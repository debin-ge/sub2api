package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAccountHandlerGetAvailableModels_MarksImagePricedModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	price := 0.3
	pricing := &service.PricingService{}
	pricing.SeedOverridesForTest([]service.ModelPriceOverride{{
		Platform: service.PlatformOpenAI, ModelName: "doubao-seedream-5-0-pro", Currency: service.ModelPriceCurrencyUSD,
		BillingMode: service.BillingModeImage, Enabled: true,
		Payload: service.ModelPriceOverridePayload{Intervals: []service.PricingInterval{{TierLabel: "1K", PerRequestPrice: &price}}},
	}})
	testSvc := service.NewAccountTestService(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	testSvc.SetPricingService(pricing)
	handler := NewAccountHandler(&availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account:          service.Account{ID: 7, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey},
	}, nil, nil, nil, nil, nil, nil, nil, testSvc, nil, nil, nil, nil, nil, nil, nil)
	handler.modelCatalog = &adminModelCatalogStub{accountModels: map[int64][]string{7: {"doubao-seedream-5-0-pro", "gpt-5.4"}}}
	router := gin.New()
	router.GET("/accounts/:id/models", handler.GetAvailableModels)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts/7/models", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Data []struct {
			ID        string `json:"id"`
			ImageTest bool   `json:"image_test"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	got := map[string]bool{}
	for _, model := range body.Data {
		got[model.ID] = model.ImageTest
	}
	require.Equal(t, map[string]bool{"doubao-seedream-5-0-pro": true, "gpt-5.4": false}, got)
}
