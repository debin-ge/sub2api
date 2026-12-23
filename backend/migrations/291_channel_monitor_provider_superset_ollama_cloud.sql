-- 合并 upstream v0.2.32 的 Ollama Cloud 渠道监控：把两条 provider CHECK 重建为
-- fork ∪ upstream 的真并集（274 的集合 + 'ollama_cloud'），是 provider 集的终态权威。
-- upstream 自己的 243 由 243_a 跳过，原因见该文件。
--
-- 平台白名单（user_platform_quotas / composite_model_routes）已由 242 / 281 移除，
-- 改为应用层按平台清单校验，本迁移不得重建它们。
--
-- 幂等：约束一律 DROP IF EXISTS + ADD。相对 274 是一次放宽（superset），存量行必然
-- 满足新约束；蓝绿窗口期内旧 slot 只写入更小的 provider 子集，同样满足。

ALTER TABLE channel_monitors
    DROP CONSTRAINT IF EXISTS channel_monitors_provider_check;

ALTER TABLE channel_monitors
    ADD CONSTRAINT channel_monitors_provider_check
    CHECK (provider IN ('openai', 'anthropic', 'gemini', 'grok', 'antigravity',
                        'kimi', 'zhipu', 'deepseek', 'minimax', 'glm', 'windsurf',
                        'opencode_go', 'ollama_cloud'));

ALTER TABLE channel_monitor_request_templates
    DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check;

ALTER TABLE channel_monitor_request_templates
    ADD CONSTRAINT channel_monitor_request_templates_provider_check
    CHECK (provider IN ('openai', 'anthropic', 'gemini', 'grok', 'antigravity',
                        'kimi', 'zhipu', 'deepseek', 'minimax', 'glm', 'windsurf',
                        'opencode_go', 'ollama_cloud'));
