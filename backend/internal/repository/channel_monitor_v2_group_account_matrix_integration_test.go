//go:build integration

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2GroupAccountMatrix(t *testing.T) {
	ctx := context.Background()
	suffix := time.Now().Format("150405.000000")
	repo := NewChannelMonitorV2GroupAccountRepository(integrationDB)
	monitorRepo := &channelMonitorV2Repository{db: integrationDB}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := integrationDB.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}

	// RecomputeRange moves the shared watermark; put it back afterwards.
	var saved struct{ usage, errs, through, last, cursor sql.NullTime }
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT usage_coverage_start, error_coverage_start, data_through, last_successful_at, backfill_cursor FROM channel_monitor_v2_watermarks WHERE id = 1`).
		Scan(&saved.usage, &saved.errs, &saved.through, &saved.last, &saved.cursor))
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), `UPDATE channel_monitor_v2_watermarks SET usage_coverage_start = $1, error_coverage_start = $2, data_through = $3, last_successful_at = $4, backfill_cursor = $5 WHERE id = 1`,
			saved.usage, saved.errs, saved.through, saved.last, saved.cursor)
	})

	group := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "cmv2-am-" + suffix, Platform: service.PlatformOpenAI})
	otherGroup := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "cmv2-am-other-" + suffix, Platform: service.PlatformOpenAI})
	user := mustCreateUser(t, integrationEntClient, &service.User{Email: "cmv2-am-" + suffix + "@example.com"})
	key := mustCreateApiKey(t, integrationEntClient, &service.APIKey{UserID: user.ID, Key: "sk-cmv2-am-" + suffix})

	future := time.Now().Add(time.Hour)
	account := func(name string, a *service.Account, bind bool) int64 {
		a.Name = name + "-" + suffix
		a.Platform = service.PlatformOpenAI
		created := mustCreateAccount(t, integrationEntClient, a)
		if bind {
			mustBindAccountToGroup(t, integrationEntClient, created.ID, group.ID, 1)
		}
		return created.ID
	}
	busyID := account("a-busy", &service.Account{}, true)
	limitedID := account("b-limited", &service.Account{RateLimitResetAt: &future}, true)
	idleID := account("c-idle", &service.Account{}, true)
	goneID := account("z-gone", &service.Account{}, false)

	base := time.Now().UTC().Truncate(5 * time.Minute).Add(-60 * time.Minute)
	b0, b1, b2, b3 := base, base.Add(5*time.Minute), base.Add(10*time.Minute), base.Add(15*time.Minute)

	seq := 0
	usage := func(accountID int64, model string, at time.Time, cost float64, ttft any) {
		seq++
		exec(`INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, input_tokens, output_tokens, cache_read_tokens, first_token_ms, actual_cost, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 100, 10, 100, $7, $8, $9)`,
			user.ID, key.ID, accountID, group.ID, fmt.Sprintf("cmv2-am-u-%s-%d", suffix, seq), model, ttft, cost, at)
	}
	opsError := func(accountID any, requestID string, at time.Time, status int, message string, countTokens bool) {
		exec(`INSERT INTO ops_error_logs (error_phase, error_type, severity, status_code, error_owner, error_message, request_id, group_id, account_id, platform, model, is_count_tokens, created_at)
			VALUES ('upstream', 'upstream_error', 'error', $1, 'provider', $2, $3, $4, $5, 'openai', 'gpt-5', $6, $7)`,
			status, message, requestID, group.ID, accountID, countTokens, at)
	}

	// b0: three billed gpt-5 calls on the busy account (TTFT bounds 100/250/500),
	// one gpt-4o call, and one unbilled row that never counts as a success.
	usage(busyID, "gpt-5", b0.Add(time.Minute), 0.01, 100)
	usage(busyID, "gpt-5", b0.Add(time.Minute), 0.01, 200)
	usage(busyID, "gpt-5", b0.Add(time.Minute), 0.01, 300)
	usage(busyID, "gpt-4o", b0.Add(2*time.Minute), 0.01, nil)
	usage(busyID, "gpt-5", b0.Add(3*time.Minute), 0, nil)
	usage(busyID, "gpt-5", b2.Add(time.Minute), 0.01, nil)
	usage(busyID, "gpt-5", base.Add(-10*time.Minute), 0.01, nil) // before the window
	usage(goneID, "gpt-5", b1.Add(time.Minute), 0.01, nil)
	// b1: errors on the limited account. "dup" first failed on the busy account
	// then on the limited one: only the last attempt counts. The 429 is in an
	// ignored category; count_tokens errors never count.
	opsError(limitedID, "cmv2-am-e1-"+suffix, b1.Add(time.Minute), 500, "upstream exploded", false)
	opsError(limitedID, "cmv2-am-e2-"+suffix, b1.Add(2*time.Minute), 429, "rate limit reached", false)
	opsError(busyID, "cmv2-am-dup-"+suffix, b1.Add(time.Minute), 500, "first attempt", false)
	opsError(limitedID, "cmv2-am-dup-"+suffix, b1.Add(3*time.Minute), 502, "second attempt", false)
	opsError(limitedID, "cmv2-am-ct-"+suffix, b1.Add(time.Minute), 500, "count tokens", true)
	// b3: an error no account can be blamed for.
	opsError(nil, "cmv2-am-noacc-"+suffix, b3.Add(time.Minute), 503, "no available accounts", false)
	exec(`UPDATE accounts SET deleted_at = NOW() WHERE id = $1`, goneID)

	end := base.Add(30 * time.Minute)
	require.NoError(t, monitorRepo.RecomputeRange(ctx, base, end))

	cfg := service.ChannelMonitorV2Config{
		Enabled:                true,
		Platforms:              []service.ChannelMonitorV2PlatformConfig{{Platform: service.PlatformOpenAI, Enabled: true}},
		GroupIDs:               []int64{group.ID},
		IgnoredErrorCategories: []string{"rate_or_capacity"},
		HealthThresholds:       service.DefaultChannelMonitorV2HealthThresholds(),
	}
	filter := service.ChannelMonitorV2Filter{Range: "90m", Platforms: []string{service.PlatformOpenAI}, Start: base, End: end, Bucket: 5 * time.Minute}
	key5m := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }
	buckets := func(row service.ChannelMonitorV2GroupAccountMatrixRow) map[string]service.ChannelMonitorV2TrendPoint {
		out := map[string]service.ChannelMonitorV2TrendPoint{}
		for _, point := range row.Buckets {
			out[key5m(point.BucketStart)] = point
		}
		return out
	}

	t.Run("rows carry state and per-bucket traffic", func(t *testing.T) {
		modelScoped := filter
		modelScoped.Models = []string{"gpt-5"}
		result, err := repo.GetGroupAccountMatrix(ctx, modelScoped, cfg, group.ID, 100)
		require.NoError(t, err)
		require.Equal(t, group.Name, result.GroupName)
		require.False(t, result.Truncated)
		require.Equal(t, 300, result.Coverage.BucketSeconds)

		ids := []int64{}
		for _, item := range result.Items {
			ids = append(ids, item.ID)
		}
		require.Equal(t, []int64{limitedID, busyID, idleID, goneID}, ids, "worst state first, deleted last")
		limited, busy, idle, gone := result.Items[0], result.Items[1], result.Items[2], result.Items[3]

		require.Equal(t, service.ChannelMonitorV2AccountStateRateLimited, limited.State)
		require.True(t, limited.Bound)
		require.Equal(t, int64(0), limited.Metrics.SuccessRequests)
		require.Equal(t, int64(3), limited.Metrics.ErrorRequests, "dup counted once, on its last account")
		require.InDelta(t, 2.0/3.0, limited.Metrics.ErrorRate, 1e-9, "the 429 is ignored")
		require.Len(t, limited.Buckets, 1)
		require.Equal(t, b1, limited.Buckets[0].BucketStart.UTC())

		require.Equal(t, int64(4), busy.Metrics.SuccessRequests, "gpt-4o, unbilled and out-of-window rows excluded")
		require.Equal(t, int64(0), busy.Metrics.ErrorRequests)
		busyBuckets := buckets(busy)
		require.Len(t, busyBuckets, 2)
		require.Equal(t, int64(3), busyBuckets[key5m(b0)].Metrics.SuccessRequests)
		require.NotNil(t, busyBuckets[key5m(b0)].Metrics.TTFT.P50Ms)
		require.Equal(t, int64(250), *busyBuckets[key5m(b0)].Metrics.TTFT.P50Ms)
		require.InDelta(t, 0.5, busyBuckets[key5m(b0)].Metrics.CacheRate, 1e-9)
		require.Equal(t, int64(1), busyBuckets[key5m(b2)].Metrics.SuccessRequests)

		require.Equal(t, service.ChannelMonitorV2AccountStateAvailable, idle.State)
		require.True(t, idle.Bound)
		require.Equal(t, int64(0), idle.Metrics.RequestCount)
		require.NotNil(t, idle.Buckets)
		require.Empty(t, idle.Buckets)

		require.Equal(t, service.ChannelMonitorV2AccountStateDeleted, gone.State)
		require.False(t, gone.Bound)
		require.Equal(t, int64(1), gone.Metrics.SuccessRequests)
	})

	t.Run("buckets add up to the matrix row and score identically", func(t *testing.T) {
		result, err := repo.GetGroupAccountMatrix(ctx, filter, cfg, group.ID, 100)
		require.NoError(t, err)
		matrix, err := monitorRepo.GetMatrix(ctx, filter, cfg, service.ChannelMonitorV2GroupByPlatformGroup, true)
		require.NoError(t, err)
		var groupRow *service.ChannelMonitorV2MatrixRow
		for i := range matrix.Items {
			if matrix.Items[i].GroupID != nil && *matrix.Items[i].GroupID == group.ID {
				groupRow = &matrix.Items[i]
			}
		}
		require.NotNil(t, groupRow)

		type counts struct{ success, errors int64 }
		sum := map[string]counts{}
		for _, item := range result.Items {
			for _, point := range item.Buckets {
				c := sum[key5m(point.BucketStart)]
				c.success += point.Metrics.SuccessRequests
				c.errors += point.Metrics.ErrorRequests
				sum[key5m(point.BucketStart)] = c
			}
		}
		rowBuckets := map[string]service.ChannelMonitorV2TrendPoint{}
		for _, point := range groupRow.Buckets {
			rowBuckets[key5m(point.BucketStart)] = point
		}
		for _, at := range []time.Time{b0, b1, b2} {
			want := rowBuckets[key5m(at)].Metrics
			require.Equal(t, counts{want.SuccessRequests, want.ErrorRequests}, sum[key5m(at)], "bucket %s", key5m(at))
		}
		require.Equal(t, int64(1), rowBuckets[key5m(b3)].Metrics.ErrorRequests)
		require.NotContains(t, sum, key5m(b3), "errors without an account stay on the group row only")

		// b0 has a single contributing account, so its cell must match exactly.
		busy := result.Items[1]
		require.Equal(t, busyID, busy.ID)
		require.Equal(t, rowBuckets[key5m(b0)].Health, buckets(busy)[key5m(b0)].Health)
		require.Equal(t, rowBuckets[key5m(b0)].Metrics.TTFT, buckets(busy)[key5m(b0)].Metrics.TTFT)
	})

	t.Run("window is clamped to the aggregation coverage", func(t *testing.T) {
		exec(`UPDATE channel_monitor_v2_watermarks SET data_through = $1 WHERE id = 1`, b2)
		defer exec(`UPDATE channel_monitor_v2_watermarks SET data_through = $1 WHERE id = 1`, end)
		result, err := repo.GetGroupAccountMatrix(ctx, filter, cfg, group.ID, 100)
		require.NoError(t, err)
		require.Equal(t, busyID, result.Items[1].ID)
		require.NotContains(t, buckets(result.Items[1]), key5m(b2))
	})

	t.Run("limit keeps the worst rows", func(t *testing.T) {
		result, err := repo.GetGroupAccountMatrix(ctx, filter, cfg, group.ID, 2)
		require.NoError(t, err)
		require.True(t, result.Truncated)
		require.Len(t, result.Items, 2)
		require.Equal(t, limitedID, result.Items[0].ID)
	})

	t.Run("rows outside the monitor scope are rejected", func(t *testing.T) {
		anthropic := filter
		anthropic.Platforms = []string{service.PlatformAnthropic}
		otherCfg := cfg
		otherCfg.Platforms = append(otherCfg.Platforms, service.ChannelMonitorV2PlatformConfig{Platform: service.PlatformAnthropic, Enabled: true})
		restricted := filter
		restricted.RestrictGroups = true
		restricted.AllowedGroupIDs = []int64{otherGroup.ID}
		cases := []struct {
			name    string
			filter  service.ChannelMonitorV2Filter
			cfg     service.ChannelMonitorV2Config
			groupID int64
		}{
			{"platform not enabled", anthropic, cfg, group.ID},
			{"platform does not match the group", anthropic, otherCfg, group.ID},
			{"group not configured", filter, cfg, otherGroup.ID},
			{"group outside viewer scope", restricted, cfg, group.ID},
			{"unknown group", filter, service.ChannelMonitorV2Config{Enabled: true, Platforms: cfg.Platforms}, 1 << 40},
		}
		for _, tc := range cases {
			_, err := repo.GetGroupAccountMatrix(ctx, tc.filter, tc.cfg, tc.groupID, 100)
			require.ErrorIs(t, err, service.ErrChannelMonitorV2GroupNotMonitored, tc.name)
		}
	})
}
