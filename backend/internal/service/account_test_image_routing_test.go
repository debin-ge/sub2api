package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func imageTestRoutingPricing(t *testing.T) *PricingService {
	t.Helper()
	price, tokenPrice := 0.3, 1e-6
	pricing := NewPricingServiceForTest(nil)
	pricing.SeedOverridesForTest([]ModelPriceOverride{
		{
			Platform: PlatformOpenAI, ModelName: "doubao-seedream-5-0-pro", Currency: ModelPriceCurrencyUSD,
			BillingMode: BillingModeImage, Enabled: true,
			Payload: ModelPriceOverridePayload{Intervals: []PricingInterval{{TierLabel: ImageBillingSize1K, PerRequestPrice: &price}}},
		},
		{
			// 能出图的对话模型：有图片 token 价，但测试仍应走文本接口。
			Platform: PlatformOpenAI, ModelName: "chat-with-image-output", Currency: ModelPriceCurrencyUSD,
			BillingMode: BillingModeToken, Enabled: true,
			Payload: ModelPriceOverridePayload{InputCostPerToken: &tokenPrice, OutputCostPerToken: &tokenPrice, OutputCostPerImageToken: &tokenPrice},
		},
	})
	return pricing
}

func TestUsesOpenAIImageTest(t *testing.T) {
	svc := &AccountTestService{pricingService: imageTestRoutingPricing(t)}
	mapping := func(from, to string) map[string]any {
		return map[string]any{"model_mapping": map[string]any{from: to}}
	}
	for name, tc := range map[string]struct {
		svc         *AccountTestService
		platform    string
		accountType string
		credentials map[string]any
		model       string
		want        bool
	}{
		"配置了图片计费":           {svc: svc, model: "doubao-seedream-5-0-pro", want: true},
		"价格配在公开名上且有映射":      {svc: svc, credentials: mapping("doubao-seedream-5-0-pro", "ep-123"), model: "doubao-seedream-5-0-pro", want: true},
		"价格配在上游名上":          {svc: svc, credentials: mapping("my-image", "doubao-seedream-5-0-pro"), model: "my-image", want: true},
		"未配置价格的文本模型":        {svc: svc, model: "gpt-5.4"},
		"只有图片 token 价的对话模型": {svc: svc, model: "chat-with-image-output"},
		"原生图片模型不依赖价格":       {svc: &AccountTestService{}, model: "gpt-image-2", want: true},
		"OAuth 只认原生图片模型":    {svc: svc, accountType: AccountTypeOAuth, model: "doubao-seedream-5-0-pro"},
		"非 OpenAI 平台不受影响":   {svc: svc, platform: PlatformKimi, model: "doubao-seedream-5-0-pro"},
	} {
		t.Run(name, func(t *testing.T) {
			account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: tc.credentials}
			if tc.platform != "" {
				account.Platform = tc.platform
			}
			if tc.accountType != "" {
				account.Type = tc.accountType
			}
			require.Equal(t, tc.want, tc.svc.UsesOpenAIImageTest(account, tc.model))
		})
	}
}

func TestAccountTestService_ImagePricedModelUsesImagesEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/1/test", nil)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"url":"https://img.example/a.png"}]}`)),
	}}
	svc := &AccountTestService{httpUpstream: upstream, cfg: &config.Config{}, pricingService: imageTestRoutingPricing(t)}
	account := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "k", "base_url": "https://ark.example/api/v3",
			"model_mapping": map[string]any{"doubao-seedream-5-0-pro": "doubao-seedream-5-0-pro-upstream"},
		},
	}

	require.NoError(t, svc.testOpenAIAccountConnection(c, account, "doubao-seedream-5-0-pro", "", AccountTestModeDefault))

	require.Equal(t, "https://ark.example/api/v3/images/generations", upstream.lastReq.URL.String())
	require.Equal(t, "doubao-seedream-5-0-pro-upstream", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, defaultOpenAIImageTestPrompt, gjson.GetBytes(upstream.lastBody, "prompt").String())
	require.Contains(t, rec.Body.String(), "https://img.example/a.png")
}

// 守住装配：合并上游时若丢了 SetPricingService，图片计费模型会悄悄退回文本测试。
func TestProvideAccountTestService_WiresModelPricing(t *testing.T) {
	gateway := &OpenAIGatewayService{billingService: &BillingService{pricingService: imageTestRoutingPricing(t)}}
	svc := ProvideAccountTestService(nil, nil, nil, nil, nil, nil, &config.Config{}, nil, gateway, nil, nil, nil, nil)
	require.True(t, svc.UsesOpenAIImageTest(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "doubao-seedream-5-0-pro"))
}
