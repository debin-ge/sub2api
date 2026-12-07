/**
 * Channel monitor V2 — per-group account availability (fork feature).
 *
 * Summary counts are served to every viewer (scoped server-side to the
 * viewer's groups); the per-account matrix rows are an admin-only endpoint.
 */
import { apiClient } from './client'
import {
  repeatedArrayParamsSerializer,
  type MonitorCoverage,
  type MonitorFilter,
  type MonitorHealth,
  type MonitorMatrixBucket,
  type MonitorMetric,
} from './channelMonitorV2'

export type GroupAccountState =
  | 'available'
  | 'rate_limited'
  | 'overloaded'
  | 'temp_unschedulable'
  | 'paused'
  | 'expired'
  | 'error'
  | 'disabled'
  /** Only on accounts that served the window but were deleted since. */
  | 'deleted'

export interface GroupAccountSummary {
  group_id: number
  group_name: string
  platform: string
  total: number
  available: number
  /** Active accounts temporarily out of rotation (rate limit / overload / temp unschedulable). */
  limited: number
  /** Error, disabled, manually paused, or expired accounts. */
  unavailable: number
}

export interface GroupAccountList {
  computed_at: string
  items: GroupAccountSummary[]
}

/** One account under an expanded matrix row: current state + bucketed traffic health. */
export interface GroupAccountMatrixRow {
  id: number
  name: string
  platform: string
  type: string
  priority: number
  state: GroupAccountState
  /** When a temporary state ends, or when the account expired. */
  until?: string
  reason?: string
  /** False when the account served the window but is no longer bound to the group. */
  bound: boolean
  metrics: MonitorMetric
  health: MonitorHealth
  buckets: MonitorMatrixBucket[]
}

export interface GroupAccountMatrix {
  group_id: number
  group_name: string
  platform: string
  coverage: MonitorCoverage
  items: GroupAccountMatrixRow[]
  truncated: boolean
}

export type GroupAccountFilter = Pick<MonitorFilter, 'platforms' | 'groupIds'>

/** Identifies the matrix row being expanded. */
export interface GroupAccountMatrixTarget {
  groupId: number
  platform: string
  /** Set for platform/group/model rows; otherwise the page model filter applies. */
  model?: string
}

function base(admin: boolean) {
  return admin ? '/admin/channel-monitor-v2' : '/channel-monitor-v2'
}

export async function getGroupAccounts(filter: GroupAccountFilter, admin = false, signal?: AbortSignal) {
  const { data } = await apiClient.get<GroupAccountList>(`${base(admin)}/group-accounts`, {
    params: {
      platform: filter.platforms.length ? filter.platforms : undefined,
      group_id: filter.groupIds.length ? filter.groupIds : undefined,
    },
    paramsSerializer: { serialize: repeatedArrayParamsSerializer },
    signal,
  })
  return data
}

/** Admin only: account rows of one matrix row, bucketed like the matrix for the same range. */
export async function getGroupAccountMatrix(
  target: GroupAccountMatrixTarget,
  filter: Pick<MonitorFilter, 'range' | 'models'>,
  signal?: AbortSignal,
) {
  const models = target.model ? [target.model] : filter.models
  const { data } = await apiClient.get<GroupAccountMatrix>(
    `/admin/channel-monitor-v2/group-accounts/${target.groupId}`,
    {
      params: {
        range: filter.range,
        platform: target.platform,
        model: models.length ? models : undefined,
      },
      paramsSerializer: { serialize: repeatedArrayParamsSerializer },
      signal,
    },
  )
  return data
}
