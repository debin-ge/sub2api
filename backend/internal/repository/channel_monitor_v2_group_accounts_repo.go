package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// channelMonitorV2GroupAccountReasonMaxRunes bounds the admin-only reason text.
const channelMonitorV2GroupAccountReasonMaxRunes = 300

type channelMonitorV2GroupAccountRepository struct {
	db *sql.DB
}

// NewChannelMonitorV2GroupAccountRepository backs the channel monitor V2
// per-group account availability drill-down.
func NewChannelMonitorV2GroupAccountRepository(db *sql.DB) service.ChannelMonitorV2GroupAccountRepository {
	return &channelMonitorV2GroupAccountRepository{db: db}
}

// channelMonitorV2GroupPlatformSQL normalizes groups.platform the same way the
// V2 matrix does (loadChannelMonitorV2GroupInfo), so platform filters match.
const channelMonitorV2GroupPlatformSQL = `lower(COALESCE(NULLIF(TRIM(g.platform), ''), 'unknown'))`

// channelMonitorV2AccountStateSQL classifies one account (alias a) in the
// precedence documented on the service state constants. Its "available"
// branch is exactly groupAccountAvailableSQL and the three window branches are
// exactly groupAccountTemporarilyLimitedSQL, so summary counts and the detail
// list never disagree.
const channelMonitorV2AccountStateSQL = `CASE
		WHEN a.status = 'error' THEN 'error'
		WHEN a.status <> 'active' THEN 'disabled'
		WHEN a.schedulable = FALSE THEN 'paused'
		WHEN a.expires_at IS NOT NULL AND a.expires_at <= NOW() AND a.auto_pause_on_expired = TRUE THEN 'expired'
		WHEN a.rate_limit_reset_at > NOW() THEN 'rate_limited'
		WHEN a.overload_until > NOW() THEN 'overloaded'
		WHEN a.temp_unschedulable_until > NOW() THEN 'temp_unschedulable'
		ELSE 'available'
	END`

func (r *channelMonitorV2GroupAccountRepository) ListGroupAccountSummaries(ctx context.Context, filter service.ChannelMonitorV2Filter, cfg service.ChannelMonitorV2Config) ([]service.ChannelMonitorV2GroupAccountSummary, error) {
	out := []service.ChannelMonitorV2GroupAccountSummary{}
	// Same scope rules as the platform_group matrix: config groups (empty =
	// every active group) ∩ viewer groups ∩ selected groups, and only groups
	// whose platform is enabled in the config (∩ selected platforms).
	groups, groupScopeEmpty := channelMonitorV2ScopedGroupIDs(filter, cfg)
	if groupScopeEmpty {
		return out, nil
	}
	platforms := channelMonitorV2EnabledPlatforms(cfg)
	if len(filter.Platforms) > 0 {
		platforms = intersectStrings(platforms, lowerStrings(filter.Platforms))
	}
	if len(platforms) == 0 {
		return out, nil
	}

	args := []any{pq.Array(platforms)}
	groupCondition := ""
	if len(groups) > 0 {
		args = append(args, pq.Array(groups))
		groupCondition = fmt.Sprintf(" AND g.id = ANY($%d)", len(args))
	}
	query := fmt.Sprintf(`SELECT g.id,
			COALESCE(g.name, ''),
			%[1]s AS platform,
			COUNT(a.id) AS total,
			COUNT(a.id) FILTER (WHERE %[2]s) AS available,
			COUNT(a.id) FILTER (WHERE %[3]s) AS limited
		FROM groups g
		LEFT JOIN account_groups ag ON ag.group_id = g.id
		LEFT JOIN accounts a ON a.id = ag.account_id AND a.deleted_at IS NULL
		WHERE g.deleted_at IS NULL
			AND g.status = 'active'
			AND %[1]s = ANY($1)%[4]s
		GROUP BY g.id, g.name, g.platform, g.sort_order
		ORDER BY platform, g.sort_order, g.id`,
		channelMonitorV2GroupPlatformSQL, groupAccountAvailableSQL, groupAccountTemporarilyLimitedSQL, groupCondition)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item service.ChannelMonitorV2GroupAccountSummary
		if err := rows.Scan(&item.GroupID, &item.GroupName, &item.Platform, &item.Total, &item.Available, &item.Limited); err != nil {
			return nil, err
		}
		item.Unavailable = item.Total - item.Available - item.Limited
		if item.Unavailable < 0 {
			item.Unavailable = 0
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// channelMonitorV2AccountRowColumnsSQL selects one account (alias a) in the
// column order scanChannelMonitorV2AccountRow reads; %s is the state expression.
const channelMonitorV2AccountRowColumnsSQL = `a.id, a.name, a.platform, a.type, a.priority,
				%s AS state,
				a.expires_at, a.rate_limit_reset_at, a.overload_until, a.temp_unschedulable_until,
				COALESCE(a.error_message, '') AS error_message,
				COALESCE(a.temp_unschedulable_reason, '') AS temp_unschedulable_reason`

// listGroupAccountRoster returns up to limit accounts bound to the group,
// worst state first, and whether the list was cut off.
func (r *channelMonitorV2GroupAccountRepository) listGroupAccountRoster(ctx context.Context, groupID int64, limit int) ([]service.ChannelMonitorV2GroupAccountRow, bool, error) {
	if groupID <= 0 || limit <= 0 {
		return []service.ChannelMonitorV2GroupAccountRow{}, false, nil
	}
	// Worst states first so a truncated list still shows what needs attention.
	query := fmt.Sprintf(`SELECT * FROM (
			SELECT `+channelMonitorV2AccountRowColumnsSQL+`
			FROM account_groups ag
			JOIN accounts a ON a.id = ag.account_id
			WHERE ag.group_id = $1 AND a.deleted_at IS NULL
		) s
		ORDER BY CASE state
				WHEN 'error' THEN 0
				WHEN 'disabled' THEN 1
				WHEN 'expired' THEN 2
				WHEN 'paused' THEN 3
				WHEN 'rate_limited' THEN 4
				WHEN 'overloaded' THEN 5
				WHEN 'temp_unschedulable' THEN 6
				ELSE 7
			END, priority, name, id
		LIMIT $2`, channelMonitorV2AccountStateSQL)
	out, err := r.queryAccountRows(ctx, query, groupID, limit+1)
	if err != nil {
		return nil, false, err
	}
	truncated := len(out) > limit
	if truncated {
		out = out[:limit]
	}
	return out, truncated, nil
}

// loadAccountsByID resolves accounts that served traffic but are not in the
// roster. Deleted accounts keep their name and report the "deleted" state.
func (r *channelMonitorV2GroupAccountRepository) loadAccountsByID(ctx context.Context, ids []int64) ([]service.ChannelMonitorV2GroupAccountRow, error) {
	if len(ids) == 0 {
		return []service.ChannelMonitorV2GroupAccountRow{}, nil
	}
	state := `CASE WHEN a.deleted_at IS NOT NULL THEN '` + service.ChannelMonitorV2AccountStateDeleted + `' ELSE ` + channelMonitorV2AccountStateSQL + ` END`
	query := fmt.Sprintf(`SELECT `+channelMonitorV2AccountRowColumnsSQL+` FROM accounts a WHERE a.id = ANY($1)`, state)
	return r.queryAccountRows(ctx, query, pq.Array(ids))
}

func (r *channelMonitorV2GroupAccountRepository) queryAccountRows(ctx context.Context, query string, args ...any) ([]service.ChannelMonitorV2GroupAccountRow, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []service.ChannelMonitorV2GroupAccountRow{}
	for rows.Next() {
		var (
			row                                                 service.ChannelMonitorV2GroupAccountRow
			expiresAt, rateLimitReset, overloadUntil, tempUntil sql.NullTime
			errorMessage, tempReason                            string
		)
		if err := rows.Scan(&row.ID, &row.Name, &row.Platform, &row.Type, &row.Priority, &row.State,
			&expiresAt, &rateLimitReset, &overloadUntil, &tempUntil, &errorMessage, &tempReason); err != nil {
			return nil, err
		}
		switch row.State {
		case service.ChannelMonitorV2AccountStateRateLimited:
			row.Until = nullTimePtr(rateLimitReset)
		case service.ChannelMonitorV2AccountStateOverloaded:
			row.Until = nullTimePtr(overloadUntil)
		case service.ChannelMonitorV2AccountStateTempUnschedulable:
			row.Until = nullTimePtr(tempUntil)
			row.Reason = truncateRunes(tempReason, channelMonitorV2GroupAccountReasonMaxRunes)
		case service.ChannelMonitorV2AccountStateExpired:
			row.Until = nullTimePtr(expiresAt)
		case service.ChannelMonitorV2AccountStateError:
			row.Reason = truncateRunes(errorMessage, channelMonitorV2GroupAccountReasonMaxRunes)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func nullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time.UTC()
	return &t
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "…"
}

func lowerStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out = append(out, v)
		}
	}
	return out
}
