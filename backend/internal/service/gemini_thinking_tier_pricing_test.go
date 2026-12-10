//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

var geminiThinkingTierTestSuffixes = []string{"-high", "-medium", "-low", "-tiered"}

func geminiAPIKeyAccountMapping(requested, upstream string) *Account {
	return &Account{
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"model_mapping": map[string]any{requested: upstream},
		},
	}
}

// 思考档位后缀只决定推理深度，不是独立价目，且规则对所有 Gemini 型号通用。
// 此前它是型号白名单，新型号（gemini-4-hydrogen、gemini-4-neon）漏登记后，第三方
// Gemini 账号把裸名映射到 -high 档，严格准入查不到价，请求在转发前被拒成
// 503 billing_configuration_error。
func TestNormalizeGeminiThinkingTierAlias(t *testing.T) {
	for in, want := range map[string]string{
		"gemini-4-neon-high":       "gemini-4-neon",
		"gemini-4-hydrogen-medium": "gemini-4-hydrogen",
		"gemini-9-future-low":      "gemini-9-future",
		"gemini-3.8-flash-tiered":  "gemini-3.8-flash",
		"gemini-4-neon":            "gemini-4-neon",
		"gemini-4-carbon-cyber":    "gemini-4-carbon-cyber",
		"gemini-high":              "gemini-high",
		"gemini--high":             "gemini--high",
		"claude-opus-5-5-high":     "claude-opus-5-5-high",
		"gpt-5.4-high":             "gpt-5.4-high",
	} {
		require.Equal(t, want, normalizeGeminiThinkingTierAlias(in), in)
	}
}

func TestGemini4HydrogenThinkingTiersUseBuiltinFallback(t *testing.T) {
	// 目录不可用时，严格口径的内置兜底价也必须认这几个档位。
	billing := NewBillingService(&config.Config{}, nil)
	tokens := UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}
	for _, suffix := range geminiThinkingTierTestSuffixes {
		model := "gemini-4-hydrogen" + suffix
		t.Run(model, func(t *testing.T) {
			_, err := billing.GetModelPricingStrictForPlatforms([]string{PlatformGemini}, model)
			require.NoError(t, err)
			cost, err := billing.CalculateCost(model, tokens, 1)
			require.NoError(t, err)
			require.InDelta(t, 1.5+7.5+0.075, cost.TotalCost, 1e-12)
		})
	}
}

func TestGatewayServiceValidateUsagePricing_GeminiThinkingTierUsesBaseCatalogPrice(t *testing.T) {
	base := &LiteLLMModelPricing{InputCostPerToken: 2e-6, OutputCostPerToken: 10e-6, CacheReadInputTokenCost: 0.1e-6}
	tierOwn := &LiteLLMModelPricing{InputCostPerToken: 3e-6, OutputCostPerToken: 15e-6, CacheReadInputTokenCost: 0.3e-6}
	catalog := &PricingService{pricingData: map[string]*LiteLLMModelPricing{
		"gemini-4-neon":      base,
		"gemini-4-xenon-low": tierOwn,
	}}
	cfg := &config.Config{RunMode: config.RunModeStandard}
	svc := &GatewayService{cfg: cfg, billingService: NewBillingService(cfg, catalog)}

	for _, suffix := range geminiThinkingTierTestSuffixes {
		upstream := "gemini-4-neon" + suffix
		t.Run(upstream, func(t *testing.T) {
			account := geminiAPIKeyAccountMapping("gemini-4-neon", upstream)
			require.Equal(t, upstream, resolveAccountUpstreamModel(account, "gemini-4-neon"))
			require.NoError(t, svc.ValidateUsagePricing(context.Background(), nil, account, "gemini-4-neon"))
			require.Same(t, base, catalog.GetIdentifiedModelPricing(upstream))
		})
	}

	// 档位自己发布了价格时优先用它，不被基础型号覆盖。
	require.Same(t, tierOwn, catalog.GetIdentifiedModelPricing("gemini-4-xenon-low"))

	for name, upstream := range map[string]string{
		// 基础型号本身无价：通用规则不能凭空造价。
		"unpriced base model": "gemini-4-xenon-high",
		// 只认思考档位后缀，不给任意后缀凑价。
		"non-tier suffix": "gemini-4-neon-ultra",
	} {
		t.Run(name, func(t *testing.T) {
			account := geminiAPIKeyAccountMapping("gemini-4-neon", upstream)
			require.ErrorIs(t, svc.ValidateUsagePricing(context.Background(), nil, account, "gemini-4-neon"), ErrModelPricingUnavailable)
		})
	}
}
