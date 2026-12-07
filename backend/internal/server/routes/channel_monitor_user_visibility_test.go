package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newChannelMonitorVisibilitySettings(values map[string]string) *service.SettingService {
	return service.NewSettingService(&channelMonitorRouteSettingRepoStub{values: values}, &config.Config{})
}

func channelMonitorRoleMiddleware(role string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 42})
		if role != "" {
			c.Set(string(middleware.ContextKeyUserRole), role)
		}
		c.Next()
	}
}

func TestChannelMonitorUserVisibilityGuard(t *testing.T) {
	hidden := map[string]string{service.SettingKeyChannelMonitorUserVisible: "false"}
	tests := []struct {
		name       string
		svc        *service.SettingService
		role       string
		wantStatus int
	}{
		{name: "nil setting service fails open", svc: nil, role: service.RoleUser, wantStatus: http.StatusOK},
		{name: "missing key keeps users in", svc: newChannelMonitorVisibilitySettings(map[string]string{}), role: service.RoleUser, wantStatus: http.StatusOK},
		{name: "explicit true keeps users in", svc: newChannelMonitorVisibilitySettings(map[string]string{service.SettingKeyChannelMonitorUserVisible: "true"}), role: service.RoleUser, wantStatus: http.StatusOK},
		{name: "hidden blocks users", svc: newChannelMonitorVisibilitySettings(hidden), role: service.RoleUser, wantStatus: http.StatusForbidden},
		{name: "hidden blocks callers without a role", svc: newChannelMonitorVisibilitySettings(hidden), role: "", wantStatus: http.StatusForbidden},
		{name: "hidden still lets admins in", svc: newChannelMonitorVisibilitySettings(hidden), role: service.RoleAdmin, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(channelMonitorRoleMiddleware(tt.role))
			router.Use(channelMonitorUserVisibilityGuard(tt.svc))
			router.GET("/test", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/test", nil))
			require.Equal(t, tt.wantStatus, rec.Code)
			if tt.wantStatus == http.StatusForbidden {
				require.Contains(t, rec.Body.String(), "CHANNEL_MONITOR_USER_HIDDEN")
			}
		})
	}
}

// TestUserChannelMonitorRoutesHonorUserVisibility guards the route wiring: both
// user-facing monitor groups (V1 and V2) must sit behind the visibility guard,
// and the group account endpoints must stay registered. A dropped .Use(...) or
// route line (e.g. during an upstream merge) fails here.
func TestUserChannelMonitorRoutesHonorUserVisibility(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := newChannelMonitorVisibilitySettings(map[string]string{
		service.SettingKeyChannelMonitorEnabled:     "true",
		service.SettingKeyChannelMonitorMode:        service.ChannelMonitorModeV2,
		service.SettingKeyChannelMonitorUserVisible: "false",
	})
	router := gin.New()
	v1 := router.Group("/api/v1")
	h := &handler.Handlers{Admin: &handler.AdminHandlers{}}
	require.NotPanics(t, func() {
		RegisterUserRoutes(v1, h, middleware.JWTAuthMiddleware(channelMonitorRoleMiddleware(service.RoleUser)), middleware.AuditLogMiddleware(mcpRouteNext), settings, nil)
		RegisterAdminRoutes(v1, h, middleware.AdminAuthMiddleware(channelMonitorRoleMiddleware(service.RoleAdmin)), middleware.AuditLogMiddleware(mcpRouteNext), middleware.StepUpAuthMiddleware(mcpRouteNext), settings, nil)
	})

	registered := map[string]bool{}
	for _, route := range router.Routes() {
		registered[route.Method+" "+route.Path] = true
	}
	for _, route := range []string{
		"GET /api/v1/channel-monitor-v2/group-accounts",
		"GET /api/v1/admin/channel-monitor-v2/group-accounts",
		"GET /api/v1/admin/channel-monitor-v2/group-accounts/:group_id",
	} {
		require.True(t, registered[route], "missing route %s", route)
	}

	// The guard rejects before any (nil) handler runs.
	for _, path := range []string{
		"/api/v1/channel-monitors",
		"/api/v1/channel-monitors/1/status",
		"/api/v1/channel-monitor-v2/snapshot",
		"/api/v1/channel-monitor-v2/group-accounts",
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusForbidden, rec.Code, path)
		require.Contains(t, rec.Body.String(), "CHANNEL_MONITOR_USER_HIDDEN", path)
	}
}
