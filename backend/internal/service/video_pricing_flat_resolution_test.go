package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 价格不分辨率的价目（后台不勾"分辨率"）必须接受任何分辨率与尺寸。
func TestVideoPricingConfigWithoutResolutionsAcceptsAnyOutputSize(t *testing.T) {
	profile := &VideoPricingConfig{
		Version: VideoPricingConfigVersion, Enabled: true, Currency: ModelPriceCurrencyUSD,
		Rules: []VideoPricingRule{{Key: "default", BillingUnit: VideoBillingUnitSecond, UnitPriceUSD: 0.1}},
	}
	for _, attrs := range []VideoPricingAttributes{
		{Seconds: 5}, {Seconds: 5, Resolution: "720p"}, {Seconds: 5, Size: "1280X720"}, {Seconds: 5, Size: "960x960", Resolution: "720p"},
	} {
		quote, err := ResolveVideoPricingConfig(profile, attrs)
		require.NoError(t, err, "%+v", attrs)
		require.InDelta(t, 0.5, quote.EstimatedCost, 1e-12)
	}
}

// 不分辨率的 token 价目没有声明尺寸，预扣按请求的实际尺寸 / 标准档位估算 token。
func TestVideoPricingConfigWithoutResolutionsEstimatesTokens(t *testing.T) {
	profile := &VideoPricingConfig{
		Version: VideoPricingConfigVersion, Enabled: true, Currency: ModelPriceCurrencyUSD,
		Estimators: map[string]VideoUsageEstimator{"auto": {
			Type: VideoEstimatorPixelFrame, TokenScope: VideoTokenScopeInputPlusOutput, FPS: 24, Divisor: 1024, MaxInputVideoSeconds: 15,
		}},
		Rules: []VideoPricingRule{{Key: "default", BillingUnit: VideoBillingUnitVideoToken, UnitPriceUSD: 1e-6, Estimator: "auto"}},
	}
	for name, tc := range map[string]struct {
		attrs VideoPricingAttributes
		want  float64
	}{
		"分辨率名":   {VideoPricingAttributes{Seconds: 5, Resolution: "1080p"}, 243_000},
		"具体尺寸":   {VideoPricingAttributes{Seconds: 5, Size: "1280x720"}, 108_000},
		"都没写":    {VideoPricingAttributes{Seconds: 5}, 108_000},
		"参考视频计入": {VideoPricingAttributes{Seconds: 5, Resolution: "720p", InputHasVideo: true}, 432_000},
	} {
		t.Run(name, func(t *testing.T) {
			quote, err := ResolveVideoPricingConfig(profile, tc.attrs)
			require.NoError(t, err)
			require.Equal(t, tc.want, quote.EstimatedUnits)
		})
	}
	_, err := ResolveVideoPricingConfig(profile, VideoPricingAttributes{Seconds: 5, Resolution: "unknown"})
	require.ErrorIs(t, err, ErrVideoPricingResolutionMissing)
}

// 同档位的其他比例按面积归档；没配价的档位仍然拒绝，也不能靠谎报分辨率降档。
func TestVideoPricingConfigGroupsUndeclaredSizesByTier(t *testing.T) {
	profile := &VideoPricingConfig{
		Version: VideoPricingConfigVersion, Enabled: true, Currency: ModelPriceCurrencyUSD,
		Resolutions: map[string]VideoResolutionSpec{
			"480p": {Sizes: []string{"864x496"}}, "720p": {Sizes: []string{"1280x720"}}, "768p": {Sizes: []string{"1366x768"}},
		},
		Rules: []VideoPricingRule{
			{Key: "480p", BillingUnit: VideoBillingUnitSecond, UnitPriceUSD: 0.1, Conditions: VideoPricingConditions{Resolutions: []string{"480p"}}},
			{Key: "720p", BillingUnit: VideoBillingUnitSecond, UnitPriceUSD: 0.2, Conditions: VideoPricingConditions{Resolutions: []string{"720p"}}},
			{Key: "768p", BillingUnit: VideoBillingUnitSecond, UnitPriceUSD: 0.3, Conditions: VideoPricingConditions{Resolutions: []string{"768p"}}},
		},
	}
	for size, want := range map[string]string{"864x480": "480p", "960x960": "720p", "720x1280": "720p", "1366x768": "768p"} {
		quote, err := ResolveVideoPricingConfig(profile, VideoPricingAttributes{Seconds: 5, Size: size})
		require.NoError(t, err, size)
		require.Equal(t, want, quote.RuleKey, size)
	}
	_, err := ResolveVideoPricingConfig(profile, VideoPricingAttributes{Seconds: 5, Size: "1920x1080", Resolution: "480p"})
	require.ErrorIs(t, err, ErrVideoPricingResolutionMissing)
}
