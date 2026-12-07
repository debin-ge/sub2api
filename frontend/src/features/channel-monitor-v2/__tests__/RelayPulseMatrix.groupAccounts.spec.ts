import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import RelayPulseMatrix from '../RelayPulseMatrix.vue'
import { healthScoreClass } from '../monitorFormat'
import type { MonitorCoverage, MonitorHealth, MonitorMatrixRow, MonitorMetric } from '@/api/channelMonitorV2'
import type { GroupAccountMatrixRow, GroupAccountSummary } from '@/api/channelMonitorV2GroupAccounts'
import type { GroupAccountRowsState, MatrixGroupAccounts } from '../useMatrixGroupAccounts'

vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({
    t: (key: string, params?: Record<string, unknown>) => (params ? `${key}:${JSON.stringify(params)}` : key),
    te: () => true,
    locale: { value: 'en' },
  }),
}))

const good: MonitorHealth = { overall: 'healthy', error_rate: 'healthy', ttft: 'healthy', cache: 'healthy', score: 95, minimum_sample: 1 }
const bad: MonitorHealth = { overall: 'critical', error_rate: 'critical', ttft: 'healthy', cache: 'healthy', score: 5, minimum_sample: 1 }

function metrics(requests: number): MonitorMetric {
  return {
    success_requests: requests,
    error_requests: 0,
    request_count: requests,
    token_count: 10,
    rpm: 1,
    tpm: 60,
    error_rate: 0,
    cache_rate: 0.25,
    cache_rate_numerator: 1,
    cache_rate_denominator: 4,
    ttft: { sample_count: requests, p50_ms: 120, p95_ms: 300, avg_ms: 150 },
    duration: { sample_count: requests, p50_ms: 500, p95_ms: 900, avg_ms: 600 },
  }
}

// Twelve one-minute columns so wheel zoom has room to narrow the window.
const coverage: MonitorCoverage = {
  requested_start: '2026-08-01T00:00:00Z',
  requested_end: '2026-08-01T00:12:00Z',
  coverage_start: '2026-08-01T00:00:00Z',
  data_through: '2026-08-01T00:12:00Z',
  computed_at: '2026-08-01T00:12:00Z',
  aggregation_lag_seconds: 0,
  coverage_complete: true,
  bucket_seconds: 60,
}

const groupRow: MonitorMatrixRow = {
  platform: 'openai',
  group_id: 3,
  group_name: 'pro',
  metrics: metrics(10),
  health: good,
  buckets: [{ bucket_start: '2026-08-01T00:00:00Z', metrics: metrics(10), health: good }],
}

function account(overrides: Partial<GroupAccountMatrixRow>): GroupAccountMatrixRow {
  return {
    id: 11,
    name: 'acc-ok',
    platform: 'openai',
    type: 'oauth',
    priority: 50,
    state: 'available',
    bound: true,
    metrics: metrics(4),
    health: good,
    buckets: [],
    ...overrides,
  }
}

function controller(options: { admin?: boolean; summary?: GroupAccountSummary; state?: GroupAccountRowsState; expanded?: boolean } = {}) {
  const store = reactive({ expanded: options.expanded ?? false, state: options.state })
  const api: MatrixGroupAccounts = {
    summaryFor: () => options.summary,
    canExpand: () => options.admin ?? true,
    isExpanded: () => store.expanded,
    toggle: vi.fn(() => {
      store.expanded = !store.expanded
    }),
    rowsFor: () => store.state,
  }
  return { api, store }
}

function mountMatrix(groupAccounts: MatrixGroupAccounts | null) {
  return mount(RelayPulseMatrix, {
    props: { rows: [groupRow], coverage, healthMode: 'overall', groupAccounts },
  })
}

function cellsOf(row: ReturnType<ReturnType<typeof mountMatrix>['find']>) {
  return row.findAll('.pulse-cell')
}

describe('RelayPulseMatrix group account drill-down', () => {
  it('renders exactly like upstream without a controller', () => {
    const wrapper = mountMatrix(null)
    expect(wrapper.find('[data-testid="matrix-expand-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="matrix-account-chip"]').exists()).toBe(false)
    expect(wrapper.findAll('.pulse-cell')).toHaveLength(12)
  })

  it('shows the available/total chip to every viewer and the toggle only when expandable', () => {
    const { api } = controller({
      admin: false,
      summary: { group_id: 3, group_name: 'pro', platform: 'openai', total: 4, available: 0, limited: 3, unavailable: 1 },
    })
    const wrapper = mountMatrix(api)
    const chip = wrapper.get('[data-testid="matrix-account-chip"]')
    expect(chip.text()).toBe('0/4')
    expect(chip.classes()).toContain('account-chip--critical')
    expect(chip.attributes('title')).toContain('"limited":3')
    expect(wrapper.find('[data-testid="matrix-expand-toggle"]').exists()).toBe(false)
  })

  it('expands a group into account rows aligned to the same columns', async () => {
    const { api } = controller({
      state: {
        loading: false,
        error: false,
        truncated: false,
        items: [
          account({
            id: 12,
            name: 'acc-broken',
            state: 'rate_limited',
            until: '2026-08-01T01:00:00Z',
            health: bad,
            buckets: [{ bucket_start: '2026-08-01T00:02:00Z', metrics: metrics(3), health: bad }],
          }),
          account({ id: 13, name: 'acc-gone', bound: false, metrics: metrics(0), buckets: [] }),
        ],
      },
    })
    const wrapper = mountMatrix(api)
    expect(wrapper.findAll('[data-testid="matrix-account-row"]')).toHaveLength(0)

    const toggle = wrapper.get('[data-testid="matrix-expand-toggle"]')
    expect(toggle.attributes('aria-expanded')).toBe('false')
    await toggle.trigger('click')
    expect(api.toggle).toHaveBeenCalledWith(groupRow)
    expect(toggle.attributes('aria-expanded')).toBe('true')

    const rows = wrapper.findAll('[data-testid="matrix-account-row"]')
    expect(rows).toHaveLength(2)
    const broken = cellsOf(rows[0])
    expect(broken).toHaveLength(12)
    expect(broken[2].classes()).toContain('has-data')
    // Same color scale as the group row.
    expect(broken[2].classes()).toContain(healthScoreClass(bad, 'overall', 3))
    expect(healthScoreClass(bad, 'overall', 3)).not.toBe(healthScoreClass(good, 'overall', 3))
    expect(broken[0].classes()).toContain('is-empty')
    expect(rows[0].text()).toContain('acc-broken')
    expect(rows[0].text()).toContain('channelMonitorV2.groupAccounts.states.rate_limited')
    expect(rows[0].find('.badge-warning').exists()).toBe(true)
    expect(rows[0].find('.account-cell').attributes('title')).toContain('channelMonitorV2.groupAccounts.until')
    expect(rows[1].text()).toContain('channelMonitorV2.groupAccounts.notInGroup')
    expect(rows[1].text()).toContain('-')
  })

  it('zooms account rows together with their group row', async () => {
    const { api } = controller({
      expanded: true,
      state: { loading: false, error: false, truncated: false, items: [account({})] },
    })
    const wrapper = mountMatrix(api)
    const groupCells = () => wrapper.findAll('.matrix-row:not(.matrix-header):not(.matrix-row--account) .pulse-cell')
    const accountCells = () => cellsOf(wrapper.get('[data-testid="matrix-account-row"]'))
    expect(accountCells()).toHaveLength(12)

    for (let i = 0; i < 6; i++) {
      await wrapper.get('[data-testid="matrix-account-row"] .pulse-track').trigger('wheel', { deltaY: -100 })
    }
    expect(groupCells().length).toBeLessThan(12)
    expect(accountCells()).toHaveLength(groupCells().length)
  })

  it.each([
    ['loading', { loading: true, error: false, truncated: false, items: [] }, 'channelMonitorV2.groupAccounts.loading'],
    ['error', { loading: false, error: true, truncated: false, items: [] }, 'channelMonitorV2.groupAccounts.error'],
    ['empty', { loading: false, error: false, truncated: false, items: [] }, 'channelMonitorV2.groupAccounts.empty'],
  ])('shows a %s note under the expanded group', (_name, state, text) => {
    const { api } = controller({ expanded: true, state })
    const wrapper = mountMatrix(api)
    const notes = wrapper.findAll('[data-testid="matrix-account-status"]')
    expect(notes).toHaveLength(1)
    expect(notes[0].text()).toContain(text)
  })

  it('keeps showing accounts while a refresh is in flight and flags truncation', () => {
    const { api } = controller({
      expanded: true,
      state: { loading: true, error: false, truncated: true, items: [account({})] },
    })
    const wrapper = mountMatrix(api)
    expect(wrapper.findAll('[data-testid="matrix-account-row"]')).toHaveLength(1)
    const notes = wrapper.findAll('[data-testid="matrix-account-status"]')
    expect(notes).toHaveLength(1)
    expect(notes[0].text()).toContain('channelMonitorV2.groupAccounts.truncated')
  })
})

describe('channel status view wiring', () => {
  it('passes the account drill-down controller to the matrix', () => {
    // Guard against an upstream merge dropping the fork wiring, which would
    // silently remove the account counts and the drill-down.
    const here = dirname(fileURLToPath(import.meta.url))
    const source = readFileSync(resolve(here, '../../../views/user/ChannelStatusV2View.vue'), 'utf8')
    expect(source).toMatch(/useMatrixGroupAccounts\(\{ filter, isAdmin, rows: matrixRows \}\)/)
    expect(source).toContain(':group-accounts="groupAccounts"')
  })
})
