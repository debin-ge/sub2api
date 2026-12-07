package service

import (
	"context"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// Account availability states reported by the V2 group account drill-down.
// The precedence (first match wins) mirrors the scheduler's eligibility
// filter, so a group's Available count equals the accounts the gateway can
// actually pick right now (same rule as the admin group page "可用" column):
//
//	error → disabled → paused → expired → rate_limited → overloaded →
//	temp_unschedulable → available
const (
	ChannelMonitorV2AccountStateAvailable         = "available"
	ChannelMonitorV2AccountStateRateLimited       = "rate_limited"
	ChannelMonitorV2AccountStateOverloaded        = "overloaded"
	ChannelMonitorV2AccountStateTempUnschedulable = "temp_unschedulable"
	ChannelMonitorV2AccountStatePaused            = "paused"
	ChannelMonitorV2AccountStateExpired           = "expired"
	ChannelMonitorV2AccountStateError             = "error"
	ChannelMonitorV2AccountStateDisabled          = "disabled"
	// ChannelMonitorV2AccountStateDeleted only appears on accounts that served
	// the window but have since been deleted.
	ChannelMonitorV2AccountStateDeleted = "deleted"
)

// ChannelMonitorV2GroupAccountDetailLimit caps the per-group account rows
// returned to admins; the summary counts always cover every account.
const ChannelMonitorV2GroupAccountDetailLimit = 500

var (
	ErrChannelMonitorV2GroupNotMonitored = infraerrors.NotFound(
		"CHANNEL_MONITOR_V2_GROUP_NOT_MONITORED",
		"group is not in the channel monitor scope",
	)
	ErrChannelMonitorV2GroupAccountsUnavailable = infraerrors.ServiceUnavailable(
		"CHANNEL_MONITOR_V2_GROUP_ACCOUNTS_UNAVAILABLE",
		"group account availability is not available",
	)
	ErrChannelMonitorV2GroupAccountsPlatformRequired = infraerrors.BadRequest(
		"CHANNEL_MONITOR_V2_GROUP_ACCOUNTS_PLATFORM_REQUIRED",
		"exactly one platform is required",
	)
)

// ChannelMonitorV2GroupAccountSummary is the per-group account availability
// shown on the channel status page. It carries counts only, so it is safe for
// ordinary users; account identities live in the admin-only detail.
type ChannelMonitorV2GroupAccountSummary struct {
	GroupID   int64  `json:"group_id"`
	GroupName string `json:"group_name"`
	Platform  string `json:"platform"`
	Total     int64  `json:"total"`
	Available int64  `json:"available"`
	// Limited counts active, schedulable accounts that are temporarily out of
	// rotation (rate limited, overloaded, or temp-unschedulable) and will come
	// back on their own.
	Limited int64 `json:"limited"`
	// Unavailable counts accounts that need operator action or never come back
	// on their own: error, disabled, manually paused, or expired.
	Unavailable int64 `json:"unavailable"`
}

type ChannelMonitorV2GroupAccountList struct {
	ComputedAt time.Time                             `json:"computed_at"`
	Items      []ChannelMonitorV2GroupAccountSummary `json:"items"`
}

// ChannelMonitorV2GroupAccountRow is one account in the admin drill-down,
// described by its current scheduling state.
type ChannelMonitorV2GroupAccountRow struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Type     string `json:"type"`
	Priority int    `json:"priority"`
	State    string `json:"state"`
	// Until is when a temporary state ends (or when the account expired).
	Until *time.Time `json:"until,omitempty"`
	// Reason is the stored error / temp-unschedulable reason, if any.
	Reason string `json:"reason,omitempty"`
}

// ChannelMonitorV2GroupAccountMatrixRow is one account row under an expanded
// matrix row: its current state plus traffic health over the same buckets
// the matrix uses, so the pulse cells line up column for column.
type ChannelMonitorV2GroupAccountMatrixRow struct {
	ChannelMonitorV2GroupAccountRow
	// Bound is false for accounts that served the group inside the window
	// but are no longer bound to it.
	Bound   bool                         `json:"bound"`
	Metrics ChannelMonitorV2Metric       `json:"metrics"`
	Health  ChannelMonitorV2Health       `json:"health"`
	Buckets []ChannelMonitorV2TrendPoint `json:"buckets"`
}

type ChannelMonitorV2GroupAccountMatrix struct {
	GroupID   int64                                   `json:"group_id"`
	GroupName string                                  `json:"group_name"`
	Platform  string                                  `json:"platform"`
	Coverage  ChannelMonitorV2Coverage                `json:"coverage"`
	Items     []ChannelMonitorV2GroupAccountMatrixRow `json:"items"`
	// Truncated is true when the group has more accounts than the detail limit.
	Truncated bool `json:"truncated"`
}

// ChannelMonitorV2GroupAccountRepository loads account availability for the
// groups covered by channel monitor V2.
type ChannelMonitorV2GroupAccountRepository interface {
	// ListGroupAccountSummaries returns every active group inside the monitor
	// scope — config group_ids ∩ viewer scope ∩ filter groups, restricted to
	// enabled platforms ∩ filter platforms (the platform_group matrix rules).
	ListGroupAccountSummaries(ctx context.Context, filter ChannelMonitorV2Filter, cfg ChannelMonitorV2Config) ([]ChannelMonitorV2GroupAccountSummary, error)
	// GetGroupAccountMatrix returns up to limit accounts of one monitored
	// group with per-bucket traffic health for filter's window. filter carries
	// exactly one platform (the matrix row's) and the row's model scope. It
	// returns ErrChannelMonitorV2GroupNotMonitored when the group/platform pair
	// is outside the monitor scope.
	GetGroupAccountMatrix(ctx context.Context, filter ChannelMonitorV2Filter, cfg ChannelMonitorV2Config, groupID int64, limit int) (*ChannelMonitorV2GroupAccountMatrix, error)
}

// SetGroupAccountRepository wires the group account availability source.
func (s *ChannelMonitorV2Service) SetGroupAccountRepository(r ChannelMonitorV2GroupAccountRepository) {
	if s == nil {
		return
	}
	s.groupAccounts = r
}

// GroupAccounts returns per-group account availability counts for the groups
// the filter can see. Callers must have scoped the filter to the viewer
// (RestrictGroups/AllowedGroupIDs) before calling.
func (s *ChannelMonitorV2Service) GroupAccounts(ctx context.Context, filter ChannelMonitorV2Filter) (*ChannelMonitorV2GroupAccountList, error) {
	cfg, err := s.getEnabledConfig(ctx)
	if err != nil {
		return nil, err
	}
	if s.groupAccounts == nil {
		return nil, ErrChannelMonitorV2GroupAccountsUnavailable
	}
	items, err := s.groupAccounts.ListGroupAccountSummaries(ctx, filter, *cfg)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []ChannelMonitorV2GroupAccountSummary{}
	}
	return &ChannelMonitorV2GroupAccountList{ComputedAt: s.now().UTC(), Items: items}, nil
}

// GroupAccountMatrix returns the account rows of one matrix row (a group on
// one platform). It exposes account names, so only admin routes may call it.
func (s *ChannelMonitorV2Service) GroupAccountMatrix(ctx context.Context, filter ChannelMonitorV2Filter, groupID int64) (*ChannelMonitorV2GroupAccountMatrix, error) {
	cfg, err := s.getEnabledConfig(ctx)
	if err != nil {
		return nil, err
	}
	if s.groupAccounts == nil {
		return nil, ErrChannelMonitorV2GroupAccountsUnavailable
	}
	if len(filter.Platforms) != 1 {
		return nil, ErrChannelMonitorV2GroupAccountsPlatformRequired
	}
	if groupID <= 0 {
		return nil, ErrChannelMonitorV2GroupNotMonitored
	}
	filter.Platforms = []string{strings.ToLower(strings.TrimSpace(filter.Platforms[0]))}
	// The path names the group; picker group filters do not apply.
	filter.GroupIDs = nil
	result, err := s.groupAccounts.GetGroupAccountMatrix(ctx, filter, *cfg, groupID, ChannelMonitorV2GroupAccountDetailLimit)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, ErrChannelMonitorV2GroupNotMonitored
	}
	if result.Items == nil {
		result.Items = []ChannelMonitorV2GroupAccountMatrixRow{}
	}
	return result, nil
}
