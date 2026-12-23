// Package pricingtest builds billing dependencies for gateway tests outside the
// service package. This fork's gateways fail closed: a model without a resolvable
// price is rejected before forwarding, and settlement requires a durable
// repository. Tests that route synthetic model names therefore need a priced
// catalog and a repository stub instead of nil dependencies.
package pricingtest

import (
	"context"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

const (
	// InputPrice and OutputPrice are the per-token prices of every seeded model.
	InputPrice  = 3e-6
	OutputPrice = 15e-6
)

// NewBillingService returns a billing service whose catalog prices exactly the
// given models. Every other model keeps the production lookup rules.
func NewBillingService(cfg *config.Config, models ...string) *service.BillingService {
	catalog := make(map[string]*service.ModelPriceEntry, len(models))
	for _, model := range models {
		catalog[model] = &service.ModelPriceEntry{
			InputCostPerToken:       InputPrice,
			OutputCostPerToken:      OutputPrice,
			CacheReadInputTokenCost: InputPrice / 10,
			Mode:                    "chat",
		}
	}
	pricing := service.NewPricingService(cfg, nil)
	pricing.SeedCatalogForTest(catalog)
	return service.NewBillingService(cfg, pricing)
}

// DurableUsageRepo settles usage by writing the usage log to Logs, the way the
// production repository records the log and the charge in one transaction. A nil
// Logs discards the log for tests that only observe the charge side effects.
type DurableUsageRepo struct {
	service.DurableUsageBillingRepository
	Logs service.UsageLogRepository

	mu       sync.Mutex
	commands []service.UsageBillingCommand
}

// Commands returns a copy of the settled commands in order.
func (r *DurableUsageRepo) Commands() []service.UsageBillingCommand {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]service.UsageBillingCommand(nil), r.commands...)
}

// ApplyAndRecord writes the usage log and reports it as recorded.
func (r *DurableUsageRepo) ApplyAndRecord(ctx context.Context, cmd *service.UsageBillingCommand, log *service.UsageLog) (*service.UsageBillingApplyResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.Logs != nil {
		if _, err := r.Logs.Create(ctx, log); err != nil {
			return nil, err
		}
	}
	if cmd != nil {
		r.mu.Lock()
		r.commands = append(r.commands, *cmd)
		r.mu.Unlock()
	}
	return &service.UsageBillingApplyResult{
		Applied:          true,
		UsageLogRecorded: true,
		OutboxReceipt:    &service.UsageBillingOutboxReceipt{ID: 1, WorkerID: "pricingtest"},
	}, nil
}

// AcknowledgeUsageBillingOutbox accepts every acknowledgement.
func (r *DurableUsageRepo) AcknowledgeUsageBillingOutbox(context.Context, string, int64) error {
	return nil
}
