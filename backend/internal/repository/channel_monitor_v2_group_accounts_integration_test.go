//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2GroupAccountRepository(t *testing.T) {
	ctx := context.Background()
	suffix := time.Now().Format("150405.000000")
	repo := NewChannelMonitorV2GroupAccountRepository(integrationDB)

	openaiGroup := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "cmv2-ga-openai-" + suffix, Platform: service.PlatformOpenAI})
	claudeGroup := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "cmv2-ga-claude-" + suffix, Platform: service.PlatformAnthropic})
	inactiveGroup := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "cmv2-ga-off-" + suffix, Platform: service.PlatformOpenAI, Status: service.StatusDisabled})
	emptyGroup := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "cmv2-ga-empty-" + suffix, Platform: service.PlatformOpenAI})

	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)
	mk := func(name string, a *service.Account) int64 {
		a.Name = name + "-" + suffix
		if a.Platform == "" {
			a.Platform = service.PlatformOpenAI
		}
		created := mustCreateAccount(t, integrationEntClient, a)
		mustBindAccountToGroup(t, integrationEntClient, created.ID, openaiGroup.ID, 1)
		return created.ID
	}
	exec := func(query string, args ...any) {
		_, err := integrationDB.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}

	availableID := mk("available", &service.Account{})
	rateLimitedID := mk("rate-limited", &service.Account{RateLimitResetAt: &future})
	overloadedID := mk("overloaded", &service.Account{OverloadUntil: &future})
	tempID := mk("temp", &service.Account{})
	exec(`UPDATE accounts SET temp_unschedulable_until = $2, temp_unschedulable_reason = 'cooling down' WHERE id = $1`, tempID, future)
	errorID := mk("error", &service.Account{Status: service.StatusError, ErrorMessage: "401 invalid api key"})
	disabledID := mk("disabled", &service.Account{Status: service.StatusDisabled})
	pausedID := mk("paused", &service.Account{})
	exec(`UPDATE accounts SET schedulable = FALSE WHERE id = $1`, pausedID)
	expiredID := mk("expired", &service.Account{})
	exec(`UPDATE accounts SET expires_at = $2, auto_pause_on_expired = TRUE WHERE id = $1`, expiredID, past)
	expiredNoPauseID := mk("expired-no-pause", &service.Account{})
	exec(`UPDATE accounts SET expires_at = $2, auto_pause_on_expired = FALSE WHERE id = $1`, expiredNoPauseID, past)
	staleWindowID := mk("stale-window", &service.Account{RateLimitResetAt: &past})
	deletedID := mk("deleted", &service.Account{})
	exec(`UPDATE accounts SET deleted_at = NOW() WHERE id = $1`, deletedID)
	// Shared with the Claude group too, so both groups count it.
	mustBindAccountToGroup(t, integrationEntClient, availableID, claudeGroup.ID, 1)
	mustBindAccountToGroup(t, integrationEntClient, availableID, inactiveGroup.ID, 1)

	cfg := service.ChannelMonitorV2Config{
		Enabled: true,
		Platforms: []service.ChannelMonitorV2PlatformConfig{
			{Platform: service.PlatformOpenAI, Enabled: true},
			{Platform: service.PlatformAnthropic, Enabled: true},
		},
		GroupIDs: []int64{openaiGroup.ID, claudeGroup.ID, inactiveGroup.ID, emptyGroup.ID},
	}

	t.Run("summaries count every state and skip inactive groups", func(t *testing.T) {
		items, err := repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{}, cfg)
		require.NoError(t, err)
		byID := map[int64]service.ChannelMonitorV2GroupAccountSummary{}
		for _, item := range items {
			byID[item.GroupID] = item
		}
		require.NotContains(t, byID, inactiveGroup.ID)
		require.Equal(t, service.ChannelMonitorV2GroupAccountSummary{
			GroupID: openaiGroup.ID, GroupName: openaiGroup.Name, Platform: service.PlatformOpenAI,
			// 11 bound, deleted excluded. available = available + expired-no-pause
			// + stale-window; limited = rate-limited + overloaded + temp;
			// unavailable = error + disabled + paused + expired.
			Total: 10, Available: 3, Limited: 3, Unavailable: 4,
		}, byID[openaiGroup.ID])
		require.Equal(t, int64(1), byID[claudeGroup.ID].Total)
		require.Equal(t, int64(1), byID[claudeGroup.ID].Available)
		require.Equal(t, service.ChannelMonitorV2GroupAccountSummary{
			GroupID: emptyGroup.ID, GroupName: emptyGroup.Name, Platform: service.PlatformOpenAI,
		}, byID[emptyGroup.ID], "monitored groups without accounts still show up")

		// Same rule as the admin group page "可用" column.
		counts, err := (&groupRepository{sql: integrationDB}).loadAccountCounts(ctx, []int64{openaiGroup.ID})
		require.NoError(t, err)
		require.Equal(t, counts[openaiGroup.ID].Active, byID[openaiGroup.ID].Available)
		require.Equal(t, counts[openaiGroup.ID].RateLimited, byID[openaiGroup.ID].Limited)
	})

	t.Run("platform filter and disabled platforms narrow the groups", func(t *testing.T) {
		items, err := repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{Platforms: []string{"Anthropic"}}, cfg)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, claudeGroup.ID, items[0].GroupID)

		onlyOpenAI := cfg
		onlyOpenAI.Platforms = []service.ChannelMonitorV2PlatformConfig{
			{Platform: service.PlatformOpenAI, Enabled: true},
			{Platform: service.PlatformAnthropic, Enabled: false},
		}
		items, err = repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{}, onlyOpenAI)
		require.NoError(t, err)
		for _, item := range items {
			require.NotEqual(t, claudeGroup.ID, item.GroupID)
		}

		none := cfg
		none.Platforms = nil
		items, err = repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{}, none)
		require.NoError(t, err)
		require.Empty(t, items)
	})

	t.Run("viewer scope limits groups", func(t *testing.T) {
		items, err := repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{RestrictGroups: true, AllowedGroupIDs: []int64{claudeGroup.ID}}, cfg)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, claudeGroup.ID, items[0].GroupID)

		items, err = repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{RestrictGroups: true}, cfg)
		require.NoError(t, err)
		require.Empty(t, items, "a user without groups sees nothing")

		items, err = repo.ListGroupAccountSummaries(ctx, service.ChannelMonitorV2Filter{GroupIDs: []int64{openaiGroup.ID}}, cfg)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, openaiGroup.ID, items[0].GroupID)
	})

	t.Run("roster lists accounts worst state first", func(t *testing.T) {
		roster := repo.(*channelMonitorV2GroupAccountRepository)
		rows, truncated, err := roster.listGroupAccountRoster(ctx, openaiGroup.ID, 100)
		require.NoError(t, err)
		require.False(t, truncated)
		require.Len(t, rows, 10)

		states := map[int64]service.ChannelMonitorV2GroupAccountRow{}
		for _, row := range rows {
			states[row.ID] = row
		}
		require.NotContains(t, states, deletedID)
		require.Equal(t, service.ChannelMonitorV2AccountStateError, rows[0].State)
		require.Equal(t, "401 invalid api key", states[errorID].Reason)
		require.Equal(t, service.ChannelMonitorV2AccountStateAvailable, states[availableID].State)
		require.Equal(t, service.ChannelMonitorV2AccountStateAvailable, states[expiredNoPauseID].State)
		require.Equal(t, service.ChannelMonitorV2AccountStateAvailable, states[staleWindowID].State)
		require.Equal(t, service.ChannelMonitorV2AccountStateRateLimited, states[rateLimitedID].State)
		require.NotNil(t, states[rateLimitedID].Until)
		require.WithinDuration(t, future, *states[rateLimitedID].Until, time.Second)
		require.Equal(t, service.ChannelMonitorV2AccountStateOverloaded, states[overloadedID].State)
		require.Equal(t, service.ChannelMonitorV2AccountStateTempUnschedulable, states[tempID].State)
		require.Equal(t, "cooling down", states[tempID].Reason)
		require.Equal(t, service.ChannelMonitorV2AccountStateDisabled, states[disabledID].State)
		require.Equal(t, service.ChannelMonitorV2AccountStatePaused, states[pausedID].State)
		require.Equal(t, service.ChannelMonitorV2AccountStateExpired, states[expiredID].State)
		require.Empty(t, states[availableID].Reason)
		require.Nil(t, states[availableID].Until)

		limited, truncated, err := roster.listGroupAccountRoster(ctx, openaiGroup.ID, 3)
		require.NoError(t, err)
		require.True(t, truncated)
		require.Len(t, limited, 3)
		require.Equal(t, rows[:3], limited)
	})
}
