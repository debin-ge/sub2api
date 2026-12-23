//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 渠道没有配价时，展示链路会用模型价格合成一份渠道定价。合成行不是运营配置，不能当作
// 渠道层参与出图计费解析，否则会挡住模型价格里的 1K/2K/4K 档位价（结算时并没有这一层）。
func TestListPublic_ImageTiersFromModelPriceWithoutChannelPricing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "doubao-seedream-5-0-pro"
	price := func(v float64) *float64 { return &v }
	tier := func(label string, v float64) service.PricingInterval {
		return service.PricingInterval{TierLabel: label, PerRequestPrice: price(v)}
	}
	tiers := []service.PricingInterval{tier("1K", 0.3), tier("2K", 0.5), tier("4K", 0.5)}
	imageOverride := func(perImage *float64, intervals []service.PricingInterval) []service.ModelPriceOverride {
		return []service.ModelPriceOverride{{
			Platform: service.PlatformOpenAI, ModelName: model, Currency: service.ModelPriceCurrencyUSD,
			BillingMode: service.BillingModeImage, Enabled: true,
			Payload: service.ModelPriceOverridePayload{OutputCostPerImage: perImage, Intervals: intervals},
		}}
	}
	catalogImage := map[string]*service.ModelPriceEntry{
		model: {Mode: "image_generation", OutputCostPerImage: 0.1, OutputCostPerImageExplicit: true},
	}

	for name, tc := range map[string]struct {
		catalog        map[string]*service.ModelPriceEntry
		overrides      []service.ModelPriceOverride
		channelPricing []service.ChannelModelPricing
		mapped         bool
		want           []userMediaTierPriceDTO
	}{
		"只配档位价": {
			overrides: imageOverride(nil, tiers),
			want:      []userMediaTierPriceDTO{{"1K", 0.3}, {"2K", 0.5}, {"4K", 0.5}},
		},
		"档位价和默认按张价都配": {
			overrides: imageOverride(price(0.2), tiers),
			want:      []userMediaTierPriceDTO{{"1K", 0.3}, {"2K", 0.5}, {"4K", 0.5}},
		},
		"只配默认按张价时按结算倍数推算": {
			overrides: imageOverride(price(0.2), nil),
			want:      []userMediaTierPriceDTO{{"1K", 0.2}, {"2K", 0.3}, {"4K", 0.4}},
		},
		"渠道只配了模型映射": {
			overrides: imageOverride(nil, tiers), mapped: true,
			want: []userMediaTierPriceDTO{{"1K", 0.3}, {"2K", 0.5}, {"4K", 0.5}},
		},
		"目录图片模型叠加档位价": {
			catalog: catalogImage, overrides: imageOverride(nil, tiers),
			want: []userMediaTierPriceDTO{{"1K", 0.3}, {"2K", 0.5}, {"4K", 0.5}},
		},
		"真实渠道价仍优先于模型价格": {
			overrides: imageOverride(nil, tiers),
			channelPricing: []service.ChannelModelPricing{{
				Platform: service.PlatformOpenAI, Models: []string{model},
				BillingMode: service.BillingModeImage, Intervals: []service.PricingInterval{tier("2K", 0.45)},
			}},
			want: []userMediaTierPriceDTO{{"1K", 0.3}, {"2K", 0.45}, {"4K", 0.5}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pricing := newHandlerTestPricingService(tc.catalog)
			pricing.SeedCatalogForTest(tc.catalog)
			pricing.SeedOverridesForTest(tc.overrides)
			channel := service.Channel{
				ID: 1, Name: "public-channel", Status: service.StatusActive, GroupIDs: []int64{1},
				ModelPricing: tc.channelPricing,
			}
			if tc.mapped {
				channel.ModelMapping = map[string]map[string]string{service.PlatformOpenAI: {model: model}}
			}
			h := &AvailableChannelHandler{
				channelService: service.NewChannelService(
					&publicChannelRepoStub{channels: []service.Channel{channel}},
					&publicGroupRepoStub{groups: []service.Group{{
						ID: 1, Name: "public-openai", Platform: service.PlatformOpenAI,
						Status: service.StatusActive, RateMultiplier: 1,
					}}},
					nil, pricing, nil),
				settingService: stubAvailableChannelSettingService{},
				modelCatalog:   &stubModelCatalogProvider{byGroup: map[int64][]string{1: {model}}},
				modelPrices:    pricing,
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/channels/public", nil)

			h.ListPublic(c)

			require.Equal(t, http.StatusOK, w.Code)
			var body struct {
				Data []userAvailableChannel `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			got := body.Data[0].Platforms[0].SupportedModels[0]
			require.Equal(t, model, got.Name)
			require.NotNil(t, got.Pricing)
			require.Equal(t, string(service.BillingModeImage), got.Pricing.ImageBillingMode)
			require.Len(t, got.Pricing.ImageTierPrices, len(tc.want))
			for i, want := range tc.want {
				require.Equal(t, want.Tier, got.Pricing.ImageTierPrices[i].Tier)
				require.InDelta(t, want.Price, got.Pricing.ImageTierPrices[i].Price, 1e-12, want.Tier)
			}
		})
	}
}
