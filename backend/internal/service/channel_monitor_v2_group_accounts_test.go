package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type channelMonitorV2GroupAccountRepoStub struct {
	summaries    []ChannelMonitorV2GroupAccountSummary
	matrix       *ChannelMonitorV2GroupAccountMatrix
	err          error
	summaryCalls []ChannelMonitorV2Filter
	matrixCalls  []channelMonitorV2GroupAccountMatrixCall
}

type channelMonitorV2GroupAccountMatrixCall struct {
	filter  ChannelMonitorV2Filter
	groupID int64
	limit   int
}

func (s *channelMonitorV2GroupAccountRepoStub) ListGroupAccountSummaries(_ context.Context, filter ChannelMonitorV2Filter, _ ChannelMonitorV2Config) ([]ChannelMonitorV2GroupAccountSummary, error) {
	s.summaryCalls = append(s.summaryCalls, filter)
	if s.err != nil {
		return nil, s.err
	}
	if len(filter.GroupIDs) == 0 {
		return s.summaries, nil
	}
	out := []ChannelMonitorV2GroupAccountSummary{}
	for _, item := range s.summaries {
		for _, id := range filter.GroupIDs {
			if item.GroupID == id {
				out = append(out, item)
			}
		}
	}
	return out, nil
}

func (s *channelMonitorV2GroupAccountRepoStub) GetGroupAccountMatrix(_ context.Context, filter ChannelMonitorV2Filter, _ ChannelMonitorV2Config, groupID int64, limit int) (*ChannelMonitorV2GroupAccountMatrix, error) {
	s.matrixCalls = append(s.matrixCalls, channelMonitorV2GroupAccountMatrixCall{filter: filter, groupID: groupID, limit: limit})
	if s.err != nil {
		return nil, s.err
	}
	return s.matrix, nil
}

func TestChannelMonitorV2GroupAccountsRequiresEnabledConfig(t *testing.T) {
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: false}})
	stub := &channelMonitorV2GroupAccountRepoStub{}
	svc.SetGroupAccountRepository(stub)

	_, err := svc.GroupAccounts(context.Background(), ChannelMonitorV2Filter{})
	require.ErrorIs(t, err, ErrChannelMonitorDisabled)
	_, err = svc.GroupAccountMatrix(context.Background(), ChannelMonitorV2Filter{Platforms: []string{"openai"}}, 1)
	require.ErrorIs(t, err, ErrChannelMonitorDisabled)
	require.Empty(t, stub.summaryCalls)
	require.Empty(t, stub.matrixCalls)
}

func TestChannelMonitorV2GroupAccountsUnavailableWithoutRepository(t *testing.T) {
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}})

	_, err := svc.GroupAccounts(context.Background(), ChannelMonitorV2Filter{})
	require.ErrorIs(t, err, ErrChannelMonitorV2GroupAccountsUnavailable)
	_, err = svc.GroupAccountMatrix(context.Background(), ChannelMonitorV2Filter{Platforms: []string{"openai"}}, 1)
	require.ErrorIs(t, err, ErrChannelMonitorV2GroupAccountsUnavailable)
}

func TestChannelMonitorV2GroupAccountsPassesViewerScopeThrough(t *testing.T) {
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}})
	stub := &channelMonitorV2GroupAccountRepoStub{summaries: []ChannelMonitorV2GroupAccountSummary{
		{GroupID: 3, GroupName: "pro", Platform: "openai", Total: 4, Available: 2, Limited: 1, Unavailable: 1},
	}}
	svc.SetGroupAccountRepository(stub)

	filter := ChannelMonitorV2Filter{RestrictGroups: true, AllowedGroupIDs: []int64{3}, Platforms: []string{"openai"}}
	result, err := svc.GroupAccounts(context.Background(), filter)
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, int64(2), result.Items[0].Available)
	require.False(t, result.ComputedAt.IsZero())
	require.Len(t, stub.summaryCalls, 1)
	require.True(t, stub.summaryCalls[0].RestrictGroups)
	require.Equal(t, []int64{3}, stub.summaryCalls[0].AllowedGroupIDs)
}

func TestChannelMonitorV2GroupAccountsNeverReturnsNilItems(t *testing.T) {
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}})
	svc.SetGroupAccountRepository(&channelMonitorV2GroupAccountRepoStub{})

	result, err := svc.GroupAccounts(context.Background(), ChannelMonitorV2Filter{})
	require.NoError(t, err)
	require.NotNil(t, result.Items)
	require.Empty(t, result.Items)
}

func TestChannelMonitorV2GroupAccountMatrixValidatesRequest(t *testing.T) {
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}})
	stub := &channelMonitorV2GroupAccountRepoStub{}
	svc.SetGroupAccountRepository(stub)

	for _, platforms := range [][]string{nil, {"openai", "anthropic"}} {
		_, err := svc.GroupAccountMatrix(context.Background(), ChannelMonitorV2Filter{Platforms: platforms}, 3)
		require.ErrorIs(t, err, ErrChannelMonitorV2GroupAccountsPlatformRequired)
	}
	_, err := svc.GroupAccountMatrix(context.Background(), ChannelMonitorV2Filter{Platforms: []string{"openai"}}, 0)
	require.ErrorIs(t, err, ErrChannelMonitorV2GroupNotMonitored)
	require.Empty(t, stub.matrixCalls)

	// A repository that finds nothing must not surface as a nil payload.
	_, err = svc.GroupAccountMatrix(context.Background(), ChannelMonitorV2Filter{Platforms: []string{"openai"}}, 3)
	require.ErrorIs(t, err, ErrChannelMonitorV2GroupNotMonitored)
}

func TestChannelMonitorV2GroupAccountMatrixNarrowsFilterToTheRow(t *testing.T) {
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}})
	stub := &channelMonitorV2GroupAccountRepoStub{matrix: &ChannelMonitorV2GroupAccountMatrix{GroupID: 3, GroupName: "pro", Platform: "openai", Truncated: true}}
	svc.SetGroupAccountRepository(stub)

	filter := ChannelMonitorV2Filter{Platforms: []string{" OpenAI "}, GroupIDs: []int64{7, 8}, Models: []string{"gpt-5"}}
	result, err := svc.GroupAccountMatrix(context.Background(), filter, 3)
	require.NoError(t, err)
	require.Equal(t, "pro", result.GroupName)
	require.True(t, result.Truncated)
	require.NotNil(t, result.Items, "items must serialize as [] not null")

	require.Len(t, stub.matrixCalls, 1)
	call := stub.matrixCalls[0]
	require.Equal(t, int64(3), call.groupID)
	require.Equal(t, ChannelMonitorV2GroupAccountDetailLimit, call.limit)
	require.Equal(t, []string{"openai"}, call.filter.Platforms)
	require.Nil(t, call.filter.GroupIDs, "the path group replaces picker group filters")
	require.Equal(t, []string{"gpt-5"}, call.filter.Models, "the row model scope is kept")
}

func TestChannelMonitorV2GroupAccountsPropagatesRepositoryErrors(t *testing.T) {
	boom := errors.New("boom")
	svc := NewChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}})
	svc.SetGroupAccountRepository(&channelMonitorV2GroupAccountRepoStub{err: boom})

	_, err := svc.GroupAccounts(context.Background(), ChannelMonitorV2Filter{})
	require.ErrorIs(t, err, boom)
	_, err = svc.GroupAccountMatrix(context.Background(), ChannelMonitorV2Filter{Platforms: []string{"openai"}}, 3)
	require.ErrorIs(t, err, boom)
}

func TestProvideChannelMonitorV2ServiceWiresGroupAccountRepository(t *testing.T) {
	// Guard: the drill-down silently 503s if the provider stops injecting the
	// fork-owned repository (e.g. after an upstream merge rewrites the provider).
	stub := &channelMonitorV2GroupAccountRepoStub{}
	svc := ProvideChannelMonitorV2Service(&channelMonitorV2RepoStub{config: ChannelMonitorV2Config{Enabled: true}}, nil, stub)

	_, err := svc.GroupAccounts(context.Background(), ChannelMonitorV2Filter{})
	require.NoError(t, err)
	require.Len(t, stub.summaryCalls, 1)
}

func TestChannelMonitorRuntimeVisibleToViewer(t *testing.T) {
	require.True(t, ChannelMonitorRuntime{UserVisible: true}.ChannelMonitorVisibleToViewer(false))
	require.False(t, ChannelMonitorRuntime{UserVisible: false}.ChannelMonitorVisibleToViewer(false))
	require.True(t, ChannelMonitorRuntime{UserVisible: false}.ChannelMonitorVisibleToViewer(true))
}
