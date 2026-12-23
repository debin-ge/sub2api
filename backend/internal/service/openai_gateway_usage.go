package service

// 本文件由 openai_gateway_service.go 纯移动拆分而来：用量记录、计费成本计算与
// Codex 用量快照。仅做代码搬迁，无任何行为变更。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"go.uber.org/zap"
)

// OpenAIRecordUsageInput input for recording usage
type OpenAIRecordUsageInput struct {
	// PrepareOnly captures an immutable billing intent without applying effects.
	PrepareOnly func(*PreparedGrokVideoBilling) error

	Result *OpenAIForwardResult
	// FallbackRequestBody is the transformed request body retained only for
	// local usage estimation when the upstream omitted usage.
	FallbackRequestBody []byte
	APIKey              *APIKey
	User                *User
	Account             *Account
	Subscription        *UserSubscription
	InboundEndpoint     string
	UpstreamEndpoint    string
	UserAgent           string // 请求的 User-Agent
	IPAddress           string // 请求的客户端 IP 地址
	SessionID           string // 客户端显式会话标识（session_id / X-Session-Id 等请求头），仅用于用量行会话关联
	RequestPayloadHash  string
	APIKeyService       APIKeyQuotaUpdater
	QuotaPlatform       string // user×platform quota platform resolved by the handler before async billing.
	// BillingKind 是路由在转发前就已确定的结算口径（token/image/video/web_search）。
	// 由入口显式传下来，而不是在这里从 result 的字段反推：上游少回一个 image_count
	// 不该把按张计费的请求变成按 token 计费，进而在没有 token 价时变成免费。
	// 零值表示该调用方尚未迁移，此时沿用旧的反推逻辑，行为不变。
	BillingKind BillingKind
	// PricingAt 是请求级定价时刻（请求开始捕获，与利润门的 D 同源）：高峰因子
	// 按该时刻计算，保证同一请求从准入到扣费不中途变价。零值回退记录时刻
	//（既有行为），供未装配的路径（图片/异步/cyber 等）沿用。
	PricingAt time.Time
	// CyberBlocked 为 true 时把该用量行标记为 cyber（request_type=cyber），计费逻辑不变。
	CyberBlocked bool
	// NativeCompactionV2 is an orthogonal semantic flag captured by the
	// Responses handler from stream=true + compaction_trigger. It never stores
	// the request payload and does not replace the transport request type.
	NativeCompactionV2 bool
	// WSTurn 是 WebSocket 接入连接内的 turn 序号（从 1 开始），由 handler 的
	// AfterTurn 钩子传入。上游中继若在每个 turn 都回同一个 response id，仅用
	// "upstream:<id>" 做计费幂等键会把整条连接压成第一轮的一次扣费；带上 turn
	// 序号后每轮独立结算。0 表示调用方未提供，沿用不带序号的旧键。
	WSTurn int
	ChannelUsageFields
}

// CyberPolicyUsageInput 是 cyber 拒绝、未走正常 RecordUsage 的请求记录用量的入参。
// 用量按上游真实 token 计费，与 WS cyber 及正常请求口径一致（InputTokens/OutputTokens
// 取自上游 response.failed 报告的 usage，即 mark.UpstreamInTok/OutTok）。
type CyberPolicyUsageInput struct {
	APIKey        *APIKey
	Account       *Account
	Subscription  *UserSubscription
	RequestID     string
	Model         string
	UpstreamModel string
	PricingAt     time.Time
	Stream        bool
	InputTokens   int
	OutputTokens  int
	// 渠道归因与请求级 meta，使 cyber 计费行与正常 RecordUsage 行口径一致
	// （否则 cyber 行 channel_id 等为空，渠道维度统计会遗漏 cyber 命中）。
	InboundEndpoint    string
	UpstreamEndpoint   string
	UserAgent          string
	IPAddress          string
	SessionID          string
	RequestPayloadHash string
	APIKeyService      APIKeyQuotaUpdater
	NativeCompactionV2 bool
	ChannelUsageFields
}

// RecordCyberPolicyUsageLog 为被上游 cyber_policy 拒绝、未走正常 RecordUsage 的请求
// （HTTP forward 返回错误路径）记录用量并按上游真实 token 计费，使其与 WS cyber 路径、
// 与正常请求的计费口径统一（不再是 tokens=0 免费行）。token 取自上游 response.failed
// 报告的 usage（非流式直接拒通常为 0，cost 随之为 0）。复用 RecordUsage 完成成本计算、
// 扣费与用量行写入（request_type=cyber 由 CyberBlocked 置位）。仅 forward 返回错误的
// 路径由 handler 调用，避免与成功路径的正常 RecordUsage 重复。
func (s *OpenAIGatewayService) RecordCyberPolicyUsageLog(ctx context.Context, in CyberPolicyUsageInput) error {
	if s == nil {
		return errors.New("openai gateway service is nil")
	}
	if in.APIKey == nil || in.APIKey.User == nil || in.Account == nil || strings.TrimSpace(in.Model) == "" {
		return errors.New("cyber usage input is incomplete")
	}
	forwardInputModel := strings.TrimSpace(in.Model)
	if mapped := strings.TrimSpace(in.ChannelMappedModel); mapped != "" {
		forwardInputModel = mapped
	}
	billingModel := resolveOpenAIForwardModel(in.Account, forwardInputModel, "")
	upstreamModel := strings.TrimSpace(in.UpstreamModel)
	if upstreamModel == "" {
		upstreamModel = normalizeOpenAIModelForUpstream(in.Account, billingModel)
	}
	result := &OpenAIForwardResult{
		RequestID:     in.RequestID,
		Model:         in.Model,
		BillingModel:  billingModel,
		UpstreamModel: upstreamModel,
		Stream:        in.Stream,
		Usage: OpenAIUsage{
			InputTokens:  in.InputTokens,
			OutputTokens: in.OutputTokens,
		},
		UsageSource:           UsageSourceUpstream,
		UsageEstimationMethod: "upstream",
	}
	err := s.RecordUsage(ctx, &OpenAIRecordUsageInput{
		Result:             result,
		APIKey:             in.APIKey,
		User:               in.APIKey.User,
		Account:            in.Account,
		Subscription:       in.Subscription,
		PricingAt:          in.PricingAt,
		InboundEndpoint:    in.InboundEndpoint,
		UpstreamEndpoint:   in.UpstreamEndpoint,
		UserAgent:          in.UserAgent,
		IPAddress:          in.IPAddress,
		SessionID:          in.SessionID,
		RequestPayloadHash: in.RequestPayloadHash,
		APIKeyService:      in.APIKeyService,
		BillingKind:        BillingKindToken,
		ChannelUsageFields: in.ChannelUsageFields,
		CyberBlocked:       true,
		NativeCompactionV2: in.NativeCompactionV2,
	})
	if err != nil {
		logger.LegacyPrintf("service.openai_gateway", "cyber usage record failed: request_id=%s err=%v", in.RequestID, err)
	}
	return err
}

// ResolveUserGroupRateMultiplier resolves the same cached multiplier used by OpenAI usage billing.
func (s *OpenAIGatewayService) ResolveUserGroupRateMultiplier(ctx context.Context, userID, groupID int64, groupDefaultMultiplier float64) float64 {
	if s == nil {
		return groupDefaultMultiplier
	}
	resolver := s.userGroupRateResolver
	if resolver == nil {
		resolver = newUserGroupRateResolver(nil, nil, resolveUserGroupRateCacheTTL(s.cfg), nil, "service.openai_gateway")
	}
	return resolver.Resolve(ctx, userID, groupID, groupDefaultMultiplier)
}

// openAIUsagePricingAt 返回本次用量记录使用的定价时刻：优先请求级 PricingAt
// （与利润门 D 同源同刻），未装配时回退记录时刻（既有行为）。
// openAIWSBillingRequestID 生成 WebSocket 模式下的计费幂等键。turn > 0 时形如
// "upstream:<id>#<turn>"，同一 upstream id 在不同 turn 得到不同键；turn <= 0
// 时退回 "upstream:<id>"（调用方未提供 turn 序号）。
func openAIWSBillingRequestID(upstreamRequestID string, turn int) string {
	upstreamRequestID = strings.TrimSpace(upstreamRequestID)
	if turn > 0 {
		return fmt.Sprintf("upstream:%s#%d", upstreamRequestID, turn)
	}
	return "upstream:" + upstreamRequestID
}

func openAIUsagePricingAt(input *OpenAIRecordUsageInput) time.Time {
	if input != nil && !input.PricingAt.IsZero() {
		return input.PricingAt
	}
	return timezone.Now()
}

func groupBillsOpenAIFastAtStandard(apiKey *APIKey, account *Account, serviceTier string) bool {
	if apiKey == nil || apiKey.Group == nil || !apiKey.Group.FreeOpenAIFast {
		return false
	}
	if account == nil || !account.IsOpenAI() {
		return false
	}
	if !groupSupportsOpenAIFast(apiKey.Group.Platform) {
		return false
	}
	switch normalizeBillingServiceTier(serviceTier) {
	case "priority", "fast":
		return true
	default:
		return false
	}
}

// 运营 preflight SQL（B2-④，上线/放量前人工执行；是一次性运营检查，不是迁移，
// 不要放进 migrations/）。用于在放量前扫出「保存期门禁（B2-③）生效前就已存在、
// 或绕过门禁写入」的无价 ollama_cloud 账号；三条都期望 0 行，均为可直接执行的
// 完整语句，在【业务主库】accounts 表跑；命中处置与存量盘点（第 0 条）见完整
// 迁移手册（运营文档）。已定价模型集合（22 名）取自 billing_service.go
// 中 Ollama 模型可用的字面价卡（含 kimi-k2.7-code）及家族兜底；查询里
// regexp_replace 剥 :tag 的二级比对与两级查价同源。
//
//	-- 1) model_mapping 目标值必须全部有价；期望 0 行（命中先甄别家族兜底
//	--    误报，再补价或改 mapping）
//	WITH priced(model) AS (VALUES
//	  ('nemotron-3-super'),('glm-5.3'),('gpt-oss:120b'),('glm-5.3-flash'),
//	  ('kimi-k2.6'),('kimi-k3'),('deepseek-v4.1-flash'),('minimax-m2.7'),
//	  ('mistral-large-3:675b'),('glm-5.1'),('glm-5.2'),('gpt-oss:20b'),
//	  ('qwen3.5:397b'),('kimi-k2.7-code'),('nemotron-3-nano:30b'),('minimax-m3'),
//	  ('gemma4:31b'),('nemotron-3-ultra'),('deepseek-v4-flash:0731'),
//	  ('deepseek-v4-pro:0813'),('deepseek-v4-flash'),('deepseek-v4-pro'))
//	SELECT a.id, a.name, kv.key AS source_model, kv.value AS target_model
//	FROM accounts a,
//	  jsonb_each_text(COALESCE(a.credentials->'model_mapping','{}'::jsonb)) AS kv
//	WHERE a.deleted_at IS NULL AND a.platform = 'ollama_cloud'
//	  AND btrim(kv.value) <> ''
//	  AND lower(btrim(kv.value)) NOT IN (SELECT model FROM priced)
//	  AND lower(regexp_replace(btrim(kv.value), ':.*$', '')) NOT IN (SELECT model FROM priced);
//
//	-- 1b) extra.allowed_models 清单值必须全部有价（清单存 accounts.extra，不在
//	--    credentials；与 model_mapping 是同地位的两条可出站来源）；期望 0 行
//	WITH priced(model) AS (VALUES
//	  ('nemotron-3-super'),('glm-5.3'),('gpt-oss:120b'),('glm-5.3-flash'),
//	  ('kimi-k2.6'),('kimi-k3'),('deepseek-v4.1-flash'),('minimax-m2.7'),
//	  ('mistral-large-3:675b'),('glm-5.1'),('glm-5.2'),('gpt-oss:20b'),
//	  ('qwen3.5:397b'),('kimi-k2.7-code'),('nemotron-3-nano:30b'),('minimax-m3'),
//	  ('gemma4:31b'),('nemotron-3-ultra'),('deepseek-v4-flash:0731'),
//	  ('deepseek-v4-pro:0813'),('deepseek-v4-flash'),('deepseek-v4-pro'))
//	SELECT a.id, a.name, btrim(m.value) AS allowed_model
//	FROM accounts a, jsonb_array_elements_text(a.extra->'allowed_models') AS m
//	WHERE a.deleted_at IS NULL AND a.platform = 'ollama_cloud'
//	  AND jsonb_typeof(a.extra->'allowed_models') = 'array'
//	  AND btrim(m.value) <> ''
//	  AND lower(btrim(m.value)) NOT IN (SELECT model FROM priced)
//	  AND lower(regexp_replace(btrim(m.value), ':.*$', '')) NOT IN (SELECT model FROM priced);
//
//	-- 2) 空 mapping 账号必须有「有效清单」（非空字符串数组）；期望 0 行
//	--    （空 mapping + 合法清单是合规形态，不算命中；此处命中的是既无 mapping
//	--    又无有效清单的账号——运行时 deny-all，需补 allowed_models/mapping 或下线）
//	SELECT a.id, a.name, a.status, a.schedulable,
//	  CASE WHEN NOT (a.extra ? 'allowed_models') THEN 'no_allowed_models_key'
//	    WHEN jsonb_typeof(a.extra->'allowed_models') <> 'array' THEN 'allowed_models_not_array'
//	    WHEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text(a.extra->'allowed_models')
//	                     WHERE btrim(value) <> '') THEN 'allowed_models_empty'
//	  END AS reason
//	FROM accounts a
//	WHERE a.deleted_at IS NULL AND a.platform = 'ollama_cloud'
//	  AND COALESCE(a.credentials->'model_mapping','{}'::jsonb) = '{}'::jsonb
//	  AND (NOT (a.extra ? 'allowed_models')
//	    OR jsonb_typeof(a.extra->'allowed_models') <> 'array'
//	    OR NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text(a.extra->'allowed_models')
//	                   WHERE btrim(value) <> ''));
//
// 上线后观察断言：日志中 `openai_usage.pricing_missing_record_zero_cost` 出现
// 次数必须为 0（出现即回滚放量）。定价门禁已前移到上游 I/O 之前的请求期预检
// （openai_gateway_ollama_cloud_pricing_preflight.go，未定价直接 400，不发上游）；
// 记账阶段不再拒绝——这里只保留零成本落账 + 本告警作为「预检漏放」的兜底观测，
// 两者不互相遮蔽：告警出现即说明有请求绕过了预检，需要排查而不是靠记账阶段补拒。
//

func (usage OpenAIUsage) billingUsageTokens() UsageTokens {
	creationTokens := usage.CacheCreationInputTokens
	if creationTokens <= 0 {
		creationTokens = max(usage.CacheCreation5mTokens, 0) + max(usage.CacheCreation1hTokens, 0)
	}
	tokens := UsageTokens{
		InputTokens:            max(usage.InputTokens-usage.CacheReadInputTokens-creationTokens, 0),
		ImageInputTokens:       max(usage.ImageInputTokens-usage.ImageCacheReadTokens, 0),
		ImageCacheReadTokens:   usage.ImageCacheReadTokens,
		OutputTokens:           usage.OutputTokens,
		CacheCreationTokens:    creationTokens,
		CacheCreation5mTokens:  usage.CacheCreation5mTokens,
		CacheCreation1hTokens:  usage.CacheCreation1hTokens,
		CacheCreation30mTokens: usage.CacheCreation30mInputTokens,
		CacheCreation12hTokens: usage.CacheCreation12hInputTokens,
		CacheReadTokens:        usage.CacheReadInputTokens,
		ImageOutputTokens:      usage.ImageOutputTokens,
	}
	return tokens
}

// RecordUsage records usage and deducts balance
func (s *OpenAIGatewayService) RecordUsage(ctx context.Context, input *OpenAIRecordUsageInput) error {
	if s == nil {
		return fmt.Errorf("%w: OpenAI gateway service is nil", ErrDurableUsageBillingRequired)
	}
	if input == nil {
		return fmt.Errorf("%w: OpenAI usage input is nil", ErrDurableUsageBillingRequired)
	}
	result := input.Result
	if result == nil {
		return fmt.Errorf("%w: OpenAI usage result is nil", ErrDurableUsageBillingRequired)
	}
	if input.APIKey == nil {
		return fmt.Errorf("%w: OpenAI usage API key is nil", ErrDurableUsageBillingRequired)
	}
	if input.User == nil {
		return fmt.Errorf("%w: OpenAI usage user is nil", ErrDurableUsageBillingRequired)
	}
	if input.Account == nil {
		return fmt.Errorf("%w: OpenAI usage account is nil", ErrDurableUsageBillingRequired)
	}
	if s.billingService == nil {
		return fmt.Errorf("%w: OpenAI billing service is nil", ErrDurableUsageBillingRequired)
	}
	// 按 token 出图的计划不走这里的文本兜底估算：提示词估算顶替不了图片输出 token，
	// 缺用量时由图片估算（尺寸 × 质量）处理，见 calculateOpenAIImageCostFromPlan。
	if result.UsageSource == UsageSourceUnknown && (input.BillingKind == BillingKindToken || input.BillingKind == BillingKindUnspecified) {
		if openAIUsageHasTokens(&result.Usage) {
			result.UsageSource = UsageSourceUpstream
			result.UsageEstimationMethod = "upstream"
		} else {
			fallbackBody := result.FallbackRequestBody
			if len(fallbackBody) == 0 {
				fallbackBody = input.FallbackRequestBody
			}
			if len(fallbackBody) > 0 {
				usage, source, method := EstimateOpenAIUsageFallback(result.Model, fallbackBody, result.FallbackSemanticOutput)
				result.Usage = usage
				result.UsageSource = source
				result.UsageEstimationMethod = method
			} else {
				result.UsageSource = UsageSourceMinimum
				result.UsageEstimationMethod = "minimum"
				if result.Usage.InputTokens < fallbackUsageMinimumTokens {
					result.Usage.InputTokens = fallbackUsageMinimumTokens
				}
			}
		}
		logger.L().Warn("openai_usage.missing_usage_fallback",
			zap.String("request_id", result.RequestID),
			zap.String("model", result.Model),
			zap.Int64("account_id", accountIDForLog(input.Account)),
			zap.String("usage_source", result.UsageSource.String()),
			zap.String("usage_estimation_method", result.UsageEstimationMethod),
		)
	}
	result.FallbackRequestBody = nil
	apiKey := input.APIKey
	user := input.User
	account := input.Account
	subscription := input.Subscription
	pricingPlatforms := pricingPlatformCandidates(apiKey, account)
	// 配额平台在入口即回退到选中账号平台（含 RecordCyberPolicyUsageLog 等缺省调用方），
	// 使 usagePricingContext 的渠道定价作用域与下方 user×platform 配额扣减严格同源。
	quotaPlatform := input.QuotaPlatform
	if quotaPlatform == "" {
		quotaPlatform = PlatformFromAPIKey(apiKey)
		if quotaPlatform == PlatformComposite && account != nil {
			quotaPlatform = account.Platform
		}
	}
	ctx = usagePricingContext(ctx, apiKey, quotaPlatform)
	if s.rateLimitService != nil && account != nil && account.Platform == PlatformOpenAI {
		s.rateLimitService.ResetOpenAI403Counter(ctx, account.ID)
	}
	billingAccount, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return err
	}
	if !isGrokVideoUsageResult(result, nil) {
		ApplyOpenAIImageBillingResolution(result)
	}
	// 计费始终按出站档位；多轮（video_read）逐轮解析，用量行记录最后一轮的档位。
	turnTier, tierAudit, hasTurnTier := resolveOpenAITurnUsageServiceTiers(result)
	if hasTurnTier {
		result.ServiceTier = nil
		if turnTier != "" {
			result.ServiceTier = &turnTier
		}
	} else {
		tierAudit = ResolveBillingServiceTier(optionalStringValue(result.ServiceTier), result.UpstreamResponseServiceTier)
	}
	logServiceTierBillingMismatch("service.openai_gateway", billingAccount, result.RequestID, tierAudit)

	// OpenAI input_tokens 是总输入，包含缓存读取和缓存写入明细。
	// 将三类 token 拆成互斥桶，避免缓存写入同时按普通输入和 cache_write 重复计费。
	tokens := result.Usage.billingUsageTokens()
	actualInputTokens := tokens.InputTokens

	// Get rate multiplier
	multiplier := 1.0
	if s.cfg != nil {
		multiplier = s.cfg.Default.RateMultiplier
	}
	if apiKey.GroupID != nil && apiKey.Group != nil {
		multiplier = s.ResolveUserGroupRateMultiplier(ctx, user.ID, *apiKey.GroupID, apiKey.Group.RateMultiplier)
	}
	// token 倍率叠加高峰因子；独立生图倍率和图片按次倍率不受影响。
	// 高峰因子按请求级 PricingAt 现算（与利润门 D 同源同刻，跨峰谷请求不中途
	// 变价）；未装配 PricingAt 的路径回退记录时刻，保持既有行为。不并入上面的
	// Resolve，以免污染 user:group 倍率缓存。
	baseMultiplier := multiplier
	pricingAt := openAIUsagePricingAt(input)
	multiplier, imageMultiplier := computePeakAwareMultipliers(apiKey, baseMultiplier, pricingAt)
	videoMultiplier := resolveVideoRateMultiplier(apiKey, baseMultiplier)

	var cost *CostBreakdown
	concreteBillingModel := forwardResultBillingModel(result.Model, result.UpstreamModel)
	if result.BillingModel != "" {
		concreteBillingModel = strings.TrimSpace(result.BillingModel)
	}
	// 来源 → 用哪个模型名查价的映射表与准入守卫共用，见 billing_model_selection.go。
	// OpenAI 侧比 Anthropic 侧多两条约束，都保留原语义：
	//   - upstream 来源不在这里覆盖。转发阶段已把最终计费模型写进 result.BillingModel
	//     （图片、WS 轮次等都有各自口径），比事后按 UpstreamModel 重推更准。
	//   - channel_mapped 与请求模型同名说明渠道没真的改名，同样不该盖掉
	//     result.BillingModel。
	// Forward resolves response-driven media to the exact model that produced
	// the asset (notably /responses tools[].model). Once media was produced that
	// identity is authoritative; reapplying the top-level text channel source
	// here can replace it with an unrelated requested alias.
	mediaBillingModelLocked := strings.TrimSpace(result.BillingModel) != "" &&
		(result.ImageCount > 0 || result.VideoCount > 0)
	compositeGroup := apiKey != nil && apiKey.Group != nil && apiKey.Group.Platform == PlatformComposite
	if compositeGroup && !mediaBillingModelLocked &&
		strings.TrimSpace(result.UpstreamModel) != "" &&
		strings.EqualFold(concreteBillingModel, strings.TrimSpace(result.Model)) &&
		!strings.EqualFold(strings.TrimSpace(result.Model), strings.TrimSpace(result.UpstreamModel)) &&
		(s.billingService == nil || !s.billingService.HasIdentifiedPositiveTokenPricing(result.Model)) {
		concreteBillingModel = strings.TrimSpace(result.UpstreamModel)
	}
	billingModel := concreteBillingModel
	if !mediaBillingModelLocked {
		if selected, ok := selectBillingModelBySource(
			input.BillingModelSource,
			input.OriginalModel,
			input.ChannelMappedModel,
			result.UpstreamModel,
		); ok && selected != "" && input.BillingModelSource != BillingModelSourceUpstream {
			if input.BillingModelSource != BillingModelSourceChannelMapped || selected != strings.TrimSpace(input.OriginalModel) {
				billingModel = selected
			}
		}
	}
	if compositeGroup && concreteBillingModel != "" && billingModel != concreteBillingModel &&
		!compositeAliasHasExplicitChannelPrice(s.resolveOpenAIChannelPricingForPlatforms(ctx, billingModel, apiKey, pricingPlatforms), billingModel) {
		billingModel = concreteBillingModel
	}
	billingModels := usageBillingModelCandidates(
		billingModel,
		concreteBillingModel,
		result.BillingModel,
		input.ChannelMappedModel,
		input.OriginalModel,
		result.UpstreamModel,
		result.Model,
	)
	billingModels = s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, billingModels)
	serviceTier := ""
	if result.ServiceTier != nil {
		serviceTier = strings.TrimSpace(*result.ServiceTier)
	}
	longContextBillingGate := openAILongContextBillingGate(billingAccount)
	modelLongContextExempt := openAISubscriptionLongContextExempt(billingAccount, result)
	cost, err = s.calculateOpenAIRecordUsageCostForPlatforms(
		ctx,
		result,
		apiKey,
		pricingPlatforms,
		billingModels,
		input.BillingKind,
		multiplier,
		imageMultiplier,
		videoMultiplier,
		baseMultiplier,
		tokens,
		serviceTier,
		longContextBillingGate,
		modelLongContextExempt,
		pricingAt,
	)
	if result.UsageEstimationMethod == ImageEstimateMethod {
		// 按 token 出图缺用量时，结算按尺寸 × 质量估算并把估算写回了 result.Usage；
		// 用量记录的输入列跟着更新，保证记录与扣费一致。
		actualInputTokens = max(result.Usage.InputTokens-result.Usage.CacheReadInputTokens-result.Usage.CacheCreationInputTokens, 0)
	}
	// 定价缺失的 fail-closed 属于准入层（转发前拒绝）；走到这里上游成本已真实
	// 发生，丢弃整条记录会连用量、配额计数和对账线索一起丢掉。改为 fail-loud：
	// 不扣费、标记为待结算、照常落库并告警。非定价错误仍然上抛。
	simpleMode := s.cfg != nil && s.cfg.RunMode == config.RunModeSimple
	billingState := BillingStateSettled
	if err != nil {
		unpriced, fatal := classifyRecordUsageCostError(err)
		if fatal != nil {
			return fatal
		}
		if unpriced {
			billingState = BillingStatePricingUnavailable
			cost = unpricedCostBreakdown(input.BillingKind, result.ImageCount, result.VideoCount)
			if result.ImageBillingPlan != nil && result.ImageBillingPlan.Mode != "" {
				// A token-priced Image API request with missing upstream usage
				// must remain identifiable as token billing in the recovery
				// queue; labeling it "image" could later settle it by count.
				cost.BillingMode = string(result.ImageBillingPlan.Mode)
			}
			logPricingUnavailableUsage("service.openai_gateway", simpleMode, err,
				zap.String("billing_kind", input.BillingKind.String()),
				zap.Strings("billing_models", billingModels),
				zap.String("requested_model", input.OriginalModel),
				zap.String("mapped_model", input.ChannelMappedModel),
				zap.String("upstream_model", result.UpstreamModel),
				zap.String("billing_model_source", input.BillingModelSource),
				zap.String("inbound_endpoint", input.InboundEndpoint),
				zap.Int64("api_key_id", apiKeyIDForLog(apiKey)),
				zap.Int64("account_id", accountIDForLog(account)),
			)
		}
	}
	// response_model：按上游成功响应自报的模型计费（渠道显式开启才生效）。
	// 采纳条件见 responseModelBillingDeclaration + hasIdentifiedOpenAIResponsePricingForPlatforms
	// + responseModelBillingAdoptable。任一条件不满足都静默回落基线，即开启本模式前的
	// 既有行为。响应模型与基线同名时直接跳过：重算必然同价，白跑一次定价解析。
	baselineBillingModel := firstUsageBillingModel(billingModels)
	if responseModel := responseModelBillingDeclaration(
		input.BillingModelSource,
		result.UpstreamResponseModel,
		result.UpstreamResponseModelConflict,
		result.ImageCount > 0 || result.VideoCount > 0 || result.WebSearchCalls > 0 ||
			result.AudioUsage != nil || result.SearchCount > 0,
	); responseModel != "" && !strings.EqualFold(responseModel, baselineBillingModel) {
		if identified, responseChannelPriced := s.hasIdentifiedOpenAIResponsePricingForPlatforms(
			ctx, responseModel, apiKey, pricingPlatforms,
		); identified {
			responseModels := s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, usageBillingModelCandidates(responseModel))
			responseCost, responseErr := s.calculateOpenAIRecordUsageCostForPlatforms(
				ctx, result, apiKey, pricingPlatforms, responseModels, input.BillingKind, multiplier, imageMultiplier,
				videoMultiplier, baseMultiplier, tokens, serviceTier, longContextBillingGate, modelLongContextExempt, pricingAt,
			)
			// 基线定价源以 baselineBillingModel 为准：它正是 calculateOpenAIRecordUsageCost
			// 内部做渠道定价判断时使用的模型，且"首候选有渠道价"必然意味着首候选就是实际
			// 定价基准（有渠道价就一定能算出价，循环不会落到后续候选）。
			baselineChannelPriced := s.resolveOpenAIChannelPricingForPlatforms(ctx, baselineBillingModel, apiKey, pricingPlatforms) != nil
			if responseErr == nil && responseModelBillingAdoptable(cost, responseCost, baselineChannelPriced, responseChannelPriced) {
				logResponseModelBillingApplied("service.openai_gateway", account, result.RequestID,
					baselineBillingModel, responseModel, cost, responseCost)
				billingModels = responseModels
				cost = responseCost
			}
		}
	}

	// Free Fast changes only the customer charge. Keep priority TotalCost and
	// service_tier for upstream accounting, but evaluate ActualCost once more at
	// the Standard tier using the same channel, peak, and long-context policy.
	if resultBillsOpenAIFastAtStandard(apiKey, billingAccount, result, serviceTier) {
		standardCost, standardErr := s.calculateOpenAIRecordUsageCostForPlatforms(
			withCapOpenAIFastTurnTierToStandard(ctx),
			result,
			apiKey,
			pricingPlatforms,
			billingModels,
			input.BillingKind,
			multiplier,
			imageMultiplier,
			videoMultiplier,
			baseMultiplier,
			tokens,
			"",
			longContextBillingGate,
			modelLongContextExempt,
			pricingAt,
		)
		if standardErr != nil && !errors.Is(standardErr, ErrModelPricingUnavailable) {
			return standardErr
		}
		// Missing pricing already fell back to a zero-cost log above; keep that
		// usage row instead of dropping it on the Standard re-evaluation.
		if standardErr == nil && cost != nil && standardCost != nil {
			cost.ActualCost = standardCost.ActualCost
		}
	}

	// Determine billing type
	isSubscriptionBilling := subscription != nil && apiKey.Group != nil && apiKey.Group.IsSubscriptionType()
	billingType := BillingTypeBalance
	if isSubscriptionBilling {
		billingType = BillingTypeSubscription
	}

	// Create usage log
	durationMs := int(result.Duration.Milliseconds())
	accountRateMultiplier := account.BillingRateMultiplier()
	requestID := resolveUsageBillingRequestID(ctx, result.RequestID)
	if result.OpenAIWSMode {
		if upstreamRequestID := strings.TrimSpace(result.RequestID); upstreamRequestID != "" {
			// A WebSocket connection reuses the server-generated client
			// correlation ID across turns, so the upstream turn ID remains the
			// correct billing key. Keep it in the same explicit namespace as
			// non-WebSocket upstream IDs to prevent values such as "client:*"
			// from colliding with another identity source. The per-connection
			// turn index is appended so a relay that echoes one response id
			// for every turn cannot collapse the whole connection into a
			// single billed turn.
			requestID = openAIWSBillingRequestID(upstreamRequestID, input.WSTurn)
		} else {
			// The client correlation ID is connection-scoped in WS mode. Using
			// it here would collapse every ID-less turn into one billing key,
			// charging at most the first turn. Each completed turn invocation
			// therefore gets its own server-generated identity when the
			// upstream did not provide a stable response ID.
			requestID = "generated:" + generateRequestID()
		}
	}
	// Async Grok video: always use the stable task id for dedup (status + content polls
	// share one bill). Context-local client/local IDs would otherwise create a new row
	// per poll if Redis claim is lost.
	if result.VideoCount > 0 {
		if stable := StableGrokVideoBillingRequestID(firstNonEmpty(
			strings.TrimPrefix(strings.TrimSpace(result.RequestID), "grok-video:"),
			strings.TrimSpace(result.ResponseID),
			strings.TrimPrefix(strings.TrimSpace(requestID), "grok-video:"),
		)); stable != "" {
			requestID = stable
		}
	}
	// WebSocket and async-video identities above intentionally replace the
	// common resolved ID. Mark after all overrides so internal relay rows remain
	// excluded from user-facing business statistics; marking is idempotent.
	requestID = markInternalRelayUsageRequestID(ctx, requestID)

	// 确定 RequestedModel（渠道映射前的原始模型）
	requestedModel := result.Model
	if input.OriginalModel != "" {
		requestedModel = input.OriginalModel
	}
	usageModel := result.Model
	if mediaBillingModelLocked && strings.TrimSpace(billingModel) != "" {
		// Responses media tools may use a model independent of the top-level text
		// model. Persist the settlement identity so pricing-unavailable rows can
		// be recovered after the corresponding media price is restored.
		usageModel = strings.TrimSpace(billingModel)
	}
	sentModel := upstreamSentModel(result.Model, result.UpstreamModel)
	if result.UpstreamResponseModelConflict {
		logger.L().Warn("upstream_response_model_conflict",
			zap.String("platform", account.Platform),
			zap.Int64("account_id", account.ID),
			zap.String("request_id", requestID),
			zap.String("sent_model", sentModel),
			zap.String("selected_response_model", strings.TrimSpace(result.UpstreamResponseModel)),
		)
	}

	imageSizeBreakdown := cloneImageSizeBreakdown(result.ImageSizeBreakdown)
	if result.Usage.ImageCacheReadTokens > 0 {
		if imageSizeBreakdown == nil {
			imageSizeBreakdown = make(map[string]int)
		}
		// Keep the image cache split in the existing usage_logs JSONB payload.
		imageSizeBreakdown["image_cache_read_tokens"] = result.Usage.ImageCacheReadTokens
	}
	usageLog := &UsageLog{
		UserID:                   user.ID,
		APIKeyID:                 apiKey.ID,
		AccountID:                account.ID,
		RequestID:                requestID,
		UpstreamRequestID:        usageUpstreamRequestIDPtr(account, result.UpstreamHeaders, result.OpenAIWSMode),
		Model:                    usageModel,
		RequestedModel:           requestedModel,
		UpstreamModel:            optionalTrimmedStringPtr(result.UpstreamModel),
		UpstreamResponseModel:    optionalTrimmedStringPtr(result.UpstreamResponseModel),
		UpstreamModelMismatch:    upstreamModelMismatch(sentModel, result.UpstreamResponseModel),
		ServiceTier:              result.ServiceTier,
		ReasoningEffort:          result.ReasoningEffort,
		RequestedReasoningEffort: coalesceRequestedReasoningEffort(result.RequestedReasoningEffort, result.ReasoningEffort),
		InboundEndpoint:          optionalTrimmedStringPtr(input.InboundEndpoint),
		UpstreamEndpoint:         optionalTrimmedStringPtr(input.UpstreamEndpoint),
		InputTokens:              actualInputTokens,
		OutputTokens:             result.Usage.OutputTokens,
		CacheCreationTokens:      result.Usage.CacheCreationInputTokens,
		CacheCreation5mTokens:    result.Usage.CacheCreation5mTokens,
		CacheCreation1hTokens:    result.Usage.CacheCreation1hTokens,
		CacheCreation30mTokens:   result.Usage.CacheCreation30mInputTokens,
		CacheCreation12hTokens:   result.Usage.CacheCreation12hInputTokens,
		CacheReadTokens:          result.Usage.CacheReadInputTokens,
		ImageInputTokens:         result.Usage.ImageInputTokens + openAIImageGenToolImageInputTokens(result.Usage.ImageGen),
		ImageOutputTokens:        result.Usage.ImageOutputTokens + openAIImageGenToolImageOutputTokens(result.Usage.ImageGen),
		ImageCount:               result.ImageCount,
		ImageSize:                optionalTrimmedStringPtr(result.ImageSize),
		ImageInputSize:           optionalTrimmedStringPtr(result.ImageInputSize),
		ImageOutputSize:          optionalTrimmedStringPtr(result.ImageOutputSize),
		ImageSizeSource:          optionalTrimmedStringPtr(result.ImageSizeSource),
		ImageSizeBreakdown:       imageSizeBreakdown,
		NativeCompactionV2:       input.NativeCompactionV2,
		UsageSource:              result.UsageSource,
		UsageEstimationMethod:    strings.TrimSpace(result.UsageEstimationMethod),
	}
	// 视频用量的判定同样以入口口径优先：videos_* 路由发出去的请求就是视频用量，
	// 不取决于上游有没有回 video_count（回不回都已经产生了成本）。
	isVideoUsage := input.BillingKind == BillingKindVideo ||
		(input.BillingKind.ResponseDrivenMediaOverride() && isGrokVideoUsageResult(result, billingModels))
	if isVideoUsage {
		// 与 calculateOpenAIVideoCost 用同一个归一化：上游漏回 video_count 时按 1 计费，
		// 日志里也必须是 1，否则"扣了 1 个的钱、记了 0 个的量"无法对账。显式未知
		// 分辨率必须原样保留，使补偿结算继续 fail-closed，不能在落库时伪装成 480p。
		usageLog.VideoCount = normalizeVideoBillingCount(result)
		videoResolution := strings.TrimSpace(result.VideoResolution)
		if normalized, err := NormalizeVideoBillingResolutionStrictOrDefault(videoResolution); err == nil {
			videoResolution = normalized
		}
		usageLog.VideoResolution = optionalTrimmedStringPtr(videoResolution)
		videoDurationSeconds := NormalizeVideoBillingDurationSecondsOrDefault(result.VideoDurationSeconds)
		usageLog.VideoDurationSeconds = &videoDurationSeconds
	}
	if cost != nil {
		usageLog.InputCost = cost.InputCost
		usageLog.ImageInputCost = cost.ImageInputCost
		usageLog.OutputCost = cost.OutputCost
		usageLog.ImageOutputCost = cost.ImageOutputCost
		usageLog.CacheCreationCost = cost.CacheCreationCost
		usageLog.CacheReadCost = cost.CacheReadCost
		usageLog.TotalCost = cost.TotalCost
		usageLog.ActualCost = cost.ActualCost
		usageLog.LongContextBillingApplied = cost.LongContextBillingApplied
	}
	if isVideoUsage && (cost == nil || cost.BillingMode != string(BillingModeToken)) {
		usageLog.RateMultiplier = videoMultiplier
	} else if result.ImageCount > 0 {
		usageLog.RateMultiplier = imageUsageRateMultiplier(apiKey, cost, multiplier, imageMultiplier)
	} else {
		usageLog.RateMultiplier = multiplier
	}
	usageLog.AccountRateMultiplier = &accountRateMultiplier
	usageLog.BillingType = billingType
	usageLog.Stream = result.Stream
	if input.CyberBlocked {
		usageLog.RequestType = RequestTypeCyberBlocked
	}
	usageLog.OpenAIWSMode = result.OpenAIWSMode
	usageLog.BillingState = billingState
	usageLog.DurationMs = &durationMs
	usageLog.FirstTokenMs = result.FirstTokenMs
	usageLog.CreatedAt = time.Now()
	// 设置渠道信息
	usageLog.ChannelID = optionalInt64Ptr(input.ChannelID)
	usageLog.ModelMappingChain = optionalTrimmedStringPtr(input.ModelMappingChain)
	// 设置计费模式
	if cost != nil && cost.BillingMode != "" {
		billingMode := cost.BillingMode
		usageLog.BillingMode = &billingMode
	} else if isVideoUsage {
		billingMode := string(BillingModeVideo)
		usageLog.BillingMode = &billingMode
	} else if result.ImageCount > 0 {
		billingMode := string(BillingModeImage)
		usageLog.BillingMode = &billingMode
	} else {
		billingMode := string(BillingModeToken)
		usageLog.BillingMode = &billingMode
	}
	// 添加 UserAgent / IPAddress。取副本地址：指向 input 字段会让整个 input（含 Result
	// 及其引用的请求体）随异步写入的 usageLog 一直存活。
	if userAgent := input.UserAgent; userAgent != "" {
		usageLog.UserAgent = &userAgent
	}
	if ipAddress := input.IPAddress; ipAddress != "" {
		usageLog.IPAddress = &ipAddress
	}

	// 添加 SessionID（客户端显式会话标识；缺失/无效时保持 nil）
	usageLog.SessionID = optionalTrimmedStringPtr(input.SessionID)

	if apiKey.GroupID != nil {
		usageLog.GroupID = apiKey.GroupID
	}
	if subscription != nil {
		usageLog.SubscriptionID = &subscription.ID
	}

	// 计算账号统计定价费用（使用最终上游模型匹配自定义规则）
	if apiKey.GroupID != nil {
		applyAccountStatsCostWithTurns(ctx, usageLog, s.channelService, s.billingService,
			account.ID, *apiKey.GroupID, result.UpstreamModel, result.Model,
			tokens, result.TurnUsages, cost.TotalCost, pricingAt, accountStatsPlatform(account.Platform),
			accountStatsLongContextPricingEnabled(longContextBillingGate) && !modelLongContextExempt, 1.0,
		)
	}

	simpleModeKeyRateLimitOnly := simpleModeKeyRateLimitBillingEnabled(s.cfg, apiKey)
	if simpleMode && !simpleModeKeyRateLimitOnly {
		if input.PrepareOnly != nil {
			return input.PrepareOnly(&PreparedGrokVideoBilling{UsageLog: usageLog, Simple: true})
		}
		if err := writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway"); err != nil {
			return err
		}
		logger.LegacyPrintf("service.openai_gateway", "[SIMPLE MODE] Usage recorded (not billed): user=%d, tokens=%d", usageLog.UserID, usageLog.TotalTokens())
		s.deferredService.ScheduleLastUsedUpdate(account.ID)
		return nil
	}

	params := &postUsageBillingParams{
		Cost:                       cost,
		User:                       user,
		APIKey:                     apiKey,
		Account:                    account,
		Subscription:               subscription,
		RequestPayloadHash:         resolveUsageBillingPayloadFingerprint(ctx, input.RequestPayloadHash),
		IsSubscriptionBill:         isSubscriptionBilling && !simpleModeKeyRateLimitOnly,
		AccountRateMultiplier:      accountRateMultiplier,
		APIKeyService:              input.APIKeyService,
		Platform:                   quotaPlatform,
		SimpleModeKeyRateLimitOnly: simpleModeKeyRateLimitOnly,
	}
	if input.PrepareOnly != nil {
		cmd := buildUsageBillingCommand(ctx, requestID, usageLog, params, s.billingDeps())
		if cmd == nil {
			return ErrDurableUsageBillingRequired
		}
		return input.PrepareOnly(&PreparedGrokVideoBilling{Command: cmd, UsageLog: usageLog})
	}
	_, usageLogRecorded, billingErr := applyUsageBilling(ctx, requestID, usageLog, params, s.billingDeps(), s.usageBillingRepo)

	if billingErr != nil {
		if shouldWriteUnsettledUsageLog(billingErr, usageLogRecorded) {
			usageLog.ActualCost = 0
			if usageLogErr := writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway"); usageLogErr != nil {
				return errors.Join(billingErr, usageLogErr)
			}
		}
		return billingErr
	}
	if !usageLogRecorded {
		if err := writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway"); err != nil {
			return err
		}
	}

	return nil
}

// hasIdentifiedOpenAIResponsePricingForPlatforms 判断上游自报的响应模型是否可以作为计费基准，
// 并回传它是否解析到了渠道级定价（供 responseModelBillingAdoptable 的跨定价源守卫使用，
// 避免为此再解析一次）。
// 只接受管理员为该模型显式配置的渠道定价，或价格表中能被确定性识别的条目；
// 刻意不接受按子串猜出来的系列兜底价，否则上游随便编一个含 "haiku" 的名字就能把
// 计费拉到最便宜的系列价上。详见 responseModelBillingDeclaration。
func (s *OpenAIGatewayService) hasIdentifiedOpenAIResponsePricingForPlatforms(
	ctx context.Context,
	model string,
	apiKey *APIKey,
	platforms []string,
) (identified bool, channelPriced bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return false, false
	}
	if s.resolveOpenAIChannelPricing(ctx, model, apiKey) != nil {
		return true, true
	}
	return s.billingService.HasIdentifiedTokenPricingForPlatforms(platforms, model), false
}

// openAILongContextBillingGate returns the per-account long-context opt-in.
// The flag is an OpenAI-only account setting, so other platforms (Grok) return
// nil — "no per-account gate" — and are governed by the group toggle alone.
// Returning a hardcoded false for them would veto the official model ladders
// (e.g. the Grok >=200k 2x card) that no account setting can ever re-enable.
func openAILongContextBillingGate(account *Account) *bool {
	if account == nil || !account.IsOpenAI() {
		return nil
	}
	enabled := account.IsOpenAILongContextBillingEnabled()
	return &enabled
}

// usageLongContextPricingEnabled applies the group toggle plus the account opt-in.
// A missing group must not override an explicit OpenAI account opt-out.
func usageLongContextPricingEnabled(group *Group, accountGate *bool) bool {
	enabled := accountGate == nil
	if group != nil {
		enabled = group.LongContextPricingEnabled
	}
	return enabled || (accountGate != nil && *accountGate)
}

// openAISubscriptionLongContextExempt 按实际凭据和最终发送模型判断订阅豁免。
// GPT-6.1 / GPT-6.2 / GPT-6.3 的订阅请求不再收取模型长上下文附加费；API Key 仍使用 API 价卡。
// 使用发送模型，避免客户别名、渠道计费模型或响应模型计费切换改变上游订阅规则。
func openAISubscriptionLongContextExempt(account *Account, result *OpenAIForwardResult) bool {
	if !account.IsOpenAIOAuthLike() || result == nil {
		return false
	}
	model := strings.TrimSpace(result.UpstreamModel)
	if model == "" {
		model = result.Model
	}
	return openai.GPT63ModelID(model) != "" || openai.GPT62ModelID(model) != "" || openai.IsGPT61SolModelSpelling(model) || openai.IsGPT61TerraModelSpelling(model)
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageCost(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	billingModels []string,
	kind BillingKind,
	multiplier float64,
	imageMultiplier float64,
	videoMultiplier float64,
	webSearchMultiplier float64,
	tokens UsageTokens,
	serviceTier string,
	longContextBillingGate *bool,
	pricingAt time.Time,
) (*CostBreakdown, error) {
	return s.calculateOpenAIRecordUsageCostForPlatforms(
		ctx,
		result,
		apiKey,
		[]string{PlatformFromAPIKey(apiKey)},
		billingModels,
		kind,
		multiplier,
		imageMultiplier,
		videoMultiplier,
		webSearchMultiplier,
		tokens,
		serviceTier,
		longContextBillingGate,
		false,
		pricingAt,
	)
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageCostForPlatforms(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	platforms []string,
	billingModels []string,
	kind BillingKind,
	multiplier float64,
	imageMultiplier float64,
	videoMultiplier float64,
	webSearchMultiplier float64,
	tokens UsageTokens,
	serviceTier string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
	pricingAt time.Time,
) (*CostBreakdown, error) {
	billingModel := firstUsageBillingModel(billingModels)

	// 媒体口径优先取入口显式传下来的 kind。旧逻辑完全从上游返回值反推口径，
	// 这让"上游少回一个字段"等价于"换一张价格表"——videos_* 路由一旦没拿到
	// video_count 就会掉进 token 分支，而 grok-imagine-video 没有 token 价，
	// 于是一条已经生成并交付的视频被记成 $0。显式 kind 下不再看这些字段是否出现，
	// 只保留"渠道显式配置了 token 价"这个管理员覆盖（那是真实意图，不是上游噪声）。
	//
	// 反过来 token 只是基线口径，仍然接受上游产出的媒体升级结算方式，
	// 见 BillingKind.ResponseDrivenMediaOverride。
	switch kind {
	case BillingKindNone:
		// 端点级非计费白名单；它不能被用作未知模型的兜底。
		return &CostBreakdown{BillingMode: string(BillingModeToken)}, nil
	case BillingKindWebSearch:
		return s.billingService.CalculateWebSearchCost(webSearchCallsFromResult(result), webSearchPricePerCallFromAPIKey(apiKey), webSearchMultiplier), nil
	case BillingKindAudio:
		if result == nil || result.AudioUsage == nil {
			return &CostBreakdown{}, nil
		}
		// Use the shared audio branch below so explicit per-request pricing and
		// reasoning multipliers have the same precedence on every audio entry.
	case BillingKindVideo:
		if resolved := s.resolveOpenAIChannelPricingForPlatforms(ctx, billingModel, apiKey, platforms); resolved == nil || resolved.Mode != BillingModeToken {
			return s.calculateOpenAIVideoCost(ctx, billingModel, apiKey, result, videoMultiplier)
		}
	case BillingKindImage:
		if result != nil && result.ImageBillingPlan != nil {
			return s.calculateOpenAIImageCostFromPlan(
				ctx,
				result,
				result.ImageBillingPlan,
				apiKey,
				tokens,
				multiplier,
				imageMultiplier,
				serviceTier,
				longContextBillingGate == nil || *longContextBillingGate,
			)
		}
		// 没有在转发前锁定计划的出图入口（Grok imagine 等）：结算时按同一口径解析计划。
		if result != nil && result.ImageCount > 0 {
			return s.calculateOpenAIImageCostResolved(ctx, result, apiKey, platforms, billingModels, kind, tokens,
				multiplier, imageMultiplier, serviceTier, longContextBillingGate, modelLongContextExempt, pricingAt)
		}
		// 一张都没出：与原先按张结算 0 张一致，不收费。
		return &CostBreakdown{BillingMode: string(BillingModeImage)}, nil
	case BillingKindToken, BillingKindUnspecified:
		// Continue below. Media upgrades observed on legacy callers are handled
		// by the response-driven checks before token settlement.
	}

	if result != nil && result.AudioUsage != nil {
		if resolved := s.resolveOpenAIChannelPricingForPlatforms(ctx, billingModel, apiKey, platforms); resolved != nil &&
			(resolved.Mode == BillingModePerRequest) {
			gid := apiKey.Group.ID
			return s.billingService.CalculateCostUnified(CostInput{
				Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
				Platforms:  platforms,
				UsageUnits: result.AudioUsage.DurationOrUnits, SizeTier: result.AudioUsage.Mode,
				RateMultiplier: webSearchMultiplier, Resolver: s.resolver, Resolved: resolved,
				ReasoningEffort: optionalStringValue(result.ReasoningEffort),
			})
		}
		cfg := groupAudioPriceConfigFromAPIKey(apiKey)
		return s.billingService.CalculateAudioCost(result.AudioUsage.Mode, result.AudioUsage.DurationOrUnits, cfg, webSearchMultiplier), nil
	}

	if result != nil && result.ImageCount > 0 {
		// 出了图（Responses 生图工具、WS、透传）：按出图计划结算，按张只收张数；按 token
		// 时工具用量按两项价、主模型 token 按主模型价另计（D7）。
		return s.calculateOpenAIImageCostResolved(ctx, result, apiKey, platforms, billingModels, kind, tokens,
			multiplier, imageMultiplier, serviceTier, longContextBillingGate, modelLongContextExempt, pricingAt)
	}
	if kind == BillingKindToken || kind == BillingKindUnspecified {
		// BillingKindToken（基线）与 BillingKindUnspecified（尚未迁移的调用方）：
		// 保留原有的反推顺序。
		if result != nil && result.WebSearchCalls > 0 {
			// Codex alpha/search 网页搜索按次计费：上游不返回 usage/token 字段，单价只取
			// 分组覆盖价（nil 时默认 0.01 = 官方 $10/1000 次），不参与渠道级模型定价。
			// 倍率与 image/video 按次口径一致：使用不含高峰因子的基础倍率
			//（用户专属 > 分组 rate_multiplier > 系统默认），与分组表单的价格预览承诺一致。
			return s.billingService.CalculateWebSearchCost(result.WebSearchCalls, webSearchPricePerCallFromAPIKey(apiKey), webSearchMultiplier), nil
		}
		if isGrokVideoUsageResult(result, billingModels) {
			if resolved := s.resolveOpenAIChannelPricingForPlatforms(ctx, billingModel, apiKey, platforms); resolved == nil || resolved.Mode != BillingModeToken {
				return s.calculateOpenAIVideoCost(ctx, billingModel, apiKey, result, videoMultiplier)
			}
		}
	}

	// Token path (optional search surcharge is additive — never replaces token cost).
	var tokenCost *CostBreakdown
	var lastErr error
	if len(billingModels) > 0 && billingModel != "" {
		for _, candidate := range billingModels {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			cost, err := s.calculateOpenAIRecordUsageTokenCostForResult(
				ctx,
				result,
				apiKey,
				platforms,
				candidate,
				multiplier,
				pricingAt,
				tokens,
				serviceTier,
				optionalStringValue(result.ReasoningEffort),
				longContextBillingGate,
				modelLongContextExempt,
			)
			if err == nil {
				tokenCost = cost
				break
			}
			lastErr = err
		}
	}
	// Search surcharge is additive. Never let a zero/default search cost mask a
	// real token-pricing failure for requests that attempted token billing.
	searchCost := (*CostBreakdown)(nil)
	if result != nil && result.SearchCount > 0 {
		price := groupSearchPricePer1kFromAPIKey(apiKey)
		if price != nil && *price == 0 {
			logger.L().Info("openai_usage.search_price_per_1k_explicit_free",
				zap.Int("search_count", result.SearchCount),
				zap.String("model", billingModel),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Any("group_id", apiKey.GroupID),
			)
		}
		searchCost = s.billingService.CalculateSearchCost(result.SearchCount, price, webSearchMultiplier)
	}

	tokenBillingAttempted := len(billingModels) > 0 && billingModel != ""
	if tokenCost == nil {
		if tokenBillingAttempted {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: no non-empty billing model candidates", ErrModelPricingUnavailable)
			}
			return nil, fmt.Errorf("calculate OpenAI usage cost failed for billing models %s: %w", strings.Join(billingModels, ","), lastErr)
		}
		// Search-only (no model / pure tool path): allow search billing alone.
		if searchCost != nil {
			return searchCost, nil
		}
		// 空候选按「无价可循」处理并携带 ErrModelPricingUnavailable：上层据此走
		// 零成本+告警落账，而不是丢弃整条 usage 记录。CN 账号的 claude-* 候选被
		// filterCNProviderBillingModelCandidates 全数过滤后即落到这里。
		if lastErr == nil {
			lastErr = fmt.Errorf("%w: openai usage billing model is empty", ErrModelPricingUnavailable)
		}
		return nil, fmt.Errorf("calculate OpenAI usage cost failed for billing models %s: %w", strings.Join(billingModels, ","), lastErr)
	}
	if searchCost == nil || (searchCost.TotalCost == 0 && searchCost.ActualCost == 0) {
		return tokenCost, nil
	}
	// Additive: tokens + search surcharge.
	tokenCost.TotalCost += searchCost.TotalCost
	tokenCost.ActualCost += searchCost.ActualCost
	return tokenCost, nil
}

func (s *OpenAIGatewayService) calculateOpenAIImageCostFromPlan(
	_ context.Context,
	result *OpenAIForwardResult,
	plan *OpenAIImageBillingPlan,
	apiKey *APIKey,
	tokens UsageTokens,
	tokenMultiplier float64,
	imageMultiplier float64,
	serviceTier string,
	_ bool,
) (*CostBreakdown, error) {
	if plan == nil || strings.TrimSpace(plan.Model) == "" {
		return nil, fmt.Errorf("%w: OpenAI image billing plan is incomplete", ErrModelPricingUnavailable)
	}
	if s == nil || s.billingService == nil {
		return nil, fmt.Errorf("%w: OpenAI billing service unavailable", ErrModelPricingUnavailable)
	}
	// Same reasoning-effort multiplier as the other image/video/audio entries,
	// so one request prices identically whichever path settles it.
	reasoningEffort := ""
	imageCount := 0
	if result != nil {
		reasoningEffort = optionalStringValue(result.ReasoningEffort)
		imageCount = result.ImageCount
	}

	switch plan.Mode {
	case BillingModeToken:
		usage := openAIImageTokenUsage(result, tokens)
		if usage.OutputTokens() <= 0 {
			usage = estimateOpenAIImageTokenUsage(result, plan.Model, usage, false)
		}
		cost, err := s.billingService.CalculateImageTokenCost(plan, usage, tokenMultiplier, serviceTier, reasoningEffort)
		applyIndependentImageTokenRate(apiKey, cost, tokenMultiplier, imageMultiplier)
		return cost, err
	case BillingModeImage:
		return s.billingService.CalculateImagePerImageCost(plan, imageCount, imageMultiplier, reasoningEffort)
	default:
		return nil, fmt.Errorf(
			"%w: unsupported OpenAI image billing mode %q",
			ErrModelPricingUnavailable,
			plan.Mode,
		)
	}
}

// calculateOpenAIImageCostResolved 结算没有在转发前锁定计划的出图结果（Responses
// 生图工具、WS、透传、Grok imagine）：按出图结果的模型与档位解析计划。
//   - 按张：张数 × 单价，主模型 token 不收（D4）。
//   - 按 token：专用图片端点只按 usage 计；Responses 生图工具的工具用量按两项价，
//     主模型 token 按主模型价另计，合并成一个 CostBreakdown：主模型计入文本列，工具
//     计入图片列（D7）。
func (s *OpenAIGatewayService) calculateOpenAIImageCostResolved(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	platforms []string,
	billingModels []string,
	kind BillingKind,
	tokens UsageTokens,
	tokenMultiplier float64,
	imageMultiplier float64,
	serviceTier string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
	pricingAt time.Time,
) (*CostBreakdown, error) {
	billingModel := firstUsageBillingModel(billingModels)
	if result == nil || billingModel == "" {
		return nil, fmt.Errorf("%w: image billing model is empty", ErrModelPricingUnavailable)
	}
	var groupID *int64
	if apiKey != nil {
		groupID = apiKey.GroupID
	}
	plan, err := s.resolveOpenAIImagePlan(ctx, apiKey, groupID, platforms, billingModel, result.ImageSize,
		result.ImageEndpoint, imageBillingPerImageOnly(nil, billingModel))
	if err != nil {
		return nil, err
	}
	reasoningEffort := optionalStringValue(result.ReasoningEffort)
	if plan.Mode == BillingModeImage {
		return s.billingService.CalculateImagePerImageCost(plan, result.ImageCount, imageMultiplier, reasoningEffort)
	}
	if kind == BillingKindImage || result.ImageEndpoint {
		usage := openAIImageTokenUsage(result, tokens)
		if usage.OutputTokens() <= 0 {
			usage = estimateOpenAIImageTokenUsage(result, plan.Model, usage, false)
		}
		cost, err := s.billingService.CalculateImageTokenCost(plan, usage, tokenMultiplier, serviceTier, reasoningEffort)
		applyIndependentImageTokenRate(apiKey, cost, tokenMultiplier, imageMultiplier)
		return cost, err
	}

	toolUsage, mainTokens := openAIResponsesImageToolUsage(result, tokens)
	if toolUsage.OutputTokens() <= 0 {
		toolUsage = estimateOpenAIImageTokenUsage(result, plan.Model, toolUsage, true)
	}
	toolCost, err := s.billingService.CalculateImageTokenCost(plan, toolUsage, tokenMultiplier, serviceTier, reasoningEffort)
	if err != nil {
		return nil, err
	}
	tokens = mainTokens
	mainCost := &CostBreakdown{}
	if usageTokensHaveAny(tokens) {
		var lastErr error
		mainCost = nil
		for _, candidate := range openAIResponsesTextBillingModels(result, billingModels, plan.Model) {
			cost, err := s.calculateOpenAIRecordUsageTokenCost(ctx, apiKey, platforms, candidate, tokenMultiplier, pricingAt,
				tokens, serviceTier, reasoningEffort, longContextBillingGate, modelLongContextExempt)
			if err == nil {
				mainCost = cost
				break
			}
			lastErr = err
		}
		if mainCost == nil {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: main model billing name is empty", ErrModelPricingUnavailable)
			}
			return nil, fmt.Errorf("calculate main model token cost for image request: %w", lastErr)
		}
	}
	merged := mergeOpenAIImageToolCost(mainCost, toolCost)
	applyIndependentImageTokenRate(apiKey, merged, tokenMultiplier, imageMultiplier)
	return merged, nil
}

// openAIResponsesImageToolUsage 拆出生图工具的用量与主模型的 token。上游单独回了
// tool_usage.image_gen 就用它；没回时，主 usage 里的图片输出 token 视为工具产出，从主模型
// token 里扣掉，避免同一批 token 按两种价各收一次。
func openAIResponsesImageToolUsage(result *OpenAIForwardResult, tokens UsageTokens) (ImageTokenUsage, UsageTokens) {
	if result != nil && result.Usage.ImageGen != nil {
		return result.Usage.ImageGen.tokenUsage(), tokens
	}
	imageOutput := max(tokens.ImageOutputTokens, 0)
	if imageOutput == 0 {
		return ImageTokenUsage{}, tokens
	}
	main := tokens
	main.ImageOutputTokens = 0
	main.OutputTokens = max(tokens.OutputTokens-imageOutput, 0)
	return ImageTokenUsage{ImageOutputTokens: imageOutput}, main
}

func usageTokensHaveAny(tokens UsageTokens) bool {
	return tokens.InputTokens > 0 || tokens.ImageInputTokens > 0 || tokens.OutputTokens > 0 ||
		tokens.CacheCreationTokens > 0 || tokens.CacheReadTokens > 0 || tokens.ImageOutputTokens > 0
}

// openAIResponsesTextBillingModels 列出主模型 token 的计费候选。转发时出了图会把
// BillingModel 切成生图工具的模型，并把原来的主模型记在 TextBillingModel：这时先用它，
// 其余候选去掉生图工具的模型。没有切换记录时，候选原样就是主模型的。
func openAIResponsesTextBillingModels(result *OpenAIForwardResult, billingModels []string, imageModel string) []string {
	textModel := ""
	if result != nil {
		textModel = strings.TrimSpace(result.TextBillingModel)
	}
	if textModel == "" {
		return billingModels
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(model string) {
		model = strings.TrimSpace(model)
		key := strings.ToLower(model)
		if model == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		if !strings.EqualFold(model, textModel) && strings.EqualFold(model, strings.TrimSpace(imageModel)) {
			return
		}
		seen[key] = struct{}{}
		out = append(out, model)
	}
	add(textModel)
	for _, model := range billingModels {
		add(model)
	}
	add(result.UpstreamModel)
	add(result.Model)
	return out
}

// mergeOpenAIImageToolCost 把生图工具的费用并进主模型费用：工具的输入侧全部计入图片输入列，
// 输出侧全部计入图片输出列。
func mergeOpenAIImageToolCost(main, tool *CostBreakdown) *CostBreakdown {
	out := &CostBreakdown{}
	if main != nil {
		*out = *main
	}
	if tool != nil {
		out.ImageInputCost += tool.InputCost + tool.ImageInputCost + tool.CacheReadCost + tool.CacheCreationCost
		out.ImageOutputCost += tool.OutputCost + tool.ImageOutputCost
		out.TotalCost += tool.TotalCost
		out.ActualCost += tool.ActualCost
	}
	out.BillingMode = string(BillingModeToken)
	return out
}

// openAIImageGenToolImage*Tokens 让用量记录的图片 token 列保持原样：工具的图片 token 以前
// 并进主模型的图片 token，现在单独存放，记录时再加回来。
func openAIImageGenToolImageInputTokens(tool *OpenAIImageGenUsage) int {
	if tool == nil {
		return 0
	}
	return max(tool.ImageInputTokens, 0)
}

func openAIImageGenToolImageOutputTokens(tool *OpenAIImageGenUsage) int {
	if tool == nil {
		return 0
	}
	return max(tool.ImageOutputTokens, 0)
}

// estimateOpenAIImageTokenUsage 在上游没回输出 token 时按尺寸 × 质量估算（方案 §5），
// 并标记用量来源；估算出的 token 写回 result.Usage，让用量记录与扣费一致。
// tool=true 表示估算的是 Responses 生图工具的用量（写进 ImageGen）。
func estimateOpenAIImageTokenUsage(result *OpenAIForwardResult, model string, actual ImageTokenUsage, tool bool) ImageTokenUsage {
	if result == nil {
		return actual
	}
	size := firstNonEmpty(result.ImageOutputSize, result.ImageInputSize, result.ImageSize)
	estimated, basis := estimateMissingImageTokenUsage(model, size, result.ImageQuality, result.ImageCount, result.ImageEstimateInput, actual)
	result.UsageSource = UsageSourceEstimated
	result.UsageEstimationMethod = ImageEstimateMethod
	if tool {
		result.Usage.ImageGen = &OpenAIImageGenUsage{
			InputTokens:       estimated.InputTokens(),
			ImageInputTokens:  estimated.ImageInputTokens,
			CachedInputTokens: estimated.CacheReadTokens,
			OutputTokens:      estimated.OutputTokens(),
			ImageOutputTokens: estimated.ImageOutputTokens,
		}
	} else {
		if result.Usage.InputTokens <= 0 {
			result.Usage.InputTokens = estimated.InputTokens()
			result.Usage.ImageInputTokens = estimated.ImageInputTokens
		}
		result.Usage.OutputTokens = estimated.OutputTokens()
		result.Usage.ImageOutputTokens = estimated.ImageOutputTokens
	}
	logger.L().Warn("openai_usage.image_usage_estimated",
		zap.String("request_id", result.RequestID),
		zap.String("model", model),
		zap.String("size", size),
		zap.String("quality", result.ImageQuality),
		zap.Int("image_count", result.ImageCount),
		zap.String("basis", basis),
		zap.Int("estimated_input_tokens", estimated.InputTokens()),
		zap.Int("estimated_output_tokens", estimated.OutputTokens()),
	)
	return estimated
}

// openAIImageTokenUsage 把 /v1/images 的用量按方案 §3.4 分桶：全部输入按图片输入价、
// 全部输出按图片输出价，用量记录的列不变。tokens 是 RecordUsage 从 usage 算好的
// （input_tokens 已扣掉缓存读写，其中包含未缓存的图片输入）。经 Responses 实现的
// Image API（OAuth）在解析时已经用严格解析的工具用量整体替换了 usage。
func openAIImageTokenUsage(_ *OpenAIForwardResult, tokens UsageTokens) ImageTokenUsage {
	input := max(tokens.InputTokens, 0)
	imageInput := min(max(tokens.ImageInputTokens, 0), input)
	imageOutput := max(tokens.ImageOutputTokens, 0)
	return ImageTokenUsage{
		TextInputTokens:     input - imageInput,
		ImageInputTokens:    imageInput,
		CacheReadTokens:     max(tokens.CacheReadTokens, 0),
		CacheCreationTokens: max(tokens.CacheCreationTokens, 0),
		TextOutputTokens:    max(tokens.OutputTokens-imageOutput, 0),
		ImageOutputTokens:   imageOutput,
	}
}

func webSearchCallsFromResult(result *OpenAIForwardResult) int {
	if result == nil {
		return 0
	}
	return result.WebSearchCalls
}

// normalizeVideoBillingCount 是视频计费与视频用量记录共用的归一化。
//
// 上游偶尔不回 video_count（尤其是 extensions 这类续写端点）。按 0 计费等于免费，
// 所以计费侧一直是「缺失就按 1 算」。此前 isVideoUsage 由 result.VideoCount > 0
// 反推，二者永远一致；改成由入口显式给出 BillingKindVideo 之后就会分叉 ——
// 扣了 1 个的钱、记了 0 个的量，账对不上。这里让两边走同一个函数。
func normalizeVideoBillingCount(result *OpenAIForwardResult) int {
	if result == nil || result.VideoCount <= 0 {
		return 1
	}
	return result.VideoCount
}

func isGrokVideoBillingModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "grok-imagine-video")
}

func isGrokVideoUsageResult(result *OpenAIForwardResult, billingModels []string) bool {
	if result == nil || result.VideoCount <= 0 {
		return false
	}
	// VideoCount alone is authoritative for async video completion billing.
	// Prefer model-family match when present; never drop video mode on rename/mapping.
	candidates := append([]string{}, billingModels...)
	candidates = append(candidates, result.BillingModel, result.Model, result.UpstreamModel)
	for _, candidate := range candidates {
		if isGrokVideoBillingModel(candidate) {
			return true
		}
	}
	return true
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageTokenCostForResult(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	platforms []string,
	billingModel string,
	multiplier float64,
	pricingAt time.Time,
	tokens UsageTokens,
	serviceTier string,
	reasoningEffort string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
) (*CostBreakdown, error) {
	if result == nil || len(result.TurnUsages) == 0 {
		return s.calculateOpenAIRecordUsageTokenCost(
			ctx,
			apiKey,
			platforms,
			billingModel,
			multiplier,
			pricingAt,
			tokens,
			serviceTier,
			reasoningEffort,
			longContextBillingGate,
			modelLongContextExempt,
		)
	}
	capFastToStandard := capOpenAIFastTurnTierToStandardFromContext(ctx)
	var combined CostBreakdown
	for i, turnUsage := range result.TurnUsages {
		turnTokens := turnUsage.billingUsageTokens()
		turnTier := resolveTurnBillingServiceTier(turnUsage, serviceTier, capFastToStandard)
		turnCost, err := s.calculateOpenAIRecordUsageTokenCost(
			ctx,
			apiKey,
			platforms,
			billingModel,
			multiplier,
			pricingAt,
			turnTokens,
			turnTier,
			reasoningEffort,
			longContextBillingGate,
			modelLongContextExempt,
		)
		if err != nil {
			return nil, err
		}
		if i == 0 && turnCost.BillingMode != "" && turnCost.BillingMode != string(BillingModeToken) {
			bestTokens, bestTier := maxContextTurnUsageTokensAndTier(result.TurnUsages, tokens, serviceTier, capFastToStandard)
			return s.calculateOpenAIRecordUsageTokenCost(
				ctx,
				apiKey,
				platforms,
				billingModel,
				multiplier,
				pricingAt,
				bestTokens,
				bestTier,
				reasoningEffort,
				longContextBillingGate,
				modelLongContextExempt,
			)
		}
		if i == 0 {
			combined.BillingMode = turnCost.BillingMode
		}
		combined.InputCost += turnCost.InputCost
		combined.ImageInputCost += turnCost.ImageInputCost
		combined.OutputCost += turnCost.OutputCost
		combined.ImageOutputCost += turnCost.ImageOutputCost
		combined.CacheCreationCost += turnCost.CacheCreationCost
		combined.CacheReadCost += turnCost.CacheReadCost
		combined.TotalCost += turnCost.TotalCost
		combined.ActualCost += turnCost.ActualCost
		if turnCost.LongContextBillingApplied {
			combined.LongContextBillingApplied = true
		}
	}
	return &combined, nil
}

type capOpenAIFastTurnTierCtxKey struct{}

func withCapOpenAIFastTurnTierToStandard(ctx context.Context) context.Context {
	return context.WithValue(ctx, capOpenAIFastTurnTierCtxKey{}, true)
}

func capOpenAIFastTurnTierToStandardFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(capOpenAIFastTurnTierCtxKey{}).(bool)
	return v
}

// resolveOpenAITurnUsageServiceTiers 为多轮用量逐轮确定计费档位：始终取该轮的出站档位
// （见 ServiceTierBillingResolution），没有逐轮声明的轮次沿用整个请求的出站档位。
// 返回最后一个显式声明轮次的计费档位、供审计的差异，以及是否存在显式声明的轮次。
func resolveOpenAITurnUsageServiceTiers(result *OpenAIForwardResult) (billed string, audit ServiceTierBillingResolution, explicit bool) {
	if result == nil {
		return "", ServiceTierBillingResolution{}, false
	}
	for i := range result.TurnUsages {
		tu := &result.TurnUsages[i]
		declared := tu.HasTurnServiceTier || tu.RequestedServiceTier != "" || tu.ObservedServiceTier != ""
		if tu.HasBillingServiceTier {
			if declared || tu.BillingServiceTier != "" {
				billed, explicit = tu.BillingServiceTier, true
			}
			continue
		}
		requested, observed := optionalStringValue(result.ServiceTier), result.UpstreamResponseServiceTier
		if declared {
			requested, observed = tu.RequestedServiceTier, tu.ObservedServiceTier
		}
		resolution := ResolveBillingServiceTier(requested, observed)
		tu.BillingServiceTier = resolution.Requested
		tu.HasBillingServiceTier = true
		if !declared {
			continue
		}
		billed, explicit = resolution.Requested, true
		if resolution.Mismatch || !audit.Mismatch {
			audit = resolution
		}
	}
	return billed, audit, explicit
}

func resultBillsOpenAIFastAtStandard(apiKey *APIKey, account *Account, result *OpenAIForwardResult, serviceTier string) bool {
	if result != nil && len(result.TurnUsages) > 0 {
		for _, tu := range result.TurnUsages {
			tier := serviceTier
			if tu.HasBillingServiceTier {
				tier = tu.BillingServiceTier
			}
			if groupBillsOpenAIFastAtStandard(apiKey, account, tier) {
				return true
			}
		}
		return false
	}
	return groupBillsOpenAIFastAtStandard(apiKey, account, serviceTier)
}

func resolveTurnBillingServiceTier(turnUsage OpenAIUsage, defaultTier string, capFastToStandard bool) string {
	tier := defaultTier
	if turnUsage.HasBillingServiceTier {
		tier = turnUsage.BillingServiceTier
	}
	if capFastToStandard {
		switch normalizeBillingServiceTier(tier) {
		case "priority", "fast":
			return ""
		}
	}
	return tier
}

func maxContextTurnUsageTokensAndTier(turnUsages []OpenAIUsage, fallback UsageTokens, defaultTier string, capFastToStandard bool) (UsageTokens, string) {
	best := fallback
	bestTier := defaultTier
	bestContext := -1
	for _, u := range turnUsages {
		t := u.billingUsageTokens()
		ctxTokens := t.InputTokens + t.CacheCreationTokens + t.CacheReadTokens
		if ctxTokens > bestContext {
			bestContext = ctxTokens
			best = t
			bestTier = resolveTurnBillingServiceTier(u, defaultTier, capFastToStandard)
		}
	}
	return best, bestTier
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageTokenCost(
	ctx context.Context,
	apiKey *APIKey,
	platforms []string,
	billingModel string,
	multiplier float64,
	pricingAt time.Time,
	tokens UsageTokens,
	serviceTier string,
	reasoningEffort string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
) (*CostBreakdown, error) {
	if s.resolver != nil && apiKey.Group != nil {
		gid := apiKey.Group.ID
		resolved, err := s.resolver.ResolveStrictToken(ctx, PricingInput{
			Model:     billingModel,
			Platforms: platforms,
			GroupID:   &gid,
			Group:     apiKey.Group,
		})
		if err != nil {
			return nil, err
		}
		return s.billingService.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
			Platforms: platforms,
			Tokens:    tokens, RequestCount: 1, RateMultiplier: multiplier, PricingAt: pricingAt,
			ServiceTier: serviceTier, ReasoningEffort: reasoningEffort, Resolver: s.resolver, Resolved: resolved,
			LongContextBillingEnabled:      longContextBillingGate,
			DisableModelLongContextPricing: modelLongContextExempt,
		})
	}
	// 按请求时点取价（GPT-6.2 Ultra Fast 促销倍率随 pricingAt 切换，延迟结算也用请求时刻）。
	strictPricingAt := pricingAt
	if strictPricingAt.IsZero() {
		strictPricingAt = timezone.Now()
	}
	pricing, err := s.billingService.getModelPricingForPlatforms(platforms, billingModel, false, strictPricingAt)
	if err != nil {
		return nil, err
	}
	var group *Group
	if apiKey != nil {
		group = apiKey.Group
	}
	longContextBillingEnabled := usageLongContextPricingEnabled(group, longContextBillingGate)
	cost, err := s.billingService.computeTokenBreakdownValidated(
		billingModel,
		pricing,
		tokens,
		multiplier,
		serviceTier,
		longContextBillingEnabled && !modelLongContextExempt,
	)
	if err != nil {
		return nil, err
	}
	// 峰谷倍率只作用在官方报价上；基准价是空闲档还是高峰档由 pricing 自己带着。
	if officialTimePricingApplies(pricing) {
		applyOfficialTimeMultiplier(cost, pricing, deepSeekOfficialTimeMultiplier(
			basePricingPlatform(platforms), billingModel, pricingAt, pricing.OfficialTimeBaseIsOffPeak))
	}
	applyCostBreakdownMultiplier(cost, maxReasoningEffortBillingMultiplier(billingModel, reasoningEffort, pricing))
	cost.BillingMode = string(BillingModeToken)
	return cost, nil
}

func (s *OpenAIGatewayService) calculateOpenAIImageCost(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	result *OpenAIForwardResult,
	multiplier float64,
) (*CostBreakdown, error) {
	return s.calculateOpenAIImageCostForPlatforms(
		ctx, billingModel, apiKey, []string{PlatformFromAPIKey(apiKey)}, result, multiplier,
	)
}

// calculateOpenAIImageCostForPlatforms 只按张结算：取价走出图计划，计划是按 token 时报缺价。
func (s *OpenAIGatewayService) calculateOpenAIImageCostForPlatforms(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	platforms []string,
	result *OpenAIForwardResult,
	multiplier float64,
) (*CostBreakdown, error) {
	if result == nil {
		return nil, fmt.Errorf("%w: image result is missing", ErrModelPricingUnavailable)
	}
	var groupID *int64
	if apiKey != nil {
		groupID = apiKey.GroupID
	}
	plan, err := s.resolveOpenAIImagePlan(ctx, apiKey, groupID, platforms, billingModel, result.ImageSize,
		result.ImageEndpoint, imageBillingPerImageOnly(nil, billingModel))
	if err != nil {
		return nil, err
	}
	if plan.Mode != BillingModeImage {
		return nil, fmt.Errorf("%w for image model %s: billing_mode=%s is not per image", ErrModelPricingUnavailable, billingModel, plan.Mode)
	}
	return s.billingService.CalculateImagePerImageCost(plan, result.ImageCount, multiplier, optionalStringValue(result.ReasoningEffort))
}

func (s *OpenAIGatewayService) calculateOpenAIVideoCost(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	result *OpenAIForwardResult,
	multiplier float64,
) (*CostBreakdown, error) {
	videoCount := normalizeVideoBillingCount(result)
	resolution, err := NormalizeVideoBillingResolutionStrictOrDefault(result.VideoResolution)
	if err != nil {
		return nil, err
	}
	durationSeconds := NormalizeVideoBillingDurationSecondsOrDefault(result.VideoDurationSeconds)
	resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey)
	if resolved != nil && resolved.Source == PricingSourceGroup && resolved.Mode == BillingModeVideo {
		gid := apiKey.Group.ID
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
			UsageUnits: float64(videoCount * durationSeconds), SizeTier: resolution,
			RateMultiplier: multiplier, Resolver: s.resolver, Resolved: resolved,
			ReasoningEffort: optionalStringValue(result.ReasoningEffort),
		})
		if err == nil {
			return cost, nil
		}
	}
	groupConfig := videoPriceConfigFromAPIKey(apiKey)
	if apiKeyHasConfiguredVideoPrice(apiKey, billingModel, resolution) {
		return s.billingService.CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier), nil
	}
	if refreshed := s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey); refreshed != apiKey {
		apiKey = refreshed
		groupConfig = videoPriceConfigFromAPIKey(apiKey)
		if apiKeyHasConfiguredVideoPrice(apiKey, billingModel, resolution) {
			return s.billingService.CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier), nil
		}
	}
	if resolved != nil && resolved.Source == PricingSourceChannel &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage || resolved.Mode == BillingModeVideo) {
		// 渠道 per_request/image 定价保持"按请求次数"口径（价格由管理员按次配置），不乘视频时长。
		gid := apiKey.Group.ID
		units := float64(videoCount)
		if resolved.Mode == BillingModeVideo {
			units = float64(videoCount * durationSeconds)
		}
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx:             ctx,
			Model:           billingModel,
			GroupID:         &gid,
			Group:           apiKey.Group,
			RequestCount:    videoCount,
			UsageUnits:      units,
			SizeTier:        resolution,
			ReasoningEffort: optionalStringValue(result.ReasoningEffort),
			RateMultiplier:  multiplier,
			Resolver:        s.resolver,
			Resolved:        resolved,
		})
		if err == nil {
			cost.BillingMode = string(BillingModeVideo)
			return cost, nil
		}
		logger.LegacyPrintf("service.openai_gateway", "Calculate video channel cost failed, checking strict catalog price: %v", err)
	}

	return s.billingService.CalculateVideoCostStrict(
		billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier,
	)
}

func (s *OpenAIGatewayService) apiKeyWithFreshGroupMediaPricing(ctx context.Context, apiKey *APIKey) *APIKey {
	if apiKey == nil || apiKey.GroupID == nil || *apiKey.GroupID <= 0 {
		return apiKey
	}
	if !groupMediaPricingLooksIncomplete(apiKey.Group) {
		return apiKey
	}
	if s == nil || s.channelService == nil || s.channelService.groupRepo == nil {
		return apiKey
	}
	group, err := s.channelService.groupRepo.GetByIDLite(ctx, *apiKey.GroupID)
	if err != nil || group == nil {
		return apiKey
	}
	clone := *apiKey
	clone.Group = group
	return &clone
}

// groupMediaPricingLooksIncomplete 判断分组对象是否可能缺失媒体/搜索/语音计费字段
// （例如由不含这些字段的旧快照或手工构造的上下文对象生成）。image/video 独立倍率在
// 数据库中的默认值均为 1.0；正常加载的分组不可能两个倍率同时为 0 且未开启独立倍率、
// 全部媒体/搜索/语音价为 nil——只有这种情况才回源查库，避免对未配置覆盖价的分组每条
// 用量都多打一次 DB 查询。
//
// 注意：apiKeyAuthSnapshotVersion 升级会强制刷新存量快照；本函数是热路径上的二次兜底，
// 不能仅凭 legacy video_price_* 判定完整而跳过 VideoModelPrices/search/audio 的回源。
func groupMediaPricingLooksIncomplete(group *Group) bool {
	if group == nil {
		return true
	}
	if group.ImageRateIndependent || group.VideoRateIndependent {
		return false
	}
	if group.ImageRateMultiplier != 0 || group.VideoRateMultiplier != 0 {
		return false
	}
	// Any first-class pricing field present means the projection is not a blank shell.
	if len(group.VideoModelPrices) > 0 {
		return false
	}
	if len(group.ModelPricing) > 0 || group.LongContextPricingEnabled {
		return false
	}
	if group.SearchPricePer1k != nil ||
		group.AudioRealtimePricePerMin != nil ||
		group.AudioTTSPricePerMillionChars != nil ||
		group.AudioSTTPricePerHour != nil ||
		group.WebSearchPricePerCall != nil {
		return false
	}
	return group.ImagePrice1K == nil && group.ImagePrice2K == nil && group.ImagePrice4K == nil && group.ImagePrice8K == nil &&
		group.VideoPrice480P == nil && group.VideoPrice720P == nil && group.VideoPrice1080P == nil
}

// filterCNProviderBillingModelCandidates 过滤 CN/类 CN 平台（kimi/zhipu/deepseek/
// opencode_go/ollama_cloud）账号的计费候选模型名：claude-* 候选仅在运营者显式
// 配置了分组/渠道定价时保留。
//
// 背景：候选链的兜底候选含客户端请求的原始模型名。CN 上游的 Anthropic 兼容端点
// 接受 claude-* 模型名但从不真正服务 Claude 模型；若放行，目录里的 Claude 价卡
// 与 getFallbackPricing 的 "claude"→Sonnet 统一兜底会把 CN 流量按 Claude 原价
// （数倍～数十倍）静默误计，且 usage 日志显示的正是 claude-* 名，无从察觉。
// ollama_cloud 同理：它服务的是自家托管模型（qwen3.5/gpt-oss/nemotron 等），
// 请求里的 claude-* 名不会真的被 Claude 服务，放行即按 Anthropic 价误计。
// 候选全部落空时走既有的零成本+告警路径（openai_usage.pricing_missing_record_
// zero_cost；ollama_cloud 已由 B2-④ 收窄为显式拒绝），与定价层「未知型号不回退
// 以避免误计价」的既有设计意图一致；运营者的修复手段是配置账号级 model_mapping
// （映射到已定价的 CN/ollama 模型）或分组/渠道显式定价。
func (s *OpenAIGatewayService) filterCNProviderBillingModelCandidates(ctx context.Context, account *Account, apiKey *APIKey, candidates []string) []string {
	if !accountServesHostedModels(account) {
		return candidates
	}
	return dropUnpricedClaudeBillingCandidates(candidates, func(model string) bool {
		return hasExplicitChannelOrGroupRate(s.resolveOpenAIChannelPricing(ctx, model, apiKey))
	})
}

// accountServesHostedModels 报告账号上游是否只服务自家托管模型（CN 供应商 /
// OpenCode Go / Ollama Cloud）：请求里的 claude-* 等名字只是入站别名，计费须按
// 实际转发的模型，不能按请求名。
func accountServesHostedModels(account *Account) bool {
	return account != nil && (account.IsCNProvider() || account.IsOpenCodeGo() || account.IsOllamaCloud())
}

// dropUnpricedClaudeBillingCandidates 剔除未显式配置分组/渠道定价的 claude-* 候选。
func dropUnpricedClaudeBillingCandidates(candidates []string, channelPriced func(model string) bool) []string {
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		if strings.Contains(strings.ToLower(trimmed), "claude") && !channelPriced(trimmed) {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

func (s *OpenAIGatewayService) resolveOpenAIChannelPricing(ctx context.Context, billingModel string, apiKey *APIKey) *ResolvedPricing {
	return s.resolveOpenAIChannelPricingForPlatforms(
		ctx, billingModel, apiKey, []string{PlatformFromAPIKey(apiKey)},
	)
}

func (s *OpenAIGatewayService) resolveOpenAIChannelPricingForPlatforms(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	platforms []string,
) *ResolvedPricing {
	if s.resolver == nil || apiKey == nil || apiKey.Group == nil {
		return nil
	}
	gid := apiKey.Group.ID
	resolved := s.resolver.Resolve(ctx, PricingInput{
		Model: billingModel, Platforms: platforms, GroupID: &gid, Group: apiKey.Group,
	})
	if resolved.Source == PricingSourceGroup || resolved.Source == PricingSourceChannel {
		return resolved
	}
	return nil
}

// ParseCodexRateLimitHeaders extracts Codex usage limits from response headers.
// Exported for use in ratelimit_service when handling OpenAI 429 responses.
func ParseCodexRateLimitHeaders(headers http.Header) *OpenAICodexUsageSnapshot {
	snapshot := &OpenAICodexUsageSnapshot{}
	hasData := false

	// Helper to parse float64 from header
	parseFloat := func(key string) *float64 {
		if v := headers.Get(key); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				return &f
			}
		}
		return nil
	}

	// Helper to parse int from header
	parseInt := func(key string) *int {
		if v := headers.Get(key); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				return &i
			}
		}
		return nil
	}

	// Primary (weekly) limits
	if v := parseFloat("x-codex-primary-used-percent"); v != nil {
		snapshot.PrimaryUsedPercent = v
		hasData = true
	}
	if v := parseInt("x-codex-primary-reset-after-seconds"); v != nil {
		snapshot.PrimaryResetAfterSeconds = v
		hasData = true
	}
	if v := parseInt("x-codex-primary-window-minutes"); v != nil {
		snapshot.PrimaryWindowMinutes = v
		hasData = true
	}

	// Secondary (5h) limits
	if v := parseFloat("x-codex-secondary-used-percent"); v != nil {
		snapshot.SecondaryUsedPercent = v
		hasData = true
	}
	if v := parseInt("x-codex-secondary-reset-after-seconds"); v != nil {
		snapshot.SecondaryResetAfterSeconds = v
		hasData = true
	}
	if v := parseInt("x-codex-secondary-window-minutes"); v != nil {
		snapshot.SecondaryWindowMinutes = v
		hasData = true
	}

	// Overflow ratio
	if v := parseFloat("x-codex-primary-over-secondary-limit-percent"); v != nil {
		snapshot.PrimaryOverSecondaryPercent = v
		hasData = true
	}

	if !hasData {
		return nil
	}

	snapshot.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return snapshot
}

func codexSnapshotBaseTime(snapshot *OpenAICodexUsageSnapshot, fallback time.Time) time.Time {
	if snapshot == nil {
		return fallback.UTC()
	}
	if snapshot.UpdatedAt == "" {
		return fallback.UTC()
	}
	base, err := time.Parse(time.RFC3339, snapshot.UpdatedAt)
	if err != nil {
		return fallback.UTC()
	}
	return base.UTC()
}

func codexResetAtRFC3339(base time.Time, resetAfterSeconds *int) *string {
	if resetAfterSeconds == nil {
		return nil
	}
	sec := *resetAfterSeconds
	if sec < 0 {
		sec = 0
	}
	resetAt := base.UTC().Add(time.Duration(sec) * time.Second).Format(time.RFC3339)
	return &resetAt
}

func buildCodexUsageExtraUpdates(snapshot *OpenAICodexUsageSnapshot, fallbackNow time.Time) map[string]any {
	if snapshot == nil {
		return nil
	}

	baseTime := codexSnapshotBaseTime(snapshot, fallbackNow)
	updates := make(map[string]any)

	// 保存原始 primary/secondary 字段，便于排查问题
	if snapshot.PrimaryUsedPercent != nil {
		updates["codex_primary_used_percent"] = *snapshot.PrimaryUsedPercent
	}
	if snapshot.PrimaryResetAfterSeconds != nil {
		updates["codex_primary_reset_after_seconds"] = *snapshot.PrimaryResetAfterSeconds
	}
	if snapshot.PrimaryWindowMinutes != nil {
		updates["codex_primary_window_minutes"] = *snapshot.PrimaryWindowMinutes
	}
	if snapshot.SecondaryUsedPercent != nil {
		updates["codex_secondary_used_percent"] = *snapshot.SecondaryUsedPercent
	}
	if snapshot.SecondaryResetAfterSeconds != nil {
		updates["codex_secondary_reset_after_seconds"] = *snapshot.SecondaryResetAfterSeconds
	}
	if snapshot.SecondaryWindowMinutes != nil {
		updates["codex_secondary_window_minutes"] = *snapshot.SecondaryWindowMinutes
	}
	if snapshot.PrimaryOverSecondaryPercent != nil {
		updates["codex_primary_over_secondary_percent"] = *snapshot.PrimaryOverSecondaryPercent
	}
	updates["codex_usage_updated_at"] = baseTime.Format(time.RFC3339)

	// 归一化到 5h/7d 规范字段
	if normalized := snapshot.Normalize(); normalized != nil {
		if normalized.Used5hPercent != nil || normalized.Used7dPercent != nil {
			updates[openAICodex5hAvailableExtraKey] = normalized.Used5hPercent != nil
			updates[openAICodex7dAvailableExtraKey] = normalized.Used7dPercent != nil
		}
		if normalized.Used5hPercent != nil {
			updates["codex_5h_used_percent"] = *normalized.Used5hPercent
		}
		if normalized.Reset5hSeconds != nil {
			updates["codex_5h_reset_after_seconds"] = *normalized.Reset5hSeconds
		}
		if normalized.Window5hMinutes != nil {
			updates["codex_5h_window_minutes"] = *normalized.Window5hMinutes
		}
		if normalized.Used7dPercent != nil {
			updates["codex_7d_used_percent"] = *normalized.Used7dPercent
		}
		if normalized.Reset7dSeconds != nil {
			updates["codex_7d_reset_after_seconds"] = *normalized.Reset7dSeconds
		}
		if normalized.Window7dMinutes != nil {
			updates["codex_7d_window_minutes"] = *normalized.Window7dMinutes
		}
		if reset5hAt := codexResetAtRFC3339(baseTime, normalized.Reset5hSeconds); reset5hAt != nil {
			updates["codex_5h_reset_at"] = *reset5hAt
		}
		if reset7dAt := codexResetAtRFC3339(baseTime, normalized.Reset7dSeconds); reset7dAt != nil {
			updates["codex_7d_reset_at"] = *reset7dAt
		}
	}

	return updates
}

// updateCodexUsageSnapshot saves the Codex usage snapshot to account's Extra field
// updateCodexUsageSnapshot 把 /responses 的 x-codex-* 全局头快照写入账号 codex_* Extra。
// ⚠️ 调用方必须排除 spark 影子账号(account.IsShadow()):影子的 codex_* 仅由 QueryUsage
// (/wham/usage bengalfox 道)更新,不能被全局头口径污染(外审第7轮 P1)。本函数仅持 accountID,
// 无法在此自检影子,故守卫前置到各调用点。
func (s *OpenAIGatewayService) updateCodexUsageSnapshot(ctx context.Context, accountID int64, snapshot *OpenAICodexUsageSnapshot) {
	if snapshot == nil {
		return
	}
	if s == nil || s.accountRepo == nil {
		return
	}

	now := time.Now()
	updates := buildCodexUsageExtraUpdates(snapshot, now)
	if len(updates) == 0 {
		return
	}
	if !s.getCodexSnapshotThrottle().Allow(accountID, now) {
		return
	}

	go func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.accountRepo.UpdateExtra(updateCtx, accountID, updates); err == nil {
			notifyOpenAIAutoReset(accountID)
		}
	}()
}

func (s *OpenAIGatewayService) UpdateCodexUsageSnapshotFromHeaders(ctx context.Context, accountID int64, headers http.Header) {
	if accountID <= 0 || headers == nil {
		return
	}
	if snapshot := ParseCodexRateLimitHeaders(headers); snapshot != nil {
		s.updateCodexUsageSnapshot(ctx, accountID, snapshot)
	}
}

func cloneImageSizeBreakdown(input map[string]int) map[string]int {
	if len(input) == 0 {
		return nil
	}
	output := make(map[string]int, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}
