package service

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
)

// PricingSource 定价来源标识
const (
	PricingSourceGroup      = "group"
	PricingSourceChannel    = "channel"
	PricingSourceModelPrice = "model_price"
	PricingSourceLiteLLM    = PricingSourceModelPrice
	PricingSourceFallback   = "fallback"
)

// ResolvedPricing 统一定价解析结果
type ResolvedPricing struct {
	// Mode 计费模式
	Mode BillingMode

	// Token 模式：基础定价（来自配置化模型价格目录或 fallback）
	BasePricing *ModelPricing

	// Token 模式：区间定价列表（如有，覆盖 BasePricing 中的对应字段）
	Intervals []PricingInterval

	// 按次/图片模式：分层定价
	RequestTiers []PricingInterval

	// 按次/图片模式：默认价格（未命中层级时使用）
	DefaultPerRequestPrice    float64
	DefaultPerRequestPriceSet bool

	// 来源标识
	Source string // "channel", "model_price", "fallback"

	// 是否支持缓存细分
	SupportsCacheBreakdown bool

	// 渠道定价原始配置（用于区间模式下获取 ImageOutputPrice）
	channelPricing *ChannelModelPricing

	longContextPricingEnabled bool
}

// ModelPricingResolver 统一模型定价解析器。
// 解析链：Group → Channel → LiteLLM → Fallback。
type ModelPricingResolver struct {
	channelService *ChannelService
	billingService *BillingService
}

// NewModelPricingResolver 创建定价解析器实例
func NewModelPricingResolver(channelService *ChannelService, billingService *BillingService) *ModelPricingResolver {
	return &ModelPricingResolver{
		channelService: channelService,
		billingService: billingService,
	}
}

// PricingInput 定价解析输入
type PricingInput struct {
	Model     string
	Platform  string
	Platforms []string
	GroupID   *int64 // nil 表示不检查渠道
	Group     *Group
}

// Resolve 解析模型定价。
// 1. 获取基础定价（configured pricing catalog → Fallback）
// 2. 如果指定了 GroupID，查找渠道定价并覆盖
func (r *ModelPricingResolver) Resolve(ctx context.Context, input PricingInput) *ResolvedPricing {
	resolved, _ := r.resolve(ctx, input, false)
	return resolved
}

func (r *ModelPricingResolver) ResolveStrictToken(ctx context.Context, input PricingInput) (*ResolvedPricing, error) {
	return r.resolve(ctx, input, true)
}

func (r *ModelPricingResolver) resolve(ctx context.Context, input PricingInput, strictTokenPricing bool) (*ResolvedPricing, error) {
	if r == nil {
		return nil, fmt.Errorf("%w for model: %s: pricing resolver unavailable", ErrModelPricingUnavailable, input.Model)
	}
	longContextPricingEnabled := input.Group == nil || input.Group.LongContextPricingEnabled
	platforms := pricingInputPlatforms(input)
	if groupPricing := matchGroupModelPricing(input.Group, input.Model); groupPricing != nil {
		// Group token cards only override the first-tier / flat rates.
		// Long-context ladders come from official presets, gated by the checkbox.
		if groupPricing.BillingMode == "" || groupPricing.BillingMode == BillingModeToken {
			stripped := groupPricing.Clone()
			stripped.Intervals = nil
			groupPricing = &stripped
		}
		resolved, err := r.resolveConfiguredPricing(groupPricing, platforms, input.Model, PricingSourceGroup, strictTokenPricing)
		if err != nil {
			return nil, err
		}
		resolved.longContextPricingEnabled = longContextPricingEnabled
		return resolved, nil
	}

	var chPricing *ChannelModelPricing
	if input.GroupID != nil && r.channelService != nil {
		chPricing = r.lookupChannelPricingNormalized(ctx, *input.GroupID, input.Model)
		if chPricing != nil {
			mode := chPricing.BillingMode
			if mode == "" {
				mode = BillingModeToken
			}
			if mode == BillingModePerRequest || mode == BillingModeImage || mode == BillingModeVideo {
				resolved := &ResolvedPricing{
					Mode:           mode,
					Source:         PricingSourceChannel,
					channelPricing: chPricing,
				}
				resolved.longContextPricingEnabled = longContextPricingEnabled
				r.applyRequestTierOverrides(chPricing, resolved)
				if strictTokenPricing && !resolved.DefaultPerRequestPriceSet && len(resolved.RequestTiers) == 0 {
					return nil, fmt.Errorf("%w for model: %s: incomplete explicit channel pricing", ErrModelPricingUnavailable, input.Model)
				}
				return resolved, nil
			}
		}
	}

	// 1. 获取基础定价
	basePricing, source, baseErr := r.resolveBasePricingForPlatforms(platforms, input.Model, strictTokenPricing)

	resolved := &ResolvedPricing{
		Mode:                   BillingModeToken,
		BasePricing:            basePricing,
		Source:                 source,
		SupportsCacheBreakdown: basePricing != nil && basePricing.SupportsCacheBreakdown,
	}
	resolved.longContextPricingEnabled = longContextPricingEnabled

	// 2. 如果有 GroupID，尝试渠道覆盖
	if chPricing != nil {
		resolved.Source = PricingSourceChannel
		resolved.channelPricing = chPricing
		if strictTokenPricing && basePricing == nil && !channelTokenPricingConfigured(chPricing) {
			return nil, fmt.Errorf(
				"%w for model: %s: strict global pricing unavailable and explicit channel pricing is incomplete",
				ErrModelPricingUnavailable,
				input.Model,
			)
		}
		r.applyTokenOverrides(chPricing, resolved)
	} else if input.GroupID != nil && r.channelService != nil {
		r.applyChannelOverrides(ctx, *input.GroupID, input.Model, resolved)
	}

	if strictTokenPricing && basePricing == nil && chPricing == nil {
		return nil, baseErr
	}
	return resolved, nil
}

func (r *ModelPricingResolver) resolveConfiguredPricing(config *ChannelModelPricing, platforms []string, model, source string, strict bool) (*ResolvedPricing, error) {
	mode := config.BillingMode
	if mode == "" {
		mode = BillingModeToken
	}
	resolved := &ResolvedPricing{Mode: mode, Source: source, channelPricing: config}
	if mode == BillingModePerRequest || mode == BillingModeImage || mode == BillingModeVideo {
		r.applyRequestTierOverrides(config, resolved)
		if strict && !resolved.DefaultPerRequestPriceSet && len(resolved.RequestTiers) == 0 {
			return nil, fmt.Errorf("%w for model: %s: incomplete explicit group pricing", ErrModelPricingUnavailable, model)
		}
		return resolved, nil
	}
	basePricing, _, baseErr := r.resolveBasePricingForPlatforms(platforms, model, strict)
	resolved.BasePricing = basePricing
	if strict && basePricing == nil && !channelTokenPricingConfigured(config) {
		return nil, fmt.Errorf("%w for model: %s: incomplete explicit group pricing", ErrModelPricingUnavailable, model)
	}
	resolved.SupportsCacheBreakdown = resolved.BasePricing != nil && resolved.BasePricing.SupportsCacheBreakdown
	r.applyTokenOverrides(config, resolved)
	if strict && resolved.BasePricing == nil {
		return nil, baseErr
	}
	return resolved, nil
}

// normalizePricingModelNameForLookup 返回模型名的第二级查价备选：剥掉最后一个
// ":tag" 后缀（如 "deepseek-v4-flash:0731" → "deepseek-v4-flash"）。ok=false 表示
// 没有可用备选（不含 ":"、":" 在首/末位或剥后为空）。
//
// 只作字面名 miss 后的第二级 fallback，调用方必须先完成字面查找；严禁把本函数
// 接入 normalizeChannelPricingModelName 之类的 cache key 归一化——bedrock 的
// canonical key（如 us.anthropic.claude-sonnet-4-5-20250929-v1:0）本身含 ":0"，
// 字面名与剥 tag 名塌缩成同一 cache key 会静默互覆渠道定价。
func normalizePricingModelNameForLookup(model string) (string, bool) {
	trimmed := strings.TrimSpace(model)
	idx := strings.LastIndex(trimmed, ":")
	if idx <= 0 || idx == len(trimmed)-1 {
		return "", false
	}
	return trimmed[:idx], true
}

func matchGroupModelPricing(group *Group, model string) *ChannelModelPricing {
	if group == nil {
		return nil
	}
	if cp := matchGroupModelPricingOnce(group, model); cp != nil {
		return cp
	}
	// 字面名（含 ":tag"）未命中时按剥 tag 名再跑一轮。通配 "prefix*" 本就能
	// 前缀命中带 tag 名，仅 exact 需要补；字面优先，配置名本身带 tag（如
	// bedrock 的 "-v1:0"）时字面即命中，不会走到这里。
	if stripped, ok := normalizePricingModelNameForLookup(model); ok {
		return matchGroupModelPricingOnce(group, stripped)
	}
	return nil
}

func matchGroupModelPricingOnce(group *Group, model string) *ChannelModelPricing {
	model = normalizeChannelPricingModelName(model)
	var wildcard *ChannelModelPricing
	for i := range group.ModelPricing {
		entry := &group.ModelPricing[i]
		for _, pattern := range entry.Models {
			normalized := normalizeChannelPricingModelName(pattern)
			if normalized == model {
				cp := entry.Clone()
				return &cp
			}
			if strings.HasSuffix(normalized, "*") && strings.HasPrefix(model, strings.TrimSuffix(normalized, "*")) && wildcard == nil {
				cp := entry.Clone()
				wildcard = &cp
			}
		}
	}
	return wildcard
}

func (r *ModelPricingResolver) resolveBasePricingForPlatforms(platforms []string, model string, strict bool) (*ModelPricing, string, error) {
	if r == nil || r.billingService == nil {
		return nil, PricingSourceFallback, fmt.Errorf("%w for model: %s: billing service unavailable", ErrModelPricingUnavailable, model)
	}
	var (
		pricing *ModelPricing
		err     error
	)
	if strict {
		pricing, err = r.billingService.GetModelPricingStrictForPlatforms(platforms, model)
	} else {
		pricing, err = r.billingService.GetModelPricingForPlatforms(platforms, model)
	}
	if err != nil {
		slog.Debug("failed to get model pricing",
			"model", model, "strict", strict, "error", err)
		return nil, PricingSourceFallback, err
	}
	return pricing, PricingSourceModelPrice, nil
}

func pricingInputPlatforms(input PricingInput) []string {
	platforms := append([]string(nil), input.Platforms...)
	if strings.TrimSpace(input.Platform) != "" {
		platforms = append(platforms, input.Platform)
	}
	if input.Group != nil {
		platforms = append(platforms, input.Group.Platform)
	}
	return normalizePricingPlatforms(platforms)
}

// lookupChannelPricingNormalized 查找渠道定价：先用字面模型名做精确/通配匹配，
// 未命中时用与官方兜底价一致的归一化模型名再查一次。
//
// 官方兜底价对 OpenAI/Codex 族会把 gpt-5.6-luna-high 这类变体名归一化到基名
// （billing_service.go 的 normalizeKnownOpenAICodexModel 分支），而渠道定价此前
// 只认字面名。两者不对称导致：管理员只配基名、请求模型带 effort 后缀时，渠道定价
// 未命中而官方兜底命中，计费候选循环首个成功即返回，渠道定价永远轮不到（issue #5256）。
//
// 字面名优先，保证管理员对具体变体的显式配价不被基名覆盖；非 OpenAI 模型
// normalizeKnownOpenAICodexModel 返回空串，此处天然 no-op。
//
// 重试顺序钉死为：字面 → Codex 归一 → 剥 ":tag"。Codex 归一是官方兜底价已
// 承认的变体名形状，优先级高于剥 tag；剥 tag 只作最后一级（ollama 的
// /v1/models 返回名可带 tag，如 deepseek-v4-flash:0731）。字面命中时绝不剥：
// bedrock canonical key（us.anthropic.…-v1:0）本身含 ":0"，字面第一步即返回。
func (r *ModelPricingResolver) lookupChannelPricingNormalized(ctx context.Context, groupID int64, model string) *ChannelModelPricing {
	if r.channelService == nil {
		return nil
	}
	if pricing := r.channelService.GetChannelModelPricing(ctx, groupID, model); pricing != nil {
		return pricing
	}
	// 第二级：OpenAI/Codex 归一重试（issue #5256，行为不变）。
	normalized := normalizeKnownOpenAICodexModel(model)
	if normalized != "" && !strings.EqualFold(normalized, strings.TrimSpace(model)) {
		if pricing := r.channelService.GetChannelModelPricing(ctx, groupID, normalized); pricing != nil {
			return pricing
		}
	}
	// 第三级：剥 ":tag" 重试（剥后名必与字面名不同，无需再去重）。
	if stripped, ok := normalizePricingModelNameForLookup(model); ok {
		return r.channelService.GetChannelModelPricing(ctx, groupID, stripped)
	}
	return nil
}

// applyChannelOverrides 应用渠道定价覆盖
func (r *ModelPricingResolver) applyChannelOverrides(ctx context.Context, groupID int64, model string, resolved *ResolvedPricing) {
	chPricing := r.lookupChannelPricingNormalized(ctx, groupID, model)
	if chPricing == nil {
		return
	}

	resolved.Source = PricingSourceChannel
	resolved.channelPricing = chPricing
	resolved.Mode = chPricing.BillingMode
	if resolved.Mode == "" {
		resolved.Mode = BillingModeToken
	}

	switch resolved.Mode {
	case BillingModeToken:
		r.applyTokenOverrides(chPricing, resolved)
	case BillingModePerRequest, BillingModeImage, BillingModeVideo:
		r.applyRequestTierOverrides(chPricing, resolved)
	}
}

func channelModelPricingHasTopLevelTokenRate(chPricing *ChannelModelPricing) bool {
	if chPricing == nil {
		return false
	}
	return chPricing.InputPrice != nil ||
		chPricing.OutputPrice != nil ||
		chPricing.CacheWritePrice != nil ||
		chPricing.CacheWrite1hPrice != nil ||
		chPricing.CacheWrite12hPrice != nil ||
		chPricing.CacheReadPrice != nil ||
		chPricing.ImageInputPrice != nil ||
		chPricing.ImageOutputPrice != nil
}

func intervalHasConcreteTokenRate(iv *PricingInterval) bool {
	if iv == nil {
		return false
	}
	return iv.InputPrice != nil ||
		iv.OutputPrice != nil ||
		iv.CacheWritePrice != nil ||
		iv.CacheWrite1hPrice != nil ||
		iv.CacheWrite12hPrice != nil ||
		iv.CacheReadPrice != nil
}

// applyTokenOverrides 应用 token 模式的渠道覆盖
func (r *ModelPricingResolver) applyTokenOverrides(chPricing *ChannelModelPricing, resolved *ResolvedPricing) {
	if chPricing.CacheWrite1hPrice != nil {
		resolved.SupportsCacheBreakdown = true
	}
	for i := range chPricing.Intervals {
		if chPricing.Intervals[i].CacheWrite1hPrice != nil {
			resolved.SupportsCacheBreakdown = true
			break
		}
	}
	// Token 区间只接受 token 价格字段。PerRequestPrice 属于按次/图片模式，
	// 不能让它创建一个命中后所有 token 单价均为 0 的区间。
	resolved.Intervals = filterValidTokenIntervals(chPricing.Intervals)

	// 覆盖顺序固定为：全局基础价 -> 渠道 flat -> 渠道 interval。
	// 即使存在 interval，flat 仍是区间缺口的安全 fallback，interval 中未配置的
	// 字段也会继承这里的结果。
	if resolved.BasePricing == nil {
		// 基础目录无价且渠道/分组卡片未显式填写任何顶层单价（例如仅配置 "*" 峰谷或推理倍率）时，
		// 保持 BasePricing 为 nil，避免把未定价模型伪装成 $0 已定价条目绕过预检与缺价告警。
		if !channelModelPricingHasTopLevelTokenRate(chPricing) {
			return
		}
		resolved.BasePricing = &ModelPricing{}
	} else {
		// 防止修改 fallbackPrices 中的共享指针
		cloned := *resolved.BasePricing
		resolved.BasePricing = &cloned
	}

	if channelHasAbsoluteTokenPrice(chPricing) {
		resolved.BasePricing.OfficialTimePricing = false
		resolved.BasePricing.OfficialTimeBaseIsOffPeak = false
	}
	applyChannelTokenPriceOverrides(resolved.BasePricing, chPricing)
	if resolved.SupportsCacheBreakdown {
		resolved.BasePricing.SupportsCacheBreakdown = true
	}
	resolved.BasePricing.FastMultiplier = chPricing.FastMultiplier
	resolved.BasePricing.FlexMultiplier = chPricing.FlexMultiplier
	if chPricing.MaxReasoningEffortMultiplier != nil {
		resolved.BasePricing.MaxReasoningEffortMultiplier = chPricing.MaxReasoningEffortMultiplier
	}
	resolved.BasePricing.UltrafastMultiplierOverride = chPricing.UltrafastMultiplier
	resolved.BasePricing.ReasoningEffortMultipliers = maps.Clone(chPricing.ReasoningEffortMultipliers)
	applyChannelImagePrices(chPricing, resolved.BasePricing)
}

// applyChannelImagePrices 应用渠道图片 token 价格。
// ImageOutputPrice=nil 表示渠道未配置：此时保留目录里已有的图片 token 价
// （若有），否则保持"未配置"让计费回退文本 output 价。只有渠道显式配置
// （含显式 0）才覆盖目录值。绝不能无条件清零目录图片价——那会让图片输出
// 静默按文本价结算，而两者通常差一个数量级。
func applyChannelImagePrices(chPricing *ChannelModelPricing, pricing *ModelPricing) {
	switch {
	case chPricing != nil && chPricing.ImageOutputPrice != nil:
		// 渠道显式配置（含显式 0）：以渠道为准
		pricing.ImageOutputPricePerToken = *chPricing.ImageOutputPrice
		pricing.ImageOutputPriceExplicit = true
	case pricing.ImageOutputPriceExplicit:
		// 渠道没配图片价，但目录里有真实的图片 token 价：原样保留。
		// 这里曾经是"一律清零"，导致 computeTokenBreakdown 退化到文本 output
		// 价——而文本价通常比图片 token 价低一个数量级（gemini-2.5-flash-image
		// 差 12×，gemini-3-pro-image-preview 差 10×），出图即漏计。
		// 运营者要覆盖应显式填 image_output_price；显式填 0 仍表示图片输出免费。
	case pricing.PricePresenceKnown:
		// 目录条目存在但确实没配图片价：保持"未配置"，让计费回退文本价。
		pricing.ImageOutputPricePerToken = 0
		pricing.ImageOutputPriceExplicit = false
	}
	applyChannelImageInputPrice(chPricing, pricing)
}

// applyChannelImageInputPrice 应用渠道图片输入价：显式配置则用配置值；
// 未配置但目录有真实图片输入价时保留目录价（与图片输出同一理由——
// 归零会静默退化到文本输入价）；目录确实没配才归零回退文本价。
func applyChannelImageInputPrice(chPricing *ChannelModelPricing, pricing *ModelPricing) {
	switch {
	case chPricing != nil && chPricing.ImageInputPrice != nil:
		pricing.ImageInputPricePerToken = *chPricing.ImageInputPrice
		pricing.ImageInputPriceExplicit = true
	case pricing.ImageInputPriceExplicit:
		// 保留目录图片输入价
	case pricing.PricePresenceKnown:
		pricing.ImageInputPricePerToken = 0
		pricing.ImageInputPriceExplicit = false
	}
}

// applyRequestTierOverrides 应用按次/图片模式的渠道覆盖
func (r *ModelPricingResolver) applyRequestTierOverrides(chPricing *ChannelModelPricing, resolved *ResolvedPricing) {
	resolved.RequestTiers = filterValidRequestTiers(chPricing.Intervals)
	if chPricing.PerRequestPrice != nil {
		resolved.DefaultPerRequestPrice = *chPricing.PerRequestPrice
		resolved.DefaultPerRequestPriceSet = true
	}
}

// filterValidTokenIntervals 仅保留包含 token 价格字段的区间。
func filterValidTokenIntervals(intervals []PricingInterval) []PricingInterval {
	var valid []PricingInterval
	for _, iv := range intervals {
		if iv.InputPrice != nil || iv.OutputPrice != nil ||
			iv.CacheWritePrice != nil || iv.CacheWrite1hPrice != nil || iv.CacheWrite12hPrice != nil || iv.CacheReadPrice != nil ||
			iv.InputMultiplier != nil || iv.OutputMultiplier != nil ||
			iv.CacheWriteMultiplier != nil || iv.CacheReadMultiplier != nil {
			valid = append(valid, iv)
		}
	}
	return valid
}

// filterValidRequestTiers 仅保留按次价格已显式配置的层级。
func filterValidRequestTiers(intervals []PricingInterval) []PricingInterval {
	var valid []PricingInterval
	for _, iv := range intervals {
		if iv.PerRequestPrice != nil {
			valid = append(valid, iv)
		}
	}
	return valid
}

// GetIntervalPricing 根据 context token 数获取区间定价。
// 如果有区间列表，找到匹配区间并构造 ModelPricing；否则直接返回 BasePricing。
func (r *ModelPricingResolver) GetIntervalPricing(resolved *ResolvedPricing, totalContextTokens int) *ModelPricing {
	if len(resolved.Intervals) == 0 {
		return resolved.BasePricing
	}

	lookupTokens := totalContextTokens
	if lookupTokens <= 0 {
		// FindMatchingInterval 使用 (min,max] 语义。上游只返回 output usage
		// 时 context 为 0；将其放入最低档，避免 interval-only 未知模型回退到空价。
		lookupTokens = 1
	}
	iv := FindMatchingInterval(resolved.Intervals, lookupTokens)
	if iv == nil {
		return resolved.BasePricing
	}
	if resolved.BasePricing == nil && !intervalHasConcreteTokenRate(iv) {
		return nil
	}

	pricing := intervalToModelPricing(iv, resolved.BasePricing, resolved.SupportsCacheBreakdown, resolved.channelPricing)
	if resolved.BasePricing == nil && resolved.channelPricing != nil {
		pricing.FastMultiplier = resolved.channelPricing.FastMultiplier
		pricing.FlexMultiplier = resolved.channelPricing.FlexMultiplier
		pricing.UltrafastMultiplierOverride = resolved.channelPricing.UltrafastMultiplier
		pricing.ReasoningEffortMultipliers = maps.Clone(resolved.channelPricing.ReasoningEffortMultipliers)
		if resolved.channelPricing.MaxReasoningEffortMultiplier != nil {
			pricing.MaxReasoningEffortMultiplier = resolved.channelPricing.MaxReasoningEffortMultiplier
		}
	}
	return pricing
}

// intervalToModelPricing 将区间定价转换为 ModelPricing
func intervalToModelPricing(iv *PricingInterval, base *ModelPricing, supportsCacheBreakdown bool, chPricing *ChannelModelPricing) *ModelPricing {
	pricing := &ModelPricing{}
	if base != nil {
		*pricing = *base
	}
	applyMultiplier := func(value float64, multiplier *float64) float64 {
		if multiplier == nil {
			return value
		}
		return value * *multiplier
	}
	pricing.SupportsCacheBreakdown = supportsCacheBreakdown
	hasAbsolutePrice := iv.InputPrice != nil || iv.OutputPrice != nil ||
		iv.CacheWritePrice != nil || iv.CacheReadPrice != nil
	if hasAbsolutePrice {
		pricing.OfficialTimePricing = false
		pricing.OfficialTimeBaseIsOffPeak = false
	}
	if iv.InputPrice != nil {
		priorityConfigured := inputPriorityPriceConfigured(pricing)
		pricing.InputPricePerTokenPriority = channelTierOverridePrice(pricing.InputPricePerToken, pricing.InputPricePerTokenPriority, *iv.InputPrice)
		pricing.InputPricePerToken = *iv.InputPrice
		pricing.InputPriceExplicit = true
		pricing.InputPriorityPriceExplicit = priorityConfigured
	} else if iv.InputMultiplier != nil {
		pricing.InputPricePerToken = applyMultiplier(pricing.InputPricePerToken, iv.InputMultiplier)
		pricing.InputPricePerTokenPriority = applyMultiplier(pricing.InputPricePerTokenPriority, iv.InputMultiplier)
	}
	if iv.OutputPrice != nil {
		priorityConfigured := outputPriorityPriceConfigured(pricing)
		pricing.OutputPricePerTokenPriority = channelTierOverridePrice(pricing.OutputPricePerToken, pricing.OutputPricePerTokenPriority, *iv.OutputPrice)
		pricing.OutputPricePerToken = *iv.OutputPrice
		pricing.OutputPriceExplicit = true
		pricing.OutputPriorityPriceExplicit = priorityConfigured
	} else if iv.OutputMultiplier != nil {
		pricing.OutputPricePerToken = applyMultiplier(pricing.OutputPricePerToken, iv.OutputMultiplier)
		pricing.OutputPricePerTokenPriority = applyMultiplier(pricing.OutputPricePerTokenPriority, iv.OutputMultiplier)
	}
	if iv.CacheWritePrice != nil {
		priorityConfigured := cacheCreationPriorityPriceConfigured(pricing)
		pricing.CacheCreationPricePerTokenPriority = channelTierOverridePrice(pricing.CacheCreationPricePerToken, pricing.CacheCreationPricePerTokenPriority, *iv.CacheWritePrice)
		pricing.CacheCreationPricePerToken = *iv.CacheWritePrice
		pricing.CacheCreationPriceExplicit = true
		pricing.CacheCreationPriorityPriceExplicit = priorityConfigured
		pricing.CacheCreation5mPrice = *iv.CacheWritePrice
		if iv.CacheWrite1hPrice == nil {
			pricing.CacheCreation1hPrice = *iv.CacheWritePrice
			pricing.CacheCreation1hPriceExplicit = true
		}
	} else if iv.CacheWriteMultiplier != nil {
		pricing.CacheCreationPricePerToken = applyMultiplier(pricing.CacheCreationPricePerToken, iv.CacheWriteMultiplier)
		pricing.CacheCreationPricePerTokenPriority = applyMultiplier(pricing.CacheCreationPricePerTokenPriority, iv.CacheWriteMultiplier)
		pricing.CacheCreation5mPrice = applyMultiplier(pricing.CacheCreation5mPrice, iv.CacheWriteMultiplier)
		pricing.CacheCreation1hPrice = applyMultiplier(pricing.CacheCreation1hPrice, iv.CacheWriteMultiplier)
		if pricing.CacheCreation12hPricePerToken != nil {
			price := applyMultiplier(*pricing.CacheCreation12hPricePerToken, iv.CacheWriteMultiplier)
			pricing.CacheCreation12hPricePerToken = &price
		}
	}
	if iv.CacheWrite12hPrice != nil {
		pricing.CacheCreation12hPricePerToken = iv.CacheWrite12hPrice
	} else if iv.CacheWritePrice != nil {
		pricing.CacheCreation12hPricePerToken = nil
	}
	if iv.CacheWrite1hPrice != nil {
		pricing.CacheCreation1hPrice = *iv.CacheWrite1hPrice
		pricing.CacheCreation1hPriceExplicit = true
		pricing.SupportsCacheBreakdown = true
	}
	if iv.CacheReadPrice != nil {
		priorityConfigured := cacheReadPriorityPriceConfigured(pricing)
		pricing.CacheReadPricePerTokenPriority = channelTierOverridePrice(pricing.CacheReadPricePerToken, pricing.CacheReadPricePerTokenPriority, *iv.CacheReadPrice)
		pricing.CacheReadPricePerToken = *iv.CacheReadPrice
		pricing.CacheReadPriceExplicit = true
		pricing.CacheReadPriorityPriceExplicit = priorityConfigured
	} else if iv.CacheReadMultiplier != nil {
		pricing.CacheReadPricePerToken = applyMultiplier(pricing.CacheReadPricePerToken, iv.CacheReadMultiplier)
		pricing.CacheReadPricePerTokenPriority = applyMultiplier(pricing.CacheReadPricePerTokenPriority, iv.CacheReadMultiplier)
	}
	// 区间不携带图片 token 价格，沿用渠道级语义。
	if chPricing != nil {
		applyChannelImagePrices(chPricing, pricing)
	}
	return pricing
}

// LookupRequestTierPrice 根据层级标签获取按次价格，并区分“未配置”和“显式 0”。
func (r *ModelPricingResolver) LookupRequestTierPrice(resolved *ResolvedPricing, tierLabel string) (float64, bool) {
	tierLabel = strings.TrimSpace(tierLabel)
	for _, tier := range resolved.RequestTiers {
		if strings.EqualFold(strings.TrimSpace(tier.TierLabel), tierLabel) && tier.PerRequestPrice != nil {
			return *tier.PerRequestPrice, true
		}
	}
	return 0, false
}

// GetRequestTierPrice 保留原有便捷接口；需要区分显式 0 时使用 LookupRequestTierPrice。
func (r *ModelPricingResolver) GetRequestTierPrice(resolved *ResolvedPricing, tierLabel string) float64 {
	price, _ := r.LookupRequestTierPrice(resolved, tierLabel)
	return price
}

// LookupRequestTierPriceByContext 根据 context token 数获取按次价格，并返回是否命中。
func (r *ModelPricingResolver) LookupRequestTierPriceByContext(resolved *ResolvedPricing, totalContextTokens int) (float64, bool) {
	lookupTokens := totalContextTokens
	if lookupTokens <= 0 {
		lookupTokens = 1
	}
	for i := range resolved.RequestTiers {
		iv := &resolved.RequestTiers[i]
		// 带 label 的媒体 tier 只能由 SizeTier 精确命中，不能在普通按次文本
		// 请求中因默认 min=0/max=nil 而抢先匹配。
		if strings.TrimSpace(iv.TierLabel) != "" {
			continue
		}
		if lookupTokens > iv.MinTokens && (iv.MaxTokens == nil || lookupTokens <= *iv.MaxTokens) && iv.PerRequestPrice != nil {
			return *iv.PerRequestPrice, true
		}
	}
	return 0, false
}

// GetRequestTierPriceByContext 保留原有便捷接口。
func (r *ModelPricingResolver) GetRequestTierPriceByContext(resolved *ResolvedPricing, totalContextTokens int) float64 {
	price, _ := r.LookupRequestTierPriceByContext(resolved, totalContextTokens)
	return price
}
