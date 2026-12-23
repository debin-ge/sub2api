//go:build unit

package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil/pricingtest"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type asyncVideoBillingRepo struct {
	pricingtest.DurableUsageRepo
	applied chan string
	err     error
}

func (r *asyncVideoBillingRepo) ApplyAndRecord(ctx context.Context, cmd *service.UsageBillingCommand, log *service.UsageLog) (*service.UsageBillingApplyResult, error) {
	r.applied <- cmd.RequestID
	if r.err != nil {
		return nil, r.err
	}
	return r.DurableUsageRepo.ApplyAndRecord(ctx, cmd, log)
}

type asyncVideoBindings struct {
	grokMediaSlotBindings
	released chan error
}

func (b *asyncVideoBindings) ReleaseGrokVideoBilled(ctx context.Context, key string) error {
	err := ctx.Err()
	if _, ok := ctx.Deadline(); !ok {
		err = errors.New("claim cleanup must have a deadline")
	}
	if err == nil {
		delete(b.billed, key)
	}
	b.released <- err
	return err
}

// 上游用 Seedance 透传任务覆盖“认领后账单不丢、失败释放认领”；本 fork 已把 Seedance 改为
// 托管视频平台（自带任务账单），同一条结算路径（recordGrokMediaUsage）由 Grok 视频认领覆盖。
func TestGrokVideoBillingAfterClaim(t *testing.T) {
	for _, tc := range []struct {
		name    string
		full    bool
		timeout time.Duration
	}{
		{name: "full queue falls back inline", full: true, timeout: time.Second},
		{name: "failed write releases claim after task deadline", timeout: time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{
				WorkerCount: 1, QueueSize: 1, OverflowPolicy: "drop", TaskTimeout: tc.timeout,
			})
			t.Cleanup(pool.Stop)
			billing := &asyncVideoBillingRepo{applied: make(chan string, 2)}
			if tc.full {
				started, release := make(chan struct{}), make(chan struct{})
				t.Cleanup(func() { close(release) })
				pool.Submit(func(context.Context) { close(started); <-release })
				<-started
				require.False(t, pool.Submit(func(context.Context) {}).Dropped())
			} else {
				billing.err = errors.New("billing write failed")
			}
			bindings := &asyncVideoBindings{released: make(chan error, 1)}
			cfg := &config.Config{}
			logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
			billing.Logs = logs
			gateway := service.NewOpenAIGatewayService(nil, logs, billing, nil, nil, nil, bindings, cfg, nil, nil,
				service.NewBillingService(cfg, nil), nil, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := &OpenAIGatewayHandler{gatewayService: gateway, usageRecordWorkerPool: pool}
			c, _ := grokMediaSlotContext(t.Context(), false)
			key, _ := middleware.GetAPIKeyFromContext(c)
			key.Group.Platform = service.PlatformGrok
			key.Group.RateMultiplier = 1
			subject, _ := middleware.GetAuthSubjectFromContext(c)
			account := &service.Account{ID: 1, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey}
			id := "task-1"
			// A group tariff keeps this test independent of external price catalogs.
			price := 0.05
			key.Group.VideoPrice480P = &price
			pending := service.GrokVideoPendingBilling{Model: "grok-imagine-video", BillingModel: "grok-imagine-video", VideoResolution: "480p", VideoDurationSeconds: 5}
			require.NoError(t, gateway.StoreGrokVideoPendingBilling(t.Context(), id, subject.UserID, key.ID, pending))
			result := &service.OpenAIForwardResult{ResponseID: id, Model: "grok-imagine-video", VideoCount: 1, VideoDurationSeconds: 5}
			claim := func() *service.OpenAIForwardResult {
				return prepareGrokVideoCompletionBilling(t.Context(), h, zap.NewNop(), key, subject, id, result)
			}
			bill := claim()
			require.NotNil(t, bill)
			require.Equal(t, 1, bill.VideoCount)
			recordGrokMediaUsage(c, h, zap.NewNop(), key, subject, nil, account, bill, service.BillingKindVideo, bill.Model, nil, id)
			if tc.full {
				require.Len(t, billing.applied, 1, "a claimed video must not be dropped")
				require.Equal(t, service.StableGrokVideoBillingRequestID(id), <-billing.applied)
				require.Len(t, logs.created, 1)
				require.Equal(t, 1, (<-logs.created).VideoCount)
				require.Nil(t, claim(), "subsequent polls must not submit the same bill again")
				return
			}
			select {
			case err := <-bindings.released:
				require.NoError(t, err)
				require.NotNil(t, claim(), "the next status request must be able to retry a failed bill")
			case <-time.After(3 * time.Second):
				t.Fatal("claim not released after failed billing")
			}
		})
	}
}
