package service

import "strings"

// strictFallbackPricingAlias 返回与已定价 SKU 同价的「厂商官方别名」对应的兜底价键，没有则返回空。
//
// getFallbackPricing 按关键字/前缀归类，严格口径（准入守卫、后扣、补账）不能照搬：那会让未知
// 型号借用别的 SKU 的价格。这里只登记官方文档或定价页明确写明同价的写法，逐条精确匹配：
//   - Kimi Code 的裸 ID（k3 / k3-256k / k3.1-pro / k3.1-pro-highspeed / kimi-for-coding-highspeed）；
//     kimi-k30 与带方括号的上下文选择语法仍是未定价的独立名字；
//   - deepseek-flash（官方现行名）/ deepseek-v4.1-flash：deepseek-v4-flash 是它们的旧名兼容路由，同一 SKU；
//   - TypeSafe 的 jev-<version> / jev-preview：官方对全部 Jev 版本统一标价；
//   - Ollama Cloud 的 "-cloud" 标签后缀：标识托管运行位置，与去掉后缀的同 tag 模型同价。
func strictFallbackPricingAlias(modelLower string) string {
	switch modelLower {
	case "k3", "k3-256k":
		return "kimi-k3"
	case "k3.1-pro", "k3.1-pro-highspeed":
		return "kimi-" + modelLower
	case "kimi-for-coding-highspeed":
		return "kimi-k2.7-code-highspeed"
	case "deepseek-flash", "deepseek-v4.1-flash":
		return "deepseek-v4-flash"
	}
	if version, ok := strings.CutPrefix(modelLower, "jev-"); ok && version != "" {
		return "jev-latest"
	}
	if base, ok := strings.CutSuffix(modelLower, "-cloud"); ok && strings.Contains(base, ":") {
		return base
	}
	return ""
}
