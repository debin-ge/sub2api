package service

import "strings"

// 账号测试连接的出图判定。只看模型名（gpt-image-*）会漏掉接在 OpenAI 兼容上游的第三方
// 图片模型（如 doubao-seedream-*），所以同时认模型价格里声明的图片计费。
// 测试分流与测试弹窗的模型列表共用这一处判定，前后端不会各判一套。

// SetPricingService 注入模型价格，供测试连接识别按图片计费的模型。
func (s *AccountTestService) SetPricingService(pricing *PricingService) {
	if s != nil {
		s.pricingService = pricing
	}
}

// modelPricingService 返回网关结算使用的模型价格服务。
func (s *OpenAIGatewayService) modelPricingService() *PricingService {
	if s == nil || s.billingService == nil {
		return nil
	}
	return s.billingService.pricingService
}

// UsesOpenAIImageTest 判断账号测试 requestedModel 时应走图片接口还是文本接口。
//
// 价格可能配在公开模型名上，也可能配在映射后的上游模型名上，两个都查。只有 API Key 账号
// 能把任意模型名转发到 /images/*；OAuth 账号只支持原生图片模型，仍只按模型名判断。
func (s *AccountTestService) UsesOpenAIImageTest(account *Account, requestedModel string) bool {
	if account == nil || !account.IsOpenAI() {
		return false
	}
	requestedModel = strings.TrimSpace(requestedModel)
	upstreamModel := account.GetMappedModel(requestedModel)
	if isOpenAIImageModel(upstreamModel) {
		return true
	}
	if s == nil || s.pricingService == nil || !account.IsOpenAIApiKey() {
		return false
	}
	for _, model := range []string{requestedModel, upstreamModel} {
		entry := s.pricingService.LookupModelPricingStrictForPlatforms([]string{account.Platform}, model)
		if modelPriceDeclaresImageModel(entry) {
			return true
		}
	}
	return false
}

// modelPriceDeclaresImageModel 判断价格条目是否表明这是图片模型：按张计费，或目录标为
// image_generation。只配了图片 token 价不算，能出图的对话模型也会有这项价格。
func modelPriceDeclaresImageModel(entry *ModelPriceEntry) bool {
	if entry == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(entry.Mode), imageGenerationCatalogMode) ||
		imageBillingModeOfEntry(entry) == BillingModeImage
}
