package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// channelMonitorUserVisibilityGuard blocks ordinary users from the user-facing
// channel monitor APIs (V1 /channel-monitors and V2 /channel-monitor-v2) when
// the operator turned channel_monitor_user_visible off. Admins pass through so
// they can still preview the user page.
//
// It must run after JWT auth (which puts the role into the context). A missing
// setting service fails open, matching the setting's default (visible).
func channelMonitorUserVisibilityGuard(settingService *service.SettingService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if settingService == nil {
			c.Next()
			return
		}
		role, _ := middleware.GetUserRoleFromContext(c)
		rt := settingService.GetChannelMonitorRuntime(c.Request.Context())
		if rt.ChannelMonitorVisibleToViewer(role == service.RoleAdmin) {
			c.Next()
			return
		}
		response.ErrorFrom(c, service.ErrChannelMonitorUserHidden)
		c.Abort()
	}
}
