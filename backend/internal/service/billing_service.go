package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
)

// APIKeyRateLimitCacheData holds rate limit usage data cached in Redis.
type APIKeyRateLimitCacheData struct {
	Usage5h  float64 `json:"usage_5h"`
	Usage1d  float64 `json:"usage_1d"`
	Usage7d  float64 `json:"usage_7d"`
	Window5h int64   `json:"window_5h"` // unix timestamp, 0 = not started
	Window1d int64   `json:"window_1d"`
	Window7d int64   `json:"window_7d"`
}

// UserPlatformQuotaKey 标识一个 user×platform，用于脏集出入与批量读。
type UserPlatformQuotaKey struct {
	UserID   int64
	Platform string
}

// UserPlatformQuotaCacheEntry Redis hash 反序列化结果。
//
// SchemaVersion 用于向后兼容：
//   - 0（旧 entry，无 SchemaVersion 字段）→ 视为 cache MISS，强制 refresh
//   - 1（当前版本）→ 包含 limits 和 window_start，可免 DB 查询
//
// limit 字段为 nil 表示"无限额"（DB 中对应列为 NULL）。
const UserPlatformQuotaCacheSchemaV1 = int64(1)

type UserPlatformQuotaCacheEntry struct {
	DailyUsageUSD   float64
	WeeklyUsageUSD  float64
	MonthlyUsageUSD float64
	Version         int64
	SchemaVersion   int64

	// 以下字段仅在 SchemaVersion >= 1 时有效
	DailyLimitUSD   *float64
	WeeklyLimitUSD  *float64
	MonthlyLimitUSD *float64

	DailyWindowStart   *time.Time
	WeeklyWindowStart  *time.Time
	MonthlyWindowStart *time.Time
}

// BillingCache defines cache operations for billing service
type BillingCache interface {
	// Balance operations
	GetUserBalance(ctx context.Context, userID int64) (float64, error)
	SetUserBalance(ctx context.Context, userID int64, balance float64) error
	DeductUserBalance(ctx context.Context, userID int64, amount float64) error
	InvalidateUserBalance(ctx context.Context, userID int64) error

	// Subscription operations
	GetSubscriptionCache(ctx context.Context, userID, groupID int64) (*SubscriptionCacheData, error)
	SetSubscriptionCache(ctx context.Context, userID, groupID int64, data *SubscriptionCacheData) error
	UpdateSubscriptionUsage(ctx context.Context, userID, groupID int64, cost float64) error
	InvalidateSubscriptionCache(ctx context.Context, userID, groupID int64) error

	// API Key rate limit operations
	GetAPIKeyRateLimit(ctx context.Context, keyID int64) (*APIKeyRateLimitCacheData, error)
	SetAPIKeyRateLimit(ctx context.Context, keyID int64, data *APIKeyRateLimitCacheData) error
	UpdateAPIKeyRateLimitUsage(ctx context.Context, keyID int64, cost float64) error
	InvalidateAPIKeyRateLimit(ctx context.Context, keyID int64) error

	// user × platform quota 缓存
	GetUserPlatformQuotaCache(ctx context.Context, userID int64, platform string) (*UserPlatformQuotaCacheEntry, bool, error)
	SetUserPlatformQuotaCache(ctx context.Context, userID int64, platform string, entry *UserPlatformQuotaCacheEntry, ttl time.Duration) error
	DeleteUserPlatformQuotaCache(ctx context.Context, userID int64, platform string) error
	// IncrUserPlatformQuotaUsageCache 在缓存命中时累加用量；缓存未命中（key 不存在）静默返回 nil。
	// markDirty=true 时将该 key 的 member 写入 Redis 脏集，供 flusher 批量回写 DB。
	IncrUserPlatformQuotaUsageCache(ctx context.Context, userID int64, platform string, cost float64, ttl time.Duration, markDirty bool) error

	// 脏集读写，供 flusher 使用。
	PopDirtyUserPlatformQuotaKeys(ctx context.Context, n int) ([]UserPlatformQuotaKey, error)
	ReaddDirtyUserPlatformQuotaKeys(ctx context.Context, keys []UserPlatformQuotaKey) error
	BatchGetUserPlatformQuotaCache(ctx context.Context, keys []UserPlatformQuotaKey) ([]*UserPlatformQuotaCacheEntry, error)
}

// ModelPricing 模型价格配置（per-token价格，与配置化模型价格目录格式一致）
type ModelPricing struct {
	InputPricePerToken                 float64  // 每token输入价格 (USD)
	InputPriceExplicit                 bool     // 是否由目录或渠道显式配置；用于区分缺失与显式 0
	InputPricePerTokenPriority         float64  // priority service tier 下每token输入价格 (USD)
	ImageInputPricePerToken            float64  // 图片输入 token 价格 (USD)，用于多模态 embedding 等图文不同价场景
	ImageInputPriceExplicit            bool     // 是否显式配置；false 且价格为 0 时回退 InputPricePerToken
	ImageCacheReadPricePerToken        float64  // 图片缓存输入价格；无独立价格时沿用缓存读取价
	OutputPricePerToken                float64  // 每token输出价格 (USD)
	OutputPriceExplicit                bool     // 是否由目录或渠道显式配置；用于区分缺失与显式 0
	OutputPricePerTokenPriority        float64  // priority service tier 下每token输出价格 (USD)
	CacheCreationPricePerToken         float64  // 缓存创建每token价格 (USD)
	CacheCreationPricePerTokenPriority float64  // priority service tier 下缓存创建每token价格 (USD)
	CacheCreationPriceExplicit         bool     // 是否由渠道/区间定价显式设定（为 true 时即使 == 0 也不回退）
	CacheReadPricePerToken             float64  // 缓存读取每token价格 (USD)
	CacheReadPricePerTokenPriority     float64  // priority service tier 下缓存读取每token价格 (USD)
	FastMultiplier                     *float64 // 渠道显式 Fast/priority 倍率；nil 时沿用模型目录行为
	FlexMultiplier                     *float64 // 渠道显式 Flex 倍率；nil 时沿用默认行为
	MaxReasoningEffortMultiplier       *float64 // max 推理等级的额度/计费倍率；nil 时沿用模型默认行为
	CacheCreation5mPrice               float64  // 5分钟缓存创建每token价格 (USD)
	CacheCreation1hPrice               float64  // 1小时缓存创建每token价格 (USD)
	SupportsCacheBreakdown             bool     // 是否支持详细的缓存分类
	LongContextInputThreshold          int      // 超过阈值后按整次会话提升输入价格
	LongContextThresholdInclusive      bool     // 达到阈值即应用（xAI）；默认保持严格大于以兼容既有模型
	LongContextInputMultiplier         float64  // 长上下文整次会话输入倍率
	LongContextOutputMultiplier        float64  // 长上下文整次会话输出倍率
	ImageOutputPricePerToken           float64  // 图片输出 token 价格 (USD)
	ImageOutputPriceExplicit           bool     // 是否由目录或渠道定价显式设定（为 true 时即使 == 0 也不回退）
	// PricePresenceKnown is true only for JSON catalog entries. It lets the
	// billing core distinguish an omitted dimension from an explicit zero
	// without changing legacy in-memory fallback entries.
	PricePresenceKnown                 bool
	CacheReadPriceExplicit             bool
	CacheCreation1hPriceExplicit       bool
	InputPriorityPriceExplicit         bool
	OutputPriorityPriceExplicit        bool
	CacheCreationPriorityPriceExplicit bool
	CacheReadPriorityPriceExplicit     bool
	LongContextPricingExplicit         bool
	OperatorOverride                   bool
	// OfficialTimePricing 标记这份价格是官方报价（价格目录 / 管理端生效价 /
	// 代码内官方兜底表），可以叠加官方峰谷倍率。渠道价、分组价是渠道侧显式定价
	// （渠道另有独立的 TimePricing 配置），必须为 false。
	OfficialTimePricing bool
	// OfficialTimeBaseIsOffPeak 标记上面这份基准价存的是官方空闲价：价格目录对
	// DeepSeek 官方分时 SKU 存的是空闲价（高峰 = 基准 ×2）；false 表示存的是高峰价
	// （代码内官方兜底表，空闲 = 基准 ×0.5）。
	OfficialTimeBaseIsOffPeak  bool
	UltrafastMultiplier        float64            // Model-owned, independent of operator Fast pricing.
	ReasoningEffortMultipliers map[string]float64 // Explicit per-effort settings precede legacy max and model defaults.
	// upstream v0.2.21–v0.2.23 新增：
	priceOverrides                tokenPriceOverrides // pricing.override_file 显式给出的 token 单价字段，不被官方价/峰谷覆盖
	UltrafastMultiplierOverride   *float64            // 渠道显式 Ultra Fast 倍率；nil 时沿用模型默认倍率
	CacheCreation12hPricePerToken *float64            // OpenAI 12h writes; nil preserves the generic price on existing operator cards.
}

func normalizeBillingServiceTier(serviceTier string) string {
	return strings.ToLower(strings.TrimSpace(serviceTier))
}

func inputPriorityPriceConfigured(pricing *ModelPricing) bool {
	return pricing != nil &&
		(pricing.InputPriorityPriceExplicit || pricing.InputPricePerTokenPriority > 0)
}

func outputPriorityPriceConfigured(pricing *ModelPricing) bool {
	return pricing != nil &&
		(pricing.OutputPriorityPriceExplicit || pricing.OutputPricePerTokenPriority > 0)
}

func cacheCreationPriorityPriceConfigured(pricing *ModelPricing) bool {
	return pricing != nil &&
		(pricing.CacheCreationPriorityPriceExplicit || pricing.CacheCreationPricePerTokenPriority > 0)
}

func cacheReadPriorityPriceConfigured(pricing *ModelPricing) bool {
	return pricing != nil &&
		(pricing.CacheReadPriorityPriceExplicit || pricing.CacheReadPricePerTokenPriority > 0)
}

func serviceTierCostMultiplier(serviceTier string) float64 {
	switch normalizeBillingServiceTier(serviceTier) {
	case "priority", "fast", OpenAIFastTierUltrafast:
		return 2.0
	case "flex":
		return 0.5
	default:
		return 1.0
	}
}

func configuredServiceTierMultiplier(serviceTier string, pricing *ModelPricing) float64 {
	if pricing != nil {
		switch normalizeBillingServiceTier(serviceTier) {
		case OpenAIFastTierUltrafast:
			if pricing.UltrafastMultiplierOverride != nil {
				return *pricing.UltrafastMultiplierOverride
			}
			if pricing.UltrafastMultiplier > 0 {
				return pricing.UltrafastMultiplier
			}
		case "priority", "fast":
			if pricing.FastMultiplier != nil {
				return *pricing.FastMultiplier
			}
		case "flex":
			if pricing.FlexMultiplier != nil {
				return *pricing.FlexMultiplier
			}
		}
	}
	return serviceTierCostMultiplier(serviceTier)
}

func pricingWithPriorityMultiplier(base *ModelPricing, multiplier float64) *ModelPricing {
	if base == nil {
		return nil
	}
	cloned := *base
	cloned.InputPricePerTokenPriority = cloned.InputPricePerToken * multiplier
	cloned.OutputPricePerTokenPriority = cloned.OutputPricePerToken * multiplier
	cloned.CacheCreationPricePerTokenPriority = cloned.CacheCreationPricePerToken * multiplier
	cloned.CacheReadPricePerTokenPriority = cloned.CacheReadPricePerToken * multiplier
	return &cloned
}

// UsageTokens 使用的token数量
type UsageTokens struct {
	InputTokens            int
	ImageInputTokens       int
	ImageCacheReadTokens   int
	OutputTokens           int
	CacheCreationTokens    int
	CacheReadTokens        int
	CacheCreation5mTokens  int
	CacheCreation1hTokens  int
	CacheCreation30mTokens int
	CacheCreation12hTokens int
	ImageOutputTokens      int
}

// CostBreakdown 费用明细
type CostBreakdown struct {
	CacheStorageCost          float64 // Independent USD storage surcharge; excludes reasoning and token tier multipliers.
	InputCost                 float64 // 文本输入费用（不含图片输入，图片输入单独记入 ImageInputCost）
	ImageInputCost            float64 // 图片输入 token 费用（如 gpt-image-2 图片编辑）
	OutputCost                float64
	ImageOutputCost           float64
	CacheCreationCost         float64
	CacheReadCost             float64
	TotalCost                 float64
	ActualCost                float64 // 应用倍率后的实际费用
	BillingMode               string  // 计费模式（"token"/"per_request"/"image"），由 CalculateCostUnified 填充
	LongContextBillingApplied bool
}

func applyCostBreakdownMultiplier(cost *CostBreakdown, multiplier float64) {
	if cost == nil || multiplier == 1 {
		return
	}
	cost.InputCost *= multiplier
	cost.ImageInputCost *= multiplier
	cost.OutputCost *= multiplier
	cost.ImageOutputCost *= multiplier
	cost.CacheCreationCost *= multiplier
	cost.CacheReadCost *= multiplier
	cost.TotalCost *= multiplier
	cost.ActualCost *= multiplier
}

// applyOfficialTimeMultiplier 叠加 DeepSeek 官方峰谷倍率。
// pricing.priceOverrides 标记的字段来自 pricing.override_file 的显式单价，是运营者最终价，
// 不参与官方峰谷（upstream v0.2.22 口径）；未被显式覆盖的字段照常叠加。
// 没有任何覆盖标记时与 applyCostBreakdownMultiplier 完全等价。
func applyOfficialTimeMultiplier(cost *CostBreakdown, pricing *ModelPricing, multiplier float64) {
	if cost == nil || multiplier == 1 {
		return
	}
	if pricing == nil || pricing.priceOverrides == (tokenPriceOverrides{}) {
		applyCostBreakdownMultiplier(cost, multiplier)
		return
	}
	// ActualCost = TotalCost × 倍率；按同一比例把增量折算进 ActualCost。
	rate := 1.0
	if cost.TotalCost != 0 {
		rate = cost.ActualCost / cost.TotalCost
	}
	delta := 0.0
	scale := func(component *float64) {
		d := *component * (multiplier - 1)
		*component += d
		delta += d
	}
	if !pricing.priceOverrides.input {
		scale(&cost.InputCost)
		scale(&cost.ImageInputCost)
	}
	if !pricing.priceOverrides.output {
		scale(&cost.OutputCost)
		scale(&cost.ImageOutputCost)
	}
	scale(&cost.CacheCreationCost)
	if !pricing.priceOverrides.cacheRead {
		scale(&cost.CacheReadCost)
	}
	cost.TotalCost += delta
	cost.ActualCost += delta * rate
}

// applyResolvedTokenTimeMultiplier 应用 resolvedTokenTimeMultiplier 的结果：渠道显式分时
// 配置对整笔费用生效；官方峰谷则尊重 override_file 的显式单价字段。
func applyResolvedTokenTimeMultiplier(
	cost *CostBreakdown,
	resolved *ResolvedPricing,
	effective *ModelPricing,
	platform, model string,
	at time.Time,
) {
	multiplier := resolvedTokenTimeMultiplier(resolved, effective, platform, model, at)
	if resolved != nil && (resolved.Source == PricingSourceChannel || resolved.Source == PricingSourceGroup) {
		applyCostBreakdownMultiplier(cost, multiplier)
		return
	}
	applyOfficialTimeMultiplier(cost, effective, multiplier)
}

func isClaudeFable51Model(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, marker := range []string{"fable-5-1", "fable-5.1", "fable5.1", "fable51"} {
		if at := strings.Index(model, marker); at >= 0 {
			after := at + len(marker)
			if after == len(model) || model[after] < '0' || model[after] > '9' {
				return true
			}
		}
	}
	return false
}

// resolvedTokenTimeMultiplier 返回 token 计费的分时倍率。
// 渠道显式分时配置优先；否则仅当生效价确实是官方报价时，才按北京时间选档
// DeepSeek 官方峰谷价。effective 是本次实际用于计算的价格，它自己带着基准档位
// （OfficialTimeBaseIsOffPeak）。
func resolvedTokenTimeMultiplier(
	resolved *ResolvedPricing,
	effective *ModelPricing,
	platform, model string,
	at time.Time,
) float64 {
	if resolved != nil && resolved.Source == PricingSourceChannel &&
		resolved.channelPricing != nil &&
		resolved.channelPricing.TimePricing != nil &&
		len(resolved.channelPricing.TimePricing.Periods) > 0 {
		return resolved.channelPricing.TimePricing.MultiplierAt(at)
	}
	// 渠道价/分组价即使没配 TimePricing 也不叠加官方峰谷：它们是显式定价。
	if resolved != nil && (resolved.Source == PricingSourceChannel || resolved.Source == PricingSourceGroup) {
		return 1
	}
	if !officialTimePricingApplies(effective) {
		return 1
	}
	return deepSeekOfficialTimeMultiplier(platform, model, at, effective.OfficialTimeBaseIsOffPeak)
}

// officialTimeMultiplierForPlatform 供无 ResolvedPricing 的旧路径使用：先确认该
// platform/model 的生效基准价确实来自官方兜底表，再返回峰谷倍率。
func (s *BillingService) officialTimeMultiplierForPlatform(platform, model string, at time.Time) float64 {
	if !usesDeepSeekOfficialTimePricing(platform, model) {
		return 1
	}
	pricing, err := s.GetModelPricingForPlatform(platform, model)
	if err != nil || !officialTimePricingApplies(pricing) {
		return 1
	}
	return deepSeekOfficialTimeMultiplier(platform, model, at, pricing.OfficialTimeBaseIsOffPeak)
}

// ErrModelPricingUnavailable indicates that none of the configured pricing
// sources can price the requested model.
var ErrModelPricingUnavailable = errors.New("pricing not found")

func validateFiniteModelPricing(model string, pricing *ModelPricing) error {
	if pricing == nil {
		return fmt.Errorf("%w for model: %s", ErrModelPricingUnavailable, model)
	}
	prices := []struct {
		name  string
		value float64
	}{
		{"input", pricing.InputPricePerToken},
		{"input_priority", pricing.InputPricePerTokenPriority},
		{"image_input", pricing.ImageInputPricePerToken},
		{"output", pricing.OutputPricePerToken},
		{"output_priority", pricing.OutputPricePerTokenPriority},
		{"cache_write", pricing.CacheCreationPricePerToken},
		{"cache_write_priority", pricing.CacheCreationPricePerTokenPriority},
		{"cache_read", pricing.CacheReadPricePerToken},
		{"cache_read_priority", pricing.CacheReadPricePerTokenPriority},
		{"image_cache_read", pricing.ImageCacheReadPricePerToken},
		{"cache_write_5m", pricing.CacheCreation5mPrice},
		{"cache_write_1h", pricing.CacheCreation1hPrice},
		{"image_output", pricing.ImageOutputPricePerToken},
		{"long_context_input_multiplier", pricing.LongContextInputMultiplier},
		{"long_context_output_multiplier", pricing.LongContextOutputMultiplier},
	}
	for _, price := range prices {
		if !isFiniteNonNegativePrice(price.value) {
			return fmt.Errorf(
				"%w: invalid %s price for model %s",
				ErrModelPricingUnavailable,
				price.name,
				model,
			)
		}
	}
	return nil
}

// validateUsedModelPricingDimensions applies presence-aware fail-closed
// validation to dimensions that are optional in the catalog but appeared in
// actual upstream usage. A float64 zero is ambiguous for legacy in-memory
// entries, so this stricter check is limited to parsed catalog entries where
// PricePresenceKnown can distinguish omission from an explicit free price.
//
// strictImage 对应 billing.strict_image_dimension：开启时图片维度与 cache 维度
// 一样 fail-closed；关闭时只打点，计费仍回退到文本价。
func validateUsedModelPricingDimensions(model string, pricing *ModelPricing, tokens UsageTokens, strictImage bool) error {
	if pricing == nil || !pricing.PricePresenceKnown {
		return nil
	}

	cacheCreationUsed := tokens.CacheCreationTokens > 0 ||
		tokens.CacheCreation5mTokens > 0 ||
		tokens.CacheCreation1hTokens > 0
	cacheCreationConfigured := pricing.CacheCreationPriceExplicit ||
		pricing.CacheCreationPricePerToken > 0
	if cacheCreationUsed && !cacheCreationConfigured {
		return fmt.Errorf(
			"%w: cache_write usage has no configured price for model %s",
			ErrModelPricingUnavailable,
			model,
		)
	}

	cacheReadConfigured := pricing.CacheReadPriceExplicit ||
		pricing.CacheReadPricePerToken > 0
	if tokens.CacheReadTokens > 0 && !cacheReadConfigured {
		return fmt.Errorf(
			"%w: cache_read usage has no configured price for model %s",
			ErrModelPricingUnavailable,
			model,
		)
	}

	// 图片维度默认不 fail-closed：缺价时 computeTokenBreakdown 会回退到文本价
	// （见 bd.ImageOutputCost / bd.InputCost 的回退分支）。文本价通常比图片
	// token 价低一个数量级，所以这种回退多半是配置遗漏而非有意免费，默认先打点
	// 观测真实发生率，strictImage 开启后收敛为拒绝。
	if tokens.ImageOutputTokens > 0 && !imageOutputPriceConfigured(pricing) {
		if strictImage {
			return fmt.Errorf(
				"%w: image_output usage has no configured price for model %s",
				ErrModelPricingUnavailable,
				model,
			)
		}
		slog.Warn("image_output_price_fallback_to_text",
			"model", model,
			"image_output_tokens", tokens.ImageOutputTokens,
			"text_output_price", pricing.OutputPricePerToken)
	}
	if tokens.ImageInputTokens > 0 && !imageInputPriceConfigured(pricing) {
		if strictImage {
			return fmt.Errorf(
				"%w: image_input usage has no configured price for model %s",
				ErrModelPricingUnavailable,
				model,
			)
		}
		slog.Warn("image_input_price_fallback_to_text",
			"model", model,
			"image_input_tokens", tokens.ImageInputTokens,
			"text_input_price", pricing.InputPricePerToken)
	}
	return nil
}

// imageOutputPriceConfigured / imageInputPriceConfigured 判定图片维度是否真的
// 配了价。与文本维度不同，这里刻意不把文本价算作"已配置"——文本价顶替图片价
// 正是要观测的那种回退。
func imageOutputPriceConfigured(pricing *ModelPricing) bool {
	return pricing != nil &&
		(pricing.ImageOutputPriceExplicit || pricing.ImageOutputPricePerToken > 0)
}

func imageInputPriceConfigured(pricing *ModelPricing) bool {
	return pricing != nil &&
		(pricing.ImageInputPriceExplicit || pricing.ImageInputPricePerToken > 0)
}

// ---- DeepSeek 官方低谷价（$/token）----
// 2026-09-10 官方公告：DeepSeek-V4.1-Flash（新名 deepseek-flash）大幅降价，
// Flash 低谷价降为 $0.15/$0.60/$0.003 per MTok（输入缓存未命中/输出/缓存命中）；
// 官方后续确认 2026-09-14 后继续提供 deepseek-v4-pro，计费方式保持不变。
// Source: https://api-docs.deepseek.com/updates/
//
//	https://api-docs.deepseek.com/quick_start/pricing
//
// 高峰价 = 2× 低谷价；高峰时段 01:00–04:00 与 06:00–10:00 UTC（仅工作日），
// 北京时间周六/周日全天低谷。时段判定见 deepSeekOfficialTimeMultiplier。
const (
	deepseekFlashOffPeakInputPrice  = 1.5e-7  // $0.15 per MTok (cache miss)
	deepseekFlashOffPeakOutputPrice = 6.0e-7  // $0.60 per MTok
	deepseekFlashOffPeakCacheRead   = 3e-9    // $0.003 per MTok (cache hit)
	deepseekProOffPeakInputPrice    = 6.6e-7  // $0.66 per MTok (cache miss)
	deepseekProOffPeakOutputPrice   = 1.98e-6 // $1.98 per MTok
	deepseekProOffPeakCacheRead     = 2.2e-8  // $0.022 per MTok (cache hit)
)

// isDeepSeekModel 判断模型名是否为 DeepSeek 模型（大小写不敏感）。
// 任意 deepseek- 前缀均视为 DeepSeek 模型；只有已知官方 V4 SKU 会获得
// 代码内兜底价格，未知型号仍按严格缺价策略处理。
func isDeepSeekModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "deepseek-")
}

func miniMaxUSDPerMillionTokens(usd float64) float64 {
	return usd / 1_000_000
}

// isDeepSeekProModel 判断模型名是否归入 deepseek-v4-pro 档（含版本化名称，
// 如 deepseek-v4-pro-0813）。
func isDeepSeekProModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "deepseek-v4-pro")
}

// BillingService 计费服务
type BillingService struct {
	cfg            *config.Config
	pricingService *PricingService
	fallbackPrices map[string]*ModelPricing // 硬编码回退价格

	// fallbackWarnSeen 记录已打过 fallback 警告日志的(已小写化)模型名,
	// 让 "[Billing] Using fallback pricing" 每个模型每进程最多打一条,
	// 避免热路径上每请求刷屏(issue #3394)。零值即可用,无需在构造函数初始化。
	fallbackWarnSeen sync.Map
}

// NewBillingService 创建计费服务实例
// strictImageDimension 读取 billing.strict_image_dimension，nil 配置视为关闭。
func (s *BillingService) strictImageDimension() bool {
	return s != nil && s.cfg != nil && s.cfg.Billing.StrictImageDimension
}

func NewBillingService(cfg *config.Config, pricingService *PricingService) *BillingService {
	s := &BillingService{
		cfg:            cfg,
		pricingService: pricingService,
		fallbackPrices: make(map[string]*ModelPricing),
	}

	// 初始化硬编码回退价格（当动态价格不可用时使用）
	s.initFallbackPricing()

	return s
}

// initFallbackPricing 初始化硬编码回退价格（当动态价格不可用时使用）
// 价格单位：USD per token（与配置化模型价格目录格式一致）
func (s *BillingService) initFallbackPricing() {
	// Claude 4.5 Opus
	s.fallbackPrices["claude-opus-4.5"] = &ModelPricing{
		InputPricePerToken:         5e-6,    // $5 per MTok
		OutputPricePerToken:        25e-6,   // $25 per MTok
		CacheCreationPricePerToken: 6.25e-6, // $6.25 per MTok
		CacheReadPricePerToken:     0.5e-6,  // $0.50 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 4 Sonnet
	s.fallbackPrices["claude-sonnet-4"] = &ModelPricing{
		InputPricePerToken:         3e-6,    // $3 per MTok
		OutputPricePerToken:        15e-6,   // $15 per MTok
		CacheCreationPricePerToken: 3.75e-6, // $3.75 per MTok
		CacheReadPricePerToken:     0.3e-6,  // $0.30 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3.5 Sonnet
	s.fallbackPrices["claude-3-5-sonnet"] = &ModelPricing{
		InputPricePerToken:         3e-6,    // $3 per MTok
		OutputPricePerToken:        15e-6,   // $15 per MTok
		CacheCreationPricePerToken: 3.75e-6, // $3.75 per MTok
		CacheReadPricePerToken:     0.3e-6,  // $0.30 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3.5 Haiku
	s.fallbackPrices["claude-3-5-haiku"] = &ModelPricing{
		InputPricePerToken:         1e-6,    // $1 per MTok
		OutputPricePerToken:        5e-6,    // $5 per MTok
		CacheCreationPricePerToken: 1.25e-6, // $1.25 per MTok
		CacheReadPricePerToken:     0.1e-6,  // $0.10 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3 Opus
	s.fallbackPrices["claude-3-opus"] = &ModelPricing{
		InputPricePerToken:         15e-6,    // $15 per MTok
		OutputPricePerToken:        75e-6,    // $75 per MTok
		CacheCreationPricePerToken: 18.75e-6, // $18.75 per MTok
		CacheReadPricePerToken:     1.5e-6,   // $1.50 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3 Haiku
	s.fallbackPrices["claude-3-haiku"] = &ModelPricing{
		InputPricePerToken:         0.25e-6, // $0.25 per MTok
		OutputPricePerToken:        1.25e-6, // $1.25 per MTok
		CacheCreationPricePerToken: 0.3e-6,  // $0.30 per MTok
		CacheReadPricePerToken:     0.03e-6, // $0.03 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 4.6 Opus (与4.5同价)
	s.fallbackPrices["claude-opus-4.6"] = s.fallbackPrices["claude-opus-4.5"]

	// Claude 4.7 Opus (暂与4.6同价，待官方定价更新)
	s.fallbackPrices["claude-opus-4.7"] = s.fallbackPrices["claude-opus-4.6"]

	// Claude 4.8 Opus / Claude Opus 5（标准 $5/$25，Fast $10/$50 per MTok）。
	// 缺少这两条时 getFallbackPricing 会掉到 claude-3-opus（$15/$75），造成 3 倍超收。
	s.fallbackPrices["claude-opus-4.8"] = pricingWithPriorityMultiplier(s.fallbackPrices["claude-opus-4.7"], 2)
	s.fallbackPrices["claude-opus-5"] = pricingWithPriorityMultiplier(s.fallbackPrices["claude-opus-4.8"], 2)

	s.fallbackPrices["claude-opus-5-5"] = &ModelPricing{
		InputPricePerToken:         4e-6,
		OutputPricePerToken:        20e-6,
		CacheCreationPricePerToken: 5e-6,
		CacheReadPricePerToken:     0.2e-6,
		CacheCreation5mPrice:       5e-6,
		CacheCreation1hPrice:       8e-6,
		SupportsCacheBreakdown:     true,
	}
	s.fallbackPrices["claude-sonnet-5-5"] = &ModelPricing{
		InputPricePerToken:         2e-6,
		OutputPricePerToken:        10e-6,
		CacheCreationPricePerToken: 2.5e-6,
		CacheReadPricePerToken:     0.1e-6,
		CacheCreation5mPrice:       2.5e-6,
		CacheCreation1hPrice:       4e-6,
		SupportsCacheBreakdown:     true,
	}
	// Opus/Sonnet 5.6 retain the corresponding 5.5 base and cache rates.
	opus56Fallback := *s.fallbackPrices["claude-opus-5-5"]
	sonnet56Fallback := *s.fallbackPrices["claude-sonnet-5-5"]
	s.fallbackPrices["claude-opus-5-6"] = &opus56Fallback
	s.fallbackPrices["claude-sonnet-5-6"] = &sonnet56Fallback
	// Claude Haiku 5.5（2026-10-07，$0.10/$0.50，prompt 超 100k tokens 整单 5x）。
	// 长文本阶梯与目录 *_above_100k_tokens 绝对价同口径，缺目录时回退也不丢阶梯。
	s.fallbackPrices["claude-haiku-5-5"] = &ModelPricing{
		InputPricePerToken:          0.1e-6,
		OutputPricePerToken:         0.5e-6,
		CacheCreationPricePerToken:  0.125e-6,
		CacheReadPricePerToken:      0.01e-6,
		CacheCreation5mPrice:        0.125e-6,
		CacheCreation1hPrice:        0.2e-6,
		SupportsCacheBreakdown:      true,
		LongContextInputThreshold:   100000,
		LongContextInputMultiplier:  5,
		LongContextOutputMultiplier: 5,
	}
	for _, model := range []string{"claude-fable-5-2", "claude-mythos-5-2"} {
		p := claude52FallbackPricing
		s.fallbackPrices[model] = &ModelPricing{
			InputPricePerToken:         p.InputCostPerToken,
			OutputPricePerToken:        p.OutputCostPerToken,
			CacheCreationPricePerToken: p.CacheCreationInputTokenCost,
			CacheCreation5mPrice:       p.CacheCreationInputTokenCost,
			CacheCreation1hPrice:       p.CacheCreationInputTokenCostAbove1hr,
			CacheReadPricePerToken:     p.CacheReadInputTokenCost,
			SupportsCacheBreakdown:     true,
		}
	}
	// Claude Fable 5.0 and 5.1 use the same input/output and cache-write prices, while
	// Fable 5.1 reduces cache reads from $1 to $0.25 per MTok.
	s.fallbackPrices["claude-fable-5"] = &ModelPricing{
		InputPricePerToken:         10e-6,
		OutputPricePerToken:        50e-6,
		CacheCreationPricePerToken: 12.5e-6,
		CacheCreation5mPrice:       12.5e-6,
		CacheCreation1hPrice:       20e-6,
		CacheReadPricePerToken:     1e-6,
		SupportsCacheBreakdown:     true,
	}
	s.fallbackPrices["claude-fable-5-1"] = &ModelPricing{
		InputPricePerToken:         10e-6,
		OutputPricePerToken:        50e-6,
		CacheCreationPricePerToken: 12.5e-6,
		CacheCreation5mPrice:       12.5e-6,
		CacheCreation1hPrice:       20e-6,
		CacheReadPricePerToken:     0.25e-6,
		SupportsCacheBreakdown:     true,
	}

	// Gemini 3.1 Pro
	s.fallbackPrices["gemini-3.1-pro"] = &ModelPricing{
		InputPricePerToken:         2e-6,   // $2 per MTok
		OutputPricePerToken:        12e-6,  // $12 per MTok
		CacheCreationPricePerToken: 2e-6,   // $2 per MTok
		CacheReadPricePerToken:     0.2e-6, // $0.20 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Gemini 3.6 Flash (Google AI pricing: $0.75 input / $3.75 output /
	// $0.075 cached input per MTok, promotional through 2026-12-31; official
	// rates double to $1.50/$7.50/$0.15 from 2027-01-01). Antigravity's
	// -high/-low/-medium/-tiered aliases are matched below so unavailable
	// remote pricing never records token-bearing requests at $0.
	s.fallbackPrices["gemini-3.6-flash"] = &ModelPricing{
		InputPricePerToken:     0.75e-6,
		OutputPricePerToken:    3.75e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}

	// Gemini 3.7 Flash (Google AI pricing: $0.75 input / $3.75 output /
	// $0.075 cached input per MTok, promotional through 2026-12-31; official
	// rates double to $1.50/$7.50/$0.15 from 2027-01-01). Antigravity's
	// -high/-low/-medium/-tiered aliases are matched below so unavailable
	// remote pricing never records token-bearing requests at $0.
	s.fallbackPrices["gemini-3.7-flash"] = &ModelPricing{
		InputPricePerToken:     0.75e-6,
		OutputPricePerToken:    3.75e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}

	// Gemini 3.8 Flash (Google AI pricing: $0.75 input / $3.75 output /
	// $0.075 cached input per MTok, promotional through 2026-12-31; official
	// rates double to $1.50/$7.50/$0.15 from 2027-01-01). Antigravity's
	// -high/-low/-medium/-tiered aliases are matched below so unavailable
	// remote pricing never records token-bearing requests at $0.
	s.fallbackPrices["gemini-3.8-flash"] = &ModelPricing{
		InputPricePerToken:     0.75e-6,
		OutputPricePerToken:    3.75e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}

	// Gemini 4 Argon (Google AI pricing: $4 input / $20 output / $0.20 cached
	// input per MTok; Priority is 1.8x). One rate covers every prompt length.
	// Antigravity's -high/-low/-medium aliases are matched below so unavailable
	// remote pricing never records token-bearing requests at $0.
	s.fallbackPrices["gemini-4-argon"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     4e-6,
		OutputPricePerToken:    20e-6,
		CacheReadPricePerToken: 0.2e-6,
		SupportsCacheBreakdown: false,
	}, 1.8)

	// Gemini 4 Carbon (Google AI pricing: $4 input / $20 output / $0.20 cached
	// input per MTok; Priority is 1.8x). One rate covers every prompt length.
	// Only implicit caching is supported (no storage fee).
	s.fallbackPrices["gemini-4-carbon"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     4e-6,
		OutputPricePerToken:    20e-6,
		CacheReadPricePerToken: 0.2e-6,
		SupportsCacheBreakdown: false,
	}, 1.8)

	// Gemini 4 Argon Cyber Permissive (Vertex AI pricing: $4 input / $20 output /
	// $0.20 cached input per MTok; Priority is 1.8x).
	s.fallbackPrices["gemini-4-argon-cyber-permissive"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     4e-6,
		OutputPricePerToken:    20e-6,
		CacheReadPricePerToken: 0.2e-6,
		SupportsCacheBreakdown: false,
	}, 1.8)

	// Gemini 4 Hydrogen (Google AI pricing: $1.50 input / $7.50 output /
	// $0.075 cached input per MTok; Priority is 1.8x). One rate covers every
	// prompt length.
	s.fallbackPrices["gemini-4-hydrogen"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     1.5e-6,
		OutputPricePerToken:    7.5e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}, 1.8)

	// OpenAI GPT-5.4（业务指定价格）
	s.fallbackPrices["gpt-5.4"] = &ModelPricing{
		InputPricePerToken:             2.5e-6,  // $2.5 per MTok
		InputPricePerTokenPriority:     5e-6,    // $5 per MTok
		OutputPricePerToken:            15e-6,   // $15 per MTok
		OutputPricePerTokenPriority:    30e-6,   // $30 per MTok
		CacheCreationPricePerToken:     2.5e-6,  // $2.5 per MTok
		CacheReadPricePerToken:         0.25e-6, // $0.25 per MTok
		CacheReadPricePerTokenPriority: 0.5e-6,  // $0.5 per MTok
		SupportsCacheBreakdown:         false,
	}
	// OpenAI GPT-5.5 官方价格；Fast 为标准价 2.5 倍。
	// Source: https://platform.openai.com/docs/pricing
	s.fallbackPrices["gpt-5.5"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:  5e-6,
		OutputPricePerToken: 30e-6,
		// 官方未列独立 cache-write 价；内部出现 cache creation token 时按输入价兜底。
		CacheCreationPricePerToken: 5e-6,
		CacheReadPricePerToken:     0.5e-6,
		SupportsCacheBreakdown:     false,
	}, 2.5)
	// GPT-5.5 Pro 当前不提供 Fast；保留标准、Flex 和长上下文 fallback 价格。
	s.fallbackPrices["gpt-5.5-pro"] = &ModelPricing{
		InputPricePerToken:  30e-6,
		OutputPricePerToken: 180e-6,
		// 官方未列独立 cached-input/cache-write 价；内部出现对应 token 时按输入价兜底。
		CacheCreationPricePerToken: 30e-6,
		CacheReadPricePerToken:     30e-6,
		SupportsCacheBreakdown:     false,
	}

	s.fallbackPrices["gpt-6-astra"] = &ModelPricing{
		InputPricePerToken:                 10e-6,
		InputPricePerTokenPriority:         20e-6,
		OutputPricePerToken:                50e-6,
		OutputPricePerTokenPriority:        100e-6,
		CacheCreationPricePerToken:         12.5e-6,
		CacheCreationPricePerTokenPriority: 25e-6,
		CacheReadPricePerToken:             1e-6,
		CacheReadPricePerTokenPriority:     2e-6,
		LongContextInputThreshold:          272_000,
		LongContextInputMultiplier:         2,
		LongContextOutputMultiplier:        1.5,
	}

	// GPT-6.1 Terra official rates, 2026-10-26.
	s.fallbackPrices["gpt-6.1-terra"] = &ModelPricing{
		InputPricePerToken:                 1e-6,
		InputPricePerTokenPriority:         2e-6,
		OutputPricePerToken:                5e-6,
		OutputPricePerTokenPriority:        10e-6,
		CacheCreationPricePerToken:         1.25e-6,
		CacheCreationPricePerTokenPriority: 2.5e-6,
		CacheReadPricePerToken:             0.05e-6,
		CacheReadPricePerTokenPriority:     0.1e-6,
		CacheCreationPriceExplicit:         true,
		LongContextInputThreshold:          272_000,
		LongContextInputMultiplier:         2,
		LongContextOutputMultiplier:        1.5,
	}
	// GPT-6 Sol/Luna official rates, 2026-09-22.
	s.fallbackPrices["gpt-6.2-astra"] = &ModelPricing{
		InputPricePerToken:                 8e-6,
		InputPricePerTokenPriority:         16e-6,
		OutputPricePerToken:                40e-6,
		OutputPricePerTokenPriority:        80e-6,
		CacheCreationPricePerToken:         10e-6,
		CacheCreationPricePerTokenPriority: 20e-6,
		CacheReadPricePerToken:             0.4e-6,
		CacheReadPricePerTokenPriority:     0.8e-6,
		CacheCreationPriceExplicit:         true,
		LongContextInputThreshold:          272_000,
		LongContextInputMultiplier:         2,
		LongContextOutputMultiplier:        1.5,
	}
	// GPT-6.3 Astra shares the static token rates of 6.2 Astra ($8/$40 per 1M).
	// Request-specific tier policies are applied to a copy after resolving the model.
	s.fallbackPrices["gpt-6.3-astra"] = s.fallbackPrices["gpt-6.2-astra"]
	s.fallbackPrices["gpt-6.1-sol"] = &ModelPricing{
		InputPricePerToken:                 2e-6,
		InputPricePerTokenPriority:         4e-6,
		OutputPricePerToken:                10e-6,
		OutputPricePerTokenPriority:        20e-6,
		CacheCreationPricePerToken:         2.5e-6,
		CacheCreationPricePerTokenPriority: 5e-6,
		CacheReadPricePerToken:             0.1e-6,
		CacheReadPricePerTokenPriority:     0.2e-6,
		CacheCreationPriceExplicit:         true,
		LongContextInputThreshold:          272_000,
		LongContextInputMultiplier:         2,
		LongContextOutputMultiplier:        1.5,
	}
	// GPT-6.2 Sol shares the static token rates of 6.1 Sol. Request-specific
	// tier policies are applied to a copy after resolving the model.
	s.fallbackPrices["gpt-6.2-sol"] = s.fallbackPrices["gpt-6.1-sol"]
	s.fallbackPrices["gpt-6-sol"] = &ModelPricing{
		InputPricePerToken:                 2e-6,
		InputPricePerTokenPriority:         4e-6,
		OutputPricePerToken:                10e-6,
		OutputPricePerTokenPriority:        20e-6,
		CacheCreationPricePerToken:         2.5e-6,
		CacheCreationPricePerTokenPriority: 5e-6,
		CacheReadPricePerToken:             0.2e-6,
		CacheReadPricePerTokenPriority:     0.4e-6,
		CacheCreationPriceExplicit:         true,
		LongContextInputThreshold:          272_000,
		LongContextInputMultiplier:         2,
		LongContextOutputMultiplier:        1.5,
	}
	s.fallbackPrices["gpt-6-luna"] = &ModelPricing{
		InputPricePerToken:                 0.1e-6,
		InputPricePerTokenPriority:         0.2e-6,
		OutputPricePerToken:                0.5e-6,
		OutputPricePerTokenPriority:        1e-6,
		CacheCreationPricePerToken:         0.125e-6,
		CacheCreationPricePerTokenPriority: 0.25e-6,
		CacheReadPricePerToken:             0.01e-6,
		CacheReadPricePerTokenPriority:     0.02e-6,
		CacheCreationPriceExplicit:         true,
		LongContextInputThreshold:          272_000,
		LongContextInputMultiplier:         2,
		LongContextOutputMultiplier:        1.5,
	}
	// OpenAI GPT-5.6 官方价格（USD/token）。缓存写入为输入价的 1.25 倍。
	s.fallbackPrices["gpt-5.6-sol"] = &ModelPricing{
		InputPricePerToken:                 5e-6,
		InputPricePerTokenPriority:         10e-6,
		OutputPricePerToken:                30e-6,
		OutputPricePerTokenPriority:        60e-6,
		CacheCreationPricePerToken:         6.25e-6,
		CacheCreationPricePerTokenPriority: 12.5e-6,
		CacheReadPricePerToken:             0.5e-6,
		CacheReadPricePerTokenPriority:     1e-6,
	}
	s.fallbackPrices["gpt-5.6-terra"] = &ModelPricing{
		InputPricePerToken:                 2e-6,
		InputPricePerTokenPriority:         4e-6,
		OutputPricePerToken:                12e-6,
		OutputPricePerTokenPriority:        24e-6,
		CacheCreationPricePerToken:         2.5e-6,
		CacheCreationPricePerTokenPriority: 5e-6,
		CacheReadPricePerToken:             0.2e-6,
		CacheReadPricePerTokenPriority:     0.4e-6,
	}
	s.fallbackPrices["gpt-5.6-luna"] = &ModelPricing{
		InputPricePerToken:                 0.2e-6,
		InputPricePerTokenPriority:         0.4e-6,
		OutputPricePerToken:                1.2e-6,
		OutputPricePerTokenPriority:        2.4e-6,
		CacheCreationPricePerToken:         0.25e-6,
		CacheCreationPricePerTokenPriority: 0.5e-6,
		CacheReadPricePerToken:             0.02e-6,
		CacheReadPricePerTokenPriority:     0.04e-6,
	}

	s.fallbackPrices["gpt-5.4-mini"] = &ModelPricing{
		InputPricePerToken:     7.5e-7,
		OutputPricePerToken:    4.5e-6,
		CacheReadPricePerToken: 7.5e-8,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["gpt-5.4-nano"] = &ModelPricing{
		InputPricePerToken:     2e-7,
		OutputPricePerToken:    1.25e-6,
		CacheReadPricePerToken: 2e-8,
		SupportsCacheBreakdown: false,
	}
	// OpenAI GPT-5.2（本地兜底）
	s.fallbackPrices["gpt-5.2"] = &ModelPricing{
		InputPricePerToken:             1.75e-6,
		InputPricePerTokenPriority:     3.5e-6,
		OutputPricePerToken:            14e-6,
		OutputPricePerTokenPriority:    28e-6,
		CacheCreationPricePerToken:     1.75e-6,
		CacheReadPricePerToken:         0.175e-6,
		CacheReadPricePerTokenPriority: 0.35e-6,
		SupportsCacheBreakdown:         false,
	}
	// Codex 族兜底统一按 GPT-5.3 Codex 价格计费
	s.fallbackPrices["gpt-5.3-codex"] = &ModelPricing{
		InputPricePerToken:             1.5e-6, // $1.5 per MTok
		InputPricePerTokenPriority:     3e-6,   // $3 per MTok
		OutputPricePerToken:            12e-6,  // $12 per MTok
		OutputPricePerTokenPriority:    24e-6,  // $24 per MTok
		CacheCreationPricePerToken:     1.5e-6, // $1.5 per MTok
		CacheReadPricePerToken:         0.15e-6,
		CacheReadPricePerTokenPriority: 0.3e-6,
		SupportsCacheBreakdown:         false,
	}

	// ============================================================
	// 国产 LLM 兜底定价（数据源：各家官方定价页/USD 口径）
	// 顺序：DeepSeek → 智谱 GLM → 月之暗面 Kimi → MiniMax
	// 覆盖逻辑见同文件 getFallbackPricing()
	// ============================================================

	// ---- DeepSeek 系列 ----
	// Source: https://api-docs.deepseek.com/quick_start/pricing
	// 官方口径（2026-09-10 公告降价后）：现行模型为 deepseek-flash（=
	// DeepSeek-V4.1-Flash，旧名 deepseek-v4-flash 兼容路由）/ deepseek-v4-pro /
	// deepseek-v4-flash-vision-exp；deepseek-chat / deepseek-reasoner 已停止服务，
	// 其余 deepseek-*（含未知型号）统一按 flash 价兜底（见 getFallbackPricing），
	// 避免计费中断。
	// 以下均为官方低谷价；高峰价 = 2× 低谷价（高峰时段 01:00–04:00
	// 与 06:00–10:00 UTC，仅工作日；北京时间周六/周日全天低谷），见 deepSeekOfficialTimeMultiplier。
	s.fallbackPrices["deepseek-v4-pro"] = &ModelPricing{
		InputPricePerToken:        deepseekProOffPeakInputPrice,
		OutputPricePerToken:       deepseekProOffPeakOutputPrice,
		CacheReadPricePerToken:    deepseekProOffPeakCacheRead,
		SupportsCacheBreakdown:    false,
		OfficialTimePricing:       true,
		OfficialTimeBaseIsOffPeak: true,
	}
	s.fallbackPrices["deepseek-v4-flash"] = &ModelPricing{
		InputPricePerToken:        deepseekFlashOffPeakInputPrice,  // $0.15 per MTok (cache miss, off-peak)
		OutputPricePerToken:       deepseekFlashOffPeakOutputPrice, // $0.60 per MTok
		CacheReadPricePerToken:    deepseekFlashOffPeakCacheRead,   // $0.003 per MTok (cache hit)
		SupportsCacheBreakdown:    false,
		OfficialTimePricing:       true,
		OfficialTimeBaseIsOffPeak: true,
	}
	s.fallbackPrices["deepseek-v4-flash-vision-exp"] = &ModelPricing{
		InputPricePerToken:        deepseekFlashOffPeakInputPrice,
		OutputPricePerToken:       deepseekFlashOffPeakOutputPrice,
		CacheReadPricePerToken:    deepseekFlashOffPeakCacheRead,
		SupportsCacheBreakdown:    false,
		OfficialTimePricing:       true,
		OfficialTimeBaseIsOffPeak: true,
	}

	// TypeSafe Jev（System One 决策模型）：输入 $0.042/M、输出免费。仅输入计费，不设缓存价。
	// Source: https://docs.typesafe.ai/models（当前版本 1.16.0 / 1.14.0 / 1.13.0）
	// 按标准列表价记账，不采用 docs 对 jev-1.16.0 的限时 50% 促销价（至 2026-12-31），
	// 与仓库其它模型采用列表价的口径一致，避免回退价随促销到期失效。
	// 任意 jev-* 版本/别名另由 getFallbackPricing 按家族匹配。
	jevPricing := &ModelPricing{
		InputPricePerToken:  0.042 / 1_000_000,
		OutputPricePerToken: 0,
	}
	for _, model := range []string{"jev-latest", "jev-1.16.0", "jev-1.14.0", "jev-1.13.0", "jev-preview"} {
		s.fallbackPrices[model] = jevPricing
	}

	// ---- 智谱 GLM（Z.AI）----
	// Source: https://docs.z.ai/guides/overview/pricing (USD per 1M tokens)
	// CacheReadPricePerToken 即「缓存命中」价；官方未公开缓存写入价，按 0 处理。
	//
	// 【合并守则】本分支统一采用 z.ai 国际版 USD 口径，与既有 Claude/GPT 对齐；
	// 不要改回「中国区 CNY ÷ 核算汇率」口径。GLM-4.5 国内价 ¥0.8/¥2 换算后约
	// $0.11/$0.28，与国际版 $0.6/$2.2 相差数倍，混用会让同一张价表自相矛盾
	// （v0.1.166 合并曾因重复键误回退到 CNY 口径，GLM 计费被下调 25~75%）。
	// GLM-5.2 与 GLM-5.1 在 z.ai 上同价。
	// GLM-5.3 / GLM-5.2 与 GLM-5.1 在 z.ai 上同价。
	// GLM-5.3-Flash 列表价 $0.15/$0.50（2026-09-09 前五折促销，此处按列表价，与其它模型口径一致）。
	// GLM-5.4 与 GLM-5.3 在 z.ai 上同价；GLM-5.3-FlashX 列表价 $0.37/$1.25/$0.075
	// （2026-12-08 核对 https://docs.z.ai/guides/overview/pricing）。
	s.fallbackPrices["glm-5.4"] = &ModelPricing{
		InputPricePerToken:     1.4e-6, // $1.40 per MTok
		OutputPricePerToken:    4.4e-6, // $4.40 per MTok
		CacheReadPricePerToken: 0.26e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5.3-flashx"] = &ModelPricing{
		InputPricePerToken:     0.37e-6,  // $0.37 per MTok
		OutputPricePerToken:    1.25e-6,  // $1.25 per MTok
		CacheReadPricePerToken: 0.075e-6, // $0.075 per MTok
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5.3-flash"] = &ModelPricing{
		InputPricePerToken:     0.15e-6, // $0.15 per MTok
		OutputPricePerToken:    0.5e-6,  // $0.50 per MTok
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5.3"] = &ModelPricing{
		InputPricePerToken:     1.4e-6, // $1.40 per MTok
		OutputPricePerToken:    4.4e-6, // $4.40 per MTok
		CacheReadPricePerToken: 0.26e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5.2"] = &ModelPricing{
		InputPricePerToken:     1.4e-6, // $1.40 per MTok
		OutputPricePerToken:    4.4e-6, // $4.40 per MTok
		CacheReadPricePerToken: 0.26e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5.1"] = &ModelPricing{
		InputPricePerToken:     1.4e-6, // $1.40 per MTok
		OutputPricePerToken:    4.4e-6, // $4.40 per MTok
		CacheReadPricePerToken: 0.26e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5"] = &ModelPricing{
		InputPricePerToken:     1e-6, // $1.00 per MTok
		OutputPricePerToken:    3.2e-6,
		CacheReadPricePerToken: 0.2e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5-turbo"] = &ModelPricing{
		InputPricePerToken:     1.2e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.24e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.7"] = &ModelPricing{
		InputPricePerToken:     0.6e-6, // $0.60 per MTok
		OutputPricePerToken:    2.2e-6,
		CacheReadPricePerToken: 0.11e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.7-flashx"] = &ModelPricing{
		InputPricePerToken:     0.07e-6, // $0.07 per MTok
		OutputPricePerToken:    0.4e-6,
		CacheReadPricePerToken: 0.01e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.6"] = &ModelPricing{
		InputPricePerToken:     0.6e-6, // $0.60 per MTok
		OutputPricePerToken:    2.2e-6,
		CacheReadPricePerToken: 0.11e-6,
		SupportsCacheBreakdown: false,
	}
	// Z.AI lists separate rates for the vision models, including free GLM-4.6V-Flash.
	s.fallbackPrices["glm-4.6v"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    0.90e-6,
		CacheReadPricePerToken: 0.05e-6,
	}
	s.fallbackPrices["glm-4.6v-flashx"] = &ModelPricing{
		InputPricePerToken:     0.04e-6,
		OutputPricePerToken:    0.40e-6,
		CacheReadPricePerToken: 0.004e-6,
	}
	s.fallbackPrices["glm-4.6v-flash"] = &ModelPricing{}
	s.fallbackPrices["glm-4.5v"] = &ModelPricing{
		InputPricePerToken:     0.60e-6,
		OutputPricePerToken:    1.80e-6,
		CacheReadPricePerToken: 0.11e-6,
	}
	s.fallbackPrices["glm-4.5"] = &ModelPricing{
		InputPricePerToken:     0.6e-6, // $0.60 per MTok
		OutputPricePerToken:    2.2e-6,
		CacheReadPricePerToken: 0.11e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5-x"] = &ModelPricing{
		InputPricePerToken:     2.2e-6, // $2.20 per MTok
		OutputPricePerToken:    8.9e-6,
		CacheReadPricePerToken: 0.45e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5-air"] = &ModelPricing{
		InputPricePerToken:     0.2e-6, // $0.20 per MTok
		OutputPricePerToken:    1.1e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5-airx"] = &ModelPricing{
		InputPricePerToken:     1.1e-6,
		OutputPricePerToken:    4.5e-6,
		CacheReadPricePerToken: 0.22e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4-32b-0414-128k"] = &ModelPricing{
		InputPricePerToken:     0.1e-6, // $0.10 per MTok
		OutputPricePerToken:    0.1e-6,
		SupportsCacheBreakdown: false,
	}
	// GLM-4.5-Flash / GLM-4.7-Flash 在 z.ai 上为 Free，保留 zero-cost entry 防止未知 alias 误计费。
	s.fallbackPrices["glm-4.5-flash"] = &ModelPricing{
		InputPricePerToken:     0,
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.7-flash"] = &ModelPricing{
		InputPricePerToken:     0,
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}

	// ---- 月之暗面 Kimi（K 系列）----
	// Source: https://platform.moonshot.cn/docs/pricing/overview (元/百万 tokens 口径)
	//       交叉验证：https://www.tmtpost.com/7961404.html (USD 口径)
	// Moonshot V1 (¥2/¥5/¥10 多 tier) 公开页未直接标注 USD 价，本分支不覆盖，避免误计价。
	// K2-0905 / K2-0711 官方页面未保留定价，不覆盖。
	// K3-series USD API rates, also used as proxy billing for the Coding Plan IDs.
	// https://platform.kimi.ai/docs/pricing/chat
	s.fallbackPrices["kimi-k3.1-pro"] = &ModelPricing{
		InputPricePerToken:         2e-6,
		OutputPricePerToken:        10e-6,
		CacheReadPricePerToken:     0.20e-6,
		CacheCreationPricePerToken: 2e-6,
		CacheCreation5mPrice:       2e-6,
		CacheCreation1hPrice:       4e-6,
		SupportsCacheBreakdown:     true,
	}
	s.fallbackPrices["kimi-k3.1-pro-highspeed"] = &ModelPricing{
		InputPricePerToken:         4e-6,
		OutputPricePerToken:        20e-6,
		CacheReadPricePerToken:     0.20e-6,
		CacheCreationPricePerToken: 4e-6,
		CacheCreation5mPrice:       4e-6,
		CacheCreation1hPrice:       8e-6,
		SupportsCacheBreakdown:     true,
	}
	s.fallbackPrices["kimi-k3"] = &ModelPricing{
		InputPricePerToken:         3e-6,
		OutputPricePerToken:        15e-6,
		CacheReadPricePerToken:     0.30e-6,
		CacheCreationPricePerToken: 3e-6,
		CacheCreation5mPrice:       3e-6,
		CacheCreation1hPrice:       6e-6,
		SupportsCacheBreakdown:     true,
	}
	// K2.7 Code is still available to existing API Platform users.
	s.fallbackPrices["kimi-k2.7-code"] = &ModelPricing{
		InputPricePerToken:     0.95e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.19e-6,
	}
	s.fallbackPrices["kimi-k2.7-code-highspeed"] = &ModelPricing{
		InputPricePerToken:     1.90e-6,
		OutputPricePerToken:    8e-6,
		CacheReadPricePerToken: 0.38e-6,
	}
	s.fallbackPrices["kimi-k2.6"] = &ModelPricing{
		InputPricePerToken:     0.95e-6, // $0.95 per MTok (cache miss)
		OutputPricePerToken:    4e-6,    // $4.00 per MTok
		CacheReadPricePerToken: 0.16e-6, // $0.16 per MTok (cache hit)
		SupportsCacheBreakdown: false,
	}
	// kimi-for-coding has no public API rate; keep the existing proxy price.
	s.fallbackPrices["kimi-for-coding"] = &ModelPricing{
		InputPricePerToken:         0.95e-6,
		OutputPricePerToken:        4e-6,
		CacheCreationPricePerToken: 0.95e-6,
		CacheReadPricePerToken:     0.16e-6,
		SupportsCacheBreakdown:     false,
	}
	s.fallbackPrices["kimi-k2.5"] = &ModelPricing{
		InputPricePerToken:     0.60e-6, // $0.60 per MTok
		OutputPricePerToken:    3e-6,    // $3.00 per MTok
		CacheReadPricePerToken: 0.098e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["kimi-k2-thinking"] = &ModelPricing{
		InputPricePerToken:     0.56e-6, // ¥4/百万 ≈ $0.56
		OutputPricePerToken:    2.24e-6, // ¥16/百万
		CacheReadPricePerToken: 0.14e-6, // ¥1/百万
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["kimi-k2"] = &ModelPricing{
		InputPricePerToken:     0.56e-6, // ¥4/百万
		OutputPricePerToken:    2.24e-6, // ¥16/百万
		CacheReadPricePerToken: 0.14e-6, // ¥1/百万
		SupportsCacheBreakdown: false,
	}

	// ---- MiniMax M 系列 ----
	// Source: https://platform.minimax.io/docs/guides/pricing-paygo
	s.fallbackPrices["minimax-m4"] = &ModelPricing{
		InputPricePerToken:     0.80e-6,
		OutputPricePerToken:    3.10e-6,
		CacheReadPricePerToken: 0.05e-6,
	}

	// MiniMax's standard API endpoint rates; US Hosting has a separate price list.
	s.fallbackPrices["minimax-m4-highspeed"] = &ModelPricing{
		InputPricePerToken:     1.60e-6,
		OutputPricePerToken:    6.20e-6,
		CacheReadPricePerToken: 0.10e-6,
	}

	// 注意：MiniMax M3 在 >512K context 时价格翻倍，本兜底采用 ≤512K 标准 tier（保守口径，对用户有利）。
	// 如需支持长上下文 multiplier，可后续参考 GPT-5.4 模式扩展 LongContextXxx 字段。
	s.fallbackPrices["minimax-m3"] = &ModelPricing{
		InputPricePerToken:     0.60e-6, // $0.60 per MTok (≤512K standard tier, 含 50% 永久折扣前原价 $1.20)
		OutputPricePerToken:    2.40e-6,
		CacheReadPricePerToken: 0.12e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2.7"] = &ModelPricing{
		InputPricePerToken:         miniMaxUSDPerMillionTokens(0.30),
		OutputPricePerToken:        miniMaxUSDPerMillionTokens(1.20),
		CacheCreationPricePerToken: miniMaxUSDPerMillionTokens(0.375),
		CacheReadPricePerToken:     miniMaxUSDPerMillionTokens(0.06),
		SupportsCacheBreakdown:     false,
	}
	s.fallbackPrices["minimax-m2.7-highspeed"] = &ModelPricing{
		InputPricePerToken:         miniMaxUSDPerMillionTokens(0.30),
		OutputPricePerToken:        miniMaxUSDPerMillionTokens(2.40),
		CacheCreationPricePerToken: miniMaxUSDPerMillionTokens(0.375),
		CacheReadPricePerToken:     miniMaxUSDPerMillionTokens(0.06),
		SupportsCacheBreakdown:     false,
	}
	s.fallbackPrices["minimax-m2.5"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2.1"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}

	// ---- 硅基流动 Qwen3-Embedding 系列（纯文本向量化）----
	// /v1/embeddings 只按输入计费，无 output，OutputPricePerToken 置 0。
	// 国际站 USD 官方价（https://www.siliconflow.com/models/qwen3-embedding-8b 及同站
	// 4B / 0.6B 模型页，2026-09-23 读取）：8B $0.04/MTok、4B $0.02/MTok、0.6B $0.01/MTok，
	// ×1e-6 换算为 USD per token。
	// 国内站 CNY 参考价（https://www.siliconflow.cn/pricing）：8B ¥0.28/MTok、
	// 4B ¥0.14/MTok、0.6B ¥0.07/MTok，输出 ¥0。
	s.fallbackPrices["qwen3-embedding-8b"] = &ModelPricing{
		InputPricePerToken:     0.04e-6, // $0.04/MTok
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["qwen3-embedding-4b"] = &ModelPricing{
		InputPricePerToken:     0.02e-6, // $0.02/MTok
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["qwen3-embedding-0.6b"] = &ModelPricing{
		InputPricePerToken:     0.01e-6, // $0.01/MTok
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}

	// ---- 硅基流动 Qwen3-Reranker 系列（文本重排序）----
	// /v1/rerank 仅按输入计费，无 output，OutputPricePerToken 置 0。
	// 国际站 USD 官方价（https://www.siliconflow.com/models?q=Reranker，2026-09-25 读取）：
	// 8B $0.04/MTok、0.6B $0.01/MTok；4B 国际站未上架，取国内站 ¥0.14/MTok 按家族
	// 隐含汇率（¥7≈$1，与 8B / 0.6B 两档一致）折算 $0.02/MTok，×1e-6 换算为 USD per token。
	// 国内站 CNY 参考价（https://www.siliconflow.cn/models?q=reranker）：
	// 8B ¥0.28/MTok、4B ¥0.14/MTok、0.6B ¥0.07/MTok，输出 ¥0。
	s.fallbackPrices["qwen3-reranker-8b"] = &ModelPricing{
		InputPricePerToken:     0.04e-6, // $0.04/MTok
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["qwen3-reranker-4b"] = &ModelPricing{
		InputPricePerToken:     0.02e-6, // $0.02/MTok（国内站 ¥0.14 折算）
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["qwen3-reranker-0.6b"] = &ModelPricing{
		InputPricePerToken:     0.01e-6, // $0.01/MTok
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}

	// ---- 火山方舟 豆包 Embedding（多模态向量化）----
	// doubao-embedding-vision 图文向量化：上游 usage 回传 prompt_tokens_details.{text_tokens,image_tokens}，
	// 按量付费官方价 文本 ¥0.7/MTok、图片 ¥1.8/MTok；汇率口径 ÷7.14（与本表其他国产模型一致，¥1≈$0.14）。
	// embedding 无 output，OutputPricePerToken 置 0。
	s.fallbackPrices["doubao-embedding-vision"] = &ModelPricing{
		InputPricePerToken:      0.098e-6, // ¥0.7/MTok ≈ $0.098（文本输入）
		ImageInputPricePerToken: 0.252e-6, // ¥1.8/MTok ≈ $0.252（图片输入）
		OutputPricePerToken:     0,
		SupportsCacheBreakdown:  false,
	}

	// ---- Ollama Cloud 托管模型（ollama 独占，别家无同名条目）----
	// Source: https://ollama.com/pricing（官方定价页，2026-09-12 检索）。
	// 与别家同名的 ollama 模型（glm-5.3 / kimi-k3 / minimax-m3 / deepseek-v4-pro
	// 等）复用上方既有同名条目，不在此重复。键名用 /v1/models 的 API id 形态；
	// 家族匹配规则见 getFallbackPricing 的 Ollama 分支。Ollama 无 priority tier
	// 公布价，*Priority 字段一律不填；未列出的 ollama 模型名保持 nil（白名单
	// 语义，getFallbackPricing 末尾 return nil），显式拒绝而非误配。
	// gpt-oss 两档（120b / 20b）价差约 4 倍，匹配必须按完整 tag 前缀分开，
	// 禁止裸 "gpt-oss" 前缀（见 getFallbackPricing）。
	// Clef / Clef-2（System One 决策模型）：输入 $0.24/M、输出免费（定价页输出标 "-"）。
	// Source: https://ollama.com/pricing
	// 无已公布缓存输入价，System One 只回报 input/output token，故仅输入计费、
	// 不设 CacheReadPricePerToken（与 Jev 一致，不臆造缓存价）。
	clefPricing := &ModelPricing{
		InputPricePerToken:  0.24 / 1_000_000,
		OutputPricePerToken: 0,
	}
	s.fallbackPrices["clef"] = clefPricing
	s.fallbackPrices["clef-2"] = clefPricing
	s.fallbackPrices["gpt-oss:120b"] = &ModelPricing{
		InputPricePerToken:     0.15e-6,  // $0.15 per MTok
		OutputPricePerToken:    0.60e-6,  // $0.60 per MTok
		CacheReadPricePerToken: 0.014e-6, // $0.014 per MTok (cache hit)
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["gpt-oss:20b"] = &ModelPricing{
		InputPricePerToken:     0.07e-6,  // $0.07 per MTok
		OutputPricePerToken:    0.30e-6,  // $0.30 per MTok
		CacheReadPricePerToken: 0.035e-6, // $0.035 per MTok (cache hit)
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["gemma4:31b"] = &ModelPricing{
		InputPricePerToken:     0.14e-6, // $0.14 per MTok
		OutputPricePerToken:    0.40e-6, // $0.40 per MTok
		CacheReadPricePerToken: 0.05e-6, // $0.05 per MTok (cache hit)
		SupportsCacheBreakdown: false,
	}
	// mistral-large-3 / qwen3.5 / nemotron-3-nano 官方未公布 cached-input 档
	// （定价页标注 "-"，非 0）。CacheReadPricePerToken 为 0 的语义是把缓存输入
	// 按免费计（computeTokenBreakdown 直接乘该字段），为不低估成本，保守取输入价。
	s.fallbackPrices["mistral-large-3:675b"] = &ModelPricing{
		InputPricePerToken:     0.50e-6, // $0.50 per MTok
		OutputPricePerToken:    1.50e-6, // $1.50 per MTok
		CacheReadPricePerToken: 0.50e-6, // cached-input 未公布，保守按输入价
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["qwen3.5:397b"] = &ModelPricing{
		InputPricePerToken:     0.60e-6, // $0.60 per MTok
		OutputPricePerToken:    3.60e-6, // $3.60 per MTok
		CacheReadPricePerToken: 0.60e-6, // cached-input 未公布，保守按输入价
		SupportsCacheBreakdown: false,
	}
	// nemotron 三款价差约 12 倍（输出 $0.24 vs $3.00 per MTok），逐款精确匹配，
	// 禁止裸 "nemotron" 兜底前缀（见 getFallbackPricing）。
	s.fallbackPrices["nemotron-3-super"] = &ModelPricing{
		InputPricePerToken:     0.015e-6, // $0.015 per MTok
		OutputPricePerToken:    0.60e-6,  // $0.60 per MTok
		CacheReadPricePerToken: 0.015e-6, // $0.015 per MTok (cache hit)
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["nemotron-3-nano:30b"] = &ModelPricing{
		InputPricePerToken:     0.06e-6, // $0.06 per MTok
		OutputPricePerToken:    0.24e-6, // $0.24 per MTok
		CacheReadPricePerToken: 0.06e-6, // cached-input 未公布，保守按输入价
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["nemotron-3-ultra"] = &ModelPricing{
		InputPricePerToken:     0.10e-6, // $0.10 per MTok
		OutputPricePerToken:    3.00e-6, // $3.00 per MTok
		CacheReadPricePerToken: 0.10e-6, // $0.10 per MTok (cache hit)
		SupportsCacheBreakdown: false,
	}

	// xAI Grok 4.5: $2 input / $0.30 cached input / $6 output below 200k;
	// long-context rates are $4 / $0.60 / $12 (>=200k prompt tokens).
	s.fallbackPrices["grok-4.5"] = &ModelPricing{
		InputPricePerToken:            2e-6,
		OutputPricePerToken:           6e-6,
		CacheReadPricePerToken:        0.3e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// xAI Grok 4.6: $2 input / $0.50 cached input / $6 output below 200k;
	// long-context rates are $4 / $1 / $12 (>=200k prompt tokens).
	s.fallbackPrices["grok-4.6"] = &ModelPricing{
		InputPricePerToken:            2e-6,
		OutputPricePerToken:           6e-6,
		CacheReadPricePerToken:        0.5e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// xAI Grok 4.7: $2 input / $0.50 cached input / $6 output below 200k;
	// long-context rates are $4 / $1 / $12 (>=200k prompt tokens).
	s.fallbackPrices["grok-4.7"] = &ModelPricing{
		InputPricePerToken:            2e-6,
		OutputPricePerToken:           6e-6,
		CacheReadPricePerToken:        0.5e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// xAI Grok 4.7 Fast (Cursor and Grok Build only): the same model on faster
	// infrastructure at $4 input / $1 cached input / $12 output below 200k;
	// long-context rates are $6 / $1.50 / $18 (1.5x of the Fast base card).
	s.fallbackPrices["grok-4.7-fast"] = &ModelPricing{
		InputPricePerToken:            4e-6,
		OutputPricePerToken:           12e-6,
		CacheReadPricePerToken:        1e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    1.5,
		LongContextOutputMultiplier:   1.5,
	}

	// xAI Grok 4.3: $1.25 input / $0.20 cached / $2.50 output below 200k;
	// long-context rates are $2.50 / $0.40 / $5.
	s.fallbackPrices["grok-4.3"] = &ModelPricing{
		InputPricePerToken:            1.25e-6,
		OutputPricePerToken:           2.5e-6,
		CacheReadPricePerToken:        0.2e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}
	// Grok 4.20 variants share the official $1.25 / $0.20 / $2.50 card
	// (and $2.50 / $0.40 / $5 long-context rates) with Grok 4.3.
	s.fallbackPrices["grok-4.20"] = &ModelPricing{
		InputPricePerToken:            1.25e-6,
		OutputPricePerToken:           2.5e-6,
		CacheReadPricePerToken:        0.2e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// Keep legacy Grok 3 Mini requests on their own historical xAI price card;
	// otherwise the generic Grok fallback bills them as Grok 4.5.
	s.fallbackPrices["grok-3-mini"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    0.50e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["grok-3-mini-fast"] = &ModelPricing{
		InputPricePerToken:     0.60e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.15e-6,
		SupportsCacheBreakdown: false,
	}
	// xAI Grok Build 0.1 (official docs: $1 input / $0.20 cached input /
	// $2 output per MTok). Composer is available only through Grok Build and
	// has no standalone public API rate card, so its aliases use this coding
	// model rate instead of silently billing at zero.
	s.fallbackPrices["grok-build-0.1"] = &ModelPricing{
		InputPricePerToken:            1e-6,
		OutputPricePerToken:           2e-6,
		CacheReadPricePerToken:        0.2e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}
}

// GetFallbackPricing 公开访问硬编码回退价（getFallbackPricing 的 public wrapper）。
// 用于模型广场等展示场景，在配置化 pricing catalog 命中失败时对齐真实计费口径。
//
// 注意：返回值中 DeepSeek 系列的单价是官方高峰 CNY 报价通过固定内部核算汇率换算得到的
// USD 数字（见 initFallbackPricing 中 deepSeekCNYPerMillionTokens）；空闲价为高峰一半。
// GLM 采用 z.ai 国际版 USD 报价，Kimi/MiniMax 采用官方 USD 报价。调用方应以「参考单价」
// 而非精确市场价处理。若模型没有硬编码 fallback，返回 nil。
func (s *BillingService) GetFallbackPricing(model string) *ModelPricing {
	return s.getFallbackPricing(model)
}

// matchesExactModelAlias only accepts the canonical model ID and the
// explicitly supported Google-style "models/" spelling. In particular, it
// must not use HasSuffix: a future or third-party provider namespace is a
// distinct SKU and must never inherit a hard-coded free price.
func matchesExactModelAlias(model, canonical string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	canonical = strings.ToLower(strings.TrimSpace(canonical))
	return model == canonical || model == "models/"+canonical
}

// matchesModelFamily 判断 model 属于 family 这一档，且不是它的更高版本。
//
// 与裸 strings.Contains 的差别是两个边界检查：
//   - family 前面不能紧邻字母或数字，避免无关 ID 误命中；
//   - family 后面不能紧跟版本延续字符（数字、".数字"、"-数字"）。
//
// 第二条是关键。glm-5.2 上线时曾被 strings.Contains(model, "glm-5") 套上低一档的
// glm-5 价，少收约 29% 且没有任何告警——宽匹配会把每一个未登记的同族新 SKU 静默
// 降档计价。加上边界后，未知的 glm-5.3 / kimi-k2-0905 一类会落空并返回
// ErrModelPricingUnavailable，暴露出来总比按错价扣费好。
//
// 后缀是词而非数字时仍然命中（glm-5-turbo 属于 glm-5 档），这类变体在本表里都有
// 各自更靠前的分支，靠"最具体优先"的排列顺序兜住。
func matchesModelFamily(model, family string) bool {
	for idx := 0; idx+len(family) <= len(model); idx++ {
		if model[idx:idx+len(family)] != family {
			continue
		}
		if idx > 0 && isModelIDWordByte(model[idx-1]) {
			continue
		}
		if modelVersionContinues(model[idx+len(family):]) {
			continue
		}
		return true
	}
	return false
}

func isModelIDWordByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// modelVersionContinues 判断紧跟 family 之后的内容是否在延续版本号，
// 即 "5" → "5.2" / "5-1" / "52" 这三种写法。
func modelVersionContinues(rest string) bool {
	if rest == "" {
		return false
	}
	if rest[0] >= '0' && rest[0] <= '9' {
		return true
	}
	return (rest[0] == '.' || rest[0] == '-') && len(rest) > 1 && rest[1] >= '0' && rest[1] <= '9'
}

// getFallbackPricingStrict 只查兜底表里这个模型自己的条目。
//
// 它对应 getFallbackPricing 的前两步——精确命中与 GLM 的 SKU 归一化——之后的分支
// 全是关键字猜测：含 opus/sonnet/haiku 的按系列套价，剩下任何含 claude 的一律套
// claude-sonnet-4。兜底表里逐个 SKU 写死的价格是开发者的真实决定，算一个来源；
// 关键字分支猜出来的不算。
func (s *BillingService) getFallbackPricingStrict(model string) *ModelPricing {
	modelLower := strings.ToLower(strings.TrimSpace(model))
	if pricing := s.fallbackPrices[modelLower]; pricing != nil {
		return pricing
	}
	strictAliasModel := modelLower
	// Apply only the same-SKU spellings admitted by the strict catalog lookup.
	// This keeps explicit namespaces such as openai/gpt-5.4 and models/gemini-*
	// working when the dynamic catalog is unavailable, without accepting an
	// arbitrary provider/model suffix.
	if _, ok := explicitPricingAliasTarget(modelLower); ok {
		if normalized := normalizeModelNameForPricing(modelLower); normalized != modelLower {
			strictAliasModel = normalized
			if pricing := s.fallbackPrices[normalized]; pricing != nil {
				return pricing
			}
		}
	}
	// Vendor-documented spellings of an exactly priced SKU (Kimi Code bare IDs,
	// versioned Jev IDs, Ollama Cloud "-cloud" tags). See the alias table.
	if canonical := strictFallbackPricingAlias(modelLower); canonical != "" {
		if pricing := s.fallbackPrices[canonical]; pricing != nil {
			return pricing
		}
	}
	if normalized := normalizeGLMBillingModelStrict(strictAliasModel); normalized != "" {
		return s.fallbackPrices[normalized]
	}
	// 硅基流动的 Qwen3-Embedding / Qwen3-Reranker 以 "Qwen/<SKU>" 命名（upstream v0.2.22 的
	// 兜底价）。严格口径下只认这六个已知 SKU 自己的条目：命名空间必须恰为 qwen/，SKU 必须
	// 精确命中；其它 qwen/ 模型与未知档位（如 qwen3-embedding-2b）仍然无价。
	if sku, ok := strings.CutPrefix(modelLower, "qwen/"); ok {
		switch strings.Replace(sku, "-0-6b", "-0.6b", 1) {
		case "qwen3-embedding-8b", "qwen3-embedding-4b", "qwen3-embedding-0.6b",
			"qwen3-reranker-8b", "qwen3-reranker-4b", "qwen3-reranker-0.6b":
			return s.fallbackPrices[strings.Replace(sku, "-0-6b", "-0.6b", 1)]
		}
	}
	return nil
}

var glmBillingCanonicalIDs = buildGLMBillingCanonicalIDs()

func buildGLMBillingCanonicalIDs() []string {
	caps, ok := GetProviderGatewayCapabilities(PlatformZhipu)
	if !ok {
		return nil
	}
	supported := caps.SupportedModelIDs
	ids := make([]string, 0, len(supported))
	for _, id := range supported {
		if trimmed := strings.ToLower(strings.TrimSpace(id)); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		if len(ids[i]) != len(ids[j]) {
			return len(ids[i]) > len(ids[j])
		}
		return ids[i] < ids[j]
	})
	return ids
}

func normalizeGLMBillingModel(model string) string {
	normalized := strings.ToLower(NormalizeGLMModel(model))
	for _, canonical := range glmBillingCanonicalIDs {
		if normalized == canonical || strings.HasPrefix(normalized, canonical+"-") {
			return canonical
		}
	}
	return ""
}

func normalizeGLMBillingModelStrict(model string) string {
	normalized := strings.ToLower(strings.TrimSpace(model))
	for _, canonical := range glmBillingCanonicalIDs {
		if normalized == canonical {
			return canonical
		}
		if suffix, ok := strings.CutPrefix(normalized, canonical+"-"); ok && isGLMReleaseSnapshotSuffix(suffix) {
			return canonical
		}
	}
	return ""
}

func isGLMReleaseSnapshotSuffix(suffix string) bool {
	switch len(suffix) {
	case 4, 6, 8:
	default:
		return false
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// getFallbackPricing 根据模型系列获取回退价格
func (s *BillingService) getFallbackPricing(model string) *ModelPricing {
	// Antigravity Claude thinking tiers are behavior aliases, not separate
	// pricing SKUs. Normalize them before exact/family fallback matching so a
	// 5.5 tier cannot fall through to the older Opus 5/Sonnet 4.5 cards.
	modelLower := normalizeAntigravityClaudeTierAlias(strings.ToLower(model))
	if isGPTImage26Model(modelLower) {
		p := openAIGPTImage25FallbackPricing
		return &ModelPricing{
			InputPricePerToken: p.InputCostPerToken, CacheReadPricePerToken: p.CacheReadInputTokenCost,
			ImageInputPricePerToken: p.InputCostPerImageToken, ImageCacheReadPricePerToken: p.CacheReadInputImageTokenCost,
			ImageOutputPricePerToken: p.OutputCostPerImageToken,
		}
	}
	if pricing := s.fallbackPrices[modelLower]; pricing != nil {
		return pricing
	}
	if normalized := normalizeGLMBillingModel(modelLower); normalized != "" {
		return s.fallbackPrices[normalized]
	}
	// TypeSafe Jev：jev-latest、带版本 jev-* 与 jev-preview 别名统一按输入 $0.042/M。
	// Source: https://docs.typesafe.ai/models
	if strings.HasPrefix(modelLower, "jev-") {
		return s.fallbackPrices["jev-latest"]
	}

	// 按模型系列匹配
	if claude.IsFable52(modelLower) {
		return s.fallbackPrices["claude-fable-5-2"]
	}
	if claude.IsMythos52(modelLower) {
		return s.fallbackPrices["claude-mythos-5-2"]
	}
	if isClaudeFable51Model(modelLower) {
		return s.fallbackPrices["claude-fable-5-1"]
	}
	if strings.Contains(modelLower, "fable-5") || strings.Contains(modelLower, "fable5") {
		return s.fallbackPrices["claude-fable-5"]
	}
	claudeModel := normalizeAntigravityClaudeTierAlias(lastSegment(modelLower))
	if id := claude.Claude56ModelID(claudeModel); id != "" {
		return s.fallbackPrices[id]
	}
	if claude.IsOpus55(claudeModel) {
		return s.fallbackPrices["claude-opus-5-5"]
	}
	if claude.IsSonnet55(claudeModel) {
		return s.fallbackPrices["claude-sonnet-5-5"]
	}
	if claude.IsHaiku55(modelLower) {
		return s.fallbackPrices["claude-haiku-5-5"]
	}
	if strings.Contains(modelLower, "opus") {
		// "opus-5" 必须先判：不能用裸 "5" 匹配，否则 claude-opus-4-5 会被误判。
		if strings.Contains(modelLower, "opus-5") || strings.Contains(modelLower, "opus5") {
			return s.fallbackPrices["claude-opus-5"]
		}
		if strings.Contains(modelLower, "4.8") || strings.Contains(modelLower, "4-8") {
			return s.fallbackPrices["claude-opus-4.8"]
		}
		if strings.Contains(modelLower, "4.7") || strings.Contains(modelLower, "4-7") {
			return s.fallbackPrices["claude-opus-4.7"]
		}
		if strings.Contains(modelLower, "4.6") || strings.Contains(modelLower, "4-6") {
			return s.fallbackPrices["claude-opus-4.6"]
		}
		if strings.Contains(modelLower, "4.5") || strings.Contains(modelLower, "4-5") {
			return s.fallbackPrices["claude-opus-4.5"]
		}
		return s.fallbackPrices["claude-3-opus"]
	}
	if strings.Contains(modelLower, "sonnet") {
		if strings.Contains(modelLower, "4") && !strings.Contains(modelLower, "3") {
			return s.fallbackPrices["claude-sonnet-4"]
		}
		return s.fallbackPrices["claude-3-5-sonnet"]
	}
	if strings.Contains(modelLower, "haiku") {
		if strings.Contains(modelLower, "3-5") || strings.Contains(modelLower, "3.5") {
			return s.fallbackPrices["claude-3-5-haiku"]
		}
		return s.fallbackPrices["claude-3-haiku"]
	}
	// Claude 未知型号统一回退到 Sonnet，避免计费中断。
	if strings.Contains(modelLower, "claude") {
		return s.fallbackPrices["claude-sonnet-4"]
	}
	if strings.Contains(modelLower, "gemini-3.1-pro") || strings.Contains(modelLower, "gemini-3-1-pro") {
		return s.fallbackPrices["gemini-3.1-pro"]
	}
	if strings.Contains(modelLower, "gemini-3.6-flash") || strings.Contains(modelLower, "gemini-3-6-flash") {
		return s.fallbackPrices["gemini-3.6-flash"]
	}
	if strings.Contains(modelLower, "gemini-3.7-flash") || strings.Contains(modelLower, "gemini-3-7-flash") {
		return s.fallbackPrices["gemini-3.7-flash"]
	}
	if strings.Contains(modelLower, "gemini-3.8-flash") || strings.Contains(modelLower, "gemini-3-8-flash") {
		return s.fallbackPrices["gemini-3.8-flash"]
	}
	if normalized := normalizeGeminiThinkingTierAlias(modelLower); normalized != modelLower {
		if pricing := s.fallbackPrices[normalized]; pricing != nil {
			return pricing
		}
	}
	if normalizeGeminiThinkingTierAlias(lastSegment(strings.TrimSpace(modelLower))) == "gemini-4-carbon" {
		return s.fallbackPrices["gemini-4-carbon"]
	}
	// Cyber 变体按独立条目匹配，须先于 "gemini-4-argon" 判断。
	if strings.Contains(modelLower, "gemini-4-argon-cyber") {
		return s.fallbackPrices["gemini-4-argon-cyber-permissive"]
	}
	if strings.Contains(modelLower, "gemini-4-argon") {
		return s.fallbackPrices["gemini-4-argon"]
	}
	if strings.Contains(modelLower, "gemini-4-hydrogen") {
		return s.fallbackPrices["gemini-4-hydrogen"]
	}

	// DeepSeek 系列：官方型号（v4-flash / v4-pro / v4-flash-vision-exp）按各自价卡
	// 计价，其余 deepseek-*（含已停服的 deepseek-chat / deepseek-reasoner 与未知
	// 型号，如 deepseek-flash 新名）统一按 flash 价兜底，避免计费中断。
	// "deepseek-v4-flash-vision-exp" 含 "deepseek-v4-flash" 子串，显式分支置于 flash 之前，语义清晰。
	if strings.Contains(modelLower, "deepseek-v4-flash-vision-exp") {
		return s.fallbackPrices["deepseek-v4-flash-vision-exp"]
	}
	if strings.Contains(modelLower, "deepseek-v4-flash") {
		return s.fallbackPrices["deepseek-v4-flash"]
	}
	if strings.Contains(modelLower, "deepseek-v4-pro") {
		return s.fallbackPrices["deepseek-v4-pro"]
	}
	if strings.HasPrefix(modelLower, "deepseek-") {
		return s.fallbackPrices["deepseek-v4-flash"]
	}
	// ---- 国产 LLM 兜底匹配 ----
	// 匹配策略：长 key 优先（具体模型 → 系列 / 厂商），未知型号不回退以避免误计价。
	// 与 DeepSeek 一样采用"白名单"语义：未在本表命中的国产模型 alias 一律不返回兜底价。

	// 智谱 GLM（z.ai 公开 SKU：glm-5.4 / glm-5.3-flashx / glm-5.3 / glm-5.3-flash / glm-5.2 / glm-5.1 / glm-5 / glm-5-turbo / glm-4.7 / glm-4.6 / glm-4.5 等）
	// 匹配顺序：先判别最高 tier，再依次降级。
	// 注意：glm-5.2 / glm-5.1 必须排在 glm-5 之前——"glm-5.2" 含子串 "glm-5"，
	// 顺序颠倒会让它误命中低一档的 glm-5 价（$1.0/$3.2 而非 $1.4/$4.4）。
	//
	// 同时接受短横线写法：Windsurf 的官方模型表用 glm-5-1 而不是 glm-5.1
	// （见 windsurfOfficialModelIDs），只认点号会让它掉到 glm-5 档、同样少收 29%。
	// Kimi / MiniMax 的分支早就两种写法都写了，这里是补齐 GLM 漏掉的那一半。
	// 带小数点的型号必须排在裸 "glm-5" 之前；flash 变体必须排在 glm-5.3 之前。
	// glm-5.4 与 glm-5.3-flashx 必须排在 glm-5.3-flash 与裸 glm-5 之前：
	// 前者包含 "glm-5"，后者包含 "glm-5.3-flash"。glm-5.4-xxx 这类变体由
	// Contains("glm-5.4") 自然覆盖，无需单独分支。
	if strings.Contains(modelLower, "glm-5.4") {
		return s.fallbackPrices["glm-5.4"]
	}
	if strings.Contains(modelLower, "glm-5.3-flashx") || strings.Contains(modelLower, "glm-5.3flashx") {
		return s.fallbackPrices["glm-5.3-flashx"]
	}
	if strings.Contains(modelLower, "glm-5.3-flash") || strings.Contains(modelLower, "glm-5.3flash") {
		return s.fallbackPrices["glm-5.3-flash"]
	}
	if strings.Contains(modelLower, "glm-5.3") {
		return s.fallbackPrices["glm-5.3"]
	}
	if strings.Contains(modelLower, "glm-5.2") || strings.Contains(modelLower, "glm-5-2") {
		return s.fallbackPrices["glm-5.2"]
	}
	if strings.Contains(modelLower, "glm-5.1") || strings.Contains(modelLower, "glm-5-1") {
		return s.fallbackPrices["glm-5.1"]
	}
	if strings.Contains(modelLower, "glm-5-turbo") || strings.Contains(modelLower, "glm-5turbo") {
		return s.fallbackPrices["glm-5-turbo"]
	}
	if matchesModelFamily(modelLower, "glm-5") {
		return s.fallbackPrices["glm-5"]
	}
	if matchesExactModelAlias(modelLower, "glm-4.7-flashx") {
		return s.fallbackPrices["glm-4.7-flashx"]
	}
	if matchesExactModelAlias(modelLower, "glm-4.7-flash") {
		return s.fallbackPrices["glm-4.7-flash"]
	}
	if matchesModelFamily(modelLower, "glm-4.7") {
		return s.fallbackPrices["glm-4.7"]
	}
	modelID := lastOpenAIModelSegment(modelLower)
	switch modelID {
	case "glm-4.5v", "glm-4.6v", "glm-4.6v-flash", "glm-4.6v-flashx":
		return s.fallbackPrices[modelID]
	}
	if matchesModelFamily(modelLower, "glm-4.6") {
		return s.fallbackPrices["glm-4.6"]
	}
	if matchesExactModelAlias(modelLower, "glm-4.5-flash") {
		return s.fallbackPrices["glm-4.5-flash"]
	}
	if strings.Contains(modelLower, "glm-4.5-x") || strings.Contains(modelLower, "glm-4.5x") {
		return s.fallbackPrices["glm-4.5-x"]
	}
	if strings.Contains(modelLower, "glm-4.5-airx") || strings.Contains(modelLower, "glm-4.5airx") {
		return s.fallbackPrices["glm-4.5-airx"]
	}
	if strings.Contains(modelLower, "glm-4.5-air") || strings.Contains(modelLower, "glm-4.5air") {
		return s.fallbackPrices["glm-4.5-air"]
	}
	if matchesModelFamily(modelLower, "glm-4.5") {
		return s.fallbackPrices["glm-4.5"]
	}
	if strings.Contains(modelLower, "glm-4-32b") {
		return s.fallbackPrices["glm-4-32b-0414-128k"]
	}

	if id := kimiK31APIModelID(modelLower); id != "" {
		return s.fallbackPrices[id]
	}

	// 月之暗面 Kimi（kimi-k3 / k3 / k3-256k / kimi-k2.6 / kimi-for-coding / kimi-k2.5 / kimi-k2-thinking / kimi-k2）
	// K2-0905 / K2-0711 官方未保留定价，不进入 fallback。
	// K3 规则置于 K2 前：API Platform 仅官方 kimi-k3（及 / 路径后缀）；
	// Code bare aliases 仅精确 k3 / k3-256k 或 /k3|/k3-256k 后缀，避免 kimi-k30 等未知型号误命中。
	// 注意：kimi-k3[1m] 是 Claude Code 上下文选择语法，不是 Kimi API 模型 ID，不进入 fallback。
	switch modelID {
	case "kimi-k2.7-code", "kimi-k2.7-code-highspeed":
		return s.fallbackPrices[modelID]
	case "kimi-for-coding-highspeed":
		// Kimi Code maps this ID to K2.7 Code Highspeed.
		return s.fallbackPrices["kimi-k2.7-code-highspeed"]
	}
	if strings.Contains(modelLower, "kimi-for-coding") {
		return s.fallbackPrices["kimi-for-coding"]
	}
	if modelLower == "kimi-k3" || strings.HasSuffix(modelLower, "/kimi-k3") ||
		modelLower == "k3" || modelLower == "k3-256k" ||
		strings.HasSuffix(modelLower, "/k3") || strings.HasSuffix(modelLower, "/k3-256k") {
		return s.fallbackPrices["kimi-k3"]
	}
	if strings.Contains(modelLower, "kimi-k2.6") || strings.Contains(modelLower, "kimi-k2-6") {
		return s.fallbackPrices["kimi-k2.6"]
	}
	if strings.Contains(modelLower, "kimi-k2.5") || strings.Contains(modelLower, "kimi-k2-5") {
		return s.fallbackPrices["kimi-k2.5"]
	}
	if strings.Contains(modelLower, "kimi-k2-thinking") || strings.Contains(modelLower, "kimi-k2-thinking-") {
		return s.fallbackPrices["kimi-k2-thinking"]
	}
	// 基础档 K2 用 matchesModelFamily 而非 Contains：注释里说的"K2-0905 / K2-0711
	// 官方未保留定价，不进入 fallback"过去并没有真的生效——裸 Contains 会把
	// kimi-k2-0905 也算成 kimi-k2。同理未来的 kimi-k2.7 也不该套 K2 基础价。
	if matchesModelFamily(modelLower, "kimi-k2") || matchesModelFamily(modelLower, "kimi/k2") {
		return s.fallbackPrices["kimi-k2"]
	}

	// MiniMax M 系列（M4 / M3 / M2.7 / M2.5 / M2.1 / M2；含 highspeed 变体）
	switch modelID {
	case "minimax-m4", "minimax-m4-highspeed":
		return s.fallbackPrices[modelID]
	}
	if matchesModelFamily(modelLower, "minimax-m3") {
		return s.fallbackPrices["minimax-m3"]
	}
	if strings.Contains(modelLower, "minimax-m2.7-highspeed") || strings.Contains(modelLower, "minimax-m2-7-highspeed") {
		return s.fallbackPrices["minimax-m2.7-highspeed"]
	}
	if strings.Contains(modelLower, "minimax-m2.7") || strings.Contains(modelLower, "minimax-m2-7") {
		return s.fallbackPrices["minimax-m2.7"]
	}
	if strings.Contains(modelLower, "minimax-m2.5") || strings.Contains(modelLower, "minimax-m2-5") {
		return s.fallbackPrices["minimax-m2.5"]
	}
	if strings.Contains(modelLower, "minimax-m2.1") || strings.Contains(modelLower, "minimax-m2-1") {
		return s.fallbackPrices["minimax-m2.1"]
	}
	if matchesModelFamily(modelLower, "minimax-m2") || matchesModelFamily(modelLower, "minimax-m-2") {
		return s.fallbackPrices["minimax-m2"]
	}

	// ---- Ollama Cloud 托管模型（ollama 独占，Source: https://ollama.com/pricing）----
	// gpt-oss 两档（120b/20b）价差约 4 倍，必须按完整 tag 前缀分开匹配，禁止裸
	// "gpt-oss" 前缀；nemotron 三款价差约 12 倍，逐款精确匹配，禁止裸 "nemotron"
	// 兜底。前缀/子串规则天然覆盖 "-cloud" 变体（真实请求形态，见
	// openai_gateway_ollama_cloud_max_tokens_test.go）与其它 tag 后缀。未列出的
	// ollama 模型名沿用白名单语义：落到函数末尾 return nil（拒绝计费）。
	// Clef / Clef-2（System One 决策模型）：输入 $0.24/M、输出免费。
	// Source: https://ollama.com/pricing
	// 仅精确名与 tag 前缀匹配，禁止裸 "clef" 子串以免误命中无关模型。
	if modelLower == "clef" || strings.HasPrefix(modelLower, "clef:") {
		return s.fallbackPrices["clef"]
	}
	if modelLower == "clef-2" || strings.HasPrefix(modelLower, "clef-2:") {
		return s.fallbackPrices["clef-2"]
	}
	if strings.HasPrefix(modelLower, "gpt-oss:120b") {
		return s.fallbackPrices["gpt-oss:120b"]
	}
	if strings.HasPrefix(modelLower, "gpt-oss:20b") {
		return s.fallbackPrices["gpt-oss:20b"]
	}
	if strings.Contains(modelLower, "gemma4") {
		return s.fallbackPrices["gemma4:31b"]
	}
	if strings.Contains(modelLower, "mistral-large-3") {
		return s.fallbackPrices["mistral-large-3:675b"]
	}
	if strings.HasPrefix(modelLower, "qwen3.5:397b") {
		return s.fallbackPrices["qwen3.5:397b"]
	}
	if strings.Contains(modelLower, "nemotron-3-super") {
		return s.fallbackPrices["nemotron-3-super"]
	}
	if strings.Contains(modelLower, "nemotron-3-nano") {
		return s.fallbackPrices["nemotron-3-nano:30b"]
	}
	if strings.Contains(modelLower, "nemotron-3-ultra") {
		return s.fallbackPrices["nemotron-3-ultra"]
	}

	// 硅基流动 Qwen3-Embedding 系列（纯文本向量化）。
	// most-specific-first：8b → 4b → 0.6b。仅白名单这三个已知档位，未知档位
	//（如 qwen3-embedding-2b）不回退，符合本表「未知型号不猜测计价」的语义。
	if strings.Contains(modelLower, "qwen3-embedding-8b") {
		return s.fallbackPrices["qwen3-embedding-8b"]
	}
	if strings.Contains(modelLower, "qwen3-embedding-4b") {
		return s.fallbackPrices["qwen3-embedding-4b"]
	}
	if strings.Contains(modelLower, "qwen3-embedding-0.6b") || strings.Contains(modelLower, "qwen3-embedding-0-6b") {
		return s.fallbackPrices["qwen3-embedding-0.6b"]
	}

	// 硅基流动 Qwen3-Reranker 系列（文本重排序）。
	// most-specific-first：8b → 4b → 0.6b。仅白名单这三个已知档位，未知档位
	//（如 qwen3-reranker-2b）不回退；qwen3-vl-reranker-8b 不含 qwen3-reranker-8b
	// 子串，不会被误命中。
	if strings.Contains(modelLower, "qwen3-reranker-8b") {
		return s.fallbackPrices["qwen3-reranker-8b"]
	}
	if strings.Contains(modelLower, "qwen3-reranker-4b") {
		return s.fallbackPrices["qwen3-reranker-4b"]
	}
	if strings.Contains(modelLower, "qwen3-reranker-0.6b") || strings.Contains(modelLower, "qwen3-reranker-0-6b") {
		return s.fallbackPrices["qwen3-reranker-0.6b"]
	}

	// 火山方舟 豆包 Embedding（多模态向量化）。
	// most-specific-first：放在未来任何 doubao-embedding / doubao 宽匹配之前。
	// 覆盖带版本后缀的别名（如 doubao-embedding-vision-251215）。
	if strings.Contains(modelLower, "doubao-embedding-vision") {
		return s.fallbackPrices["doubao-embedding-vision"]
	}

	// OpenAI（GPT-5 / Codex 族）：仅匹配已知型号，避免未知 OpenAI 型号误计价。
	if normalized := normalizeKnownOpenAICodexModel(modelLower); normalized != "" {
		switch normalized {
		case "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna":
			return s.fallbackPrices[normalized]
		case "gpt-6-astra":
			return s.fallbackPrices["gpt-6-astra"]
		case "gpt-5.6-sol":
			return s.fallbackPrices["gpt-5.6-sol"]
		case "gpt-5.6-terra":
			return s.fallbackPrices["gpt-5.6-terra"]
		case "gpt-5.6-luna":
			return s.fallbackPrices["gpt-5.6-luna"]
		case "gpt-5.5-pro":
			return s.fallbackPrices["gpt-5.5-pro"]
		case "gpt-5.5":
			return s.fallbackPrices["gpt-5.5"]
		case "gpt-5.4-mini":
			return s.fallbackPrices["gpt-5.4-mini"]
		case "gpt-5.4-nano":
			return s.fallbackPrices["gpt-5.4-nano"]
		case "gpt-5.4":
			return s.fallbackPrices["gpt-5.4"]
		case "gpt-5.2":
			return s.fallbackPrices["gpt-5.2"]
		case "gpt-5.3-codex", "gpt-5.3-codex-spark":
			return s.fallbackPrices["gpt-5.3-codex"]
		}
	}

	switch modelLower {
	case "grok", "grok-latest", "grok-4.6", "grok-4.6-latest":
		return s.fallbackPrices["grok-4.6"]
	case "grok-4.7", "grok-4.7-latest":
		return s.fallbackPrices["grok-4.7"]
	// Grok 4.7 Fast IDs (grok-4.7-fast, and the Grok Build ID
	// grok-4.7-build-fast). Without these cases both fall into the unknown-Grok
	// family card and bill at the standard 4.7 rate (#8119).
	case "grok-4.7-fast", "grok-4.7-build-fast":
		return s.fallbackPrices["grok-4.7-fast"]
	case "grok-4.5", "grok-4.5-latest":
		return s.fallbackPrices["grok-4.5"]
	case "grok-3-mini":
		return s.fallbackPrices["grok-3-mini"]
	case "grok-3-mini-fast":
		return s.fallbackPrices["grok-3-mini-fast"]
	case "grok-4.3":
		return s.fallbackPrices["grok-4.3"]
	case "grok-4.20-0309-reasoning",
		"grok-4.20-0309-non-reasoning",
		"grok-4.20-multi-agent-0309",
		"grok-4.20-reasoning",
		"grok-4.20-non-reasoning":
		return s.fallbackPrices["grok-4.20"]
	case "grok-build", "grok-build-latest", "grok-build-0.1", "grok-composer", "grok-composer-2.5-fast", "composer-2.5":
		return s.fallbackPrices["grok-build-0.1"]
	}

	// Unknown Grok text IDs (grok-5, dated snapshots, provider-prefixed) inherit
	// the current default text card so a new model cannot ship unbilled.
	if pricing := s.grokUnknownTextFamilyFallback(modelLower); pricing != nil {
		return pricing
	}

	return nil
}

func (s *BillingService) grokUnknownTextFamilyFallback(model string) *ModelPricing {
	if s == nil || !isGrokUnknownTextFamilyModel(model) {
		return nil
	}
	return s.fallbackPrices["grok-4.6"]
}

func isGrokUnknownTextFamilyModel(model string) bool {
	native := strings.ToLower(strings.TrimSpace(xai.StripGrokProviderPrefix(model)))
	if isGrokMediaFamilyModel(native) {
		return false
	}
	switch {
	case native == "grok", native == "grok-latest":
		return true
	case strings.HasPrefix(native, "grok-build"),
		strings.HasPrefix(native, "grok-composer"),
		strings.HasPrefix(native, "composer-"):
		return true
	case len(native) > 5 && strings.HasPrefix(native, "grok-"):
		rest := native[len("grok-"):]
		return rest[0] >= '0' && rest[0] <= '9'
	default:
		return false
	}
}

// isGrokMediaFamilyModel matches ids that are billed per image/video/audio unit
// rather than per token, so version-numbered media ids (grok-2-image-1212,
// grok-5-video) cannot slip into the unknown-text fallback and pick up a token
// card. "vision" is deliberately absent: multimodal chat models are token billed.
func isGrokMediaFamilyModel(native string) bool {
	for _, marker := range []string{"imagine", "image", "video", "audio", "speech", "tts", "transcribe", "realtime"} {
		if strings.Contains(native, marker) {
			return true
		}
	}
	return false
}

// HasIdentifiedTokenPricing 判断模型能否在价格表中被"确定性识别"出 token 价格。
//
// 与 GetModelPricing 的关键区别：本函数拒绝按子串猜系列的兜底。GetModelPricing 会
// 让任意含 "haiku"/"opus"/"claude" 的名字（哪怕是不存在的型号）落到 getFallbackPricing
// 的系列兜底价上，因此凡是模型名来自外部、且"能查到价"会直接影响计费金额的场景
// （如按上游响应自报模型计费），都必须用本函数而不是 GetModelPricing 做准入判断。
func (s *BillingService) HasIdentifiedTokenPricing(model string) bool {
	return s.HasIdentifiedTokenPricingForPlatform("", model)
}

func (s *BillingService) HasIdentifiedTokenPricingForPlatform(platform, model string) bool {
	return s.HasIdentifiedTokenPricingForPlatforms([]string{platform}, model)
}

func (s *BillingService) HasIdentifiedTokenPricingForPlatforms(platforms []string, model string) bool {
	if s == nil {
		return false
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	if s.pricingService != nil {
		// 仅有图片价的条目不能用于 token 计费，口径与 GetModelPricing 保持一致。
		if pricing := s.pricingService.GetIdentifiedModelPricingForPlatforms(platforms, model); pricing != nil && !pricing.TokenPricingAbsent {
			return true
		}
	}
	pricing, ok := s.fallbackPrices[model]
	return ok && pricing != nil
}

// HasIdentifiedPositiveTokenPricing 判断模型是否在价格表中能被确定性识别且具备正 token 单价。
// 用于区分「真实标准模型名（如 claude-sonnet-4-5）」与「未识别公开别名（如 haiku-pro）或
// LiteLLM 中的 $0 实验占位条目（如 gemini-flash-experimental）」。
func (s *BillingService) HasIdentifiedPositiveTokenPricing(model string) bool {
	if s == nil {
		return false
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	if s.pricingService != nil {
		if pricing := s.pricingService.GetIdentifiedModelPricing(model); pricing != nil && !pricing.TokenPricingAbsent {
			return pricing.InputCostPerToken > 0 || pricing.OutputCostPerToken > 0
		}
	}
	pricing, ok := s.fallbackPrices[model]
	return ok && pricing != nil && (pricing.InputPricePerToken > 0 || pricing.OutputPricePerToken > 0)
}

// GetModelPricing 获取模型价格配置
func (s *BillingService) GetModelPricing(model string) (*ModelPricing, error) {
	return s.GetModelPricingForPlatform("", model)
}

// CacheStoragePricePerTokenHour 返回模型的显式上下文缓存存储单价（每 token 每小时，USD）。
// 优先级：价格表（override_file 等）按确定性识别配置的值 > 内置型号价 > 内置 Pro/Flash 系列兜底价；
// 均未命中返回 0。
func (s *BillingService) CacheStoragePricePerTokenHour(model string) float64 {
	return s.cacheStoragePricePerTokenHourAt(model, timezone.Now())
}

func (s *BillingService) cacheStoragePricePerTokenHourAt(model string, at time.Time) float64 {
	price, _ := s.lookupCacheStoragePricePerTokenHourAt(model, at)
	return price
}

// The presence bit distinguishes a configured free storage rate from missing pricing.
func (s *BillingService) lookupCacheStoragePricePerTokenHourAt(model string, at time.Time) (float64, bool) {
	if s != nil && s.pricingService != nil {
		if pricing := s.pricingService.GetIdentifiedModelPricing(model); pricing != nil {
			price := pricing.CacheStorageCostPerTokenPerHour
			// Preserve explicit invalid values for fail-closed validation; never replace
			// them with a paid built-in or a different model's storage rate.
			if pricing.CacheStoragePriceExplicit || price != 0 {
				return price, true
			}
		}
	}
	price := builtinGeminiCacheStoragePriceAt(model, at)
	return price, validReasoningMultiplier(price)
}

func (s *BillingService) GetModelPricingForPlatform(platform, model string) (*ModelPricing, error) {
	return s.GetModelPricingForPlatforms([]string{platform}, model)
}

func (s *BillingService) GetModelPricingForPlatforms(platforms []string, model string) (*ModelPricing, error) {
	// 无显式计费时点，使用当前时刻计算 DeepSeek 官方峰谷倍率。
	return s.getModelPricingForPlatforms(platforms, model, true, timezone.Now())
}

// getModelPricingAt 是 GetModelPricing 的带显式计费时点内部变体（无 platform
// 约束），供历史补账/固定时点场景与测试使用，避免依赖墙上时钟。
//
// 仅被 deepseek_pricing_test.go（//go:build unit）调用；golangci-lint 的 unused
// 检查未启用该 build tag，因此看不到这个调用点，属已知的 lint 盲区，非死代码。
//
//nolint:unused
func (s *BillingService) getModelPricingAt(model string, pricingAt time.Time) (*ModelPricing, error) {
	return s.getModelPricingForPlatforms(nil, model, true, pricingAt)
}

// GetModelPricingStrict 只在模型自身配过价时返回价格，不接受跨模型推断出来的价格。
//
// 供准入守卫、实时后扣与补偿结算共同使用。GetModelPricing 那条链的最后两级
// （PricingService 的 family/OpenAI 兜底、以及这里 getFallbackPricing 的关键字分支）
// 会把别的模型的价格套到未知型号上，用它判断"配没配价"接近恒真——任何含 claude
// 的模型名都能拿到 claude-sonnet-4 的价，任何 gpt- 开头的都能兜到 DefaultTestModel。
//
// 参见 PricingService.LookupModelPricingStrict 对两种口径差异的完整说明。
func (s *BillingService) GetModelPricingStrict(model string) (*ModelPricing, error) {
	return s.GetModelPricingStrictForPlatform("", model)
}

func (s *BillingService) GetModelPricingStrictForPlatform(platform, model string) (*ModelPricing, error) {
	return s.GetModelPricingStrictForPlatforms([]string{platform}, model)
}

func (s *BillingService) GetModelPricingStrictForPlatforms(platforms []string, model string) (*ModelPricing, error) {
	return s.getModelPricingForPlatforms(platforms, model, false, timezone.Now())
}

func (s *BillingService) modelPricingFromCatalogEntry(model string, catalogEntry *ModelPriceEntry, pricingAt time.Time) (*ModelPricing, error) {
	if catalogEntry == nil {
		return nil, fmt.Errorf("%w for model: %s", ErrModelPricingUnavailable, model)
	}
	// Presence-aware catalog entries preserve an explicitly configured 1h tier
	// even when it is zero or below the 5m price. Legacy in-memory entries
	// retain the historical positive-and-higher condition.
	price5m := catalogEntry.CacheCreationInputTokenCost
	price1h := catalogEntry.CacheCreationInputTokenCostAbove1hr
	enableBreakdown := catalogEntry.CacheCreationAbove1hrPriceExplicit &&
		price1h != price5m
	if !catalogEntry.PricePresenceKnown {
		enableBreakdown = price1h > 0 && price1h > price5m
	}
	// DeepSeek 目录价一律强制回官方低谷价：远端价目仓库（model-price-repo）
	// 存的 DeepSeek 价是低谷价的 2 倍（旧价 / 高峰口径），而目录路径随后会标记
	// OfficialTimeBaseIsOffPeak，若不强制会低谷多收 2 倍、高峰多收 4 倍。
	// 管理端覆盖（OperatorOverride）不受影响，见 applyModelSpecificPricingPolicyEx。
	pricing := s.applyModelSpecificPricingPolicyEx(model, &ModelPricing{
		InputPricePerToken:                 catalogEntry.InputCostPerToken,
		InputPriceExplicit:                 catalogEntry.InputPriceExplicit,
		InputPricePerTokenPriority:         catalogEntry.InputCostPerTokenPriority,
		OutputPricePerToken:                catalogEntry.OutputCostPerToken,
		OutputPriceExplicit:                catalogEntry.OutputPriceExplicit,
		OutputPricePerTokenPriority:        catalogEntry.OutputCostPerTokenPriority,
		CacheCreationPricePerToken:         catalogEntry.CacheCreationInputTokenCost,
		CacheCreationPricePerTokenPriority: catalogEntry.CacheCreationInputTokenCostPriority,
		CacheCreationPriceExplicit:         catalogEntry.CacheCreationPriceExplicit,
		CacheReadPricePerToken:             catalogEntry.CacheReadInputTokenCost,
		CacheReadPricePerTokenPriority:     catalogEntry.CacheReadInputTokenCostPriority,
		CacheReadPriceExplicit:             catalogEntry.CacheReadPriceExplicit,
		CacheCreation5mPrice:               price5m,
		CacheCreation1hPrice:               price1h,
		CacheCreation1hPriceExplicit:       catalogEntry.CacheCreationAbove1hrPriceExplicit,
		SupportsCacheBreakdown:             enableBreakdown,
		LongContextInputThreshold:          catalogEntry.LongContextInputTokenThreshold,
		LongContextInputMultiplier:         catalogEntry.LongContextInputCostMultiplier,
		LongContextOutputMultiplier:        catalogEntry.LongContextOutputCostMultiplier,
		LongContextPricingExplicit:         catalogEntry.LongContextPricingExplicit,
		LongContextThresholdInclusive:      catalogEntry.LongContextThresholdInclusive,
		OperatorOverride:                   catalogEntry.OperatorOverride,
		priceOverrides:                     catalogEntry.priceOverrides,
		ImageInputPricePerToken:            catalogEntry.InputCostPerImageToken,
		ImageInputPriceExplicit:            catalogEntry.ImageInputPriceExplicit,
		ImageCacheReadPricePerToken:        catalogEntry.CacheReadInputImageTokenCost,
		ImageOutputPricePerToken:           catalogEntry.OutputCostPerImageToken,
		ImageOutputPriceExplicit:           catalogEntry.ImageOutputPriceExplicit,
		PricePresenceKnown:                 catalogEntry.PricePresenceKnown,
		InputPriorityPriceExplicit:         catalogEntry.InputPriorityPriceExplicit,
		OutputPriorityPriceExplicit:        catalogEntry.OutputPriorityPriceExplicit,
		CacheCreationPriorityPriceExplicit: catalogEntry.CacheCreationPriorityPriceExplicit,
		CacheReadPriorityPriceExplicit:     catalogEntry.CacheReadPriorityPriceExplicit,
	}, true, pricingAt)
	if err := validateFiniteModelPricing(model, pricing); err != nil {
		return nil, err
	}
	return pricing, nil
}

// getModelPricingForPlatforms 是 GetModelPricingForPlatforms/GetModelPricingStrictForPlatforms
// 的带计费时点内部变体：pricingAt 显式驱动 DeepSeek 官方峰谷倍率，使展示/估算路径
// 可与历史补账同刻复算，测试也能用固定时点钉住断言。
//
// 两级查价：字面名未被确定性识别且名含 ":tag" 时，用剥 tag 名重查一次（pricingAt 与平台
// 作用域原样传递）。字面优先：bedrock canonical key（如
// us.anthropic.claude-sonnet-4-5-20250929-v1:0）本身含 ":0"，字面命中时绝不剥；见
// normalizePricingModelNameForLookup。
//
// 第二级只接受严格口径命中，不走按子串猜系列的兜底：剥掉 tag 的名字（如
// gpt-oss:latest → gpt-oss）会被家族/OpenAI 末端 catch-all 猜成无关模型的价格，并让计费
// 门禁误判为已定价。因此严格入口（allowInference=false）同样可以安全地使用第二级。
func (s *BillingService) getModelPricingForPlatforms(platforms []string, model string, allowInference bool, pricingAt time.Time) (*ModelPricing, error) {
	stripped, tagged := normalizePricingModelNameForLookup(model)
	if !tagged {
		return s.getModelPricingForPlatformsOnce(platforms, model, allowInference, pricingAt)
	}
	// 带 ":tag" 模型：先做字面严格识别（保证 "foo:0" 与 bedrock "...-v1:0" 优先于剥后名），
	// 再做剥 ":tag" 正价严格识别（防止第一轮家族/OpenAI catch-all 在生产目录含 gpt-5.4 时把
	// "gpt-4o-mini:free" / "claude-haiku-4-5:latest" 短路成错价，同时避免目录中的 $0 家族基名占位
	// 遮蔽 "gpt-oss:120b-cloud" 的内置正价），最后回退字面完整链。
	pricing, err := s.getModelPricingForPlatformsOnce(platforms, model, false, pricingAt)
	if err == nil || !errors.Is(err, ErrModelPricingUnavailable) || errors.Is(err, errTokenPricingDeclaredAbsent) {
		// 非「查无价格」的错误（目录价非有限值、运营者声明只按张 / 只按视频计费）是对该字面名的
		// 明确结论，不得改用剥 tag 名的价格绕过。
		return pricing, err
	}
	retry, retryErr := s.getModelPricingForPlatformsOnce(platforms, stripped, false, pricingAt)
	if retryErr == nil && (retry.InputPricePerToken > 0 || retry.OutputPricePerToken > 0) {
		return retry, nil
	}
	if allowInference {
		if pricing, inferErr := s.getModelPricingForPlatformsOnce(platforms, model, true, pricingAt); inferErr == nil {
			return pricing, nil
		}
	}
	if retryErr == nil {
		return retry, nil
	}
	return nil, err
}

// errTokenPricingDeclaredAbsent 标记运营者显式把模型声明为只按张 / 只按视频计费。
var errTokenPricingDeclaredAbsent = errors.New("token pricing declared absent")

// getModelPricingForPlatformsOnce 按字面名跑一遍查找链。
func (s *BillingService) getModelPricingForPlatformsOnce(platforms []string, model string, allowInference bool, pricingAt time.Time) (*ModelPricing, error) {
	// 标准化模型名称（转小写）
	model = strings.ToLower(model)
	pricingPlatform := basePricingPlatform(platforms)

	// 1. 优先从动态价格服务获取
	if s.pricingService != nil {
		var catalogEntry *ModelPriceEntry
		var matchedPlatform string
		if allowInference {
			catalogEntry, matchedPlatform = s.pricingService.lookupModelPricingForPlatforms(platforms, model, true)
		} else {
			catalogEntry, matchedPlatform = s.pricingService.lookupModelPricingForPlatforms(platforms, model, false)
		}
		// input/output token 价不完整的条目（如 LiteLLM 的 imagen 类模型）不能用于
		// token 计费：直接返回会把缺失的一侧按 $0 计费。跳过后走 fallback，
		// 无 fallback 则 fail-closed（ErrModelPricingUnavailable）。
		// 图片计费路径（getDefaultImagePrice / getImageUnitPrice）直接读
		// PricingService，不受影响。
		if catalogEntry != nil && catalogEntry.TokenPricingAbsent {
			// image / video 档覆盖是运营者显式声明"该模型只按张 / 只按视频计费"，token 价
			// 被刻意抹掉。此时不能再回落到按模型名关键词匹配的硬编码价（claude/sonnet 等），
			// 否则对话请求会按兜底价被计费，而不是按保存时的提示被拒绝。
			if catalogEntry.BillingMode == BillingModeVideo || catalogEntry.BillingMode == BillingModeImage {
				return nil, fmt.Errorf("%w for model: %s (billing_mode=%s): %w", ErrModelPricingUnavailable, model, catalogEntry.BillingMode, errTokenPricingDeclaredAbsent)
			}
			catalogEntry = nil
		}
		if catalogEntry != nil {
			pricing, err := s.modelPricingFromCatalogEntry(model, catalogEntry, pricingAt)
			if err != nil {
				return nil, err
			}
			// 价格目录（含管理端手动覆盖后的生效价）对 DeepSeek 官方分时 SKU 存的是
			// 官方空闲价，高峰按北京时间翻倍。第三方中转（platform 非 deepseek）
			// 不是官方计费口径，usesDeepSeekOfficialTimePricing 已把它挡在外面。
			if !pricing.OperatorOverride && usesDeepSeekOfficialTimePricing(matchedPlatform, model) {
				pricing.OfficialTimePricing = true
				pricing.OfficialTimeBaseIsOffPeak = true
			}
			return pricing, nil
		}
	}

	// 2. 使用硬编码回退价格
	if isDeepSeekModel(model) && !deepSeekFallbackAllowedForPlatforms(platforms) {
		return nil, fmt.Errorf("%w for model: %s", ErrModelPricingUnavailable, model)
	}
	var fallback *ModelPricing
	if allowInference {
		fallback = s.getFallbackPricing(model)
	} else {
		fallback = s.getFallbackPricingStrict(model)
	}
	if fallback != nil {
		// 按模型名去重:每个模型每进程最多打一条 warn,避免热路径每请求刷屏（issue #3394）。
		// model 在函数入口已 ToLower,故 GLM-5.2 / glm-5.2 视为同一条目。
		if _, seen := s.fallbackWarnSeen.LoadOrStore(model, struct{}{}); !seen {
			log.Printf("[Billing] Using fallback pricing for model: %s", model)
		}
		pricing := s.applyModelSpecificPricingPolicyEx(model, fallback, true, pricingAt)
		if usesDeepSeekOfficialTimePricing(pricingPlatform, model) {
			pricing.OfficialTimePricing = true
			pricing.OfficialTimeBaseIsOffPeak = true
		}
		if err := validateFiniteModelPricing(model, pricing); err != nil {
			return nil, err
		}
		return pricing, nil
	}

	return nil, fmt.Errorf("%w for model: %s", ErrModelPricingUnavailable, model)
}

// GetModelPricingWithChannel 获取模型定价，渠道配置的价格覆盖默认值。
// 与其他 token 字段一致，渠道留空的图片输入/输出价沿用目录价，见 applyChannelImagePrices。
func (s *BillingService) GetModelPricingWithChannel(model string, channelPricing *ChannelModelPricing) (*ModelPricing, error) {
	return s.GetModelPricingWithChannelForPlatform("", model, channelPricing)
}

func (s *BillingService) GetModelPricingWithChannelForPlatform(platform, model string, channelPricing *ChannelModelPricing) (*ModelPricing, error) {
	pricing, err := s.GetModelPricingForPlatform(platform, model)
	if err != nil {
		return nil, err
	}
	if channelPricing == nil {
		return pricing, nil
	}
	// 防止修改 fallbackPrices 中的共享指针
	cloned := *pricing
	pricing = &cloned
	// 只有绝对价格覆盖才会脱离官方价卡。仅配置 Fast/Flex 或区间倍率时，
	// 官方峰谷价仍先确定基础价，各业务倍率随后各应用一次。
	if channelHasAbsoluteTokenPrice(channelPricing) {
		pricing.OfficialTimePricing = false
		pricing.OfficialTimeBaseIsOffPeak = false
	}
	applyChannelTokenPriceOverrides(pricing, channelPricing)
	pricing.FastMultiplier = channelPricing.FastMultiplier
	pricing.FlexMultiplier = channelPricing.FlexMultiplier
	pricing.UltrafastMultiplierOverride = channelPricing.UltrafastMultiplier
	pricing.ReasoningEffortMultipliers = maps.Clone(channelPricing.ReasoningEffortMultipliers)
	if channelPricing.MaxReasoningEffortMultiplier != nil {
		pricing.MaxReasoningEffortMultiplier = channelPricing.MaxReasoningEffortMultiplier
	}
	applyChannelImagePrices(channelPricing, pricing)
	return pricing, nil
}

func channelHasAbsoluteTokenPrice(pricing *ChannelModelPricing) bool {
	return pricing != nil && (pricing.InputPrice != nil || pricing.OutputPrice != nil ||
		pricing.CacheWritePrice != nil || pricing.CacheReadPrice != nil ||
		pricing.ImageInputPrice != nil || pricing.ImageOutputPrice != nil)
}

// channelTierOverridePrice applies a Standard-tier override while preserving
// an explicit model-catalog Fast/Priority ratio. If the catalog has no tier
// price, generic service-tier defaults remain responsible for the fallback.
func channelTierOverridePrice(baseStandard, baseTier, channelStandard float64) float64 {
	if baseStandard > 0 && baseTier > 0 {
		return channelStandard * (baseTier / baseStandard)
	}
	return 0
}

func applyChannelTokenPriceOverrides(pricing *ModelPricing, channelPricing *ChannelModelPricing) {
	if pricing == nil || channelPricing == nil {
		return
	}
	if channelPricing.InputPrice != nil {
		priorityConfigured := inputPriorityPriceConfigured(pricing)
		priority := channelTierOverridePrice(pricing.InputPricePerToken, pricing.InputPricePerTokenPriority, *channelPricing.InputPrice)
		pricing.InputPricePerToken = *channelPricing.InputPrice
		pricing.InputPriceExplicit = true
		pricing.InputPricePerTokenPriority = priority
		// An explicit zero Standard price must also suppress generic Priority
		// fallback; otherwise a free channel override can be charged at the model
		// default tier rate even though the operator explicitly set zero.
		pricing.InputPriorityPriceExplicit = priorityConfigured || *channelPricing.InputPrice == 0
	}
	if channelPricing.OutputPrice != nil {
		priorityConfigured := outputPriorityPriceConfigured(pricing)
		priority := channelTierOverridePrice(pricing.OutputPricePerToken, pricing.OutputPricePerTokenPriority, *channelPricing.OutputPrice)
		pricing.OutputPricePerToken = *channelPricing.OutputPrice
		pricing.OutputPriceExplicit = true
		pricing.OutputPricePerTokenPriority = priority
		pricing.OutputPriorityPriceExplicit = priorityConfigured || *channelPricing.OutputPrice == 0
	}
	if channelPricing.CacheWritePrice != nil {
		priorityConfigured := cacheCreationPriorityPriceConfigured(pricing)
		priority := channelTierOverridePrice(pricing.CacheCreationPricePerToken, pricing.CacheCreationPricePerTokenPriority, *channelPricing.CacheWritePrice)
		pricing.CacheCreationPricePerToken = *channelPricing.CacheWritePrice
		pricing.CacheCreationPricePerTokenPriority = priority
		pricing.CacheCreationPriceExplicit = true
		pricing.CacheCreationPriorityPriceExplicit = priorityConfigured || *channelPricing.CacheWritePrice == 0
		pricing.CacheCreation5mPrice = *channelPricing.CacheWritePrice
		if channelPricing.CacheWrite1hPrice == nil {
			// Preserve the pre-split behavior for existing configurations: a lone
			// cache_write_price continues to override both TTL tiers.
			pricing.CacheCreation1hPrice = *channelPricing.CacheWritePrice
			pricing.CacheCreation1hPriceExplicit = true
		}
	}
	if channelPricing.CacheWrite1hPrice != nil {
		pricing.CacheCreation1hPrice = *channelPricing.CacheWrite1hPrice
		pricing.CacheCreation1hPriceExplicit = true
		pricing.SupportsCacheBreakdown = true
	}
	if channelPricing.CacheWrite12hPrice != nil {
		pricing.CacheCreation12hPricePerToken = channelPricing.CacheWrite12hPrice
	} else if channelPricing.CacheWritePrice != nil {
		// An existing flat operator price remains flat until 12h is configured.
		pricing.CacheCreation12hPricePerToken = nil
	}
	if channelPricing.CacheReadPrice != nil {
		priorityConfigured := cacheReadPriorityPriceConfigured(pricing)
		priority := channelTierOverridePrice(pricing.CacheReadPricePerToken, pricing.CacheReadPricePerTokenPriority, *channelPricing.CacheReadPrice)
		pricing.CacheReadPricePerToken = *channelPricing.CacheReadPrice
		pricing.CacheReadPriceExplicit = true
		pricing.CacheReadPricePerTokenPriority = priority
		pricing.CacheReadPriorityPriceExplicit = priorityConfigured || *channelPricing.CacheReadPrice == 0
	}
}

// --- 统一计费入口 ---

// CostInput 统一计费输入
type CostInput struct {
	Ctx                       context.Context
	Model                     string
	Platform                  string
	Platforms                 []string
	GroupID                   *int64 // 用于渠道定价查找
	Group                     *Group
	Tokens                    UsageTokens
	RequestCount              int     // 按次计费时使用
	UsageUnits                float64 // 音频等连续计量单位（分钟/小时/百万字符）
	SizeTier                  string  // 按次/图片模式的层级标签（"1K","2K","4K","HD" 等）
	RateMultiplier            float64
	PricingAt                 time.Time             // 分时定价时刻：渠道 TimePricing 与 DeepSeek 官方峰谷价共用
	ServiceTier               string                // "priority","flex","" 等
	ReasoningEffort           string                // 最终转发的推理等级，按匹配定价中配置的等级倍率计费
	Resolver                  *ModelPricingResolver // 定价解析器
	Resolved                  *ResolvedPricing      // 可选：预解析的定价结果（避免重复 Resolve 调用）
	LongContextBillingEnabled *bool
	// DisableModelLongContextPricing 豁免模型价卡的长上下文附加费，不改变自定义区间价格。
	DisableModelLongContextPricing bool
}

// CalculateCostUnified 统一计费入口，支持三种计费模式。
// 使用 ModelPricingResolver 解析定价，然后根据 BillingMode 分发计算。
func (s *BillingService) CalculateCostUnified(input CostInput) (*CostBreakdown, error) {
	pricingPlatform := strings.TrimSpace(input.Platform)
	if pricingPlatform == "" {
		pricingPlatform = basePricingPlatform(input.Platforms)
	}
	if input.Resolver == nil {
		// 无 Resolver，回退到旧路径
		applyLongContextBilling := true
		if input.LongContextBillingEnabled != nil {
			applyLongContextBilling = *input.LongContextBillingEnabled
		}
		platforms := input.Platforms
		if len(platforms) == 0 {
			platforms = []string{pricingPlatform}
		}
		pricingAt := input.PricingAt
		if pricingAt.IsZero() {
			pricingAt = timezone.Now()
		}
		pricing, err := s.getModelPricingForPlatforms(platforms, input.Model, true, pricingAt)
		if err != nil {
			return nil, err
		}
		breakdown, err := s.computeTokenBreakdownValidated(input.Model, pricing, input.Tokens, input.RateMultiplier, input.ServiceTier, applyLongContextBilling && !input.DisableModelLongContextPricing)
		if err != nil {
			return nil, err
		}
		applyResolvedTokenTimeMultiplier(breakdown, nil, pricing, pricingPlatform, input.Model, pricingAt)
		applyCostBreakdownMultiplier(breakdown, maxReasoningEffortBillingMultiplier(input.Model, input.ReasoningEffort, pricing))
		return breakdown, nil
	}

	// 优先使用预解析结果，避免重复 Resolve 调用
	resolved := input.Resolved
	if resolved == nil {
		resolved = input.Resolver.Resolve(input.Ctx, PricingInput{
			Model:     input.Model,
			Platform:  input.Platform,
			Platforms: input.Platforms,
			GroupID:   input.GroupID,
			Group:     input.Group,
		})
	}

	// 保存时强制 > 0；若仍有负数泄漏（缓存/迁移残留），按 0 处理避免按 1x 误扣。
	if input.RateMultiplier < 0 {
		input.RateMultiplier = 0
	}

	var breakdown *CostBreakdown
	var err error
	switch resolved.Mode {
	case BillingModePerRequest, BillingModeImage, BillingModeVideo:
		breakdown, err = s.calculatePerRequestCost(resolved, input)
		if err == nil && resolved.channelPricing != nil {
			applyCostBreakdownMultiplier(breakdown, maxReasoningEffortBillingMultiplier(input.Model, input.ReasoningEffort, &ModelPricing{ReasoningEffortMultipliers: resolved.channelPricing.ReasoningEffortMultipliers, MaxReasoningEffortMultiplier: resolved.channelPricing.MaxReasoningEffortMultiplier}))
		}
	default: // BillingModeToken
		breakdown, err = s.calculateTokenCost(resolved, input)
	}
	if err == nil && breakdown != nil {
		breakdown.BillingMode = string(resolved.Mode)
		if breakdown.BillingMode == "" {
			breakdown.BillingMode = string(BillingModeToken)
		}
	}
	return breakdown, err
}

// calculateTokenCost 按 token 区间计费
func (s *BillingService) calculateTokenCost(resolved *ResolvedPricing, input CostInput) (*CostBreakdown, error) {
	totalContext := input.Tokens.InputTokens + input.Tokens.CacheCreationTokens + input.Tokens.CacheReadTokens

	// 分组开关是统一入口；账号 API 开关保留为额外开启能力，但 false 不否决分组配置。
	contextTierPricingEnabled := resolved.longContextPricingEnabled
	if input.LongContextBillingEnabled != nil && *input.LongContextBillingEnabled {
		contextTierPricingEnabled = true
	}

	pricingContext := totalContext
	if !contextTierPricingEnabled {
		// 渠道可能显式配置了第一档，也可能只配置高上下文档。用 1 token
		// 选择最低档；未命中时自然回退到渠道基础价。
		pricingContext = 1
	}
	pricing := input.Resolver.GetIntervalPricing(resolved, pricingContext)
	if pricing == nil {
		return nil, fmt.Errorf("no pricing available for model: %s: %w", input.Model, ErrModelPricingUnavailable)
	}

	// 计费时点：优先请求级 PricingAt（历史补账与 DeepSeek 官方峰谷判定同源），
	// 零值回退当前时刻。
	pricingAt := input.PricingAt
	if pricingAt.IsZero() {
		pricingAt = timezone.Now()
	}

	// 默认价卡（Source=LiteLLM）应用 DeepSeek 官方价强制覆盖（幂等，GetModelPricing
	// 内部已强制过）；分组/渠道自定义定价保留运营者配置，不强制覆盖官方价。
	pricing = s.applyModelSpecificPricingPolicyEx(input.Model, pricing, resolved.Source == PricingSourceLiteLLM, pricingAt)

	// 注意：DeepSeek 官方峰谷倍率（高峰时段 01:00–04:00 与 06:00–10:00 UTC，
	// 仅工作日 2× 低谷价）不在此处叠加——它已通过 applyModelSpecificPricingPolicyEx
	// 标记的 OfficialTimePricing/OfficialTimeBaseIsOffPeak，由函数末尾
	// resolvedTokenTimeMultiplier 对整个 CostBreakdown 统一生效。此处若再对
	// pricing 的单价克隆相乘会与该机制重复叠加，导致高峰时段按 4× 而非 2× 计费。

	// 官方长上下文阶梯仅在无区间定价时应用（区间定价已包含上下文分层）。
	applyLongCtx := len(resolved.Intervals) == 0 && contextTierPricingEnabled && !input.DisableModelLongContextPricing

	breakdown, err := s.computeTokenBreakdownValidated(
		input.Model,
		pricing,
		input.Tokens,
		input.RateMultiplier,
		input.ServiceTier,
		applyLongCtx,
	)
	if err != nil {
		return nil, err
	}
	pricingPlatform := strings.TrimSpace(input.Platform)
	if pricingPlatform == "" {
		pricingPlatform = basePricingPlatform(input.Platforms)
	}
	applyResolvedTokenTimeMultiplier(breakdown, resolved, pricing, pricingPlatform, input.Model, input.PricingAt)
	applyCostBreakdownMultiplier(breakdown, maxReasoningEffortBillingMultiplier(input.Model, input.ReasoningEffort, pricing))
	return breakdown, nil
}

func (s *BillingService) computeTokenBreakdownValidated(
	model string,
	pricing *ModelPricing,
	tokens UsageTokens,
	rateMultiplier float64,
	serviceTier string,
	applyLongCtx bool,
) (*CostBreakdown, error) {
	if err := validateFiniteModelPricing(model, pricing); err != nil {
		return nil, err
	}
	if err := validateUsedModelPricingDimensions(model, pricing, tokens, s.strictImageDimension()); err != nil {
		return nil, err
	}
	return s.computeTokenBreakdown(pricing, tokens, rateMultiplier, serviceTier, applyLongCtx), nil
}

// computeTokenBreakdown 是 token 计费的核心逻辑，由 calculateTokenCost 和 calculateCostInternal 共用。
// applyLongCtx 控制是否检查长上下文定价（区间定价已自含上下文分层，不需要额外应用）。
func (s *BillingService) computeTokenBreakdown(
	pricing *ModelPricing, tokens UsageTokens,
	rateMultiplier float64, serviceTier string,
	applyLongCtx bool,
) *CostBreakdown {
	// 保存时强制 > 0；若仍有负数泄漏，按 0 处理避免按 1x 误扣。
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}

	inputPrice := pricing.InputPricePerToken
	outputPrice := pricing.OutputPricePerToken
	cacheReadPrice := pricing.CacheReadPricePerToken
	cacheCreationPrice := pricing.CacheCreationPricePerToken
	cacheCreationPricing := pricing
	cacheCreationMultiplier := 1.0
	inputTierMultiplier := 1.0
	var imageInputTierMultiplier float64
	outputTierMultiplier := 1.0
	var imageOutputTierMultiplier float64
	cacheCreationTierMultiplier := 1.0
	cacheReadTierMultiplier := 1.0

	serviceTier = normalizeBillingServiceTier(serviceTier)
	if (serviceTier == "priority" || serviceTier == "fast") && pricing.FastMultiplier == nil {
		if inputPriorityPriceConfigured(pricing) {
			inputPrice = pricing.InputPricePerTokenPriority
		} else {
			inputTierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
		if outputPriorityPriceConfigured(pricing) {
			outputPrice = pricing.OutputPricePerTokenPriority
		} else {
			outputTierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
		if cacheReadPriorityPriceConfigured(pricing) {
			cacheReadPrice = pricing.CacheReadPricePerTokenPriority
		} else {
			cacheReadTierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
		if cacheCreationPriorityPriceConfigured(pricing) {
			cacheCreationPrice = pricing.CacheCreationPricePerTokenPriority
			if pricing.SupportsCacheBreakdown {
				switch {
				case pricing.CacheCreationPricePerToken > 0:
					// The catalog has one priority cache-write price but separate
					// standard 5m/1h prices. Apply the declared priority/base
					// ratio to both cache durations instead of silently using
					// the standard tier for breakdown usage.
					cacheCreationTierMultiplier =
						cacheCreationPrice / pricing.CacheCreationPricePerToken
				case cacheCreationPrice == 0:
					// Explicit zero remains an intentional free priority tier.
					cacheCreationTierMultiplier = 0
				default:
					// Legacy in-memory entries cannot express presence. Preserve
					// the documented whole-tier multiplier rather than settling
					// a positive priority price as standard-price zero.
					cacheCreationTierMultiplier = serviceTierCostMultiplier(serviceTier)
				}
			}
		} else {
			cacheCreationTierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
		// The catalog has no separate priority fields for image-token prices.
		// An omitted image price falls back to the already tier-adjusted text
		// price, so it must reuse that text dimension's multiplier. A dedicated
		// image price has not been tier-adjusted and uses the explicit 2x policy.
		imageInputTierMultiplier = inputTierMultiplier
		if pricing.ImageInputPriceExplicit {
			imageInputTierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
		imageOutputTierMultiplier = outputTierMultiplier
		if pricing.ImageOutputPriceExplicit {
			imageOutputTierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
		if pricing.CacheCreation12hPricePerToken != nil {
			// Free short writes and free ordinary input have no usable catalog ratio.
			ratio := configuredServiceTierMultiplier(serviceTier, pricing)
			if pricing.CacheCreationPricePerToken > 0 {
				ratio = cacheCreationPrice / pricing.CacheCreationPricePerToken
			} else if pricing.InputPricePerToken > 0 {
				ratio = inputPrice / pricing.InputPricePerToken
			}
			cloned := *pricing
			price := *pricing.CacheCreation12hPricePerToken * ratio
			cloned.CacheCreation12hPricePerToken = &price
			cacheCreationPricing = &cloned
		}
	} else {
		tierMultiplier := configuredServiceTierMultiplier(serviceTier, pricing)
		inputTierMultiplier = tierMultiplier
		imageInputTierMultiplier = tierMultiplier
		outputTierMultiplier = tierMultiplier
		imageOutputTierMultiplier = tierMultiplier
		cacheCreationTierMultiplier = tierMultiplier
		cacheReadTierMultiplier = tierMultiplier
	}

	longContextPricingEligible := applyLongCtx && s.shouldApplySessionLongContextPricing(tokens, pricing)
	var baselineCost *CostBreakdown
	if longContextPricingEligible {
		baselineCost = s.computeTokenBreakdown(pricing, tokens, rateMultiplier, serviceTier, false)
		// A missing multiplier means 1, never zero.
		longCtxInputMultiplier := longContextMultiplierOrOne(pricing.LongContextInputMultiplier)
		longCtxOutputMultiplier := longContextMultiplierOrOne(pricing.LongContextOutputMultiplier)
		inputPrice *= longCtxInputMultiplier
		outputPrice *= longCtxOutputMultiplier
		// Dedicated image-token prices do not flow through inputPrice/outputPrice.
		// Apply the corresponding long-context multiplier exactly once here.
		// Omitted image prices fall back to the already-adjusted text price below
		// and therefore must not receive this extra multiplier.
		if pricing.ImageInputPriceExplicit {
			imageInputTierMultiplier *= longCtxInputMultiplier
		}
		if pricing.ImageOutputPriceExplicit {
			imageOutputTierMultiplier *= longCtxOutputMultiplier
		}
		// 缓存读取本质上是输入侧的复用，应与 input 一同应用长上下文倍率；
		// 否则 cache hit 越多，少计的费用越多（见 #2293）。
		cacheReadPrice *= longCtxInputMultiplier
		// 缓存创建（cache_write）也是输入侧操作，三档价格（标准 / 5m / 1h）
		// 都通过 computeCacheCreationCost 直接读取 pricing.*，不会经过这里
		// 的倍率修改，因此显式向下传一个倍率，避免长上下文场景下被漏乘。
		cacheCreationMultiplier = longCtxInputMultiplier
	}

	bd := &CostBreakdown{}
	// 分离图片输入 token 与文本输入 token（多模态 embedding、图片编辑等图文不同价场景）。
	// InputCost 仅计文本输入，图片输入费用单独记入 ImageInputCost，便于对账；总额不变。
	// ImageInputTokens 为 0 时（绝大多数 chat/vision 流量）走原始单价路径，行为不变。
	if tokens.ImageInputTokens > 0 {
		imageInputTokens := tokens.ImageInputTokens
		textInputTokens := tokens.InputTokens - imageInputTokens
		if textInputTokens < 0 {
			textInputTokens = 0
			imageInputTokens = tokens.InputTokens
		}
		imageInputPrice := pricing.ImageInputPricePerToken
		if imageInputPrice == 0 && !pricing.ImageInputPriceExplicit {
			// 未配置图片输入档时回退到文本 input 价（已含 priority / 长上下文调整）
			imageInputPrice = inputPrice
		}
		bd.InputCost = float64(textInputTokens) * inputPrice
		bd.ImageInputCost = float64(imageInputTokens) * imageInputPrice
	} else {
		bd.InputCost = float64(tokens.InputTokens) * inputPrice
	}

	// 分离图片输出 token 与文本输出 token
	textOutputTokens := tokens.OutputTokens - tokens.ImageOutputTokens
	if textOutputTokens < 0 {
		textOutputTokens = 0
	}
	bd.OutputCost = float64(textOutputTokens) * outputPrice

	// 图片输出 token 费用（独立费率）
	if tokens.ImageOutputTokens > 0 {
		imgPrice := pricing.ImageOutputPricePerToken
		if imgPrice == 0 && !pricing.ImageOutputPriceExplicit {
			imgPrice = outputPrice
		}
		bd.ImageOutputCost = float64(tokens.ImageOutputTokens) * imgPrice
	}

	// 缓存创建费用
	bd.CacheCreationCost = s.computeCacheCreationCost(cacheCreationPricing, tokens, cacheCreationPrice, cacheCreationMultiplier)

	bd.CacheReadCost = float64(tokens.CacheReadTokens) * cacheReadPrice
	if imageCached := min(max(tokens.ImageCacheReadTokens, 0), max(tokens.CacheReadTokens, 0)); imageCached > 0 && pricing.ImageCacheReadPricePerToken > 0 {
		bd.CacheReadCost = float64(tokens.CacheReadTokens-imageCached)*cacheReadPrice + float64(imageCached)*pricing.ImageCacheReadPricePerToken
	}

	bd.InputCost *= inputTierMultiplier
	bd.ImageInputCost *= imageInputTierMultiplier
	bd.OutputCost *= outputTierMultiplier
	bd.ImageOutputCost *= imageOutputTierMultiplier
	bd.CacheCreationCost *= cacheCreationTierMultiplier
	bd.CacheReadCost *= cacheReadTierMultiplier

	bd.TotalCost = bd.InputCost + bd.ImageInputCost + bd.OutputCost + bd.ImageOutputCost +
		bd.CacheCreationCost + bd.CacheReadCost
	bd.ActualCost = bd.TotalCost * rateMultiplier
	bd.LongContextBillingApplied = baselineCost != nil && bd.ActualCost > baselineCost.ActualCost

	return bd
}

// computeCacheCreationCost handles OpenAI 30m/12h, Anthropic 5m/1h, or aggregate writes.
// multiplier 用于长上下文等场景下的整体价格缩放（普通调用传 1.0 即可）。
func (s *BillingService) computeCacheCreationCost(pricing *ModelPricing, tokens UsageTokens, price, multiplier float64) float64 {
	if cost, ok := openAICacheCreationTTLCost(tokens, price, pricing.CacheCreation12hPricePerToken); ok {
		return cost * multiplier
	}
	totalTokens := tokens.CacheCreationTokens
	reportedClassifiedTokens := tokens.CacheCreation5mTokens + tokens.CacheCreation1hTokens
	if totalTokens <= 0 && reportedClassifiedTokens > 0 {
		// Some providers return only the ephemeral duration breakdown.
		totalTokens = reportedClassifiedTokens
	}

	if pricing.SupportsCacheBreakdown && (pricing.CacheCreation5mPrice > 0 || pricing.CacheCreation1hPrice > 0) {
		cacheCreation5mTokens, cacheCreation1hTokens := normalizeCacheCreationBreakdown(tokens)
		if cacheCreation5mTokens == 0 && cacheCreation1hTokens == 0 && tokens.CacheCreationTokens > 0 {
			// API 未返回 ephemeral 明细，回退到全部按 5m 单价计费
			return float64(totalTokens) * pricing.CacheCreation5mPrice * multiplier
		}
		// If the aggregate exceeds the normalized detail, conservatively price
		// the unclassified remainder at the 5m/base cache-write tier. Never
		// subtract when a provider reports detail greater than its aggregate.
		unclassifiedTokens := totalTokens - cacheCreation5mTokens - cacheCreation1hTokens
		if unclassifiedTokens < 0 {
			unclassifiedTokens = 0
		}
		return float64(cacheCreation5mTokens+unclassifiedTokens)*pricing.CacheCreation5mPrice*multiplier +
			float64(cacheCreation1hTokens)*pricing.CacheCreation1hPrice*multiplier
	}
	return float64(totalTokens) * price * multiplier
}

func allocateCacheCreationBillingTokens(tokens UsageTokens) (int, int) {
	cacheCreation5mTokens, cacheCreation1hTokens := normalizeCacheCreationBreakdown(tokens)
	if tokens.CacheCreationTokens > 0 {
		cacheCreation5mTokens += tokens.CacheCreationTokens - cacheCreation5mTokens - cacheCreation1hTokens
	}
	return cacheCreation5mTokens, cacheCreation1hTokens
}

// OpenAI's two write buckets are disjoint and exhaustive. Do not add the
// aggregate again or reuse the Anthropic 5m/1h buckets. Invalid or unknown
// breakdowns fall back to the aggregate's existing price.
func openAICacheCreationTTLCost(tokens UsageTokens, shortPrice float64, longPrice *float64) (float64, bool) {
	a, b := tokens.CacheCreation30mTokens, tokens.CacheCreation12hTokens
	if tokens.CacheCreationTokens <= 0 || a < 0 || b < 0 || a > tokens.CacheCreationTokens || b != tokens.CacheCreationTokens-a {
		return 0, false
	}
	p := shortPrice
	if longPrice != nil {
		p = *longPrice
	}
	return float64(a)*shortPrice + float64(b)*p, true
}

// normalizeCacheCreationBreakdown caps contradictory 5m/1h details at an explicitly
// positive aggregate while retaining their reported ratio as closely as integer tokens allow.
func normalizeCacheCreationBreakdown(tokens UsageTokens) (int, int) {
	cacheCreation5mTokens := tokens.CacheCreation5mTokens
	cacheCreation1hTokens := tokens.CacheCreation1hTokens
	aggregate := tokens.CacheCreationTokens
	if cacheCreation5mTokens < 0 {
		cacheCreation5mTokens = 0
	}
	if cacheCreation1hTokens < 0 {
		cacheCreation1hTokens = 0
	}
	if aggregate <= 0 || (cacheCreation5mTokens <= aggregate && cacheCreation1hTokens <= aggregate-cacheCreation5mTokens) {
		return cacheCreation5mTokens, cacheCreation1hTokens
	}

	detailTotal := float64(cacheCreation5mTokens) + float64(cacheCreation1hTokens)
	normalized5mTokens := math.Round(float64(aggregate) * float64(cacheCreation5mTokens) / detailTotal)
	if normalized5mTokens >= float64(aggregate) {
		cacheCreation5mTokens = aggregate
	} else {
		cacheCreation5mTokens = int(normalized5mTokens)
	}
	return cacheCreation5mTokens, aggregate - cacheCreation5mTokens
}

// calculatePerRequestCost 按次/图片计费
func (s *BillingService) calculatePerRequestCost(resolved *ResolvedPricing, input CostInput) (*CostBreakdown, error) {
	units := input.UsageUnits
	if units <= 0 {
		count := input.RequestCount
		if count <= 0 {
			count = 1
		}
		units = float64(count)
	}

	var (
		unitPrice float64
		found     bool
	)
	if input.SizeTier != "" {
		unitPrice, found = input.Resolver.LookupRequestTierPrice(resolved, input.SizeTier)
	}
	// 尺寸档未命中（或无尺寸档）时按上下文分档匹配：渠道按次价只配了上下文分档时，
	// 图片请求也要能命中（上游 3ce09c8af）。上下文查找会跳过带 label 的尺寸档，
	// 不会让 4K 请求误命中 1K 档。
	if !found {
		totalContext := input.Tokens.InputTokens + input.Tokens.CacheCreationTokens + input.Tokens.CacheReadTokens
		unitPrice, found = input.Resolver.LookupRequestTierPriceByContext(resolved, totalContext)
	}

	// 仅在层级未命中时回退默认价。显式 0 是有效免费配置，不能继续 fallback。
	if !found && resolved.DefaultPerRequestPriceSet {
		unitPrice = resolved.DefaultPerRequestPrice
		found = true
	}
	if !found {
		return nil, fmt.Errorf(
			"%w for model=%s billing_mode=%s size_tier=%q",
			ErrModelPricingUnavailable,
			input.Model,
			resolved.Mode,
			input.SizeTier,
		)
	}
	if !isFiniteNonNegativePrice(unitPrice) {
		return nil, fmt.Errorf(
			"%w: invalid per-request price for model=%s billing_mode=%s size_tier=%q",
			ErrModelPricingUnavailable,
			input.Model,
			resolved.Mode,
			input.SizeTier,
		)
	}

	totalCost := unitPrice * units
	actualCost := totalCost * input.RateMultiplier

	return &CostBreakdown{
		TotalCost:  totalCost,
		ActualCost: actualCost,
	}, nil
}

// CalculateCost 计算使用费用
func (s *BillingService) CalculateCost(model string, tokens UsageTokens, rateMultiplier float64) (*CostBreakdown, error) {
	return s.calculateCostInternal(model, tokens, rateMultiplier, "", nil)
}

func (s *BillingService) CalculateCostWithServiceTier(model string, tokens UsageTokens, rateMultiplier float64, serviceTier string) (*CostBreakdown, error) {
	return s.calculateCostInternal(model, tokens, rateMultiplier, serviceTier, nil)
}

func (s *BillingService) CalculateCostWithServiceTierForPlatform(platform, model string, tokens UsageTokens, rateMultiplier float64, serviceTier string) (*CostBreakdown, error) {
	return s.calculateCostInternalForPlatform(platform, model, tokens, rateMultiplier, serviceTier, nil, true)
}

func (s *BillingService) calculateCostInternal(model string, tokens UsageTokens, rateMultiplier float64, serviceTier string, channelPricing *ChannelModelPricing) (*CostBreakdown, error) {
	return s.calculateCostInternalForPlatform("", model, tokens, rateMultiplier, serviceTier, channelPricing, true)
}

func (s *BillingService) calculateCostInternalForPlatform(
	platform string,
	model string,
	tokens UsageTokens,
	rateMultiplier float64,
	serviceTier string,
	channelPricing *ChannelModelPricing,
	longContextBillingEnabled bool,
) (*CostBreakdown, error) {
	var pricing *ModelPricing
	var err error
	if channelPricing != nil {
		pricing, err = s.GetModelPricingWithChannelForPlatform(platform, model, channelPricing)
	} else {
		pricing, err = s.GetModelPricingForPlatform(platform, model)
	}
	if err != nil {
		return nil, err
	}
	return s.computeTokenBreakdownValidated(
		model,
		pricing,
		tokens,
		rateMultiplier,
		serviceTier,
		longContextBillingEnabled,
	)
}

// applyModelSpecificPricingPolicy 对目录数据做模型特定修正：DeepSeek 官方价
// 强制覆盖；GPT-5.6 缺 cache_write 价时按官方规则补 1.25 倍输入价；Fast/priority
// 档按业务倍率改写（本地/远程目录的 priority 价可能沿用官方旧口径）。长上下文
// 阶梯不在此处补齐：一律由目录数据（above_XXXk 折算或显式 long_context_* 字段）
// 驱动。强制 DeepSeek 官方价且无显式计费时点（峰谷倍率按当前时刻判定），
// 供无既有时点的策略修正场景与测试使用；计费/展示主路径分别经
// calculateTokenCost 与 getModelPricingForPlatforms 显式传时点，分组/渠道自定义定价
// 用 applyModelSpecificPricingPolicyEx 关闭强制，保留运营者配置。
func (s *BillingService) applyModelSpecificPricingPolicy(model string, pricing *ModelPricing) *ModelPricing {
	return s.applyModelSpecificPricingPolicyEx(model, pricing, true, time.Time{})
}

// applyModelSpecificPricingPolicyEx 与 applyModelSpecificPricingPolicy 相同，
// 但由调用方控制是否强制 DeepSeek 官方价（forceDeepSeekRates），并显式传入
// 计费时点 pricingAt（零值表示按当前时刻判定）。
// GPT-6.2 Ultrafast 按请求时点计算。
// calculateTokenCost 对分组/渠道自定义定价（Source 非 LiteLLM）传 false：
// 强制覆盖会把运营者配置的售价盖回官方价，违反自定义定价语义。
func (s *BillingService) applyModelSpecificPricingPolicyEx(model string, pricing *ModelPricing, forceDeepSeekRates bool, pricingAt time.Time) *ModelPricing {
	if pricing == nil {
		return nil
	}
	// DeepSeek 模型：目录/回退数据使用官方低谷价；override_file 显式覆盖的字段保留。
	// （Flash 三档为 2026-09-10 官方降价后口径）。这是覆盖远端旧价的关键——远端
	// 仓库不可改，生产会先拉到旧价（实测为低谷价的 2 倍），必须在此兜底修正；
	// 克隆后再覆盖，避免污染共享 fallbackPrices 指针。OperatorOverride 时不覆盖：
	// 管理端已显式定过价，强制改写会盖掉运营者的手动配置。
	// 档位判定：含 "deepseek-v4-pro" 的版本化名称（如 deepseek-v4-pro-0813）归 pro 档，
	// 其余 deepseek-*（含已停服的 chat/reasoner 与未知型号）统一归 flash 档，
	// 避免未知/新增 SKU 因无匹配分支而计费中断。
	// 官方后续保留了 Pro 服务及其计费方式，Pro 不按日期切换成 Flash 价。
	// 高峰时段倍率不在本函数处理，由调用方通过 OfficialTimePricing 标记，
	// 交给 resolvedTokenTimeMultiplier 对整个 CostBreakdown 统一叠加
	// （分组/渠道自定义定价不叠加）。
	if forceDeepSeekRates && !pricing.OperatorOverride && isDeepSeekModel(model) {
		cloned := *pricing
		inputPrice, outputPrice, cacheReadPrice := deepseekFlashOffPeakInputPrice, deepseekFlashOffPeakOutputPrice, deepseekFlashOffPeakCacheRead
		if isDeepSeekProModel(model) {
			inputPrice, outputPrice, cacheReadPrice = deepseekProOffPeakInputPrice, deepseekProOffPeakOutputPrice, deepseekProOffPeakCacheRead
		}
		if !cloned.priceOverrides.input {
			cloned.InputPricePerToken = inputPrice
		}
		if !cloned.priceOverrides.output {
			cloned.OutputPricePerToken = outputPrice
		}
		if !cloned.priceOverrides.cacheRead {
			cloned.CacheReadPricePerToken = cacheReadPrice
		}
		cloned.OfficialTimePricing = true
		cloned.OfficialTimeBaseIsOffPeak = true
		return &cloned
	}
	normalized := normalizeKnownOpenAICodexModel(model)
	usesCacheWritePremium := isOpenAIGPT56Model(normalized) || isOpenAIGPT6AstraModel(normalized) || (openai.IsGPT6SolOrLunaModelSpelling(normalized) || openai.IsGPT61SolModelSpelling(normalized) || openai.IsGPT61TerraModelSpelling(normalized) || openai.GPT62ModelID(normalized) != "" || openai.GPT63ModelID(normalized) != "")
	needsCacheCreationPolicy := usesCacheWritePremium && !pricing.CacheCreationPriceExplicit && (pricing.CacheCreationPricePerToken <= 0 ||
		(pricing.InputPricePerTokenPriority > 0 && pricing.CacheCreationPricePerTokenPriority <= 0))
	fastRatio := openAIModelFastPricingRatio(normalized)
	needsOpusFastMultiplier := pricing.FastMultiplier == nil && (claude.IsOpus55(model) || claude.Claude56ModelID(model) == "claude-opus-5-6")
	if !needsCacheCreationPolicy && fastRatio <= 0 && !needsOpusFastMultiplier {
		return pricing
	}
	cloned := *pricing
	if openAIModelSupportsUltrafast(normalized) {
		cloned.UltrafastMultiplier = openAIUltrafastMultiplier(normalized, pricingAt)
	}
	if needsOpusFastMultiplier {
		multiplier := 2.0
		cloned.FastMultiplier = &multiplier
	}
	if usesCacheWritePremium && !cloned.CacheCreationPriceExplicit {
		if cloned.CacheCreationPricePerToken <= 0 {
			cloned.CacheCreationPricePerToken = cloned.InputPricePerToken * 1.25
		}
		if cloned.CacheCreationPricePerTokenPriority <= 0 {
			cloned.CacheCreationPricePerTokenPriority = cloned.InputPricePerTokenPriority * 1.25
		}
	}
	if usesCacheWritePremium && cloned.CacheCreation12hPricePerToken == nil && (forceDeepSeekRates || !cloned.CacheCreationPriceExplicit) {
		price := cloned.InputPricePerToken * 2.5
		cloned.CacheCreation12hPricePerToken = &price
	}
	if fastRatio > 0 {
		enforceOpenAIFastPricingRatio(&cloned, fastRatio)
		if (openai.IsGPT6SolOrLunaModelSpelling(normalized) || openai.IsGPT61SolModelSpelling(normalized) || openai.IsGPT61TerraModelSpelling(normalized) || openai.GPT62ModelID(normalized) != "" || openai.GPT63ModelID(normalized) != "") && cloned.CacheCreationPriceExplicit {
			cloned.CacheCreationPricePerTokenPriority = cloned.CacheCreationPricePerToken * fastRatio
		}
	}
	return &cloned
}

// openAIModelFastPricingRatio 返回业务口径下 OpenAI GPT 模型 Fast/priority
// 的标准价倍率：gpt-5.6 / gpt-6-astra / gpt-5.4 为 2x，gpt-5.5 为 2.5x。未定义 Fast
// 档的模型（如 gpt-5.5-pro、gpt-5.4-mini/nano）返回 0。
func openAIModelFastPricingRatio(normalized string) float64 {
	switch normalized {
	case "gpt-5.4", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-6-astra", "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna":
		return 2.0
	case "gpt-5.5":
		return 2.5
	default:
		if isOpenAIGPT6AstraModel(normalized) {
			return 2.0
		}
		return 0
	}
}

// enforceOpenAIFastPricingRatio 把 priority 档价格改写为「标准价 × ratio」。
// 本地/远程 LiteLLM 目录可能只带官方旧口径（如 gpt-5.5 priority 仍标 2x），
// 直接采用会导致 Fast 模式少计费；这里按业务倍率兜底修正，且对已正确的
// fallback 条目（2x/2.5x）是幂等的。computeTokenBreakdown 在 priority 价格
// 存在时走显式档位价、不再叠加通用 tier 倍率，因此不会重复乘价。
func enforceOpenAIFastPricingRatio(pricing *ModelPricing, ratio float64) {
	if pricing == nil || ratio <= 0 {
		return
	}
	pricing.InputPricePerTokenPriority = pricing.InputPricePerToken * ratio
	pricing.OutputPricePerTokenPriority = pricing.OutputPricePerToken * ratio
	if pricing.CacheReadPricePerToken > 0 {
		pricing.CacheReadPricePerTokenPriority = pricing.CacheReadPricePerToken * ratio
	}
	if pricing.CacheCreationPricePerToken > 0 {
		pricing.CacheCreationPricePerTokenPriority = pricing.CacheCreationPricePerToken * ratio
	}
}

// longContextMultiplierOrOne 把未配置（≤0）的长上下文倍率归一为 1。
func longContextMultiplierOrOne(m float64) float64 {
	if m <= 0 {
		return 1
	}
	return m
}

func (s *BillingService) shouldApplySessionLongContextPricing(tokens UsageTokens, pricing *ModelPricing) bool {
	if pricing == nil || pricing.LongContextInputThreshold <= 0 {
		return false
	}
	if pricing.LongContextInputMultiplier <= 1 && pricing.LongContextOutputMultiplier <= 1 {
		return false
	}
	totalInputTokens := tokens.InputTokens + tokens.CacheCreationTokens + tokens.CacheReadTokens
	if pricing.LongContextThresholdInclusive {
		return totalInputTokens >= pricing.LongContextInputThreshold
	}
	return totalInputTokens > pricing.LongContextInputThreshold
}

// CalculateCostWithConfig 使用配置中的默认倍率计算费用
func (s *BillingService) CalculateCostWithConfig(model string, tokens UsageTokens) (*CostBreakdown, error) {
	multiplier := s.cfg.Default.RateMultiplier
	if multiplier <= 0 {
		multiplier = 1.0
	}
	return s.CalculateCost(model, tokens, multiplier)
}

// ListSupportedModels 列出所有支持的模型（现在总是返回true，因为有模糊匹配）
func (s *BillingService) ListSupportedModels() []string {
	models := make([]string, 0)
	// 返回回退价格支持的模型系列
	for model := range s.fallbackPrices {
		models = append(models, model)
	}
	return models
}

// IsModelSupported 检查模型是否支持（现在总是返回true，因为有模糊匹配回退）
func (s *BillingService) IsModelSupported(model string) bool {
	// 所有Claude模型都有回退价格支持
	modelLower := strings.ToLower(model)
	return strings.Contains(modelLower, "claude") ||
		strings.Contains(modelLower, "opus") ||
		strings.Contains(modelLower, "sonnet") ||
		strings.Contains(modelLower, "haiku") ||
		normalizeGLMBillingModel(modelLower) != ""
}

// GetEstimatedCost 估算费用（用于前端展示）
func (s *BillingService) GetEstimatedCost(model string, estimatedInputTokens, estimatedOutputTokens int) (float64, error) {
	tokens := UsageTokens{
		InputTokens:  estimatedInputTokens,
		OutputTokens: estimatedOutputTokens,
	}

	breakdown, err := s.CalculateCostWithConfig(model, tokens)
	if err != nil {
		return 0, err
	}

	return breakdown.ActualCost, nil
}

// GetPricingServiceStatus 获取价格服务状态
func (s *BillingService) GetPricingServiceStatus() map[string]any {
	if s.pricingService != nil {
		return s.pricingService.GetStatus()
	}
	return map[string]any{
		"model_count":  len(s.fallbackPrices),
		"last_updated": "using fallback",
		"local_hash":   "N/A",
	}
}

// ForceUpdatePricing 强制更新价格数据
func (s *BillingService) ForceUpdatePricing() error {
	if s.pricingService != nil {
		return s.pricingService.ForceUpdate()
	}
	return fmt.Errorf("pricing service not initialized")
}

// ImagePriceConfig 图片计费配置
type ImagePriceConfig struct {
	Price1K *float64 // 1K 尺寸价格（nil 表示使用默认值）
	Price2K *float64 // 2K 尺寸价格（nil 表示使用默认值）
	Price4K *float64 // 4K 尺寸价格（nil 表示使用默认值）
	Price8K *float64 // 8K 尺寸价格（nil 表示使用默认值）
}

// VideoPriceConfig 视频生成计费配置。所有价格均为**每秒**单价（USD/s），与 xAI 官方计费口径一致。
type VideoPriceConfig struct {
	Price480P  *float64 // 480p 每秒价格（nil 表示使用默认值）
	Price720P  *float64 // 720p 每秒价格（nil 表示使用默认值）
	Price1080P *float64 // 1080p 每秒价格（nil 表示使用默认值）
	// ModelPrices is optional per-model-family override: family → resolution → USD/s.
	// When set for a model, it wins over Price* flat columns for that model only.
	ModelPrices map[string]map[string]float64
}

const (
	defaultImageGenerationPrice = 0.134

	defaultGrokImagineImagePrice1K        = 0.02
	defaultGrokImagineImagePrice2K        = 0.02
	defaultGrokImagineImageQualityPrice1K = 0.05
	defaultGrokImagineImageQualityPrice2K = 0.07
	defaultGrokImagineImage20Price1K      = 0.06 // default quality is Medium
	defaultGrokImagineImage20Price2K      = 0.08

	// 视频默认价为 xAI 官方**每秒**输出价格（USD/s），总价 = 每秒价 × 时长（秒）。
	defaultGrokImagineVideoPrice480P    = 0.05
	defaultGrokImagineVideoPrice720P    = 0.07
	defaultGrokImagineVideo15Price480P  = 0.08
	defaultGrokImagineVideo15Price720P  = 0.14
	defaultGrokImagineVideo15Price1080P = 0.25

	// Codex alpha/search 网页搜索单次默认价：OpenAI 官方 web search 定价 $10/1000 次。
	defaultWebSearchPricePerCall = 0.01

	// xAI server-side web/X search and code execution are $5/1000 calls.
	defaultSearchPricePer1k = 5.0

	// Generic realtime defaults to think-fast-1.0; think-fast-2.0 can be
	// configured independently through per-model group/channel pricing.
	defaultAudioRealtimePricePerMin     = 0.05
	defaultAudioTTSPricePerMillionChars = 15.0
	defaultAudioSTTPricePerHour         = 0.10
)

// CalculateWebSearchCost 计算 Codex alpha/search 网页搜索按次费用。
// callCount: 搜索调用次数（每次请求为 1）
// groupPrice: 分组配置的单次价格（nil 表示使用默认价 0.01；0 表示免费）
// rateMultiplier: 分组费率倍数
func (s *BillingService) CalculateWebSearchCost(callCount int, groupPrice *float64, rateMultiplier float64) *CostBreakdown {
	if callCount <= 0 {
		return &CostBreakdown{}
	}
	unitPrice := defaultWebSearchPricePerCall
	if groupPrice != nil && isFiniteNonNegativePrice(*groupPrice) {
		unitPrice = *groupPrice
	}
	totalCost := unitPrice * float64(callCount)

	// 应用倍率（保存时强制 > 0；负数按 0 处理避免按 1x 误扣）
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  totalCost * rateMultiplier,
		BillingMode: string(BillingModePerRequest),
	}
}

// CalculateSearchCost bills search/tool invocations (e.g. web_search) per 1k calls.
// groupPricePer1k: nil → defaultSearchPricePer1k; explicit 0 → free; >0 → that rate.
func (s *BillingService) CalculateSearchCost(numCalls int, groupPricePer1k *float64, rateMultiplier float64) *CostBreakdown {
	if numCalls <= 0 {
		return &CostBreakdown{}
	}
	pricePer1k := defaultSearchPricePer1k
	if groupPricePer1k != nil {
		if *groupPricePer1k < 0 {
			return &CostBreakdown{}
		}
		pricePer1k = *groupPricePer1k
	}
	if pricePer1k == 0 {
		return &CostBreakdown{}
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	unit := pricePer1k / 1000.0
	total := unit * float64(numCalls)
	return &CostBreakdown{
		TotalCost:   total,
		ActualCost:  total * rateMultiplier,
		BillingMode: string(BillingModePerRequest),
	}
}

type audioPriceConfig struct {
	RealtimePerMin *float64
	TTSPerMChars   *float64
	STTPerHour     *float64
}

// CalculateAudioCost supports realtime (per min), tts (per M chars), stt (per hr).
// Missing group prices use defaults; explicit 0 means free for that mode.
func (s *BillingService) CalculateAudioCost(mode string, durationOrUnits float64, groupConfig *audioPriceConfig, rateMultiplier float64) *CostBreakdown {
	if durationOrUnits <= 0 {
		return &CostBreakdown{}
	}
	var unitPrice float64
	switch strings.ToLower(mode) {
	case "realtime":
		unitPrice = defaultAudioRealtimePricePerMin
		if groupConfig != nil && groupConfig.RealtimePerMin != nil {
			unitPrice = *groupConfig.RealtimePerMin
		}
	case "tts":
		unitPrice = defaultAudioTTSPricePerMillionChars
		if groupConfig != nil && groupConfig.TTSPerMChars != nil {
			unitPrice = *groupConfig.TTSPerMChars
		}
	case "stt":
		unitPrice = defaultAudioSTTPricePerHour
		if groupConfig != nil && groupConfig.STTPerHour != nil {
			unitPrice = *groupConfig.STTPerHour
		}
	default:
		return &CostBreakdown{}
	}
	if unitPrice <= 0 {
		return &CostBreakdown{}
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	total := unitPrice * durationOrUnits
	return &CostBreakdown{
		TotalCost:   total,
		ActualCost:  total * rateMultiplier,
		BillingMode: string(BillingModePerRequest),
	}
}

// CalculateImageCost 计算图片生成费用
// model: 请求的模型名称（用于获取配置化模型价格目录默认价格）
// imageSize: 图片尺寸 "1K", "2K", "4K", "8K"
// imageCount: 生成的图片数量
// groupConfig: 分组配置的价格（可能为 nil，表示使用默认值）
// rateMultiplier: 费率倍数
func (s *BillingService) CalculateImageCost(model string, imageSize string, imageCount int, groupConfig *ImagePriceConfig, rateMultiplier float64) *CostBreakdown {
	if imageCount <= 0 {
		return &CostBreakdown{}
	}
	imageSize = NormalizeImageBillingTierOrDefault(imageSize)

	// 获取单价
	unitPrice := s.getImageUnitPrice(model, imageSize, groupConfig)

	// 计算总费用
	totalCost := unitPrice * float64(imageCount)

	// 应用倍率（保存时强制 > 0；负数按 0 处理避免按 1x 误扣）
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	actualCost := totalCost * rateMultiplier

	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  actualCost,
		BillingMode: string(BillingModeImage),
	}
}

// CalculateImageCostStrict calculates image cost only when the actual output
// tier has a real price source. Unlike CalculateImageCost it never falls back
// to defaultImageGenerationPrice, which is a generic safety placeholder rather
// than a price for an arbitrary model.
func (s *BillingService) CalculateImageCostStrict(
	model string,
	imageSize string,
	imageCount int,
	groupConfig *ImagePriceConfig,
	rateMultiplier float64,
) (*CostBreakdown, error) {
	return s.CalculateImageCostStrictForPlatforms(nil, model, imageSize, imageCount, groupConfig, rateMultiplier)
}

func (s *BillingService) CalculateImageCostStrictForPlatforms(
	platforms []string,
	model string,
	imageSize string,
	imageCount int,
	groupConfig *ImagePriceConfig,
	rateMultiplier float64,
) (*CostBreakdown, error) {
	if imageCount <= 0 {
		return &CostBreakdown{}, nil
	}
	var err error
	imageSize, err = NormalizeImageBillingTierStrictOrDefault(imageSize)
	if err != nil {
		return nil, err
	}
	unitPrice, ok := s.strictImageUnitPriceForPlatforms(platforms, model, imageSize, groupConfig)
	if !ok {
		return nil, fmt.Errorf(
			"%w for image model %q tier %q",
			ErrModelPricingUnavailable,
			strings.TrimSpace(model),
			imageSize,
		)
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	totalCost := unitPrice * float64(imageCount)
	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  totalCost * rateMultiplier,
		BillingMode: string(BillingModeImage),
	}, nil
}

// ImageTokenUsage 是按 token 出图的用量分桶。用量记录的列不变，只换单价（方案 §3.4）：
// 输入侧（文本、图片、缓存读写）全按图片输入价，输出侧（图片、文字）全按图片输出价。
type ImageTokenUsage struct {
	TextInputTokens     int
	ImageInputTokens    int
	CacheReadTokens     int
	CacheCreationTokens int
	TextOutputTokens    int
	ImageOutputTokens   int
}

func (u ImageTokenUsage) clamped() ImageTokenUsage {
	return ImageTokenUsage{
		TextInputTokens:     max(u.TextInputTokens, 0),
		ImageInputTokens:    max(u.ImageInputTokens, 0),
		CacheReadTokens:     max(u.CacheReadTokens, 0),
		CacheCreationTokens: max(u.CacheCreationTokens, 0),
		TextOutputTokens:    max(u.TextOutputTokens, 0),
		ImageOutputTokens:   max(u.ImageOutputTokens, 0),
	}
}

// InputTokens 是全部输入 token（提示词 + 输入图 + 缓存读写）。
func (u ImageTokenUsage) InputTokens() int {
	u = u.clamped()
	return u.TextInputTokens + u.ImageInputTokens + u.CacheReadTokens + u.CacheCreationTokens
}

// OutputTokens 是全部输出 token（图片 + 文字）。
func (u ImageTokenUsage) OutputTokens() int {
	u = u.clamped()
	return u.TextOutputTokens + u.ImageOutputTokens
}

func imagePlanRowPricing(plan *ImageBillingPlan) *ModelPricing {
	if plan == nil || plan.channelPricing == nil {
		return nil
	}
	row := plan.channelPricing
	return &ModelPricing{
		FastMultiplier:               row.FastMultiplier,
		FlexMultiplier:               row.FlexMultiplier,
		MaxReasoningEffortMultiplier: row.MaxReasoningEffortMultiplier,
		ReasoningEffortMultipliers:   row.EffectiveReasoningEffortMultipliers(),
	}
}

// CalculateImageTokenCost 按两项价计算按 token 出图的费用（D2）：全部输入 × 图片输入价 +
// 全部输出 × 图片输出价。服务档：分组卡或渠道行配了 Fast/Flex 倍率用配置值，否则用
// serviceTierCostMultiplier；推理等级倍率与按张路径一致，取分组卡或渠道行的配置。
// rateMultiplier 是 token 倍率（含高峰因子）。
func (s *BillingService) CalculateImageTokenCost(
	plan *ImageBillingPlan,
	usage ImageTokenUsage,
	rateMultiplier float64,
	serviceTier, reasoningEffort string,
) (*CostBreakdown, error) {
	if plan == nil || plan.Mode != BillingModeToken {
		return nil, fmt.Errorf("%w: image token billing needs a token plan", ErrModelPricingUnavailable)
	}
	if !isFiniteNonNegativePrice(plan.ImageInputPrice) || !isFiniteNonNegativePrice(plan.ImageOutputPrice) {
		return nil, fmt.Errorf("%w: invalid image token price for model %s", ErrModelPricingUnavailable, plan.Model)
	}
	usage = usage.clamped()
	cost := &CostBreakdown{
		InputCost:         float64(usage.TextInputTokens) * plan.ImageInputPrice,
		ImageInputCost:    float64(usage.ImageInputTokens) * plan.ImageInputPrice,
		CacheReadCost:     float64(usage.CacheReadTokens) * plan.ImageInputPrice,
		CacheCreationCost: float64(usage.CacheCreationTokens) * plan.ImageInputPrice,
		OutputCost:        float64(usage.TextOutputTokens) * plan.ImageOutputPrice,
		ImageOutputCost:   float64(usage.ImageOutputTokens) * plan.ImageOutputPrice,
	}
	cost.TotalCost = cost.InputCost + cost.ImageInputCost + cost.CacheReadCost + cost.CacheCreationCost +
		cost.OutputCost + cost.ImageOutputCost
	rowPricing := imagePlanRowPricing(plan)
	applyCostBreakdownMultiplier(cost, configuredServiceTierMultiplier(serviceTier, rowPricing))
	applyCostBreakdownMultiplier(cost, maxReasoningEffortBillingMultiplier(plan.Model, reasoningEffort, rowPricing))
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	cost.ActualCost = cost.TotalCost * rateMultiplier
	cost.BillingMode = string(BillingModeToken)
	return cost, nil
}

// CalculateImagePerImageCost 按张计划的费用：张数 × 单价 × 图片倍率。单价来自分组卡或
// 渠道行时，与按次路径一样叠加该行的推理等级倍率。
func (s *BillingService) CalculateImagePerImageCost(
	plan *ImageBillingPlan,
	imageCount int,
	rateMultiplier float64,
	reasoningEffort string,
) (*CostBreakdown, error) {
	if plan == nil || plan.Mode != BillingModeImage {
		return nil, fmt.Errorf("%w: per-image billing needs a per-image plan", ErrModelPricingUnavailable)
	}
	if imageCount <= 0 {
		return nil, fmt.Errorf("%w: billable image count is missing", ErrModelPricingUnavailable)
	}
	if !isFiniteNonNegativePrice(plan.UnitPrice) {
		return nil, fmt.Errorf("%w: invalid per-image price for model %s", ErrModelPricingUnavailable, plan.Model)
	}
	cost := &CostBreakdown{TotalCost: plan.UnitPrice * float64(imageCount)}
	if rowPricing := imagePlanRowPricing(plan); rowPricing != nil {
		applyCostBreakdownMultiplier(cost, maxReasoningEffortBillingMultiplier(plan.Model, reasoningEffort, rowPricing))
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	cost.ActualCost = cost.TotalCost * rateMultiplier
	cost.BillingMode = string(BillingModeImage)
	if plan.channelPricing != nil && plan.channelPricing.BillingMode == BillingModePerRequest {
		// 单价来自按次档的分组卡或渠道行：用量记录沿用 per_request，与原先按次路径一致。
		cost.BillingMode = string(BillingModePerRequest)
	}
	return cost, nil
}

// CalculateVideoCost 计算视频生成费用（按秒计费，与 xAI 口径一致）。
// model: 请求的模型名称（用于获取默认价格）
// resolution: 视频分辨率 "480p", "720p", "1080p"
// videoCount: 生成的视频数量
// durationSeconds: 单个视频时长（秒），<=0 时按上游默认时长计
// groupConfig: 分组配置的每秒价格（可能为 nil，表示使用默认值）
// rateMultiplier: 费率倍数
func (s *BillingService) CalculateVideoCost(model string, resolution string, videoCount int, durationSeconds int, groupConfig *VideoPriceConfig, rateMultiplier float64) *CostBreakdown {
	if videoCount <= 0 {
		return &CostBreakdown{}
	}
	resolution = NormalizeVideoBillingResolutionOrDefault(resolution)
	durationSeconds = NormalizeVideoBillingDurationSecondsOrDefault(durationSeconds)

	perSecondPrice := s.getVideoUnitPrice(model, resolution, groupConfig)
	totalCost := perSecondPrice * float64(durationSeconds) * float64(videoCount)

	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	actualCost := totalCost * rateMultiplier

	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  actualCost,
		BillingMode: string(BillingModeVideo),
	}
}

// CalculateVideoCostStrict is the fail-loud settlement counterpart of the
// media admission guard. It requires a real price for the actual resolution
// and never turns an unknown video SKU into the generic image placeholder.
func (s *BillingService) CalculateVideoCostStrict(
	model string,
	resolution string,
	videoCount int,
	durationSeconds int,
	groupConfig *VideoPriceConfig,
	rateMultiplier float64,
) (*CostBreakdown, error) {
	if videoCount <= 0 {
		return &CostBreakdown{}, nil
	}
	normalizedResolution, err := NormalizeVideoBillingResolutionStrictOrDefault(resolution)
	if err != nil {
		return nil, err
	}
	resolution = normalizedResolution
	durationSeconds = NormalizeVideoBillingDurationSecondsOrDefault(durationSeconds)
	perSecondPrice, ok := s.strictVideoUnitPrice(model, resolution, groupConfig)
	if !ok {
		return nil, fmt.Errorf(
			"%w for video model %q tier %q",
			ErrModelPricingUnavailable,
			strings.TrimSpace(model),
			resolution,
		)
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	totalCost := perSecondPrice * float64(durationSeconds) * float64(videoCount)
	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  totalCost * rateMultiplier,
		BillingMode: string(BillingModeVideo),
	}, nil
}

// strictImageUnitPriceForPlatforms resolves only explicit group pricing, exact hard-coded
// SKUs, or an exact catalog entry. The bool distinguishes an explicitly
// configured zero price from a missing price.
func (s *BillingService) strictImageUnitPriceForPlatforms(
	platforms []string,
	model string,
	imageSize string,
	groupConfig *ImagePriceConfig,
) (float64, bool) {
	var err error
	imageSize, err = NormalizeImageBillingTierStrictOrDefault(imageSize)
	if err != nil {
		return 0, false
	}
	if groupConfig != nil {
		var configured *float64
		switch imageSize {
		case ImageBillingSize1K:
			configured = groupConfig.Price1K
		case ImageBillingSize2K:
			configured = groupConfig.Price2K
		case ImageBillingSize4K:
			configured = groupConfig.Price4K
		case ImageBillingSize8K:
			configured = groupConfig.Price8K
		}
		if validConfiguredPrice(configured) {
			return *configured, true
		}
	}

	if price, ok := s.strictCatalogImageTierPriceForPlatforms(platforms, model, imageSize); ok {
		return price, true
	}
	if price, ok := builtinPerImageTierPrice(model, imageSize); ok {
		return price, true
	}
	basePrice, ok := s.strictCatalogMediaBasePriceForPlatforms(platforms, model)
	if !ok {
		return 0, false
	}
	switch imageSize {
	case ImageBillingSize2K:
		return basePrice * 1.5, true
	case ImageBillingSize4K:
		return basePrice * 2, true
	case ImageBillingSize8K:
		return basePrice * 4, true
	default:
		return basePrice, true
	}
}

func (s *BillingService) strictCatalogImageTierPriceForPlatforms(platforms []string, model, tier string) (float64, bool) {
	if s == nil || s.pricingService == nil {
		return 0, false
	}
	entry := s.pricingService.LookupModelPricingStrictForPlatforms(platforms, strings.TrimSpace(model))
	if entry == nil {
		return 0, false
	}
	for _, interval := range entry.Intervals {
		if strings.EqualFold(strings.TrimSpace(interval.TierLabel), tier) && validConfiguredPrice(interval.PerRequestPrice) {
			return *interval.PerRequestPrice, true
		}
	}
	if price, ok := publishedCatalogImageTierPrice(entry, model, tier); ok {
		return price, true
	}
	if !isFiniteNonNegativePrice(entry.OutputCostPerImage) ||
		(entry.OutputCostPerImage == 0 && !entry.OutputCostPerImageExplicit) {
		return 0, false
	}
	switch tier {
	case ImageBillingSize2K:
		return entry.OutputCostPerImage * 1.5, true
	case ImageBillingSize4K:
		return entry.OutputCostPerImage * 2, true
	case ImageBillingSize8K:
		return entry.OutputCostPerImage * 4, true
	default:
		return entry.OutputCostPerImage, true
	}
}

func (s *BillingService) strictVideoUnitPrice(
	model string,
	resolution string,
	groupConfig *VideoPriceConfig,
) (float64, bool) {
	normalizedResolution, err := NormalizeVideoBillingResolutionStrictOrDefault(resolution)
	if err != nil {
		return 0, false
	}
	resolution = normalizedResolution
	if groupConfig != nil {
		var configured *float64
		switch resolution {
		case VideoBillingResolution480P:
			configured = groupConfig.Price480P
		case VideoBillingResolution720P:
			configured = groupConfig.Price720P
		case VideoBillingResolution1080P:
			configured = groupConfig.Price1080P
		}
		if validConfiguredPrice(configured) {
			return *configured, true
		}
	}

	if price, ok := getDefaultGrokImagineVideoPrice(model, resolution); ok {
		return price, true
	}
	// The bundled catalog exposes output_cost_per_image but no video-per-second
	// field. Treating an image price as a video price is an inference, not a
	// real source. Video therefore requires an explicit group/channel tier or
	// an exact hard-coded video SKU.
	return 0, false
}

func (s *BillingService) strictCatalogMediaBasePriceForPlatforms(platforms []string, model string) (float64, bool) {
	if s == nil || s.pricingService == nil {
		return 0, false
	}
	pricing := s.pricingService.LookupModelPricingStrictForPlatforms(platforms, strings.TrimSpace(model))
	if pricing == nil || !isFiniteNonNegativePrice(pricing.OutputCostPerImage) ||
		(pricing.OutputCostPerImage == 0 && !pricing.OutputCostPerImageExplicit) {
		return 0, false
	}
	return pricing.OutputCostPerImage, true
}

// getImageUnitPrice 获取图片单价
func (s *BillingService) getImageUnitPrice(model string, imageSize string, groupConfig *ImagePriceConfig) float64 {
	// 优先使用分组配置的价格
	if groupConfig != nil {
		switch imageSize {
		case "1K":
			if groupConfig.Price1K != nil && isFiniteNonNegativePrice(*groupConfig.Price1K) {
				return *groupConfig.Price1K
			}
		case "2K":
			if groupConfig.Price2K != nil && isFiniteNonNegativePrice(*groupConfig.Price2K) {
				return *groupConfig.Price2K
			}
		case "4K":
			if groupConfig.Price4K != nil && isFiniteNonNegativePrice(*groupConfig.Price4K) {
				return *groupConfig.Price4K
			}
		case "8K":
			if groupConfig.Price8K != nil {
				return *groupConfig.Price8K
			}
		}
	}

	// 回退到配置化模型价格目录默认价格
	return s.getDefaultImagePrice(model, imageSize)
}

func (s *BillingService) getVideoUnitPrice(model string, resolution string, groupConfig *VideoPriceConfig) float64 {
	// Order: (a) per-model map (b) flat group video_price_* (c) model-aware code defaults.
	if groupConfig != nil {
		if price := LookupVideoModelPrice(groupConfig.ModelPrices, model, resolution); price != nil {
			return *price
		}
		switch NormalizeVideoBillingResolutionOrDefault(resolution) {
		case VideoBillingResolution480P:
			if groupConfig.Price480P != nil && isFiniteNonNegativePrice(*groupConfig.Price480P) {
				return *groupConfig.Price480P
			}
		case VideoBillingResolution720P:
			if groupConfig.Price720P != nil && isFiniteNonNegativePrice(*groupConfig.Price720P) {
				return *groupConfig.Price720P
			}
		case VideoBillingResolution1080P:
			if groupConfig.Price1080P != nil && isFiniteNonNegativePrice(*groupConfig.Price1080P) {
				return *groupConfig.Price1080P
			}
		}
	}

	return s.getDefaultVideoPrice(model, resolution)
}

// getDefaultImagePrice 获取配置化模型价格目录默认图片价格。
func (s *BillingService) getDefaultImagePrice(model string, imageSize string) float64 {
	basePrice := 0.0
	priceConfigured := false
	var pricing *ModelPriceEntry

	if s.pricingService != nil {
		pricing = s.pricingService.GetModelPricing(model)
		if pricing != nil {
			for _, interval := range pricing.Intervals {
				if strings.EqualFold(strings.TrimSpace(interval.TierLabel), imageSize) && validConfiguredPrice(interval.PerRequestPrice) {
					return *interval.PerRequestPrice
				}
			}
			if price, ok := publishedCatalogImageTierPrice(pricing, model, imageSize); ok {
				return price
			}
		}
		if pricing != nil && isFiniteNonNegativePrice(pricing.OutputCostPerImage) &&
			(pricing.OutputCostPerImage > 0 || pricing.OutputCostPerImageExplicit) {
			basePrice = pricing.OutputCostPerImage
			priceConfigured = true
		}
	}
	if priceConfigured {
		if imageSize == ImageBillingSize2K {
			return basePrice * 1.5
		}
		if imageSize == ImageBillingSize4K {
			return basePrice * 2
		}
		if imageSize == ImageBillingSize8K {
			return basePrice * 4
		}
		return basePrice
	}
	if price, ok := builtinPerImageTierPrice(model, imageSize); ok {
		return price
	}

	// 如果没有找到价格，使用硬编码默认值（$0.134，来自 gemini-3-pro-image-preview）
	if !priceConfigured {
		basePrice = defaultImageGenerationPrice
	}

	// 2K 尺寸 1.5 倍，4K 尺寸翻倍，8K 尺寸 4 倍
	if imageSize == "2K" {
		return basePrice * 1.5
	}
	if imageSize == "4K" {
		return basePrice * 2
	}
	if imageSize == "8K" {
		return basePrice * 4
	}

	return basePrice
}

func isGeminiNanoBanana3Model(model string) bool {
	normalized := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	return normalized == "gemini-nano-banana-3" || strings.HasPrefix(normalized, "gemini-nano-banana-3-")
}

func getDefaultGeminiNanoBanana3ImagePrice(model string, imageSize string) (float64, bool) {
	if !isGeminiNanoBanana3Model(model) {
		return 0, false
	}
	switch NormalizeImageBillingTierOrDefault(imageSize) {
	case ImageBillingSize1K:
		return 0.0336, true
	case ImageBillingSize2K:
		return 0.0504, true
	case ImageBillingSize4K:
		return 0.1130, true
	case ImageBillingSize8K:
		return 0.3402, true
	default:
		return 0.0504, true
	}
}

func (s *BillingService) getDefaultVideoPrice(model string, resolution string) float64 {
	if price, ok := getDefaultGrokImagineVideoPrice(model, resolution); ok {
		return price
	}

	// The bundled LiteLLM schema does not expose an output video generation price.
	// Keep the historical model default as the fallback (interpreted as a per-second
	// rate; today only Grok models reach video billing, so this path is a safety net),
	// while letting group-level video prices override it independently from image prices.
	return s.getDefaultImagePrice(model, ImageBillingSize2K)
}

func getDefaultGrokImagineImagePrice(model string, imageSize string) (float64, bool) {
	tier, err := NormalizeImageBillingTierStrictOrDefault(imageSize)
	if err != nil {
		return 0, false
	}
	model = strings.ToLower(strings.TrimSpace(model))
	switch model {
	case "grok-imagine-image-2.0":
		return getGrokImagineImageTierPrice(
			imageSize,
			defaultGrokImagineImage20Price1K,
			defaultGrokImagineImage20Price2K,
		), true
	case "grok-imagine-image-quality":
		switch tier {
		case ImageBillingSize1K:
			return defaultGrokImagineImageQualityPrice1K, true
		case ImageBillingSize2K:
			return defaultGrokImagineImageQualityPrice2K, true
		}
	case "grok-imagine", "grok-imagine-image", "grok-imagine-edit":
		switch tier {
		case ImageBillingSize1K:
			return defaultGrokImagineImagePrice1K, true
		case ImageBillingSize2K:
			return defaultGrokImagineImagePrice2K, true
		}
	}
	return 0, false
}

func getGrokImagineImageTierPrice(imageSize string, price1K float64, price2K float64) float64 {
	switch NormalizeImageBillingTierOrDefault(imageSize) {
	case ImageBillingSize1K:
		return price1K
	case ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K:
		return price2K
	default:
		return price2K
	}
}

func getDefaultGrokImagineVideoPrice(model string, resolution string) (float64, bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	switch model {
	case "grok-imagine-video-1.5":
		switch NormalizeVideoBillingResolutionOrDefault(resolution) {
		case VideoBillingResolution480P:
			return defaultGrokImagineVideo15Price480P, true
		case VideoBillingResolution720P:
			return defaultGrokImagineVideo15Price720P, true
		case VideoBillingResolution1080P:
			return defaultGrokImagineVideo15Price1080P, true
		default:
			return defaultGrokImagineVideo15Price480P, true
		}
	case "grok-imagine-video":
		switch NormalizeVideoBillingResolutionOrDefault(resolution) {
		case VideoBillingResolution480P:
			return defaultGrokImagineVideoPrice480P, true
		case VideoBillingResolution720P, VideoBillingResolution1080P:
			return defaultGrokImagineVideoPrice720P, true
		default:
			return defaultGrokImagineVideoPrice480P, true
		}
	default:
		return 0, false
	}
}

// openAIUltrafastMultiplier uses the request instant, including for delayed
// settlement. March 1, 2027 00:00 Pacific is 08:00 UTC (before DST).
func openAIUltrafastMultiplier(model string, at time.Time) float64 {
	if at.IsZero() {
		at = timezone.Now()
	}
	if openai.GPT62ModelID(model) != "" && at.Before(time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)) {
		return 3
	}
	return 6
}
