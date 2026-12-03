package routes

import (
	"mime"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	compositeVideoJSONBodyLimit = int64(1 << 20)
	videoWebhookBodyLimit       = int64(1 << 20)
)

// RegisterGatewayRoutes 注册 API 网关路由（Claude/OpenAI/Gemini 兼容）
func RegisterGatewayRoutes(
	r *gin.Engine,
	h *handler.Handlers,
	apiKeyAuth middleware.APIKeyAuthMiddleware,
	apiKeyService *service.APIKeyService,
	subscriptionService *service.SubscriptionService,
	opsService *service.OpsService,
	settingService *service.SettingService,
	compositeResolver *service.CompositeRouteResolver,
	cfg *config.Config,
) {
	// CompatibleGateway is the canonical multi-protocol ingress. Keep a
	// fallback for tests/integrations that still construct only OpenAIGateway.
	if h != nil && h.CompatibleGateway == nil {
		h.CompatibleGateway = h.OpenAIGateway
	}
	bodyMemoryBudget := pkghttputil.NewBodyMemoryBudget(cfg.Gateway.RequestBodyMemoryBudgetBytes)
	bodyLimit := middleware.RequestBodyLimit(cfg.Gateway.MaxBodySize, bodyMemoryBudget)
	textBodyLimit := middleware.RequestBodyLimit(cfg.Gateway.TextMaxBodySize, bodyMemoryBudget)
	// 分组链上的中间件（白名单、字段歧义检查、合成路由）会在 handler 之前读完
	// 请求体，路由级的上限来不及生效；纯文本入口的上限必须在分组层按路由选择。
	textBodyRoutes := map[string]bool{
		"/v1/systemone":                   true,
		"/v1/alpha/search":                true,
		"/v1/embeddings":                  true,
		"/backend-api/codex/alpha/search": true,
	}
	groupBodyLimit := func(c *gin.Context) {
		if textBodyRoutes[c.FullPath()] {
			textBodyLimit(c)
			return
		}
		bodyLimit(c)
	}
	clientRequestID := middleware.ClientRequestID()
	opsErrorLogger := handler.OpsErrorLoggerMiddleware(opsService)
	endpointNorm := handler.InboundEndpointMiddleware()
	compositeTarget := compositeTargetPlatformMiddleware(compositeResolver, h.Video)
	videoCreateIntent := gin.HandlerFunc(h.Video.CreateIntentMiddleware)
	compositeGeminiTarget := compositeGeminiTargetPlatformMiddleware(compositeResolver)
	// byteDanceVideoOnly 拦截"仅视频"平台分组（bytedance 与聚合媒体平台 fal /
	// wavespeed / runware）的非视频请求。变量名保留 byteDanceVideoOnly：路由契约测试
	// 按源码文本校验它在四组入口上的挂载位置。
	byteDanceVideoOnly := func(c *gin.Context) {
		platform := getGroupPlatform(c)
		if !service.IsVideoOnlyPlatform(platform) {
			c.Next()
			return
		}
		// 仅视频平台只走 Ark 任务协议（/contents/generations/*）与几条只读账务接口；
		// /v1/videos* 的 OpenAI 形态对它们已下线，给出指向新入口的错误码。
		if service.IsArkVideoPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		path := strings.TrimPrefix(c.Request.URL.Path, "/v1")
		if path == "/models" || path == "/balance" || path == "/usage" || path == "/sub2api/billing" {
			c.Next()
			return
		}
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
		if path == "/videos" || strings.HasPrefix(path, "/videos/") {
			writeVideoUseArkEndpoint(c, platform)
		} else {
			writeVideoOnlyPlatformUnsupported(c, platform)
		}
		c.Abort()
	}

	// 未分组 Key 拦截中间件（按协议格式区分错误响应）
	requireGroupAnthropic := middleware.RequireGroupAssignment(settingService, middleware.AnthropicErrorWriter)
	requireGroupGoogle := middleware.RequireGroupAssignment(settingService, middleware.GoogleErrorWriter)

	// 分组级模型白名单准入：在 apiKeyAuth 之后、compositeTarget 之前，
	// 保证校验发生在合成路由改写与调度之前，且只看客户端书写的模型名。
	groupModelAllowlist := middleware.GroupModelAllowlist()

	// 请求体字段歧义拒绝：同名字段重复且取值不一致（如两个不同的 model）时，
	// 计费读到的值和实际转发的值会分叉。对所有分组生效，紧跟在白名单准入之后、
	// 合成路由改写之前，白名单的拒绝响应保持不变。
	rejectConflictingFields := middleware.RejectConflictingRequestFields()

	isOpenAIResponsesCompatibleGatewayPlatform := func(c *gin.Context) bool {
		return domain.UsesOpenAIGateway(service.CanonicalCNPlatform(getGroupPlatform(c)))
	}
	countTokensHandler := func(c *gin.Context) {
		switch platform := service.CanonicalCNPlatform(getGroupPlatform(c)); {
		case platform == service.PlatformGrok:
			h.CompatibleGateway.GrokCountTokens(c)
		case platform == service.PlatformMiniMax:
			writeMiniMaxUnsupported(c, h)
		case platform == service.PlatformWindsurf:
			writeWindsurfUnsupported(c, h)
		case domain.UsesOpenAIGateway(platform):
			h.CompatibleGateway.CountTokens(c)
		default:
			h.Gateway.CountTokens(c)
		}
	}
	codexModelsHandler := func(c *gin.Context) {
		dispatchCodexModelsGateway(c, h.OpenAIGateway.CodexModels, h.Gateway.CodexModels)
	}
	modelsHandler := func(c *gin.Context) {
		if c.Query("client_version") != "" {
			codexModelsHandler(c)
			return
		}
		h.Gateway.Models(c)
	}
	isOpenAIOnlyEndpointGatewayPlatform := func(c *gin.Context) bool {
		return getGroupPlatform(c) == service.PlatformOpenAI
	}
	imagesHandler := func(c *gin.Context) {
		switch getGroupPlatform(c) {
		case service.PlatformOpenAI:
			h.CompatibleGateway.Images(c)
		case service.PlatformGrok:
			h.CompatibleGateway.GrokImages(c)
		case service.PlatformMiniMax:
			writeMiniMaxUnsupported(c, h)
		case service.PlatformWindsurf:
			writeWindsurfUnsupported(c, h)
		default:
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusNotFound, gin.H{
				"error": gin.H{
					"type":    "not_found_error",
					"message": "Images API is not supported for this platform",
				},
			})
		}
	}
	videoUnsupported := func(c *gin.Context) {
		if platform := getGroupPlatform(c); service.IsArkVideoPlatform(platform) {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			writeVideoUseArkEndpoint(c, platform)
			return
		}
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
		c.JSON(http.StatusNotFound, gin.H{
			"error": gin.H{
				"type":    "not_found_error",
				"message": "Videos API is not supported for this platform",
			},
		})
	}
	videoCreateHandler := func(c *gin.Context) {
		platform := getGroupPlatform(c)
		switch {
		case platform == service.PlatformGrok:
			h.CompatibleGateway.GrokVideoGeneration(c)
		case isManagedVideoGroupPlatform(platform):
			if h.Video == nil {
				videoUnsupported(c)
				return
			}
			h.Video.Create(c)
		default:
			videoUnsupported(c)
		}
	}
	legacyVideoGenerationHandler := func(c *gin.Context) {
		if platform := getGroupPlatform(c); platform == service.PlatformGrok || platform == service.PlatformComposite {
			h.CompatibleGateway.GrokVideoGeneration(c)
			return
		}
		videoUnsupported(c)
	}
	videoRetrieveHandler := func(c *gin.Context) {
		platform := getGroupPlatform(c)
		if platform == service.PlatformGrok || (platform == service.PlatformComposite && !service.IsValidVideoTaskID(c.Param("request_id"))) {
			h.CompatibleGateway.GrokVideoStatus(c)
			return
		}
		if !isManagedVideoGroupPlatform(platform) || h.Video == nil {
			videoUnsupported(c)
			return
		}
		h.Video.Retrieve(c)
	}
	videoContentHandler := func(c *gin.Context) {
		platform := getGroupPlatform(c)
		if platform == service.PlatformGrok || (platform == service.PlatformComposite && !service.IsValidVideoTaskID(c.Param("request_id"))) {
			h.CompatibleGateway.GrokVideoContent(c)
			return
		}
		if !isManagedVideoGroupPlatform(platform) || h.Video == nil {
			videoUnsupported(c)
			return
		}
		h.Video.Content(c)
	}
	legacyVideoStatusHandler := func(c *gin.Context) {
		if platform := getGroupPlatform(c); platform == service.PlatformGrok || platform == service.PlatformComposite {
			h.CompatibleGateway.GrokVideoStatus(c)
			return
		}
		videoUnsupported(c)
	}
	legacyVideoContentHandler := func(c *gin.Context) {
		if platform := getGroupPlatform(c); platform == service.PlatformGrok || platform == service.PlatformComposite {
			h.CompatibleGateway.GrokVideoContent(c)
			return
		}
		videoUnsupported(c)
	}
	videoEditHandler := func(c *gin.Context) {
		platform := getGroupPlatform(c)
		switch {
		case platform == service.PlatformGrok:
			h.CompatibleGateway.GrokVideoEdit(c)
		case isManagedVideoGroupPlatform(platform):
			if h.Video == nil {
				videoUnsupported(c)
				return
			}
			h.Video.Edit(c)
		default:
			videoUnsupported(c)
		}
	}
	videoExtensionHandler := func(c *gin.Context) {
		platform := getGroupPlatform(c)
		switch {
		case platform == service.PlatformGrok:
			h.CompatibleGateway.GrokVideoExtension(c)
		case isManagedVideoGroupPlatform(platform):
			if h.Video == nil {
				videoUnsupported(c)
				return
			}
			h.Video.Extend(c)
		default:
			videoUnsupported(c)
		}
	}
	videoListHandler := func(c *gin.Context) {
		if isManagedVideoGroupPlatform(getGroupPlatform(c)) && h.Video != nil {
			h.Video.List(c)
			return
		}
		videoUnsupported(c)
	}
	videoModelsHandler := func(c *gin.Context) {
		if isManagedVideoGroupPlatform(getGroupPlatform(c)) && h.Video != nil {
			h.Video.Models(c)
			return
		}
		videoUnsupported(c)
	}
	videoDeleteHandler := func(c *gin.Context) {
		if isManagedVideoGroupPlatform(getGroupPlatform(c)) && h.Video != nil {
			h.Video.Delete(c)
			return
		}
		videoUnsupported(c)
	}
	videoCharacterCreateHandler := func(c *gin.Context) {
		if (getGroupPlatform(c) == service.PlatformOpenAI || getGroupPlatform(c) == service.PlatformComposite) && h.Video != nil {
			h.Video.CreateCharacter(c)
			return
		}
		videoUnsupported(c)
	}
	videoCharacterGetHandler := func(c *gin.Context) {
		if (getGroupPlatform(c) == service.PlatformOpenAI || getGroupPlatform(c) == service.PlatformComposite) && h.Video != nil {
			h.Video.GetCharacter(c)
			return
		}
		videoUnsupported(c)
	}
	videoCharacterDeleteHandler := func(c *gin.Context) {
		if (getGroupPlatform(c) == service.PlatformOpenAI || getGroupPlatform(c) == service.PlatformComposite) && h.Video != nil {
			h.Video.DeleteCharacter(c)
			return
		}
		videoUnsupported(c)
	}
	videoProviderWebhookHandler := func(c *gin.Context) {
		if h == nil || h.Video == nil {
			videoUnsupported(c)
			return
		}
		h.Video.ProviderWebhook(c)
	}
	r.POST("/webhooks/videos/:provider/:account_id", middleware.RequestBodyLimit(videoWebhookBodyLimit), clientRequestID, opsErrorLogger, videoProviderWebhookHandler)
	// /responses/*subpath 的子路径会被转发到上游同名端点之后，因此在入口就拒掉
	// 不可转发的子路径，不让它进入调度与转发流程。可转发的判定见
	// service.IsForwardableOpenAIResponsesRequestPath 及 upstream_path_guard.go。
	guardResponsesSubpath := func(next gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			if !service.IsForwardableOpenAIResponsesRequestPath(c) {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
				c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
					"error": gin.H{
						"type":    "not_found_error",
						"message": "Unsupported responses subpath",
					},
				})
				return
			}
			if service.IsOpenAIResponsesInputTokensRequestPath(c) && isOpenAIResponsesCompatibleGatewayPlatform(c) {
				h.OpenAIGateway.ResponsesInputTokens(c)
				return
			}
			next(c)
		}
	}

	// API网关（Claude API兼容）
	gateway := r.Group("/v1")
	gateway.Use(groupBodyLimit)
	gateway.Use(clientRequestID)
	gateway.Use(opsErrorLogger)
	gateway.Use(endpointNorm)
	gateway.Use(gin.HandlerFunc(apiKeyAuth))
	gateway.GET("/sub2api/billing", h.Gateway.KeyBillingInfo)
	gateway.Use(groupModelAllowlist)
	gateway.Use(rejectConflictingFields)
	gateway.Use(compositeTarget)
	gateway.Use(byteDanceVideoOnly)
	gateway.Use(videoCreateIntent)
	gateway.Use(requireGroupAnthropic)
	{
		// /v1/messages: auto-route based on group platform
		gateway.POST("/messages", func(c *gin.Context) {
			switch getGroupPlatform(c) {
			case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
				h.CompatibleGateway.Messages(c)
				return
			case service.PlatformMiniMax:
				if h.MiniMaxGateway == nil {
					c.JSON(http.StatusServiceUnavailable, gin.H{
						"type": "error",
						"error": gin.H{
							"type":    "api_error",
							"message": "minimax gateway service unavailable",
						},
					})
					return
				}
				h.MiniMaxGateway.Messages(c)
				return
			case service.PlatformWindsurf:
				if h.WindsurfGateway == nil {
					c.JSON(http.StatusServiceUnavailable, gin.H{
						"type": "error",
						"error": gin.H{
							"type":    "api_error",
							"message": "windsurf gateway service unavailable",
						},
					})
					return
				}
				h.WindsurfGateway.Messages(c)
				return
			}
			h.Gateway.Messages(c)
		})
		// System One carries only JSON text; groupBodyLimit applies the text body limit.
		gateway.POST("/systemone", h.Gateway.SystemOne)
		// /v1/messages/count_tokens: OpenAI bridges upstream, Grok estimates
		// locally, while fork-specific providers keep their explicit capability gates.
		gateway.POST("/messages/count_tokens", countTokensHandler)
		// Codex CLI / Codex app refresh their model picker from the provider's
		// /models endpoint with a client_version query and expect the ChatGPT
		// Codex manifest format; other clients keep the OpenAI-style list.
		gateway.GET("/models", modelsHandler)
		// Single-model discovery never selects the Codex client_version manifest.
		gateway.GET("/models/:model", h.Gateway.Models)
		gateway.GET("/balance", h.Gateway.Balance)
		// /v1/usage 是纯本地端点（用量/额度/限速/余额均取自本地库，不回源上游），
		// 因此对所有分组平台一律放行，与相邻的 /v1/balance 保持一致。
		gateway.GET("/usage", h.Gateway.Usage)
		gateway.POST("/live", h.CompatibleGateway.Live)
		gateway.GET("/live/:call_id", h.CompatibleGateway.LiveSideband)
		// OpenAI Responses API: auto-route based on group platform
		gateway.POST("/responses", func(c *gin.Context) {
			switch getGroupPlatform(c) {
			case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
				h.CompatibleGateway.Responses(c)
				return
			case service.PlatformMiniMax:
				writeMiniMaxResponses(c, h)
				return
			case service.PlatformWindsurf:
				writeWindsurfResponses(c, h)
				return
			}
			h.Gateway.Responses(c)
		})
		gateway.POST("/responses/*subpath", guardResponsesSubpath(func(c *gin.Context) {
			switch getGroupPlatform(c) {
			case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
				h.CompatibleGateway.Responses(c)
				return
			case service.PlatformMiniMax:
				writeMiniMaxUnsupported(c, h)
				return
			case service.PlatformWindsurf:
				writeWindsurfUnsupported(c, h)
				return
			}
			h.Gateway.Responses(c)
		}))
		gateway.POST("/alpha/search", h.CompatibleGateway.AlphaSearch)
		gateway.GET("/responses", func(c *gin.Context) {
			if getGroupPlatform(c) == service.PlatformMiniMax {
				writeMiniMaxUnsupported(c, h)
				return
			}
			if getGroupPlatform(c) == service.PlatformWindsurf {
				writeWindsurfUnsupported(c, h)
				return
			}
			h.CompatibleGateway.ResponsesWebSocket(c)
		})
		// OpenAI Chat Completions API: auto-route based on group platform
		gateway.POST("/chat/completions", func(c *gin.Context) {
			switch getGroupPlatform(c) {
			case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
				h.CompatibleGateway.ChatCompletions(c)
				return
			case service.PlatformMiniMax:
				writeMiniMaxChatCompletions(c, h)
				return
			case service.PlatformWindsurf:
				writeWindsurfChatCompletions(c, h)
				return
			}
			h.Gateway.ChatCompletions(c)
		})
		gateway.POST("/embeddings", func(c *gin.Context) {
			if !isOpenAIOnlyEndpointGatewayPlatform(c) {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
				c.JSON(http.StatusNotFound, gin.H{
					"error": gin.H{
						"type":    "not_found_error",
						"message": "Embeddings API is not supported for this platform",
					},
				})
				return
			}
			h.CompatibleGateway.Embeddings(c)
		})
		gateway.POST("/images/generations", imagesHandler)
		gateway.POST("/images/edits", imagesHandler)
		gateway.POST("/images/generations/async", h.AsyncImage.Submit)
		gateway.POST("/images/edits/async", h.AsyncImage.Submit)
		gateway.GET("/images/tasks/:task_id", h.AsyncImage.Get)
		gateway.POST("/images/batches", h.BatchImage.Submit)
		gateway.GET("/images/batches", h.BatchImage.List)
		gateway.GET("/images/batches/models", h.BatchImage.Models)
		gateway.GET("/images/batches/:id", h.BatchImage.Get)
		gateway.GET("/images/batches/:id/items", h.BatchImage.Items)
		gateway.GET("/images/batches/:id/items/:custom_id/content", h.BatchImage.ItemContent)
		gateway.GET("/images/batches/:id/download", h.BatchImage.Download)
		gateway.POST("/images/batches/:id/cancel", h.BatchImage.Cancel)
		gateway.DELETE("/images/batches/:id", h.BatchImage.DeleteRecord)
		gateway.DELETE("/images/batches/:id/outputs", h.BatchImage.DeleteOutputs)
		// OpenAI-compatible clients may create through /videos; xAI receives the
		// canonical /videos/generations route inside the Grok media forwarder.
		gateway.POST("/videos", videoCreateHandler)
		gateway.GET("/videos", videoListHandler)
		// 静态段先于 /videos/:request_id 匹配，与既有的 /videos/characters 同理。
		gateway.GET("/videos/models", videoModelsHandler)
		gateway.POST("/videos/generations", legacyVideoGenerationHandler)
		gateway.POST("/videos/edits", videoEditHandler)
		gateway.POST("/videos/extensions", videoExtensionHandler)
		gateway.POST("/videos/characters", videoCharacterCreateHandler)
		gateway.GET("/videos/characters/:character_id", videoCharacterGetHandler)
		gateway.DELETE("/videos/characters/:character_id", videoCharacterDeleteHandler)
		gateway.GET("/videos/generations/:request_id/content", legacyVideoContentHandler)
		gateway.GET("/videos/edits/:request_id/content", legacyVideoContentHandler)
		gateway.GET("/videos/extensions/:request_id/content", legacyVideoContentHandler)
		gateway.GET("/videos/generations/:request_id", legacyVideoStatusHandler)
		gateway.GET("/videos/edits/:request_id", legacyVideoStatusHandler)
		gateway.GET("/videos/extensions/:request_id", legacyVideoStatusHandler)
		gateway.GET("/videos/:request_id", videoRetrieveHandler)
		gateway.DELETE("/videos/:request_id", videoDeleteHandler)
		gateway.GET("/videos/:request_id/content", videoContentHandler)
		gateway.HEAD("/videos/:request_id/content", videoContentHandler)

		// xAI Voice APIs (Grok platform only): HTTP TTS/STT + Realtime WS.
		// Not part of the creation-center product surface — gateway relay only.
		voiceHandler := func(endpoint string) gin.HandlerFunc {
			return func(c *gin.Context) {
				if getGroupPlatform(c) != service.PlatformGrok {
					service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
					c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Voice API is not supported for this platform"}})
					return
				}
				h.CompatibleGateway.GrokVoice(c, endpoint)
			}
		}
		gateway.POST("/tts", voiceHandler("tts"))
		gateway.POST("/stt", voiceHandler("stt"))
		gateway.POST("/custom-voices", voiceHandler("custom-voices"))
		customVoicePathHandler := func(c *gin.Context) {
			if getGroupPlatform(c) != service.PlatformGrok {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
				c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Voice API is not supported for this platform"}})
				return
			}
			h.CompatibleGateway.GrokVoice(c, grokCustomVoiceEndpoint(c))
		}
		gateway.GET("/custom-voices", voiceHandler("custom-voices"))
		gateway.GET("/custom-voices/:voice_id/audio", customVoicePathHandler)
		gateway.GET("/custom-voices/:voice_id", customVoicePathHandler)
		gateway.PATCH("/custom-voices/:voice_id", customVoicePathHandler)
		gateway.DELETE("/custom-voices/:voice_id", customVoicePathHandler)
		gateway.GET("/realtime", func(c *gin.Context) {
			if getGroupPlatform(c) != service.PlatformGrok {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
				c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Realtime API is not supported for this platform"}})
				return
			}
			h.CompatibleGateway.GrokRealtime(c)
		})
		gateway.POST("/web_search", func(c *gin.Context) {
			if getGroupPlatform(c) != service.PlatformGrok {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
				c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Web Search API is not supported for this platform"}})
				return
			}
			h.Gateway.WebSearch(c)
		})
		gateway.POST("/x_search", func(c *gin.Context) {
			if getGroupPlatform(c) != service.PlatformGrok {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
				c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "X Search API is not supported for this platform"}})
				return
			}
			h.Gateway.XSearch(c)
		})
	}

	// Gemini 原生 API 兼容层（Gemini SDK/CLI 直连）
	gemini := r.Group("/v1beta")
	gemini.Use(bodyLimit)
	gemini.Use(clientRequestID)
	gemini.Use(opsErrorLogger)
	gemini.Use(endpointNorm)
	gemini.Use(middleware.APIKeyAuthWithSubscriptionGoogle(apiKeyService, subscriptionService, cfg))
	gemini.Use(groupModelAllowlist)
	gemini.Use(rejectConflictingFields)
	gemini.Use(compositeGeminiTarget)
	gemini.Use(byteDanceVideoOnly)
	gemini.Use(requireGroupGoogle)
	{
		gemini.GET("/models", h.Gateway.GeminiV1BetaListModels)
		gemini.GET("/models/:model", h.Gateway.GeminiV1BetaGetModel)
		// Gin treats ":" as a param marker, but Gemini uses "{model}:{action}" in the same segment.
		gemini.POST("/models/*modelAction", h.Gateway.GeminiV1BetaModels)
		// 显式上下文缓存：网关自管资源 ID 与账号绑定，list/get 只读本地记录。
		gemini.POST("/cachedContents", h.Gateway.GeminiCachedContentsCreate)
		gemini.GET("/cachedContents", h.Gateway.GeminiCachedContentsList)
		gemini.GET("/cachedContents/:cacheID", h.Gateway.GeminiCachedContentsGet)
		gemini.PATCH("/cachedContents/:cacheID", h.Gateway.GeminiCachedContentsPatch)
		gemini.DELETE("/cachedContents/:cacheID", h.Gateway.GeminiCachedContentsDelete)
	}

	// OpenAI Responses API（不带v1前缀的别名）— auto-route based on group platform
	responsesHandler := func(c *gin.Context) {
		switch getGroupPlatform(c) {
		case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
			h.CompatibleGateway.Responses(c)
			return
		case service.PlatformMiniMax:
			writeMiniMaxResponses(c, h)
			return
		case service.PlatformWindsurf:
			writeWindsurfResponses(c, h)
			return
		}
		h.Gateway.Responses(c)
	}
	responsesSubpathHandler := func(c *gin.Context) {
		switch getGroupPlatform(c) {
		case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
			h.CompatibleGateway.Responses(c)
			return
		case service.PlatformMiniMax:
			writeMiniMaxUnsupported(c, h)
			return
		case service.PlatformWindsurf:
			writeWindsurfUnsupported(c, h)
			return
		}
		h.Gateway.Responses(c)
	}
	// Root aliases share the same allowlist and composite-routing middleware.
	rootRoute := func(method, path string, limit gin.HandlerFunc, handler gin.HandlerFunc) {
		r.Handle(method, path, limit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, byteDanceVideoOnly, requireGroupAnthropic, handler)
	}
	// Ark 视频任务协议（五家托管视频平台的唯一公开入口）。创建请求的体上限独立配置：
	// content[] 里的 data: URI 图片会内联在请求体里。
	arkTaskBodyLimit := bodyLimit
	if cfg.Gateway.Video.TaskJSONBodyMaxBytes > cfg.Gateway.MaxBodySize {
		arkTaskBodyLimit = middleware.RequestBodyLimit(cfg.Gateway.Video.TaskJSONBodyMaxBytes)
	}
	arkVideo := func(invoke func(*handler.VideoHandler, *gin.Context)) gin.HandlerFunc {
		return func(c *gin.Context) {
			if h == nil || h.Video == nil {
				videoUnsupported(c)
				return
			}
			invoke(h.Video, c)
		}
	}
	arkCreateRoute := func(path string) {
		r.Handle(http.MethodPost, path, arkTaskBodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth),
			groupModelAllowlist, rejectConflictingFields, compositeTarget, byteDanceVideoOnly, videoCreateIntent, requireGroupAnthropic,
			arkVideo(func(v *handler.VideoHandler, c *gin.Context) { v.ArkCreate(c) }))
	}
	arkSignedContentHandler := arkVideo(func(v *handler.VideoHandler, c *gin.Context) { v.ArkSignedContent(c) })
	for _, prefix := range []string{"/api/v3", "/v3", "/v1", ""} {
		arkCreateRoute(prefix + service.ArkVideoTasksPathSuffix)
		rootRoute(http.MethodGet, prefix+service.ArkVideoTasksPathSuffix, bodyLimit, arkVideo(func(v *handler.VideoHandler, c *gin.Context) { v.ArkList(c) }))
		rootRoute(http.MethodGet, prefix+service.ArkVideoTasksPathSuffix+"/:task_id", bodyLimit, arkVideo(func(v *handler.VideoHandler, c *gin.Context) { v.ArkRetrieve(c) }))
		rootRoute(http.MethodDelete, prefix+service.ArkVideoTasksPathSuffix+"/:task_id", bodyLimit, arkVideo(func(v *handler.VideoHandler, c *gin.Context) { v.ArkDelete(c) }))
		rootRoute(http.MethodGet, prefix+service.ArkVideoModelsPathSuffix, bodyLimit, arkVideo(func(v *handler.VideoHandler, c *gin.Context) { v.ArkModels(c) }))
		// 签名内容链接：URL 自带 HMAC 签名与过期时间，不挂 API Key（与 /v1/videos/:id/content/signed 同理）。
		r.GET(prefix+service.ArkVideoTasksPathSuffix+"/:task_id/content", bodyLimit, clientRequestID, opsErrorLogger, arkSignedContentHandler)
		r.HEAD(prefix+service.ArkVideoTasksPathSuffix+"/:task_id/content", bodyLimit, clientRequestID, opsErrorLogger, arkSignedContentHandler)
	}
	rootRoute(http.MethodPost, "/responses", bodyLimit, responsesHandler)
	rootRoute(http.MethodPost, "/responses/*subpath", bodyLimit, guardResponsesSubpath(responsesSubpathHandler))
	rootRoute(http.MethodPost, "/alpha/search", textBodyLimit, h.CompatibleGateway.AlphaSearch)
	rootRoute(http.MethodGet, "/responses", bodyLimit, func(c *gin.Context) {
		if getGroupPlatform(c) == service.PlatformMiniMax {
			writeMiniMaxUnsupported(c, h)
			return
		}
		if getGroupPlatform(c) == service.PlatformWindsurf {
			writeWindsurfUnsupported(c, h)
			return
		}
		h.CompatibleGateway.ResponsesWebSocket(c)
	})
	rootRoute(http.MethodGet, "/models", bodyLimit, modelsHandler)
	rootRoute(http.MethodGet, "/models/:model", bodyLimit, h.Gateway.Models)
	rootRoute(http.MethodPost, "/messages/count_tokens", bodyLimit, countTokensHandler)
	codexDirect := r.Group("/backend-api/codex")
	codexDirect.Use(groupBodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, byteDanceVideoOnly, requireGroupAnthropic)
	{
		codexDirect.POST("/realtime/calls", h.CompatibleGateway.Live)
		codexDirect.GET("/:call_id", h.CompatibleGateway.LiveSideband)
		codexDirect.POST("/responses", responsesHandler)
		codexDirect.POST("/responses/*subpath", guardResponsesSubpath(responsesSubpathHandler))
		codexDirect.POST("/alpha/search", h.CompatibleGateway.AlphaSearch)
		codexDirect.GET("/responses", func(c *gin.Context) {
			if getGroupPlatform(c) == service.PlatformMiniMax {
				writeMiniMaxUnsupported(c, h)
				return
			}
			if getGroupPlatform(c) == service.PlatformWindsurf {
				writeWindsurfUnsupported(c, h)
				return
			}
			h.CompatibleGateway.ResponsesWebSocket(c)
		})
		codexDirect.GET("/models", codexModelsHandler)
	}
	// OpenAI Chat Completions API（不带v1前缀的别名）— auto-route based on group platform
	rootRoute(http.MethodPost, "/chat/completions", bodyLimit, func(c *gin.Context) {
		switch getGroupPlatform(c) {
		case service.PlatformOpenAI, service.PlatformGrok, service.PlatformKimi, service.PlatformZhipu, service.PlatformDeepseek, service.PlatformGLM, service.PlatformOpenCodeGo:
			h.CompatibleGateway.ChatCompletions(c)
			return
		case service.PlatformMiniMax:
			writeMiniMaxChatCompletions(c, h)
			return
		case service.PlatformWindsurf:
			writeWindsurfChatCompletions(c, h)
			return
		}
		h.Gateway.ChatCompletions(c)
	})
	rootRoute(http.MethodPost, "/embeddings", textBodyLimit, func(c *gin.Context) {
		if !isOpenAIOnlyEndpointGatewayPlatform(c) {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusNotFound, gin.H{
				"error": gin.H{
					"type":    "not_found_error",
					"message": "Embeddings API is not supported for this platform",
				},
			})
			return
		}
		h.CompatibleGateway.Embeddings(c)
	})
	r.POST("/images/generations", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, imagesHandler)
	r.POST("/images/edits", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, imagesHandler)
	r.POST("/images/generations/async", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, h.AsyncImage.Submit)
	r.POST("/images/edits/async", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, h.AsyncImage.Submit)
	r.GET("/images/tasks/:task_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, h.AsyncImage.Get)
	r.POST("/videos", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, videoCreateIntent, requireGroupAnthropic, videoCreateHandler)
	r.GET("/videos", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoListHandler)
	r.GET("/videos/models", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoModelsHandler)
	r.POST("/videos/generations", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, videoCreateIntent, requireGroupAnthropic, legacyVideoGenerationHandler)
	r.POST("/videos/edits", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, videoCreateIntent, requireGroupAnthropic, videoEditHandler)
	r.POST("/videos/extensions", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, videoCreateIntent, requireGroupAnthropic, videoExtensionHandler)
	r.POST("/videos/characters", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, videoCreateIntent, requireGroupAnthropic, videoCharacterCreateHandler)
	r.GET("/videos/characters/:character_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoCharacterGetHandler)
	r.DELETE("/videos/characters/:character_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoCharacterDeleteHandler)
	r.GET("/videos/generations/:request_id/content", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, legacyVideoContentHandler)
	r.GET("/videos/edits/:request_id/content", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, legacyVideoContentHandler)
	r.GET("/videos/extensions/:request_id/content", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, legacyVideoContentHandler)
	r.GET("/videos/generations/:request_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, legacyVideoStatusHandler)
	r.GET("/videos/edits/:request_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, legacyVideoStatusHandler)
	r.GET("/videos/extensions/:request_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, legacyVideoStatusHandler)
	r.GET("/videos/:request_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoRetrieveHandler)
	r.DELETE("/videos/:request_id", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoDeleteHandler)
	r.GET("/videos/:request_id/content", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoContentHandler)
	r.HEAD("/videos/:request_id/content", bodyLimit, clientRequestID, opsErrorLogger, endpointNorm, gin.HandlerFunc(apiKeyAuth), groupModelAllowlist, rejectConflictingFields, compositeTarget, requireGroupAnthropic, videoContentHandler)
	// 签名内容链接（SEC-014）：URL 自带 HMAC 签名与过期时间，这就是全部凭据，因此不挂
	// API Key 鉴权，也不进入 /v1 分组的平台/模型中间件；只保留请求体上限、client request id
	// 与 ops 错误日志。路径与需要 API Key 的 /v1/videos/:request_id/content 并存、互不影响。
	videoSignedContentHandler := func(c *gin.Context) {
		if h == nil || h.Video == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Video content is not available"}})
			return
		}
		h.Video.SignedContent(c)
	}
	r.GET("/v1/videos/:request_id/content/signed", bodyLimit, clientRequestID, opsErrorLogger, videoSignedContentHandler)
	r.HEAD("/v1/videos/:request_id/content/signed", bodyLimit, clientRequestID, opsErrorLogger, videoSignedContentHandler)

	rootVoiceHandler := func(endpoint string) gin.HandlerFunc {
		return func(c *gin.Context) {
			if getGroupPlatform(c) != service.PlatformGrok {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
				c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Voice API is not supported for this platform"}})
				return
			}
			h.CompatibleGateway.GrokVoice(c, endpoint)
		}
	}
	rootRoute(http.MethodPost, "/tts", bodyLimit, rootVoiceHandler("tts"))
	rootRoute(http.MethodPost, "/stt", bodyLimit, rootVoiceHandler("stt"))
	rootRoute(http.MethodPost, "/custom-voices", bodyLimit, rootVoiceHandler("custom-voices"))
	rootCustomVoicePathHandler := func(c *gin.Context) {
		if getGroupPlatform(c) != service.PlatformGrok {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Voice API is not supported for this platform"}})
			return
		}
		h.CompatibleGateway.GrokVoice(c, grokCustomVoiceEndpoint(c))
	}
	rootRoute(http.MethodGet, "/custom-voices", bodyLimit, rootVoiceHandler("custom-voices"))
	rootRoute(http.MethodGet, "/custom-voices/:voice_id/audio", bodyLimit, rootCustomVoicePathHandler)
	rootRoute(http.MethodGet, "/custom-voices/:voice_id", bodyLimit, rootCustomVoicePathHandler)
	rootRoute(http.MethodPatch, "/custom-voices/:voice_id", bodyLimit, rootCustomVoicePathHandler)
	rootRoute(http.MethodDelete, "/custom-voices/:voice_id", bodyLimit, rootCustomVoicePathHandler)
	rootRoute(http.MethodGet, "/realtime", bodyLimit, func(c *gin.Context) {
		if getGroupPlatform(c) != service.PlatformGrok {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Realtime API is not supported for this platform"}})
			return
		}
		h.CompatibleGateway.GrokRealtime(c)
	})
	rootRoute(http.MethodPost, "/web_search", bodyLimit, func(c *gin.Context) {
		if getGroupPlatform(c) != service.PlatformGrok {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "Web Search API is not supported for this platform"}})
			return
		}
		h.Gateway.WebSearch(c)
	})
	rootRoute(http.MethodPost, "/x_search", bodyLimit, func(c *gin.Context) {
		if getGroupPlatform(c) != service.PlatformGrok {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "message": "X Search API is not supported for this platform"}})
			return
		}
		h.Gateway.XSearch(c)
	})

	// Antigravity 模型列表
	r.GET("/antigravity/models", gin.HandlerFunc(apiKeyAuth), requireGroupAnthropic, h.Gateway.AntigravityModels)

	// Antigravity 专用路由（仅使用 antigravity 账户，不混合调度）
	antigravityV1 := r.Group("/antigravity/v1")
	antigravityV1.Use(bodyLimit)
	antigravityV1.Use(clientRequestID)
	antigravityV1.Use(opsErrorLogger)
	antigravityV1.Use(endpointNorm)
	antigravityV1.Use(middleware.ForcePlatform(service.PlatformAntigravity))
	antigravityV1.Use(gin.HandlerFunc(apiKeyAuth))
	antigravityV1.Use(groupModelAllowlist)
	antigravityV1.Use(rejectConflictingFields)
	antigravityV1.Use(requireGroupAnthropic)
	{
		antigravityV1.POST("/messages", h.Gateway.Messages)
		antigravityV1.POST("/messages/count_tokens", h.Gateway.CountTokens)
		antigravityV1.GET("/models", h.Gateway.AntigravityModels)
		antigravityV1.GET("/usage", h.Gateway.Usage)
	}

	antigravityV1Beta := r.Group("/antigravity/v1beta")
	antigravityV1Beta.Use(bodyLimit)
	antigravityV1Beta.Use(clientRequestID)
	antigravityV1Beta.Use(opsErrorLogger)
	antigravityV1Beta.Use(endpointNorm)
	antigravityV1Beta.Use(middleware.ForcePlatform(service.PlatformAntigravity))
	antigravityV1Beta.Use(middleware.APIKeyAuthWithSubscriptionGoogle(apiKeyService, subscriptionService, cfg))
	antigravityV1Beta.Use(groupModelAllowlist)
	antigravityV1Beta.Use(rejectConflictingFields)
	antigravityV1Beta.Use(requireGroupGoogle)
	{
		antigravityV1Beta.GET("/models", h.Gateway.GeminiV1BetaListModels)
		antigravityV1Beta.GET("/models/:model", h.Gateway.GeminiV1BetaGetModel)
		antigravityV1Beta.POST("/models/*modelAction", h.Gateway.GeminiV1BetaModels)
	}

}

func dispatchCodexModelsGateway(c *gin.Context, openAIHandler, generatedHandler gin.HandlerFunc) {
	if getGroupPlatform(c) == service.PlatformOpenAI {
		openAIHandler(c)
		return
	}
	generatedHandler(c)
}

// getGroupPlatform extracts the group platform from the API Key stored in context.
func getGroupPlatform(c *gin.Context) string {
	apiKey, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || apiKey.Group == nil {
		return ""
	}
	if apiKey.Group.Platform == service.PlatformComposite {
		if platform, ok := service.ResolvedTargetPlatformFromContext(c.Request.Context()); ok {
			return platform
		}
	}
	return apiKey.Group.Platform
}

type providerResponsesHandler interface {
	Responses(*gin.Context)
}

func writeMiniMaxUnsupported(c *gin.Context, _ *handler.Handlers) {
	c.JSON(http.StatusNotFound, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "not_found_error",
			"message": "MiniMax gateway does not support this endpoint",
		},
	})
}

// isManagedVideoGroupPlatform 报告分组平台是否该进通用视频任务平台：托管视频平台
// 本身，或会被组合路由解析到其一的 composite。
// isManagedVideoGroupPlatform 报告分组是否仍通过 /v1/videos（OpenAI 形态）使用托管视频：
// composite 与 OpenAI。五家 Ark 形态平台走 /contents/generations/tasks。
func isManagedVideoGroupPlatform(platform string) bool {
	return platform == service.PlatformComposite || (service.IsManagedVideoPlatform(platform) && !service.IsArkVideoPlatform(platform))
}

func writeVideoOnlyPlatformUnsupported(c *gin.Context, platform string) {
	c.JSON(http.StatusNotFound, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "not_found_error",
			"message": service.VideoOnlyPlatformLabel(platform) + " gateway supports only the video task API at /api/v3/contents/generations/tasks",
		},
	})
}

// writeVideoUseArkEndpoint 回应仅视频平台分组打 /v1/videos*：OpenAI 形态已下线，给出新入口。
func writeVideoUseArkEndpoint(c *gin.Context, platform string) {
	c.JSON(http.StatusNotFound, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "not_found_error",
			"code":    "use_contents_generations_tasks",
			"message": service.VideoOnlyPlatformLabel(platform) + " serves video tasks at /api/v3/contents/generations/tasks; /v1/videos is not available for this group",
		},
	})
}

func writeMiniMaxResponses(c *gin.Context, h *handler.Handlers) {
	if h != nil && h.MiniMaxGateway != nil {
		if responsesHandler, ok := any(h.MiniMaxGateway).(providerResponsesHandler); ok {
			responsesHandler.Responses(c)
			return
		}
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "api_error",
			"message": "minimax gateway service unavailable",
		},
	})
}

func writeMiniMaxChatCompletions(c *gin.Context, h *handler.Handlers) {
	if h != nil && h.MiniMaxGateway != nil {
		h.MiniMaxGateway.ChatCompletions(c)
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

func writeWindsurfUnsupported(c *gin.Context, _ *handler.Handlers) {
	c.JSON(http.StatusNotFound, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "not_found_error",
			"message": "Windsurf gateway does not support this endpoint",
		},
	})
}

func writeWindsurfResponses(c *gin.Context, h *handler.Handlers) {
	if h != nil && h.WindsurfGateway != nil {
		if responsesHandler, ok := any(h.WindsurfGateway).(providerResponsesHandler); ok {
			responsesHandler.Responses(c)
			return
		}
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "api_error",
			"message": "windsurf gateway service unavailable",
		},
	})
}

func writeWindsurfChatCompletions(c *gin.Context, h *handler.Handlers) {
	if h != nil && h.WindsurfGateway != nil {
		h.WindsurfGateway.ChatCompletions(c)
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

func compositeTargetPlatformMiddleware(resolver *service.CompositeRouteResolver, videoHandlers ...*handler.VideoHandler) gin.HandlerFunc {
	if resolver == nil {
		resolver = service.NewCompositeRouteResolver(nil)
	}
	// Ark 创建请求的体上限由视频处理器的配置决定（data: URI 图片内联在请求体里）。
	arkBodyLimit := compositeVideoJSONBodyLimit
	if len(videoHandlers) > 0 && videoHandlers[0] != nil {
		if limit := videoHandlers[0].ArkJSONBodyLimit(); limit > arkBodyLimit {
			arkBodyLimit = limit
		}
	}
	return func(c *gin.Context) {
		apiKey, ok := middleware.GetAPIKeyFromContext(c)
		if !ok || apiKey == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformComposite {
			c.Next()
			return
		}
		if c.Request == nil || c.Request.Method == http.MethodGet {
			c.Next()
			return
		}
		endpoint := compositeRouteEndpointForPath(c.Request.URL.Path)
		if isCompositeVideoEndpoint(endpoint) {
			mediaType, _, _ := mime.ParseMediaType(strings.TrimSpace(c.GetHeader("Content-Type")))
			if strings.EqualFold(mediaType, "multipart/form-data") {
				// The VideoHandler streams file parts into the encrypted submission
				// spool and resolves the composite route after parsing all scalar
				// fields. Buffering here would materialize the media in memory.
				c.Next()
				return
			}
			if _, managed := service.ManagedVideoOperationForPath(c.Request.URL.Path); managed && c.Request.Method == http.MethodPost {
				if len(videoHandlers) > 0 && videoHandlers[0] != nil {
					videoHandlers[0].PrepareCompositeVideoRoute(c)
					if !c.IsAborted() {
						c.Next()
					}
					return
				}
				if strings.TrimSpace(c.GetHeader("Idempotency-Key")) != "" {
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"type": "server_error", "message": "Video replay routing is unavailable"}})
					c.Abort()
					return
				}
			}
			jsonLimit := compositeVideoJSONBodyLimit
			if service.IsArkVideoTasksPath(c.Request.URL.Path) && arkBodyLimit > jsonLimit {
				jsonLimit = arkBodyLimit
			}
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, jsonLimit)
		}

		body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil {
			if middleware.RejectRequestBodyReadError(c, "middleware.composite_route", err) {
				return
			}
			middleware.AbortWithRequestBodyReadFailure(c, "middleware.composite_route", err)
			return
		}

		// Live 入口按 session.model 分发并改写（与白名单准入、Live handler 的
		// 解析保持一致），避免顶层 model 别名与 session 模型不一致时改错对象。
		routePath := c.FullPath()
		model := requestmodel.FromBodyForRoute(routePath, c.GetHeader("Content-Type"), body)
		if model != "" {
			decision, err := resolver.Resolve(c.Request.Context(), apiKey.Group.ID, model, endpoint)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"type": "server_error", "message": "Failed to resolve composite model route"}})
				c.Abort()
				return
			}
			// 含 OAuth 账号的跨平台歧义是分组配置错误：拒绝而不是放行。否则未解析的
			// 请求落到默认 Anthropic handler，handler 再按模型名前缀另猜平台，
			// OAuth 凭据被送进不匹配的协议管线（如 ChatGPT token 发往 Anthropic）。
			if decision.OAuthAmbiguous() {
				service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": decision.AmbiguousMessage()}})
				return
			}
			if decision.Matched {
				c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), decision))
				_, managedVideo := service.ManagedVideoOperationForPath(c.Request.URL.Path)
				preserveVideoModel := managedVideo && service.IsManagedVideoPlatform(decision.TargetPlatform)
				if upstreamModel := strings.TrimSpace(decision.UpstreamModel); !preserveVideoModel && upstreamModel != "" && upstreamModel != model && gjson.ValidBytes(body) {
					if _, modelPath := requestmodel.JSONModelPathForRoute(routePath, body); modelPath != "" {
						body = service.RewriteCompositeRequestModel(body, modelPath, upstreamModel)
					}
				}
			}
		}
		requestmodel.ResetRequestBody(c.Request, body)
		c.Next()
	}
}

func isCompositeVideoEndpoint(endpoint string) bool {
	switch endpoint {
	case service.CompositeRouteEndpointVideos,
		service.CompositeRouteEndpointVideoCharacters,
		service.CompositeRouteEndpointVideoEdits,
		service.CompositeRouteEndpointVideoExtensions:
		return true
	default:
		return false
	}
}

func compositeGeminiTargetPlatformMiddleware(resolver *service.CompositeRouteResolver) gin.HandlerFunc {
	if resolver == nil {
		resolver = service.NewCompositeRouteResolver(nil)
	}
	return func(c *gin.Context) {
		apiKey, ok := middleware.GetAPIKeyFromContext(c)
		if ok && apiKey != nil && apiKey.Group != nil && apiKey.Group.Platform == service.PlatformComposite {
			model := compositeGeminiModelFromParams(c)
			if model != "" {
				decision, err := resolver.Resolve(c.Request.Context(), apiKey.Group.ID, model, service.CompositeRouteEndpointGemini)
				if err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"type": "server_error", "message": "Failed to resolve composite model route"}})
					c.Abort()
					return
				}
				if decision.Matched {
					c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), decision))
				}
			}
			if _, resolved := service.ResolvedTargetPlatformFromContext(c.Request.Context()); !resolved {
				c.Request = c.Request.WithContext(service.WithResolvedTargetPlatform(c.Request.Context(), service.PlatformGemini))
			}
		}
		c.Next()
	}
}

// grokCustomVoiceEndpoint derives the upstream Voice endpoint for the
// /custom-voices/:voice_id[/audio] routes.
//
// The /audio suffix must be decided from the matched route template, not from
// the raw URL path: a voice literally named "audio" makes GET
// /custom-voices/audio match /custom-voices/:voice_id, and a raw-path suffix
// check would rewrite it to custom-voices/audio/audio — turning a profile
// lookup into an audio download.
func grokCustomVoiceEndpoint(c *gin.Context) string {
	endpoint := "custom-voices/" + c.Param("voice_id")
	if strings.HasSuffix(c.FullPath(), "/:voice_id/audio") {
		endpoint += "/audio"
	}
	return endpoint
}

func compositeGeminiModelFromParams(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if model := strings.TrimSpace(c.Param("model")); model != "" {
		return model
	}
	modelAction := strings.TrimPrefix(strings.TrimSpace(c.Param("modelAction")), "/")
	if modelAction == "" {
		return ""
	}
	if idx := strings.LastIndex(modelAction, ":"); idx >= 0 {
		return strings.TrimSpace(modelAction[:idx])
	}
	return modelAction
}

func compositeRouteEndpointForPath(path string) string {
	switch {
	case strings.Contains(path, "/messages/count_tokens"):
		return service.CompositeRouteEndpointCountTokens
	case strings.Contains(path, "/messages"):
		return service.CompositeRouteEndpointMessages
	case strings.Contains(path, "/responses"),
		strings.Contains(path, "/alpha/search"),
		strings.Contains(path, "/realtime/calls"),
		strings.HasSuffix(strings.TrimRight(path, "/"), "/live"):
		return service.CompositeRouteEndpointResponses
	case strings.Contains(path, "/chat/completions"):
		return service.CompositeRouteEndpointChatCompletions
	case strings.Contains(path, "/embeddings"):
		return service.CompositeRouteEndpointEmbeddings
	case strings.Contains(path, "/images/"):
		return service.CompositeRouteEndpointImages
	case strings.Contains(path, "/videos/characters"):
		return service.CompositeRouteEndpointVideoCharacters
	case strings.Contains(path, "/videos/edits"):
		return service.CompositeRouteEndpointVideoEdits
	case strings.Contains(path, "/videos/extensions"):
		return service.CompositeRouteEndpointVideoExtensions
	case strings.Contains(path, "/videos"), strings.Contains(path, "/contents/generations"):
		return service.CompositeRouteEndpointVideos
	case strings.Contains(path, "/v1beta/"):
		return service.CompositeRouteEndpointGemini
	default:
		return service.CompositeRouteEndpointAny
	}
}
