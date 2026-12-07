/**
 * Account drill-down for the channel monitor V2 pulse matrix (fork feature).
 *
 * - Every viewer gets an "available / total" account count per group row.
 * - Admins can expand a group row into one row per account, bucketed exactly
 *   like the matrix so the pulse cells line up and share its zoom.
 *
 * State refreshes whenever the matrix rows are replaced (range, filters,
 * grouping or auto refresh), so expanded rows never lag the matrix.
 */
import { onBeforeUnmount, reactive, ref, watch, type Ref } from 'vue'
import type { MonitorFilter, MonitorMatrixRow } from '@/api/channelMonitorV2'
import {
  getGroupAccountMatrix,
  getGroupAccounts,
  type GroupAccountMatrixRow,
  type GroupAccountSummary,
} from '@/api/channelMonitorV2GroupAccounts'

export interface GroupAccountRowsState {
  loading: boolean
  error: boolean
  items: GroupAccountMatrixRow[]
  truncated: boolean
}

/** What RelayPulseMatrix needs; tests can pass a plain object. */
export interface MatrixGroupAccounts {
  summaryFor(row: MonitorMatrixRow): GroupAccountSummary | undefined
  canExpand(row: MonitorMatrixRow): boolean
  isExpanded(row: MonitorMatrixRow): boolean
  toggle(row: MonitorMatrixRow): void
  rowsFor(row: MonitorMatrixRow): GroupAccountRowsState | undefined
}

export function matrixRowKey(row: Pick<MonitorMatrixRow, 'platform' | 'group_id' | 'model'>): string {
  return [row.platform, row.group_id || 0, row.model || ''].join(':')
}

function groupIdOf(row: MonitorMatrixRow): number {
  const id = Number(row.group_id)
  return Number.isInteger(id) && id > 0 ? id : 0
}

function isCanceled(err: unknown) {
  const e = err as { name?: string; code?: string }
  return e?.name === 'CanceledError' || e?.name === 'AbortError' || e?.code === 'ERR_CANCELED'
}

export function useMatrixGroupAccounts(options: {
  filter: Readonly<Ref<MonitorFilter>>
  isAdmin: Readonly<Ref<boolean>>
  rows: Readonly<Ref<MonitorMatrixRow[]>>
}): MatrixGroupAccounts {
  const summaries = ref(new Map<number, GroupAccountSummary>())
  const expanded = ref(new Set<string>())
  const details = reactive(new Map<string, GroupAccountRowsState>())
  const controllers = new Map<string, AbortController>()
  let summaryController: AbortController | null = null

  async function loadSummaries(rows: MonitorMatrixRow[]) {
    summaryController?.abort()
    summaryController = null
    if (!rows.some((row) => groupIdOf(row) > 0)) {
      summaries.value = new Map()
      return
    }
    const request = new AbortController()
    summaryController = request
    const filter = options.filter.value
    try {
      const result = await getGroupAccounts(
        { platforms: filter.platforms, groupIds: filter.groupIds },
        options.isAdmin.value,
        request.signal,
      )
      if (request.signal.aborted) return
      summaries.value = new Map((result.items || []).map((item) => [item.group_id, item]))
    } catch (err) {
      // Counts are decoration on the matrix; keep the last ones on failure.
      if (!isCanceled(err)) console.warn('[channel-monitor] group account summary failed', err)
    }
  }

  async function loadRows(row: MonitorMatrixRow) {
    const key = matrixRowKey(row)
    controllers.get(key)?.abort()
    const request = new AbortController()
    controllers.set(key, request)
    if (!details.has(key)) details.set(key, { loading: false, error: false, items: [], truncated: false })
    // Mutate through the reactive map so the matrix re-renders.
    const state = details.get(key)!
    state.loading = true
    state.error = false
    try {
      const result = await getGroupAccountMatrix(
        { groupId: groupIdOf(row), platform: row.platform, model: row.model || undefined },
        options.filter.value,
        request.signal,
      )
      if (request.signal.aborted) return
      state.items = result.items || []
      state.truncated = Boolean(result.truncated)
    } catch (err) {
      if (isCanceled(err) || request.signal.aborted) return
      state.error = true
    } finally {
      if (controllers.get(key) === request) {
        controllers.delete(key)
        state.loading = false
      }
    }
  }

  function forget(key: string) {
    controllers.get(key)?.abort()
    controllers.delete(key)
    details.delete(key)
  }

  function refresh(rows: MonitorMatrixRow[]) {
    const present = new Map<string, MonitorMatrixRow>()
    for (const row of rows) {
      if (groupIdOf(row) > 0) present.set(matrixRowKey(row), row)
    }
    const stillExpanded = new Set<string>()
    for (const key of expanded.value) {
      if (present.has(key) && options.isAdmin.value) stillExpanded.add(key)
    }
    expanded.value = stillExpanded
    for (const key of [...details.keys()]) {
      if (!stillExpanded.has(key)) forget(key)
    }
    for (const key of stillExpanded) void loadRows(present.get(key)!)
    void loadSummaries(rows)
  }

  watch(options.rows, (rows) => refresh(rows || []), { immediate: true })

  onBeforeUnmount(() => {
    summaryController?.abort()
    for (const request of controllers.values()) request.abort()
    controllers.clear()
  })

  function canExpand(row: MonitorMatrixRow) {
    return options.isAdmin.value && groupIdOf(row) > 0
  }

  return {
    summaryFor: (row) => {
      const id = groupIdOf(row)
      return id > 0 ? summaries.value.get(id) : undefined
    },
    canExpand,
    isExpanded: (row) => expanded.value.has(matrixRowKey(row)),
    toggle: (row) => {
      if (!canExpand(row)) return
      const key = matrixRowKey(row)
      const next = new Set(expanded.value)
      if (next.has(key)) {
        next.delete(key)
        // Drop an in-flight load so re-expanding starts clean.
        if (details.get(key)?.loading) forget(key)
      } else {
        next.add(key)
        if (!details.has(key)) void loadRows(row)
      }
      expanded.value = next
    },
    rowsFor: (row) => details.get(matrixRowKey(row)),
  }
}
