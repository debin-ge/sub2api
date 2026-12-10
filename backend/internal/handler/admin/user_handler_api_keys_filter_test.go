package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type userAPIKeysRecordingStub struct {
	service.AdminService
	page, pageSize int
	filters        service.APIKeyListFilters
}

func (s *userAPIKeysRecordingStub) GetUserAPIKeys(_ context.Context, _ int64, page, pageSize int, _, _ string, filters service.APIKeyListFilters) ([]service.APIKey, int64, error) {
	s.page, s.pageSize, s.filters = page, pageSize, filters
	return nil, 0, nil
}

func getUserAPIKeys(t *testing.T, rawQuery string) *userAPIKeysRecordingStub {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := &userAPIKeysRecordingStub{AdminService: newStubAdminService()}
	r := gin.New()
	r.GET("/admin/users/:id/api-keys", NewUserHandler(svc, nil, nil, nil, nil, nil, nil).GetUserAPIKeys)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/admin/users/7/api-keys?"+rawQuery, nil)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	return svc
}

// Guards the fork wiring that lets the admin dialog page and filter a user's
// keys; losing it in an upstream merge would hide all but the 20 newest keys.
func TestAdminGetUserAPIKeys_PassesPaginationAndFilters(t *testing.T) {
	svc := getUserAPIKeys(t, "page=3&page_size=50&search=%20prod%20&status=inactive")
	require.Equal(t, 3, svc.page)
	require.Equal(t, 50, svc.pageSize)
	require.Equal(t, "prod", svc.filters.Search)
	require.Equal(t, "inactive", svc.filters.Status)
	require.Nil(t, svc.filters.GroupID)
}

func TestAdminGetUserAPIKeys_NoFiltersByDefault(t *testing.T) {
	svc := getUserAPIKeys(t, "")
	require.Equal(t, service.APIKeyListFilters{}, svc.filters)
}

func TestAdminGetUserAPIKeys_TruncatesSearchByRune(t *testing.T) {
	svc := getUserAPIKeys(t, "search="+strings.Repeat("密", 150))
	require.Equal(t, strings.Repeat("密", 100), svc.filters.Search)
}
