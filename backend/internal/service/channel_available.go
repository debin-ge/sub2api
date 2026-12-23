package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// AvailableGroupRef 渠道视图中关联分组的简要信息。
//
// 用户侧「可用渠道」页面据此展示：专属分组 vs 公开分组（IsExclusive）、
// 订阅 vs 标准（SubscriptionType）、默认倍率（RateMultiplier）与高峰倍率规则。
// 用户专属倍率不在这里暴露，前端自己通过 /groups/rates 拉取，和 API 密钥页面保持一致。
type AvailableGroupRef struct {
	ID                   int64
	Name                 string
	Platform             string
	SubscriptionType     string
	RateMultiplier       float64
	PeakRateEnabled      bool
	PeakStart            string
	PeakEnd              string
	PeakRateMultiplier   float64
	IsExclusive          bool
	VIPOnly              bool
	ImageRateIndependent bool
	ImageRateMultiplier  float64
	ImagePrice1K         *float64
	ImagePrice2K         *float64
	ImagePrice4K         *float64
	ImagePrice8K         *float64
	VideoRateIndependent bool
	VideoRateMultiplier  float64
	VideoPrice480P       *float64
	VideoPrice720P       *float64
	VideoPrice1080P      *float64
	VideoModelPrices     map[string]map[string]float64
	ModelPricing         []ChannelModelPricing
	ModelsListConfig     GroupModelsListConfig
	I18n                 GroupI18n
}

// AvailableChannel 可用渠道视图：用于「可用渠道」页面展示渠道基础信息 +
// 关联的分组 + 推导出的支持模型列表（无通配符）。
type AvailableChannel struct {
	ID                 int64
	Name               string
	Description        string
	Status             string
	BillingModelSource string
	RestrictModels     bool
	Groups             []AvailableGroupRef
	SupportedModels    []SupportedModel
}

const PublicCatalogChannelName = "Public Model Catalog"

// ListAvailable 返回所有渠道的可用视图：每个渠道附带关联分组信息与支持模型列表。
//
// 支持模型通过 (*Channel).SupportedModels() 计算（mapping ∪ pricing 并联）。
// 对于渠道未配置定价的模型，进一步用 PricingService 的全局 LiteLLM 数据合成
// 一份展示用定价，让用户看到默认价格而非"未配置"。
//
// 关联分组信息通过 groupRepo.ListActive 查询后按 ID 映射；渠道 GroupIDs 中未在活跃列表中
// 的分组（已停用或删除）会被忽略。
//
// 前置条件：s.groupRepo 必须非 nil（由 wire DI 保证）。直接 nil-deref 用于 fail-fast，
// 避免静默掩盖注入缺失。
func (s *ChannelService) ListAvailable(ctx context.Context) ([]AvailableChannel, error) {
	return s.listAvailable(ctx, availableListOptions{selectGroups: channelBoundGroups})
}

// ListPublicAvailable 返回公开模型广场使用的可用视图。
//
// 已绑定到活跃渠道的分组只出现在其真实渠道下，避免把其他渠道价格与该分组倍率错误组合。
// 未绑定到任何活跃渠道的分组归入合成的公共目录，仍可通过分组模型目录和全局价格回退展示。
func (s *ChannelService) ListPublicAvailable(ctx context.Context) ([]AvailableChannel, error) {
	return s.listAvailable(ctx, availableListOptions{
		selectGroups:             channelBoundGroups,
		synthesizePublicCatalog:  true,
		publicCatalogChannelName: PublicCatalogChannelName,
		publicCatalogDescription: "",
	})
}

type availableGroupSelector func(ch *Channel, groupByID map[int64]AvailableGroupRef, allGroups []AvailableGroupRef) []AvailableGroupRef

type availableListOptions struct {
	selectGroups             availableGroupSelector
	synthesizePublicCatalog  bool
	publicCatalogChannelName string
	publicCatalogDescription string
}

func (s *ChannelService) listAvailable(ctx context.Context, opts availableListOptions) ([]AvailableChannel, error) {
	channels, err := s.repo.ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}

	groups, err := s.groupRepo.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active groups: %w", err)
	}
	groupByID := make(map[int64]AvailableGroupRef, len(groups))
	allGroupRefs := make([]AvailableGroupRef, 0, len(groups))
	for i := range groups {
		g := groups[i]
		ref := AvailableGroupRef{
			ID:                   g.ID,
			Name:                 g.Name,
			Platform:             g.Platform,
			SubscriptionType:     g.SubscriptionType,
			RateMultiplier:       g.RateMultiplier,
			PeakRateEnabled:      g.PeakRateEnabled,
			PeakStart:            g.PeakStart,
			PeakEnd:              g.PeakEnd,
			PeakRateMultiplier:   g.PeakRateMultiplier,
			IsExclusive:          g.IsExclusive,
			VIPOnly:              g.VIPOnly,
			ImageRateIndependent: g.ImageRateIndependent,
			ImageRateMultiplier:  g.ImageRateMultiplier,
			ImagePrice1K:         g.ImagePrice1K,
			ImagePrice2K:         g.ImagePrice2K,
			ImagePrice4K:         g.ImagePrice4K,
			ImagePrice8K:         g.ImagePrice8K,
			VideoRateIndependent: g.VideoRateIndependent,
			VideoRateMultiplier:  g.VideoRateMultiplier,
			VideoPrice480P:       g.VideoPrice480P,
			VideoPrice720P:       g.VideoPrice720P,
			VideoPrice1080P:      g.VideoPrice1080P,
			VideoModelPrices:     NormalizeVideoModelPrices(g.VideoModelPrices),
			ModelPricing:         g.ModelPricing,
			ModelsListConfig:     g.ModelsListConfig,
			I18n:                 g.I18n,
		}
		groupByID[g.ID] = ref
		allGroupRefs = append(allGroupRefs, ref)
	}

	out := make([]AvailableChannel, 0, len(channels))
	boundActiveGroupIDs := make(map[int64]struct{}, len(allGroupRefs))
	for i := range channels {
		ch := &channels[i]
		groups := opts.selectGroups(ch, groupByID, allGroupRefs)
		sort.SliceStable(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
		if opts.synthesizePublicCatalog && ch.Status == StatusActive {
			for _, group := range groups {
				boundActiveGroupIDs[group.ID] = struct{}{}
			}
		}

		ch.normalizeBillingModelSource()

		supported := ch.SupportedModels()
		fillGlobalPricingFallback(s.pricingService, supported)

		out = append(out, AvailableChannel{
			ID:                 ch.ID,
			Name:               ch.Name,
			Description:        ch.Description,
			Status:             ch.Status,
			BillingModelSource: ch.BillingModelSource,
			RestrictModels:     ch.RestrictModels,
			Groups:             groups,
			SupportedModels:    supported,
		})
	}

	if opts.synthesizePublicCatalog && len(allGroupRefs) > 0 {
		groups := make([]AvailableGroupRef, 0, len(allGroupRefs))
		for _, group := range allGroupRefs {
			if _, bound := boundActiveGroupIDs[group.ID]; bound {
				continue
			}
			groups = append(groups, group)
		}
		sort.SliceStable(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
		if len(groups) > 0 {
			out = append(out, AvailableChannel{
				Name:        opts.publicCatalogChannelName,
				Description: opts.publicCatalogDescription,
				Status:      StatusActive,
				Groups:      groups,
			})
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func channelBoundGroups(ch *Channel, groupByID map[int64]AvailableGroupRef, _ []AvailableGroupRef) []AvailableGroupRef {
	groups := make([]AvailableGroupRef, 0, len(ch.GroupIDs))
	for _, gid := range ch.GroupIDs {
		if ref, ok := groupByID[gid]; ok {
			groups = append(groups, ref)
		}
	}
	return groups
}

// AvailableImageDisplayPricing 为模型广场的图片计费模型合成展示档位价，使展示与实收一致。
// 1K/2K/4K 的价格优先级为：分组图片价 > 渠道同档位价 > 渠道默认按次价；8K 只在分组图片价
// 或渠道 8K 档位价显式配置时展示，不回落到渠道默认按次价。
// 分组未配置任何图片价、定价为空或不是图片模式时原样返回。返回值是独立克隆，
// 不会修改渠道缓存中共享的定价对象。
func AvailableImageDisplayPricing(p *ChannelModelPricing, g AvailableGroupRef) *ChannelModelPricing {
	if p == nil || p.BillingMode != BillingModeImage {
		return p
	}
	if g.ImagePrice1K == nil && g.ImagePrice2K == nil && g.ImagePrice4K == nil && g.ImagePrice8K == nil {
		return p
	}

	channelTierPrice := func(label string) *float64 {
		if explicit := explicitChannelTierPrice(p, label); explicit != nil {
			return explicit
		}
		if label == ImageBillingSize8K {
			return nil
		}
		return p.PerRequestPrice
	}

	tiers := []struct {
		label      string
		groupPrice *float64
	}{
		{label: ImageBillingSize1K, groupPrice: g.ImagePrice1K},
		{label: ImageBillingSize2K, groupPrice: g.ImagePrice2K},
		{label: ImageBillingSize4K, groupPrice: g.ImagePrice4K},
		{label: ImageBillingSize8K, groupPrice: g.ImagePrice8K},
	}

	clone := p.Clone()
	clone.Intervals = make([]PricingInterval, 0, len(tiers))
	for i, tier := range tiers {
		price := tier.groupPrice
		if price == nil {
			price = channelTierPrice(tier.label)
		}
		if price == nil {
			continue
		}
		value := *price
		clone.Intervals = append(clone.Intervals, PricingInterval{
			TierLabel:       tier.label,
			PerRequestPrice: &value,
			SortOrder:       i,
		})
	}
	return &clone
}

// FillGlobalPricingFallback fills display-only pricing for supported models that
// do not already carry channel pricing. It does not change real billing rules.
func (s *ChannelService) FillGlobalPricingFallback(models []SupportedModel) {
	if s == nil {
		return
	}
	fillGlobalPricingFallback(s.pricingService, models)
}

// fillGlobalPricingFallback 对未命中渠道定价的支持模型，从全局 LiteLLM 数据合成一份
// 展示用定价。仅用于「可用渠道」展示，不影响真实计费链路。
//
// 触发条件：
//  1. Pricing == nil（渠道完全没声明该模型的定价条目）
//  2. Pricing 非 nil 但所有价格字段为空（admin UI 建了条目但没填价格）
//
// 当 pricingService 为 nil（测试场景），跳过价格回落。
// 可用渠道与模型广场共用。改写 Pricing 之前先把真实渠道行留存到 ChannelRow：合成行默认是
// token 模式，若被当成渠道层参与出图计费解析，会挡住模型价格里的按张档位价。
func fillGlobalPricingFallback(pricingService *PricingService, models []SupportedModel) {
	for i := range models {
		if models[i].Pricing != nil {
			row := models[i].Pricing.Clone()
			models[i].ChannelRow = &row
		}
		if pricingService != nil {
			lp := pricingService.GetModelPricingForPlatform(models[i].Platform, models[i].Name)
			if lp != nil {
				if pricingNeedsFallback(models[i].Pricing) {
					models[i].Pricing = synthesizePricingFromModelPrice(lp, models[i].Pricing)
				} else {
					enrichPricingFromModelPrice(models[i].Pricing, lp)
				}
			}
		}
	}
}

// enrichPricingFromModelPrice 用配置化模型价格目录补齐渠道定价中缺失的字段（仅展示用）。
// admin 已设值不覆盖，只填 nil 字段；模型价格目录中零值也当作缺失。不动 intervals。
func enrichPricingFromModelPrice(existing *ChannelModelPricing, lp *ModelPriceEntry) {
	if existing == nil || lp == nil {
		return
	}
	if existing.InputPrice == nil {
		existing.InputPrice = nonZeroPtr(lp.InputCostPerToken)
	}
	if existing.OutputPrice == nil {
		existing.OutputPrice = nonZeroPtr(lp.OutputCostPerToken)
	}
	if existing.CacheWritePrice == nil {
		existing.CacheWritePrice = nonZeroPtr(lp.CacheCreationInputTokenCost)
	}
	if existing.CacheReadPrice == nil {
		existing.CacheReadPrice = nonZeroPtr(lp.CacheReadInputTokenCost)
	}
	if existing.ImageOutputPrice == nil {
		existing.ImageOutputPrice = nonZeroPtr(lp.OutputCostPerImageToken)
	}
}

// pricingNeedsFallback 判定一个 ChannelModelPricing 是否需要走全局回落。
// 价格全部缺失（无 flat 字段且无任何带价 interval）即视为未配置。
func pricingNeedsFallback(p *ChannelModelPricing) bool {
	if p == nil {
		return true
	}
	if p.InputPrice != nil || p.OutputPrice != nil ||
		p.CacheWritePrice != nil || p.CacheWrite1hPrice != nil || p.CacheWrite12hPrice != nil || p.CacheReadPrice != nil ||
		p.ImageOutputPrice != nil || p.PerRequestPrice != nil {
		return false
	}
	for _, iv := range p.Intervals {
		if iv.InputPrice != nil || iv.OutputPrice != nil ||
			iv.CacheWritePrice != nil || iv.CacheWrite1hPrice != nil || iv.CacheWrite12hPrice != nil || iv.CacheReadPrice != nil ||
			iv.PerRequestPrice != nil {
			return false
		}
	}
	return true
}

// synthesizePricingFromModelPrice 把配置化模型价格目录的数据转成 ChannelModelPricing 形态，
// 仅用于展示。
//
// 计费模式优先级：
//  1. 渠道已选 BillingMode（admin 在 UI 里选了 image / per_request 但没填价的场景，
//     按选定模式合成对应字段）
//  2. LiteLLM mode="image_generation" → image
//  3. 默认 token
//
// 模型价格目录中字段 0 视为未配置，不带入展示。
func synthesizePricingFromModelPrice(lp *ModelPriceEntry, existing *ChannelModelPricing) *ChannelModelPricing {
	if lp == nil {
		return existing
	}

	mode := BillingModeToken
	switch {
	case existing != nil && existing.BillingMode != "":
		mode = existing.BillingMode
	case lp.Mode == "image_generation":
		mode = BillingModeImage
	}

	if mode == BillingModeImage || mode == BillingModePerRequest {
		return &ChannelModelPricing{
			BillingMode:                mode,
			PerRequestPrice:            nonZeroPtr(lp.OutputCostPerImage),
			ImageOutputPrice:           nonZeroPtr(lp.OutputCostPerImageToken),
			InputPrice:                 nonZeroPtr(lp.InputCostPerToken),
			OutputPrice:                nonZeroPtr(lp.OutputCostPerToken),
			ReasoningEffortMultipliers: reasoningEffortMultipliersFromPricing(existing),
		}
	}
	return &ChannelModelPricing{
		BillingMode:                mode,
		InputPrice:                 nonZeroPtr(lp.InputCostPerToken),
		OutputPrice:                nonZeroPtr(lp.OutputCostPerToken),
		CacheWritePrice:            nonZeroPtr(lp.CacheCreationInputTokenCost),
		CacheWrite1hPrice:          nonZeroPtr(lp.CacheCreationInputTokenCostAbove1hr),
		CacheReadPrice:             nonZeroPtr(lp.CacheReadInputTokenCost),
		ImageOutputPrice:           nonZeroPtr(lp.OutputCostPerImageToken),
		ReasoningEffortMultipliers: reasoningEffortMultipliersFromPricing(existing),
	}
}

func nonZeroPtr(v float64) *float64 {
	if v == 0 {
		return nil
	}
	return &v
}

func reasoningEffortMultipliersFromPricing(pricing *ChannelModelPricing) map[string]float64 {
	if pricing == nil {
		return nil
	}
	return pricing.EffectiveReasoningEffortMultipliers()
}

// ResolveDisplayReasoningEffortMultipliers mirrors billing precedence without changing the catalog display prices.
func ResolveDisplayReasoningEffortMultipliers(model string, groupPricing []ChannelModelPricing, channelPricing *ChannelModelPricing) map[string]float64 {
	pricing := channelPricing
	if override := matchGroupModelPricing(&Group{ModelPricing: groupPricing}, model); override != nil {
		pricing = override
	}
	out := reasoningEffortMultipliersFromPricing(pricing)
	if _, explicit := out["max"]; !explicit {
		if fallback := defaultMaxReasoningEffortMultiplier(model); fallback != nil {
			if out == nil {
				out = make(map[string]float64)
			}
			out["max"] = *fallback
		}
	}
	return out
}
