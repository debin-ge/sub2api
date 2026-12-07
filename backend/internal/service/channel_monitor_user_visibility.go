package service

import infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"

// ErrChannelMonitorUserHidden is returned by the user-facing channel monitor
// APIs when channel_monitor_user_visible=false and the caller is not an admin.
var ErrChannelMonitorUserHidden = infraerrors.Forbidden(
	"CHANNEL_MONITOR_USER_HIDDEN",
	"channel status is not available to users",
)

// ChannelMonitorVisibleToViewer reports whether a viewer with the given admin
// flag may use the user-facing channel status page and APIs. Admins always
// may; ordinary users follow channel_monitor_user_visible.
func (r ChannelMonitorRuntime) ChannelMonitorVisibleToViewer(admin bool) bool {
	return admin || r.UserVisible
}
