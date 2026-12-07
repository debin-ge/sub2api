package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// channelMonitorV2ConfigRepoStub only answers GetConfig; the embedded nil
// interface panics if a test unexpectedly reaches any other method.
type channelMonitorV2ConfigRepoStub struct {
	service.ChannelMonitorV2Repository
	cfg service.ChannelMonitorV2Config
}

func (s *channelMonitorV2ConfigRepoStub) GetConfig(context.Context) (*service.ChannelMonitorV2Config, error) {
	cfg := s.cfg
	return &cfg, nil
}

type channelMonitorV2GroupAccountRepoStub struct {
	summaries     []service.ChannelMonitorV2GroupAccountSummary
	accounts      []service.ChannelMonitorV2GroupAccountMatrixRow
	filters       []service.ChannelMonitorV2Filter
	matrixFilters []service.ChannelMonitorV2Filter
}

func (s *channelMonitorV2GroupAccountRepoStub) ListGroupAccountSummaries(_ context.Context, filter service.ChannelMonitorV2Filter, _ service.ChannelMonitorV2Config) ([]service.ChannelMonitorV2GroupAccountSummary, error) {
	s.filters = append(s.filters, filter)
	out := []service.ChannelMonitorV2GroupAccountSummary{}
	for _, item := range s.summaries {
		if len(filter.GroupIDs) == 0 || item.GroupID == filter.GroupIDs[0] {
			out = append(out, item)
		}
	}
	return out, nil
}

// GetGroupAccountMatrix only knows group 3; anything else is out of scope.
func (s *channelMonitorV2GroupAccountRepoStub) GetGroupAccountMatrix(_ context.Context, filter service.ChannelMonitorV2Filter, _ service.ChannelMonitorV2Config, groupID int64, _ int) (*service.ChannelMonitorV2GroupAccountMatrix, error) {
	s.matrixFilters = append(s.matrixFilters, filter)
	if groupID != 3 {
		return nil, service.ErrChannelMonitorV2GroupNotMonitored
	}
	return &service.ChannelMonitorV2GroupAccountMatrix{GroupID: 3, GroupName: "pro", Platform: filter.Platforms[0], Items: s.accounts}, nil
}

func newChannelMonitorV2GroupAccountHandler(groups *channelMonitorV2GroupAccountRepoStub, authorizer channelMonitorV2GroupAuthorizer) *ChannelMonitorV2Handler {
	svc := service.NewChannelMonitorV2Service(&channelMonitorV2ConfigRepoStub{cfg: service.ChannelMonitorV2Config{Enabled: true}})
	svc.SetGroupAccountRepository(groups)
	return &ChannelMonitorV2Handler{service: svc, apiKeyService: authorizer}
}

func TestChannelMonitorV2GroupAccountsScopesOrdinaryUsers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groups := &channelMonitorV2GroupAccountRepoStub{summaries: []service.ChannelMonitorV2GroupAccountSummary{
		{GroupID: 3, GroupName: "pro", Platform: "openai", Total: 2, Available: 1, Unavailable: 1},
	}}
	authorizer := &channelMonitorV2GroupAuthorizerStub{groups: []service.Group{{ID: 3}}}
	h := newChannelMonitorV2GroupAccountHandler(groups, authorizer)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/channel-monitor-v2/group-accounts?platform=openai", nil)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 42})
	c.Set(string(middleware.ContextKeyUserRole), service.RoleUser)
	h.GroupAccounts(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Len(t, groups.filters, 1)
	require.True(t, groups.filters[0].RestrictGroups)
	require.Equal(t, []int64{3}, groups.filters[0].AllowedGroupIDs)
	require.Equal(t, []string{"openai"}, groups.filters[0].Platforms)

	var body struct {
		Data service.ChannelMonitorV2GroupAccountList `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Len(t, body.Data.Items, 1)
	require.Equal(t, int64(1), body.Data.Items[0].Available)
	require.NotContains(t, recorder.Body.String(), `"accounts"`, "the summary must not carry account identities")
}

func TestChannelMonitorV2GroupAccountsLeavesAdminsUnrestricted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groups := &channelMonitorV2GroupAccountRepoStub{}
	authorizer := &channelMonitorV2GroupAuthorizerStub{}
	h := newChannelMonitorV2GroupAccountHandler(groups, authorizer)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/channel-monitor-v2/group-accounts", nil)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1})
	c.Set(string(middleware.ContextKeyUserRole), service.RoleAdmin)
	h.GroupAccounts(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.False(t, groups.filters[0].RestrictGroups)
	require.Empty(t, authorizer.calls)
}

func TestChannelMonitorV2AdminGroupAccountMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groups := &channelMonitorV2GroupAccountRepoStub{
		accounts: []service.ChannelMonitorV2GroupAccountMatrixRow{{
			ChannelMonitorV2GroupAccountRow: service.ChannelMonitorV2GroupAccountRow{ID: 11, Name: "acc-1", State: service.ChannelMonitorV2AccountStateAvailable},
			Bound:                           true,
		}},
	}
	h := newChannelMonitorV2GroupAccountHandler(groups, nil)

	call := func(groupID, query string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/channel-monitor-v2/group-accounts/"+groupID+"?"+query, nil)
		c.Params = gin.Params{{Key: "group_id", Value: groupID}}
		h.AdminGroupAccountMatrix(c)
		return recorder
	}

	require.Equal(t, http.StatusBadRequest, call("abc", "platform=openai").Code)
	require.Equal(t, http.StatusBadRequest, call("0", "platform=openai").Code)
	require.Equal(t, http.StatusBadRequest, call("3", "platform=openai&range=1y").Code)
	missingPlatform := call("3", "range=24h")
	require.Equal(t, http.StatusBadRequest, missingPlatform.Code)
	require.Contains(t, missingPlatform.Body.String(), "CHANNEL_MONITOR_V2_GROUP_ACCOUNTS_PLATFORM_REQUIRED")
	notFound := call("99", "platform=openai")
	require.Equal(t, http.StatusNotFound, notFound.Code)
	require.Contains(t, notFound.Body.String(), "CHANNEL_MONITOR_V2_GROUP_NOT_MONITORED")

	ok := call("3", "range=24h&platform=openai&model=gpt-5&group_id=8")
	require.Equal(t, http.StatusOK, ok.Code)
	var body struct {
		Data service.ChannelMonitorV2GroupAccountMatrix `json:"data"`
	}
	require.NoError(t, json.Unmarshal(ok.Body.Bytes(), &body))
	require.Equal(t, int64(3), body.Data.GroupID)
	require.Len(t, body.Data.Items, 1)
	require.Equal(t, "acc-1", body.Data.Items[0].Name)
	require.True(t, body.Data.Items[0].Bound)

	last := groups.matrixFilters[len(groups.matrixFilters)-1]
	require.Equal(t, "24h", last.Range)
	require.Equal(t, time.Hour, last.Bucket, "buckets follow the matrix range")
	require.Equal(t, []string{"gpt-5"}, last.Models)
	require.Nil(t, last.GroupIDs)
}
