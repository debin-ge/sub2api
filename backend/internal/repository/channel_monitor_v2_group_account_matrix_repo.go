package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Per-account traffic for the channel monitor V2 matrix drill-down.
//
// The aggregated V2 fact tables have no account dimension, so an expanded
// matrix row reads the raw usage/error logs of that one group on demand
// (usage_logs (group_id, created_at) and ops_error_logs (group_id, created_at)
// are indexed). Every rule that decides a matrix cell is reused rather than
// re-derived, so an account row is scored exactly like its parent row:
//
//   - platform: channelMonitorV2PlatformSQL (usage) / the aggregator's
//     composite-aware error platform expression
//   - model scope: channelMonitorV2ModelSelected on the raw model
//   - success: usageLogSuccessFilterUL, excluding request types 4/6
//   - latency percentiles: channelMonitorV2HistogramBoundSQL buckets
//   - errors: last error per request id (90 min lookback), status >= 400 or
//     cyber_policy, count_tokens excluded, classified by the aggregator's own
//     CASE so ignored categories drop out of the error rate the same way
//   - buckets: date_bin on the UTC origin, window clamped to the aggregation
//     coverage, so columns align with the matrix and sums match its timing.

// channelMonitorV2ErrorPlatformSQL mirrors the platform expression inside
// channelMonitorV2ErrorAggregationSQL (alias e for current_error).
const channelMonitorV2ErrorPlatformSQL = `lower(CASE
      WHEN g.platform = 'composite' THEN COALESCE(NULLIF(TRIM(a.platform), ''), NULLIF(NULLIF(lower(TRIM(e.platform)), ''), 'composite'), 'unknown')
      ELSE COALESCE(NULLIF(TRIM(e.platform), ''), 'unknown')
    END)`

const channelMonitorV2ErrorModelSQL = `COALESCE(NULLIF(TRIM(e.requested_model), ''), NULLIF(TRIM(e.model), ''), 'unknown')`

// channelMonitorV2ErrorCategorySQL is the aggregator's classifier, lifted
// verbatim from channelMonitorV2ErrorAggregationSQL so the two can never
// drift. It reads error_type, error_owner, status_code, upstream_status_code
// and text.
var channelMonitorV2ErrorCategorySQL = extractChannelMonitorV2ErrorCategorySQL(channelMonitorV2ErrorAggregationSQL)

func extractChannelMonitorV2ErrorCategorySQL(aggregation string) string {
	const head, tail = "SELECT *, CASE", "END AS category"
	start := strings.Index(aggregation, head)
	if start < 0 {
		return ""
	}
	end := strings.Index(aggregation[start:], tail)
	if end < 0 {
		return ""
	}
	return aggregation[start+len("SELECT *, ") : start+end+len("END")]
}

// $1 bucket interval, $2 group id, $3/$4 window, $5 platform.
var channelMonitorV2AccountUsageSQL = `
SELECT ` + channelMonitorV2DateBinExpr("ul.created_at") + `, ul.account_id, ` + channelMonitorV2ModelSQL + `,
       COUNT(DISTINCT COALESCE(NULLIF(ul.request_id, ''), 'usage:' || ul.id::text))
         FILTER (WHERE COALESCE(ul.request_type, 0) NOT IN (4, 6) AND ` + usageLogSuccessFilterUL + `),
       COALESCE(SUM(ul.input_tokens) FILTER (WHERE ` + usageLogSuccessFilterUL + `), 0),
       COALESCE(SUM(ul.output_tokens) FILTER (WHERE ` + usageLogSuccessFilterUL + `), 0),
       COALESCE(SUM(ul.cache_creation_tokens) FILTER (WHERE ` + usageLogSuccessFilterUL + `), 0),
       COALESCE(SUM(ul.cache_read_tokens) FILTER (WHERE ` + usageLogSuccessFilterUL + `), 0),
       COALESCE(SUM(ul.first_token_ms) FILTER (WHERE ul.first_token_ms IS NOT NULL AND ` + usageLogSuccessFilterUL + `), 0),
       COUNT(ul.first_token_ms) FILTER (WHERE ` + usageLogSuccessFilterUL + `),
       COALESCE(SUM(ul.duration_ms) FILTER (WHERE ul.duration_ms IS NOT NULL AND ` + usageLogSuccessFilterUL + `), 0),
       COUNT(ul.duration_ms) FILTER (WHERE ` + usageLogSuccessFilterUL + `)
FROM usage_logs ul
LEFT JOIN groups g ON g.id = ul.group_id
LEFT JOIN accounts a ON a.id = ul.account_id
WHERE ul.group_id = $2 AND ul.created_at >= $3 AND ul.created_at < $4
  AND ul.account_id IS NOT NULL AND ` + channelMonitorV2PlatformSQL + ` = $5
GROUP BY 1, 2, 3`

var channelMonitorV2AccountHistogramSQL = `
SELECT ` + channelMonitorV2DateBinExpr("ul.created_at") + `, ul.account_id, ` + channelMonitorV2ModelSQL + `,
       latency.metric, ` + channelMonitorV2HistogramBoundSQL("latency.value_ms") + `, COUNT(*)
FROM usage_logs ul
LEFT JOIN groups g ON g.id = ul.group_id
LEFT JOIN accounts a ON a.id = ul.account_id
CROSS JOIN LATERAL (VALUES ('ttft'::text, ul.first_token_ms), ('duration'::text, ul.duration_ms)) latency(metric, value_ms)
WHERE ul.group_id = $2 AND ul.created_at >= $3 AND ul.created_at < $4
  AND ul.account_id IS NOT NULL AND ` + channelMonitorV2PlatformSQL + ` = $5
  AND latency.value_ms IS NOT NULL AND latency.value_ms >= 0
  AND ` + usageLogSuccessFilterUL + `
GROUP BY 1, 2, 3, 4, 5`

func channelMonitorV2AccountErrorSQL(categorySQL string) string {
	return `
WITH candidate_ids AS MATERIALIZED (
  SELECT DISTINCT request_id
  FROM ops_error_logs
  WHERE group_id = $2 AND created_at >= $3 AND created_at < $4 AND NULLIF(request_id, '') IS NOT NULL
), dedup AS (
  SELECT DISTINCT ON (COALESCE(NULLIF(e.request_id, ''), 'error:' || e.id::text))
    e.created_at, e.account_id,
    ` + channelMonitorV2ErrorPlatformSQL + ` AS platform,
    ` + channelMonitorV2ErrorModelSQL + ` AS model,
    e.error_type, e.error_owner, COALESCE(e.status_code, 0) AS status_code,
    COALESCE(e.upstream_status_code, 0) AS upstream_status_code,
    lower(CONCAT_WS(' ', e.error_type, e.error_source, e.error_message, e.upstream_error_message, e.upstream_error_detail, e.error_body)) AS text
  FROM ops_error_logs e
  LEFT JOIN groups g ON g.id = e.group_id
  LEFT JOIN accounts a ON a.id = e.account_id
  WHERE e.group_id = $2
    AND (
      (NULLIF(e.request_id, '') IS NULL AND e.created_at >= $3 AND e.created_at < $4)
      OR (
        e.request_id IN (SELECT request_id FROM candidate_ids)
        AND e.created_at >= $3::timestamptz - INTERVAL '90 minutes'
        AND e.created_at < $4
      )
    )
    AND NOT e.is_count_tokens
    AND (COALESCE(e.status_code, 0) >= 400 OR e.error_type = 'cyber_policy')
  ORDER BY COALESCE(NULLIF(e.request_id, ''), 'error:' || e.id::text), e.created_at DESC, e.id DESC
)
SELECT ` + channelMonitorV2DateBinExpr("created_at") + `, account_id, model, ` + categorySQL + ` AS category, COUNT(*)
FROM dedup
WHERE created_at >= $3 AND created_at < $4 AND account_id IS NOT NULL AND platform = $5
GROUP BY 1, 2, 3, 4`
}

type channelMonitorV2AccountTraffic struct {
	total           *metricAccumulator
	buckets         map[string]*metricAccumulator
	ignoredTotal    int64
	ignoredByBucket map[string]int64
	requests        int64
}

func newChannelMonitorV2AccountTraffic() *channelMonitorV2AccountTraffic {
	return &channelMonitorV2AccountTraffic{
		total:           newMetricAccumulator(),
		buckets:         map[string]*metricAccumulator{},
		ignoredByBucket: map[string]int64{},
	}
}

func (t *channelMonitorV2AccountTraffic) bucket(key string) *metricAccumulator {
	acc := t.buckets[key]
	if acc == nil {
		acc = newMetricAccumulator()
		t.buckets[key] = acc
	}
	return acc
}

func (r *channelMonitorV2GroupAccountRepository) GetGroupAccountMatrix(ctx context.Context, filter service.ChannelMonitorV2Filter, cfg service.ChannelMonitorV2Config, groupID int64, limit int) (*service.ChannelMonitorV2GroupAccountMatrix, error) {
	if groupID <= 0 || len(filter.Platforms) != 1 {
		return nil, service.ErrChannelMonitorV2GroupNotMonitored
	}
	platform := strings.ToLower(strings.TrimSpace(filter.Platforms[0]))
	if !containsString(channelMonitorV2EnabledPlatforms(cfg), platform) {
		return nil, service.ErrChannelMonitorV2GroupNotMonitored
	}
	scoped := filter
	scoped.GroupIDs = []int64{groupID}
	if _, empty := channelMonitorV2ScopedGroupIDs(scoped, cfg); empty {
		return nil, service.ErrChannelMonitorV2GroupNotMonitored
	}
	// Any group the matrix can show a row for is allowed, including disabled
	// ones that still carry traffic in the window. Composite groups route to
	// accounts of several platforms and appear once per platform.
	var groupName, groupPlatform string
	err := r.db.QueryRowContext(ctx,
		`SELECT COALESCE(g.name, ''), `+channelMonitorV2GroupPlatformSQL+` FROM groups g WHERE g.id = $1`,
		groupID).Scan(&groupName, &groupPlatform)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrChannelMonitorV2GroupNotMonitored
	}
	if err != nil {
		return nil, err
	}
	composite := groupPlatform == service.PlatformComposite
	if groupPlatform != platform && !composite {
		return nil, service.ErrChannelMonitorV2GroupNotMonitored
	}

	coverage, err := (&channelMonitorV2Repository{db: r.db}).loadCoverage(ctx, filter)
	if err != nil {
		return nil, err
	}
	traffic, err := r.loadAccountTraffic(ctx, channelMonitorV2CommonCoverageFilter(filter, *coverage), cfg, groupID, platform)
	if err != nil {
		return nil, err
	}

	roster, truncated, err := r.listGroupAccountRoster(ctx, groupID, limit)
	if err != nil {
		return nil, err
	}
	// Composite groups have no bound accounts of their own; every account that
	// served through them belongs on the row.
	bound := make(map[int64]bool, len(roster))
	accounts := make([]service.ChannelMonitorV2GroupAccountRow, 0, len(roster))
	for _, row := range roster {
		if composite && !strings.EqualFold(row.Platform, platform) {
			continue
		}
		bound[row.ID] = true
		accounts = append(accounts, row)
	}
	// Accounts that served this row but are not (or no longer) bound: busiest
	// first, so the limit keeps the ones that matter.
	extraIDs := make([]int64, 0)
	for id := range traffic {
		if !bound[id] {
			extraIDs = append(extraIDs, id)
		}
	}
	sort.Slice(extraIDs, func(i, j int) bool {
		a, b := traffic[extraIDs[i]].requests, traffic[extraIDs[j]].requests
		if a != b {
			return a > b
		}
		return extraIDs[i] < extraIDs[j]
	})
	room := limit - len(accounts)
	if room < 0 {
		room = 0
	}
	if len(extraIDs) > room {
		truncated = true
		extraIDs = extraIDs[:room]
	}
	extras, err := r.loadAccountsByID(ctx, extraIDs)
	if err != nil {
		return nil, err
	}
	accounts = append(accounts, extras...)

	minutes := channelMonitorV2CoveredMinutes(filter, *coverage)
	items := make([]service.ChannelMonitorV2GroupAccountMatrixRow, 0, len(accounts))
	for _, account := range accounts {
		item := service.ChannelMonitorV2GroupAccountMatrixRow{
			ChannelMonitorV2GroupAccountRow: account,
			Bound:                           bound[account.ID] || composite,
			Buckets:                         []service.ChannelMonitorV2TrendPoint{},
		}
		t := traffic[account.ID]
		if t == nil {
			t = newChannelMonitorV2AccountTraffic()
		}
		item.Metrics = t.total.metric(minutes, false)
		applyIgnoredErrors(&item.Metrics, t.ignoredTotal)
		item.Health = service.ChannelMonitorV2HealthForWithThresholds(item.Metrics, cfg.HealthThresholds)
		keys := make([]string, 0, len(t.buckets))
		for key := range t.buckets {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			start, parseErr := time.Parse(time.RFC3339Nano, key)
			if parseErr != nil {
				continue
			}
			m := t.buckets[key].metric(filter.Bucket.Minutes(), false)
			applyIgnoredErrors(&m, t.ignoredByBucket[key])
			item.Buckets = append(item.Buckets, service.ChannelMonitorV2TrendPoint{
				BucketStart: start,
				Metrics:     m,
				Health:      service.ChannelMonitorV2HealthForWithThresholds(m, cfg.HealthThresholds),
			})
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if ra, rb := channelMonitorV2AccountStateRank(a.State), channelMonitorV2AccountStateRank(b.State); ra != rb {
			return ra < rb
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
	return &service.ChannelMonitorV2GroupAccountMatrix{
		GroupID:   groupID,
		GroupName: groupName,
		Platform:  platform,
		Coverage:  *coverage,
		Items:     items,
		Truncated: truncated,
	}, nil
}

// channelMonitorV2AccountStateRank matches the roster ORDER BY (worst first).
func channelMonitorV2AccountStateRank(state string) int {
	switch state {
	case service.ChannelMonitorV2AccountStateError:
		return 0
	case service.ChannelMonitorV2AccountStateDisabled:
		return 1
	case service.ChannelMonitorV2AccountStateExpired:
		return 2
	case service.ChannelMonitorV2AccountStatePaused:
		return 3
	case service.ChannelMonitorV2AccountStateRateLimited:
		return 4
	case service.ChannelMonitorV2AccountStateOverloaded:
		return 5
	case service.ChannelMonitorV2AccountStateTempUnschedulable:
		return 6
	case service.ChannelMonitorV2AccountStateAvailable:
		return 7
	default:
		return 8
	}
}

// loadAccountTraffic aggregates one group's usage and errors per account and
// bucket over window. Rows whose model falls outside the filter are dropped.
func (r *channelMonitorV2GroupAccountRepository) loadAccountTraffic(ctx context.Context, window service.ChannelMonitorV2Filter, cfg service.ChannelMonitorV2Config, groupID int64, platform string) (map[int64]*channelMonitorV2AccountTraffic, error) {
	out := map[int64]*channelMonitorV2AccountTraffic{}
	if !window.Start.Before(window.End) {
		return out, nil
	}
	bucketSeconds := int(window.Bucket.Seconds())
	if bucketSeconds < 60 {
		bucketSeconds = 60
	}
	args := []any{fmt.Sprintf("%d seconds", bucketSeconds), groupID, window.Start, window.End, platform}
	get := func(accountID int64) *channelMonitorV2AccountTraffic {
		t := out[accountID]
		if t == nil {
			t = newChannelMonitorV2AccountTraffic()
			out[accountID] = t
		}
		return t
	}

	if err := r.scanAccountTraffic(ctx, channelMonitorV2AccountUsageSQL, args, func(scan func(...any) error) error {
		var bucket time.Time
		var accountID int64
		var model string
		var f channelMonitorV2Fact
		if err := scan(&bucket, &accountID, &model, &f.Success, &f.Input, &f.Output, &f.CacheCreation, &f.CacheRead,
			&f.TTFTSum, &f.TTFTCount, &f.DurationSum, &f.DurationCount); err != nil {
			return err
		}
		if !channelMonitorV2ModelSelected(window, cfg, platform, model) {
			return nil
		}
		t := get(accountID)
		key := bucket.UTC().Format(time.RFC3339Nano)
		t.total.addFact(f)
		t.bucket(key).addFact(f)
		t.requests += f.Success
		return nil
	}); err != nil {
		return nil, fmt.Errorf("load account usage: %w", err)
	}

	if err := r.scanAccountTraffic(ctx, channelMonitorV2AccountHistogramSQL, args, func(scan func(...any) error) error {
		var bucket time.Time
		var accountID int64
		var model string
		var h channelMonitorV2Histogram
		if err := scan(&bucket, &accountID, &model, &h.Metric, &h.UpperBound, &h.Count); err != nil {
			return err
		}
		if !channelMonitorV2ModelSelected(window, cfg, platform, model) {
			return nil
		}
		t := get(accountID)
		t.total.addHistogram(h)
		t.bucket(bucket.UTC().Format(time.RFC3339Nano)).addHistogram(h)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("load account latency: %w", err)
	}

	categorySQL := channelMonitorV2ErrorCategorySQL
	if categorySQL == "" {
		// Unreachable while the aggregator keeps its classifier (guarded by a
		// test); degrade to "nothing ignored" rather than failing the page.
		categorySQL = `'other'`
	}
	ignored := service.ChannelMonitorV2IgnoredCategorySet(cfg)
	if err := r.scanAccountTraffic(ctx, channelMonitorV2AccountErrorSQL(categorySQL), args, func(scan func(...any) error) error {
		var bucket time.Time
		var accountID, count int64
		var model, category string
		if err := scan(&bucket, &accountID, &model, &category, &count); err != nil {
			return err
		}
		if !channelMonitorV2ModelSelected(window, cfg, platform, model) {
			return nil
		}
		t := get(accountID)
		key := bucket.UTC().Format(time.RFC3339Nano)
		f := channelMonitorV2Fact{Errors: count}
		t.total.addFact(f)
		t.bucket(key).addFact(f)
		t.requests += count
		if _, skip := ignored[category]; skip {
			t.ignoredTotal += count
			t.ignoredByBucket[key] += count
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("load account errors: %w", err)
	}
	return out, nil
}

func (r *channelMonitorV2GroupAccountRepository) scanAccountTraffic(ctx context.Context, query string, args []any, each func(scan func(...any) error) error) error {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := each(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}
