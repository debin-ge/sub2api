package routes

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// textGatewayHandlers 汇总一个文本端点在各网关族上的入口。
type textGatewayHandlers struct {
	compatible gin.HandlerFunc // OpenAI 兼容族（openai / grok / 多协议 API Key 供应商）
	miniMax    gin.HandlerFunc // 本 fork 的 MiniMax 独立网关
	windsurf   gin.HandlerFunc // 本 fork 的 Windsurf 独立网关
	generic    gin.HandlerFunc // Anthropic 原生 / Gemini / Antigravity 等通用网关
}

// dispatchTextGateway 是文本端点（messages / responses / chat completions / count_tokens）的
// 统一分发出口。MiniMax 与 Windsurf 在本 fork 有独立网关，单目标请求先于 upstream 的族分发
// 命中；composite 账号池请求没有单一目标平台，一律交给 upstream 的池分发。
func dispatchTextGateway(c *gin.Context, handlers textGatewayHandlers) {
	if dispatchForkSingleTarget(c, handlers) {
		return
	}
	dispatchOpenAICompatibleGateway(c, handlers.compatible, handlers.generic)
}

// dispatchTextCountTokens 与 dispatchTextGateway 同构，族分发沿用 count_tokens 的既有语义
// （grok 本地估算）。
func dispatchTextCountTokens(c *gin.Context, handlers textGatewayHandlers, grok gin.HandlerFunc) {
	if dispatchForkSingleTarget(c, handlers) {
		return
	}
	dispatchOpenAICompatibleCountTokens(c, handlers.compatible, grok, handlers.generic)
}

func dispatchForkSingleTarget(c *gin.Context, handlers textGatewayHandlers) bool {
	if _, pooled := compositePoolCandidatePlatforms(c); pooled {
		return false
	}
	switch service.CanonicalCNPlatform(getGroupPlatform(c)) {
	case service.PlatformMiniMax:
		handlers.miniMax(c)
		return true
	case service.PlatformWindsurf:
		handlers.windsurf(c)
		return true
	}
	return false
}

func writeMiniMaxMessages(c *gin.Context, h *handler.Handlers) {
	if h != nil && h.MiniMaxGateway != nil {
		h.MiniMaxGateway.Messages(c)
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "api_error",
			"message": "minimax gateway service unavailable",
		},
	})
}

func writeWindsurfMessages(c *gin.Context, h *handler.Handlers) {
	if h != nil && h.WindsurfGateway != nil {
		h.WindsurfGateway.Messages(c)
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "api_error",
			"message": "windsurf gateway service unavailable",
		},
	})
}
