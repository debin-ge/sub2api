package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 额度重置后上游 usage API 返回 {"utilization":0,"resets_at":null}：
// 主动查询必须把它当作一次明确的“已归零”观测，而不是“窗口缺失”。
func TestBuildUsageInfo_ResetWindowWithNullResetsAt(t *testing.T) {
	raw := `{
  "five_hour": {"utilization": 0, "resets_at": null},
  "seven_day": {"utilization": 0, "resets_at": null},
  "seven_day_overage_included": {"utilization": 0, "resets_at": null}
}`
	var resp ClaudeUsageResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &resp))
	require.True(t, resp.SevenDay.Present)
	require.True(t, resp.SevenDayOverageIncluded.Present)

	now := time.Now()
	info := (&AccountUsageService{}).buildUsageInfo(&resp, &now)
	require.NotNil(t, info.SevenDay)
	require.Zero(t, info.SevenDay.Utilization)
	require.Nil(t, info.SevenDay.ResetsAt)
	require.NotNil(t, info.SevenDayFable)
	require.Zero(t, info.SevenDayFable.Utilization)
	require.Nil(t, info.SevenDayFable.ResetsAt)
}

func TestClaudeUsageWindow_NullOrAbsentIsNotPresent(t *testing.T) {
	var resp ClaudeUsageResponse
	require.NoError(t, json.Unmarshal([]byte(`{"five_hour": {"utilization": 3, "resets_at": "2026-07-03T10:00:00Z"}, "seven_day": null}`), &resp))
	require.True(t, resp.FiveHour.Present)
	require.False(t, resp.SevenDay.Present)
	require.False(t, resp.SevenDayOverageIncluded.Present)

	now := time.Now()
	info := (&AccountUsageService{}).buildUsageInfo(&resp, &now)
	require.Nil(t, info.SevenDay)
	require.Nil(t, info.SevenDayFable)
}

func TestSyncActiveToPassive_ClearsStaleWeeklyResetAfterQuotaReset(t *testing.T) {
	repo := &sessionWindowSyncRepo{}
	svc := &AccountUsageService{accountRepo: repo}
	account := &Account{ID: 7, Platform: PlatformAnthropic, Type: AccountTypeOAuth}

	svc.syncActiveToPassive(t.Context(), account, &UsageInfo{
		FiveHour:      &UsageProgress{Utilization: 0},
		SevenDay:      &UsageProgress{Utilization: 0},
		SevenDayFable: &UsageProgress{Utilization: 0},
	})

	require.Len(t, repo.extraUpdates, 1)
	require.Empty(t, repo.sessionWindowEnds)
	updates := repo.extraUpdates[0]
	require.Equal(t, 0.0, updates["passive_usage_7d_utilization"])
	require.Contains(t, updates, "passive_usage_7d_reset")
	require.Nil(t, updates["passive_usage_7d_reset"])
	require.Equal(t, 0.0, updates["passive_usage_7d_oi_utilization"])
	require.Contains(t, updates, "passive_usage_7d_oi_reset")
	require.Nil(t, updates["passive_usage_7d_oi_reset"])

	// 回写后的被动缓存不再展示上个窗口的用量。
	require.Nil(t, buildPassiveUsageWindow(updates, "passive_usage_7d_utilization", "passive_usage_7d_reset"))
}

func TestBuildPassiveUsageWindow_ElapsedResetMeansReset(t *testing.T) {
	past := time.Now().Add(-time.Minute).Unix()
	progress := buildPassiveUsageWindow(map[string]any{
		"passive_usage_7d_utilization": 0.93,
		"passive_usage_7d_reset":       float64(past),
	}, "passive_usage_7d_utilization", "passive_usage_7d_reset")
	require.NotNil(t, progress)
	require.Zero(t, progress.Utilization)
	require.Nil(t, progress.ResetsAt)
	require.Zero(t, progress.RemainingSeconds)

	future := time.Now().Add(time.Hour).Unix()
	progress = buildPassiveUsageWindow(map[string]any{
		"passive_usage_7d_utilization": 0.42,
		"passive_usage_7d_reset":       float64(future),
	}, "passive_usage_7d_utilization", "passive_usage_7d_reset")
	require.NotNil(t, progress)
	require.InDelta(t, 42.0, progress.Utilization, 1e-9)
	require.NotNil(t, progress.ResetsAt)
	require.Greater(t, progress.RemainingSeconds, 0)
}
