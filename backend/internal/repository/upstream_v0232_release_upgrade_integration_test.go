//go:build integration

package repository

import (
	"context"
	"database/sql"
	"io/fs"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// 合并 upstream v0.2.32 新增的迁移。生产库停在 290，这些文件对它都是迟到执行。
var upstreamV0232Migrations = map[string]bool{
	"243_a_skip_ollama_cloud_monitor_provider.sql":           true,
	"243_ollama_cloud_channel_monitor_provider.sql":          true,
	"253_group_image_price_8k.sql":                           true,
	"291_channel_monitor_provider_superset_ollama_cloud.sql": true,
	"292_group_auth_cache_image_price_8k.sql":                true,
}

// 两种血脉都要到达同一个终态：渠道监控放行 fork 平台与 ollama_cloud，8K 图价可写且改动
// 会让绑定该分组的 Key 缓存失效。升级血脉带着 glm / windsurf 监控行 —— 上游 243 单独
// 执行时会因这些行违反新 CHECK 而启动失败。
func TestUpstreamV0232MigrationsReachSameStateOnBothLineages(t *testing.T) {
	for _, lineage := range []struct {
		name    string
		upgrade bool
	}{{name: "全新安装"}, {name: "从 290 升级", upgrade: true}} {
		t.Run(lineage.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			name := "upstream_v0232_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			_, err := integrationDB.ExecContext(ctx, `CREATE DATABASE `+pq.QuoteIdentifier(name))
			require.NoError(t, err)
			t.Cleanup(func() {
				cleanupCtx, release := context.WithTimeout(context.Background(), 10*time.Second)
				defer release()
				_, err := integrationDB.ExecContext(cleanupCtx, `DROP DATABASE `+pq.QuoteIdentifier(name)+` WITH (FORCE)`)
				require.NoError(t, err)
			})
			dsn, err := url.Parse(integrationDSN)
			require.NoError(t, err)
			dsn.Path = "/" + name
			db, err := sql.Open("postgres", dsn.String())
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			insertMonitor := func(provider string) error {
				_, err := db.ExecContext(ctx, `INSERT INTO channel_monitors
					(name,provider,endpoint,api_key_encrypted,primary_model,interval_seconds,created_by)
					VALUES($1,$1,'https://example.invalid','synthetic','m',60,1)`, provider)
				return err
			}
			seeded := []string{}
			if lineage.upgrade {
				baseline := fstest.MapFS{}
				entries, err := fs.ReadDir(migrations.FS, ".")
				require.NoError(t, err)
				skipped := 0
				for _, entry := range entries {
					if !strings.HasSuffix(entry.Name(), ".sql") {
						continue
					}
					if upstreamV0232Migrations[entry.Name()] {
						skipped++
						continue
					}
					if entry.Name() >= "291_" {
						continue
					}
					body, err := fs.ReadFile(migrations.FS, entry.Name())
					require.NoError(t, err)
					baseline[entry.Name()] = &fstest.MapFile{Data: body}
				}
				require.Len(t, upstreamV0232Migrations, skipped, "清单里的迁移必须都存在")
				require.NoError(t, applyMigrationsFS(ctx, db, baseline))
				seeded = []string{"glm", "windsurf"}
				for _, provider := range seeded {
					require.NoError(t, insertMonitor(provider), "升级前的生产库可以有 %s 监控", provider)
				}
				require.Error(t, insertMonitor("ollama_cloud"), "基线必须还没有放行 ollama_cloud")
			}

			require.NoError(t, ApplyMigrations(ctx, db))
			require.NoError(t, ApplyMigrations(ctx, db), "重复执行必须是空操作")

			var kept int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_monitors`).Scan(&kept))
			require.Equal(t, len(seeded), kept, "升级不能丢监控行")
			for _, provider := range []string{"glm", "windsurf", "opencode_go", "ollama_cloud"} {
				require.NoError(t, insertMonitor(provider), provider)
			}
			require.Error(t, insertMonitor("not-a-provider"), "CHECK 仍然要拦住未知平台")

			var userID, groupID int64
			require.NoError(t, db.QueryRowContext(ctx,
				`INSERT INTO users(email,password_hash,balance) VALUES('v0232@example.invalid','synthetic',1) RETURNING id`).Scan(&userID))
			require.NoError(t, db.QueryRowContext(ctx,
				`INSERT INTO groups(name,platform) VALUES('v0232','gemini') RETURNING id`).Scan(&groupID))
			_, err = db.ExecContext(ctx,
				`INSERT INTO api_keys(user_id,key,name,group_id) VALUES($1,'sk-v0232','v0232',$2)`, userID, groupID)
			require.NoError(t, err)
			outbox := func() (count int) {
				require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_cache_invalidation_outbox
					WHERE cache_key = encode(sha256(convert_to('sk-v0232', 'UTF8')), 'hex')`).Scan(&count))
				return count
			}
			before := outbox()
			_, err = db.ExecContext(ctx, `UPDATE groups SET image_price_8k = 0.34 WHERE id = $1`, groupID)
			require.NoError(t, err)
			require.Equal(t, before+1, outbox(), "改 8K 图价必须让该分组的 Key 缓存失效")
			_, err = db.ExecContext(ctx, `UPDATE groups SET image_price_8k = 0.34 WHERE id = $1`, groupID)
			require.NoError(t, err)
			require.Equal(t, before+1, outbox(), "值没变不能重复入队")
		})
	}
}
