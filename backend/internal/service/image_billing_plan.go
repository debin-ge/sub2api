package service

import (
	"context"
	"fmt"
	"strings"
)

// 出图计费：按张与按 token 二选一（docs/图片计费二选一改造方案.md §3）。
//
// 一次出图请求从上往下找第一个声明了出图方式的层，方式就此锁定，不跨层混用（D5）：
//
//	① 分组模型定价卡（groups.model_pricing）
//	② 分组 1K/2K/4K/8K 图片价；分组「按实际出图张数计费」开关（只作用于专用图片端点）
//	③ 渠道模型定价
//	④ 模型价格（覆盖行或目录，见 ModelPriceEntry.ImageBillingMode）
//	⑤ 内置价（Grok imagine、Gemini Nano Banana 3，只有按张）
//
// 取价只在同方式的层里找，声明另一种方式的层直接跳过：
//   - 按张：从声明层往下，每层先看档位价、再看该层默认价，最后看 ⑤。④ 的默认价按
//     2K ×1.5、4K ×2、8K ×4 推算；官方按档公布价格的型号（Gemini Nano Banana 3）用
//     公布价，不按倍数推算。都没有就拒绝。
//   - 按 token：图片输入价、图片输出价分别从声明层往下找，只认按 token 的层；任一项
//     找不到就拒绝，不再回退文本价。
const (
	ImageBillingDeclaredByGroupCard       = "group_card"
	ImageBillingDeclaredByGroupImagePrice = "group_image_price"
	ImageBillingDeclaredByGroupImageCount = "group_image_count_billing"
	ImageBillingDeclaredByChannel         = "channel"
	ImageBillingDeclaredByModelOverride   = "model_price_override"
	ImageBillingDeclaredByModelCatalog    = "model_price"
	ImageBillingDeclaredByBuiltin         = "builtin"
)

// ImageBillingInput 是一次出图请求的计费解析输入。
type ImageBillingInput struct {
	Model     string
	Platforms []string
	GroupID   *int64
	// Group 提供分组模型定价卡、分组图片价与按张开关。调用方先用
	// apiKeyWithFreshGroupMediaPricing 之类的方法补全分组媒体价字段。
	Group *Group
	// SizeTier 是 1K/2K/4K/8K，空或 auto 按 2K。
	SizeTier string
	// ImageEndpoint 表示专用图片端点；分组「按实际出图张数计费」开关只作用于它。
	ImageEndpoint bool
	// PerImageOnly 表示入口只能按张结算（Grok imagine）；声明成按 token 时拒绝。
	PerImageOnly bool
	// ForceMode 只给补账用：按用量记录里的方式重算，配置里的方式不一致时拒绝。
	ForceMode BillingMode
	// ChannelRow 是调用方已经匹配好的渠道定价行（模型广场按渠道逐行展示时用）；
	// 非空时直接作为第 ③ 层，不再按 GroupID 查渠道。
	ChannelRow *ChannelModelPricing
	// ContextTokens 是结算时的上下文 token 数（输入 + 缓存读写），只用于渠道或分组卡
	// 按次档里不带档位标签的上下文分档。转发前不知道用量，传 0 按最低档判断。
	ContextTokens int
	// CrossModel 表示计费名和实际转发的模型不同（组合分组的公开别名、模型映射）。
	// 这时只认按张，或由显式配置（分组卡、渠道、覆盖行）声明的按 token：token 用量
	// 属于实际出图的模型，不能拿别名的目录 token 价去乘（方案 §3.2 第 3 条）。
	CrossModel bool
}

// ImageBillingPlan 锁定出图请求的计费方式与价格快照，转发前解析、结算时直接使用。
type ImageBillingPlan struct {
	// Mode 是 BillingModeImage（按张）或 BillingModeToken（按 token）。
	Mode     BillingMode
	Model    string
	SizeTier string
	// DeclaredBy 是声明出图方式的层，取值见 ImageBillingDeclaredBy*。
	DeclaredBy string
	// Source 是单价（按张）或图片输出价（按 token）的取价来源，取值见 PricingSource*。
	Source string
	// UnitPrice 是按张单价（Mode=image）。
	UnitPrice float64
	// ImageInputPrice、ImageOutputPrice 是按 token 的两项价（Mode=token）。
	ImageInputPrice  float64
	ImageOutputPrice float64

	// channelPricing 是参与解析的分组卡或渠道行，结算时取它的推理等级与服务档倍率。
	channelPricing *ChannelModelPricing
}

// OpenAIImageBillingPlan 是 ImageBillingPlan 的旧名，/v1/images 与 Responses 的转发结果沿用它。
type OpenAIImageBillingPlan = ImageBillingPlan

// explicitTokenDeclaration 判断按 token 的计划是否由显式配置声明。
func (p *ImageBillingPlan) explicitTokenDeclaration() bool {
	if p == nil {
		return false
	}
	switch p.DeclaredBy {
	case ImageBillingDeclaredByGroupCard, ImageBillingDeclaredByChannel, ImageBillingDeclaredByModelOverride:
		return true
	default:
		return false
	}
}

// imageBillingLayer 是解析过程中的一层候选：声明的方式与该层能提供的价格。
type imageBillingLayer struct {
	declaredBy string
	source     string
	mode       BillingMode
	row        *ChannelModelPricing
	// 按张：该层的档位价与默认价。
	perImage func(tier string) (float64, bool)
	// 按 token：该层的图片输入价与图片输出价（nil 表示该层没配）。
	imageInput  *float64
	imageOutput *float64
	// invalid 表示显式配置里有非法价格（负数、NaN）。按 token 的层遇到它直接拒绝，
	// 不能悄悄跳过、改用下层的价。
	invalid bool
}

// ResolveImageBilling 按方案 §3.2 解析一次出图请求的计费方式与价格。
// 失败时返回包装了 ErrModelPricingUnavailable 的错误，消息里带声明层、方式与缺的维度。
func (r *ModelPricingResolver) ResolveImageBilling(ctx context.Context, in ImageBillingInput) (*ImageBillingPlan, error) {
	model := strings.TrimSpace(in.Model)
	if r == nil || r.billingService == nil {
		return nil, fmt.Errorf("%w for image model %q: pricing resolver unavailable", ErrModelPricingUnavailable, model)
	}
	if model == "" {
		return nil, fmt.Errorf("%w: image billing model is empty", ErrModelPricingUnavailable)
	}
	tier, err := NormalizeImageBillingTierStrictOrDefault(in.SizeTier)
	if err != nil {
		return nil, err
	}
	layers := r.imageBillingLayers(ctx, in, model)

	declared := -1
	for i := range layers {
		if layers[i].mode != "" {
			declared = i
			break
		}
	}
	if declared < 0 {
		return nil, fmt.Errorf("%w for image model %q tier %s: no layer declares an image billing mode",
			ErrModelPricingUnavailable, model, tier)
	}
	decl := layers[declared]
	if in.PerImageOnly && decl.mode != BillingModeImage {
		return nil, fmt.Errorf("%w for image model %q: declared_by=%s billing_mode=%s, this endpoint only bills per image",
			ErrModelPricingUnavailable, model, decl.declaredBy, decl.mode)
	}
	if in.ForceMode != "" && in.ForceMode != decl.mode {
		return nil, fmt.Errorf("%w for image model %q: declared_by=%s billing_mode=%s does not match recorded billing_mode=%s",
			ErrModelPricingUnavailable, model, decl.declaredBy, decl.mode, in.ForceMode)
	}

	plan := &ImageBillingPlan{
		Mode:       decl.mode,
		Model:      model,
		SizeTier:   tier,
		DeclaredBy: decl.declaredBy,
	}
	switch decl.mode {
	case BillingModeImage:
		if !resolvePerImagePrice(plan, layers[declared:], tier) {
			return nil, fmt.Errorf("%w for image model %q tier %s: declared_by=%s billing_mode=image, no per-image price for this tier",
				ErrModelPricingUnavailable, model, tier, decl.declaredBy)
		}
	case BillingModeToken:
		if missing := resolveImageTokenPrices(plan, layers[declared:]); missing != "" {
			return nil, fmt.Errorf("%w for image model %q: declared_by=%s billing_mode=token, missing %s",
				ErrModelPricingUnavailable, model, decl.declaredBy, missing)
		}
		if in.CrossModel && !plan.explicitTokenDeclaration() {
			return nil, fmt.Errorf("%w for image model %q: declared_by=%s billing_mode=token, catalog token prices do not apply to another upstream model",
				ErrModelPricingUnavailable, model, decl.declaredBy)
		}
	}
	return plan, nil
}

func resolvePerImagePrice(plan *ImageBillingPlan, layers []imageBillingLayer, tier string) bool {
	for _, layer := range layers {
		if layer.mode != BillingModeImage || layer.perImage == nil {
			continue
		}
		if price, ok := layer.perImage(tier); ok {
			plan.UnitPrice = price
			plan.Source = layer.source
			plan.channelPricing = layer.row
			return true
		}
	}
	return false
}

func resolveImageTokenPrices(plan *ImageBillingPlan, layers []imageBillingLayer) string {
	var input, output *float64
	for _, layer := range layers {
		if layer.mode != BillingModeToken {
			continue
		}
		if layer.invalid {
			return fmt.Sprintf("a valid image token price (invalid explicit price at declared_by=%s)", layer.declaredBy)
		}
		if plan.channelPricing == nil && layer.row != nil {
			plan.channelPricing = layer.row
		}
		if input == nil && validConfiguredPrice(layer.imageInput) {
			input = layer.imageInput
		}
		if output == nil && validConfiguredPrice(layer.imageOutput) {
			output = layer.imageOutput
			plan.Source = layer.source
		}
	}
	switch {
	case input == nil:
		return "image input price"
	case output == nil:
		return "image output price"
	}
	plan.ImageInputPrice = *input
	plan.ImageOutputPrice = *output
	return ""
}

// imageBillingLayers 依次列出 ①–⑤ 各层。mode 为空的层没有声明出图方式。
func (r *ModelPricingResolver) imageBillingLayers(ctx context.Context, in ImageBillingInput, model string) []imageBillingLayer {
	layers := make([]imageBillingLayer, 0, 6)

	// ① 分组模型定价卡。
	if card := matchGroupModelPricing(in.Group, model); card != nil {
		layers = append(layers, channelRowImageBillingLayer(card, ImageBillingDeclaredByGroupCard, PricingSourceGroup, in.ContextTokens))
	}

	// ② 分组图片价：配了任意一档即声明按张；按张开关只作用于专用图片端点，价格向下层找。
	if group := in.Group; group != nil {
		if validConfiguredPrice(group.ImagePrice1K) || validConfiguredPrice(group.ImagePrice2K) ||
			validConfiguredPrice(group.ImagePrice4K) || validConfiguredPrice(group.ImagePrice8K) {
			layers = append(layers, imageBillingLayer{
				declaredBy: ImageBillingDeclaredByGroupImagePrice,
				source:     PricingSourceGroup,
				mode:       BillingModeImage,
				perImage: func(tier string) (float64, bool) {
					price := group.GetImagePrice(tier)
					if !validConfiguredPrice(price) {
						return 0, false
					}
					return *price, true
				},
			})
		}
		if in.ImageEndpoint && group.ImageCountBilling {
			layers = append(layers, imageBillingLayer{
				declaredBy: ImageBillingDeclaredByGroupImageCount,
				source:     PricingSourceGroup,
				mode:       BillingModeImage,
			})
		}
	}

	// ③ 渠道模型定价。
	groupID := in.GroupID
	if groupID == nil && in.Group != nil && in.Group.ID > 0 {
		id := in.Group.ID
		groupID = &id
	}
	if in.ChannelRow != nil {
		layers = append(layers, channelRowImageBillingLayer(in.ChannelRow, ImageBillingDeclaredByChannel, PricingSourceChannel, in.ContextTokens))
	} else if groupID != nil && r.channelService != nil {
		if row := r.lookupChannelPricingNormalized(ctx, *groupID, model); row != nil {
			layers = append(layers, channelRowImageBillingLayer(row, ImageBillingDeclaredByChannel, PricingSourceChannel, in.ContextTokens))
		}
	}

	// ④ 模型价格（覆盖行或目录）。
	if pricing := r.billingService.pricingService; pricing != nil {
		platforms := normalizePricingPlatforms(append(append([]string(nil), in.Platforms...), groupPlatform(in.Group)))
		if entry := pricing.LookupModelPricingStrictForPlatforms(platforms, model); entry != nil {
			layers = append(layers, modelPriceImageBillingLayer(entry, model))
		}
	}

	// ⑤ 内置价（Grok imagine、Gemini Nano Banana 3）。
	if _, ok := builtinPerImageTierPrice(model, ImageBillingSize1K); ok {
		layers = append(layers, imageBillingLayer{
			declaredBy: ImageBillingDeclaredByBuiltin,
			source:     PricingSourceModelPrice,
			mode:       BillingModeImage,
			perImage: func(tier string) (float64, bool) {
				return builtinPerImageTierPrice(model, tier)
			},
		})
	}
	return layers
}

func groupPlatform(group *Group) string {
	if group == nil {
		return ""
	}
	return group.Platform
}

// channelRowImageBillingLayer 把分组卡或渠道行转成一层：image / per_request 档声明按张，
// token 档（含空）声明按 token；video 档不声明出图方式。
func channelRowImageBillingLayer(row *ChannelModelPricing, declaredBy, source string, contextTokens int) imageBillingLayer {
	layer := imageBillingLayer{declaredBy: declaredBy, source: source, row: row}
	switch row.BillingMode {
	case BillingModeImage, BillingModePerRequest:
		layer.mode = BillingModeImage
		layer.perImage = func(tier string) (float64, bool) {
			return channelRowPerImagePrice(row, tier, contextTokens)
		}
	case BillingModeToken, "":
		layer.mode = BillingModeToken
		layer.imageInput = row.ImageInputPrice
		layer.imageOutput = row.ImageOutputPrice
		layer.invalid = channelTokenPricingHasInvalidPrice(row) || hasInvalidTokenPrice(row.ImageInputPrice, row.ImageOutputPrice)
	}
	return layer
}

// channelRowPerImagePrice 取按张档位价：先看档位标签，再看不带标签的上下文分档（渠道
// 按次价只配了上下文分档时图片请求也要能命中；contextTokens 为 0 时按最低档），最后看
// 该行默认按次价。
func channelRowPerImagePrice(row *ChannelModelPricing, tier string, contextTokens int) (float64, bool) {
	if row == nil {
		return 0, false
	}
	for _, interval := range row.Intervals {
		if strings.EqualFold(strings.TrimSpace(interval.TierLabel), tier) && validConfiguredPrice(interval.PerRequestPrice) {
			return *interval.PerRequestPrice, true
		}
	}
	lookup := max(contextTokens, 1)
	for _, interval := range row.Intervals {
		if strings.TrimSpace(interval.TierLabel) != "" || !validConfiguredPrice(interval.PerRequestPrice) {
			continue
		}
		if lookup > interval.MinTokens && (interval.MaxTokens == nil || lookup <= *interval.MaxTokens) {
			return *interval.PerRequestPrice, true
		}
	}
	if validConfiguredPrice(row.PerRequestPrice) {
		return *row.PerRequestPrice, true
	}
	return 0, false
}

// builtinPerImageTierPrice 返回代码内置的官方按档图片价。
func builtinPerImageTierPrice(model, tier string) (float64, bool) {
	if price, ok := getDefaultGrokImagineImagePrice(model, tier); ok {
		return price, true
	}
	return getDefaultGeminiNanoBanana3ImagePrice(model, tier)
}

// publishedCatalogImageTierPrice 返回目录条目应改用的官方按档价：官方各档价格不成倍数的
// 型号（Gemini Nano Banana 3：4K $0.1130、8K $0.3402，而目录只有 1K 价），按 ×2 / ×4 推算
// 会少收。运营者覆盖过的条目与目录自带档位价的条目不适用。
func publishedCatalogImageTierPrice(entry *ModelPriceEntry, model, tier string) (float64, bool) {
	if entry == nil || entry.BillingMode != "" || entry.OperatorOverride {
		return 0, false
	}
	for _, interval := range entry.Intervals {
		if strings.EqualFold(strings.TrimSpace(interval.TierLabel), tier) && validConfiguredPrice(interval.PerRequestPrice) {
			return 0, false
		}
	}
	return getDefaultGeminiNanoBanana3ImagePrice(model, tier)
}

func modelPriceImageBillingLayer(entry *ModelPriceEntry, model string) imageBillingLayer {
	declaredBy := ImageBillingDeclaredByModelCatalog
	if entry.BillingMode != "" {
		declaredBy = ImageBillingDeclaredByModelOverride
	}
	layer := imageBillingLayer{declaredBy: declaredBy, source: PricingSourceModelPrice}
	switch imageBillingModeOfEntry(entry) {
	case BillingModeImage:
		layer.mode = BillingModeImage
		layer.perImage = func(tier string) (float64, bool) {
			if price, ok := publishedCatalogImageTierPrice(entry, model, tier); ok {
				return price, true
			}
			return entryPerImageTierPrice(entry, tier)
		}
	case BillingModeToken:
		layer.mode = BillingModeToken
		if entryHasImageInputTokenPrice(entry) {
			input := entry.InputCostPerImageToken
			layer.imageInput = &input
		}
		if entryHasImageOutputTokenPrice(entry) {
			output := entry.OutputCostPerImageToken
			layer.imageOutput = &output
		}
	}
	return layer
}

// imageBillingModeOfEntry 返回条目声明的出图方式。JSON 目录与覆盖行构建的条目在构建时
// 已推导好；没走构建流程的条目（代码内的兜底表、直接构造的条目）按同一规则现推：覆盖行
// 按覆盖规则，带价格存在性标记的目录条目按目录规则，旧式条目（没标 mode）按价格是否存在。
func imageBillingModeOfEntry(entry *ModelPriceEntry) BillingMode {
	if entry == nil {
		return ""
	}
	if entry.ImageBillingMode != "" {
		return entry.ImageBillingMode
	}
	if entry.BillingMode != "" {
		return deriveImageBillingMode(entry, entry.BillingMode, true)
	}
	if entry.PricePresenceKnown {
		return deriveImageBillingMode(entry, "", false)
	}
	mode := strings.TrimSpace(entry.Mode)
	if mode != "" && !strings.EqualFold(mode, imageGenerationCatalogMode) {
		return ""
	}
	if entryHasPerImagePrice(entry) {
		return BillingModeImage
	}
	if entryHasImageOutputTokenPrice(entry) {
		return BillingModeToken
	}
	return ""
}

// entryPerImageTierPrice 取模型价格的按张价：先看档位价，再按默认价推算（2K ×1.5、4K ×2、8K ×4）。
func entryPerImageTierPrice(entry *ModelPriceEntry, tier string) (float64, bool) {
	if entry == nil {
		return 0, false
	}
	for _, interval := range entry.Intervals {
		if strings.EqualFold(strings.TrimSpace(interval.TierLabel), tier) && validConfiguredPrice(interval.PerRequestPrice) {
			return *interval.PerRequestPrice, true
		}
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

func entryHasImageInputTokenPrice(entry *ModelPriceEntry) bool {
	return entry != nil && isFiniteNonNegativePrice(entry.InputCostPerImageToken) &&
		(entry.ImageInputPriceExplicit || (!entry.PricePresenceKnown && entry.InputCostPerImageToken > 0))
}
