-- 把 upstream v0.2.32 带来的 243_ollama_cloud_channel_monitor_provider.sql 登记为
-- 「已应用」，让 runner 跳过它。本文件名按字节序排在它之前（'a' < 'o'），因此先执行。
--
-- 与 238_a_skip_upstream_platform_migrations.sql 记录的是同一类问题：243 会 DROP 并重建
-- channel_monitors / channel_monitor_request_templates 的 provider CHECK，新集合含
-- 'ollama_cloud'，但不含 fork 自有的 'glm' / 'windsurf'。两种血脉都会出事：
--   - 已迁移到 290 的库：243 是迟到执行，约束不含 'ollama_cloud' 会触发重建；若存在
--     provider='glm' 或 'windsurf' 的行，ADD CONSTRAINT 当场报 violated by some row，
--     容器反复重启；没有这类行时也会静默禁止新建 Windsurf / GLM 监控；
--   - 全新安装：243 先执行，随后 274_platform_superset_opencode_go.sql 用不含
--     'ollama_cloud' 的集合覆盖它，Ollama Cloud 渠道监控写入失败。
--
-- 跳过是安全的：243 的全部效果就是这两个 CHECK，没有任何 DML；
-- 291_channel_monitor_provider_superset_ollama_cloud.sql 用 fork ∪ upstream 的真并集
-- 重建同样两个约束，是其 provider 集的严格超集，终态完全覆盖。
--
-- 下面的 checksum 必须等于 243 文件内容 strings.TrimSpace 之后的 SHA256，由 migrations
-- 包的钉住测试保护。已应用过 243 的库由 ON CONFLICT DO NOTHING 退化为空操作。

INSERT INTO schema_migrations (filename, checksum)
VALUES ('243_ollama_cloud_channel_monitor_provider.sql',
        '6d5c11e66f256cda8bd9faa0ae57cf30f06f62beb9341490a54e81e93c81cf5c')
ON CONFLICT (filename) DO NOTHING;
