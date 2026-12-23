//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// Ollama Cloud 的默认模型清单会直接出现在账号表单和模型列表里。本 fork 的准入是严格
// 口径：没有可识别价格就在转发前拒绝，所以清单里的每个模型都必须能按 ollama_cloud 平台
// 解析出非零价格，否则「默认能选、一用就报错」。
func TestDefaultOllamaCloudModelsAreStrictlyPriced(t *testing.T) {
	billing := NewBillingService(&config.Config{}, nil)
	models := DefaultOllamaCloudModelIDs()
	require.NotEmpty(t, models)
	for _, model := range models {
		pricing, err := billing.GetModelPricingStrictForPlatforms([]string{PlatformOllamaCloud}, model)
		require.NoError(t, err, model)
		require.Positive(t, pricing.InputPricePerToken, model)
		require.Positive(t, pricing.OutputPricePerToken, model)
	}
	_, err := billing.GetModelPricingStrictForPlatforms([]string{PlatformOllamaCloud}, "no-such-model:1b")
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
}

// 多轮请求（video_read）的账号统计成本：按 token 逐轮计价再相加，不能把各轮上下文加总后
// 误入长上下文阶梯；按次规则整个请求只收一次。
func TestApplyAccountStatsCostWithTurns(t *testing.T) {
	turns := []OpenAIUsage{
		{InputTokens: 80, OutputTokens: 10},
		{InputTokens: 90, OutputTokens: 20, HasBillingServiceTier: true, BillingServiceTier: "priority"},
	}
	total := UsageTokens{InputTokens: 170, OutputTokens: 30}
	billing := newTestBillingServiceWithPrices(map[string]*ModelPricing{
		"gpt-5.6-sol": {
			InputPricePerToken: 0.001, InputPricePerTokenPriority: 0.002,
			OutputPricePerToken: 0.002, OutputPricePerTokenPriority: 0.004,
			LongContextInputThreshold: 100, LongContextInputMultiplier: 2, LongContextOutputMultiplier: 1.5,
		},
	})
	rule := func(pricing ChannelModelPricing) []AccountStatsPricingRule {
		pricing.Models = []string{"gpt-5.6-sol"}
		return []AccountStatsPricingRule{{AccountIDs: []int64{1}, Pricing: []ChannelModelPricing{pricing}}}
	}
	for name, tc := range map[string]struct {
		channel Channel
		turns   []OpenAIUsage
		want    float64
	}{
		// 第一轮 80×0.001+10×0.002；第二轮按优先档 90×0.002+20×0.004。两轮都没过 100。
		"目录价逐轮计": {turns: turns, want: 0.1 + 0.26},
		// 对照：不拆轮时合计 170 超过阈值，走长上下文倍率。
		"没有分轮时按合计": {want: 170*0.001*2 + 30*0.002*1.5},
		"自定义 token 规则逐轮累计": {
			channel: Channel{AccountStatsPricingRules: rule(ChannelModelPricing{InputPrice: testPtrFloat64(0.01), OutputPrice: testPtrFloat64(0.1)})},
			turns:   turns, want: 170*0.01 + 30*0.1,
		},
		"自定义按次规则只收一次": {
			channel: Channel{AccountStatsPricingRules: rule(ChannelModelPricing{BillingMode: BillingModePerRequest, PerRequestPrice: testPtrFloat64(0.7)})},
			turns:   turns, want: 0.7,
		},
		"沿用客户计费只取一次": {channel: Channel{ApplyPricingToAccountStats: true}, turns: turns, want: 99},
	} {
		t.Run(name, func(t *testing.T) {
			channel := tc.channel
			channel.ID, channel.Status = 1, StatusActive
			channels := newTestChannelServiceForStats(t, &channel, 10, PlatformOpenAI)
			usageLog := &UsageLog{}
			applyAccountStatsCostWithTurns(context.Background(), usageLog, channels, billing,
				1, 10, "gpt-5.6-sol", "gpt-5.6-sol", total, tc.turns, 99, time.Time{}, true, 1.0)
			require.NotNil(t, usageLog.AccountStatsCost)
			require.InDelta(t, tc.want, *usageLog.AccountStatsCost, 1e-12)
		})
	}
}
