package migrations

import (
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	skipUpstream243File        = "243_a_skip_ollama_cloud_monitor_provider.sql"
	monitorProviderSupersetSQL = "291_channel_monitor_provider_superset_ollama_cloud.sql"
	groupAuthCacheImage8KSQL   = "292_group_auth_cache_image_price_8k.sql"
	groupAuthCachePreviousSQL  = "290_group_auth_cache_force_openai_ultrafast.sql"
	groupImagePrice8KColumnSQL = "253_group_image_price_8k.sql"
)

// 243_a 把 upstream v0.2.32 的 243 登记为已应用来跳过它（243 的 provider 集不含 fork 的
// glm / windsurf）。checksum 对不上时 runner 会在跳过之后立刻抛 mismatch。
func TestSkipUpstream243PinsChecksumAndOnlyWritesLedger(t *testing.T) {
	body, err := FS.ReadFile(skipUpstream243File)
	require.NoError(t, err)
	sql := string(body)
	require.Contains(t, sql, "'"+ollamaCloudMonitorProviderMigrationFile+"'")
	require.Contains(t, sql, migrationChecksum(t, ollamaCloudMonitorProviderMigrationFile))

	lower := strings.ToLower(stripSQLComments(sql))
	require.Contains(t, lower, "on conflict (filename) do nothing")
	for _, forbidden := range []string{"alter table", "create table", "drop ", "update ", "delete "} {
		require.NotContains(t, lower, forbidden)
	}

	names := []string{ollamaCloudMonitorProviderMigrationFile, skipUpstream243File}
	sort.Strings(names)
	require.Equal(t, skipUpstream243File, names[0], "243_a 必须排在 upstream 243 之前")
}

// provider CHECK 的终态（按文件名排序最后一条重建它的迁移）必须同时覆盖 fork 与 upstream。
func TestFinalChannelMonitorProviderCheckCarriesBothLineages(t *testing.T) {
	entries, err := fs.ReadDir(FS, ".")
	require.NoError(t, err)
	for _, table := range []string{"channel_monitors", "channel_monitor_request_templates"} {
		check := regexp.MustCompile(`(?is)ADD\s+CONSTRAINT\s+` + table + `_provider_check\s+CHECK\s*\(provider\s+IN\s*\(([^)]*)\)`)
		var last, values string
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".sql") {
				continue
			}
			body, err := FS.ReadFile(entry.Name())
			require.NoError(t, err)
			if m := check.FindStringSubmatch(stripSQLComments(string(body))); m != nil {
				last, values = entry.Name(), m[1]
			}
		}
		require.Equal(t, monitorProviderSupersetSQL, last, "%s 的 provider CHECK 终态应由 291 写定", table)
		for _, provider := range []string{
			"openai", "anthropic", "gemini", "grok", "antigravity", "kimi", "zhipu", "deepseek",
			"minimax", "glm", "windsurf", "opencode_go", "ollama_cloud",
		} {
			require.Contains(t, values, "'"+provider+"'", "%s 终态缺少 %s", table, provider)
		}
	}
}

// 292 只能在 290 的基础上增加 image_price_8k，不能丢掉此前任何一列。
func TestGroupAuthCacheTriggerTracksImagePrice8K(t *testing.T) {
	compared := regexp.MustCompile(`OLD\.(\w+) IS NOT DISTINCT FROM NEW\.(\w+)`)
	columns := func(name string) []string {
		body, err := FS.ReadFile(name)
		require.NoError(t, err)
		var out []string
		for _, m := range compared.FindAllStringSubmatch(string(body), -1) {
			require.Equal(t, m[1], m[2])
			out = append(out, m[1])
		}
		return out
	}
	require.ElementsMatch(t, append(columns(groupAuthCachePreviousSQL), "image_price_8k"), columns(groupAuthCacheImage8KSQL))

	names := []string{groupAuthCacheImage8KSQL, groupAuthCachePreviousSQL, groupImagePrice8KColumnSQL}
	sort.Strings(names)
	require.Equal(t, []string{groupImagePrice8KColumnSQL, groupAuthCachePreviousSQL, groupAuthCacheImage8KSQL}, names)
}
