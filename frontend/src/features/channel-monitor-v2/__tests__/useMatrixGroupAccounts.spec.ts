import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, ref } from 'vue'
import type { MonitorFilter, MonitorHealth, MonitorMatrixRow, MonitorMetric } from '@/api/channelMonitorV2'
import { useMatrixGroupAccounts, type MatrixGroupAccounts } from '../useMatrixGroupAccounts'

const mocks = vi.hoisted(() => ({
  getGroupAccounts: vi.fn(),
  getGroupAccountMatrix: vi.fn(),
}))
vi.mock('@/api/channelMonitorV2GroupAccounts', () => ({
  getGroupAccounts: mocks.getGroupAccounts,
  getGroupAccountMatrix: mocks.getGroupAccountMatrix,
}))

const health = { overall: 'healthy', error_rate: 'healthy', ttft: 'healthy', cache: 'healthy', minimum_sample: 1 } as MonitorHealth
const metrics = { request_count: 0 } as MonitorMetric

function row(groupId: number | undefined, model?: string): MonitorMatrixRow {
  return { platform: 'openai', group_id: groupId, group_name: `g${groupId}`, model, metrics, health, buckets: [] }
}

function setup(initialRows: MonitorMatrixRow[], admin = true) {
  const filter = ref<MonitorFilter>({ range: '24h', platforms: ['openai'], groupIds: [3], models: ['gpt-5'] })
  const isAdmin = ref(admin)
  const rows = ref(initialRows)
  let api!: MatrixGroupAccounts
  const wrapper = mount(defineComponent({
    setup() {
      api = useMatrixGroupAccounts({ filter, isAdmin, rows })
      return () => h('div')
    },
  }))
  return { api, filter, rows, wrapper }
}

function accountsPayload(names: string[]) {
  return { group_id: 3, group_name: 'g3', platform: 'openai', coverage: {}, truncated: false, items: names.map((name, i) => ({ id: i + 1, name })) }
}

describe('useMatrixGroupAccounts', () => {
  beforeEach(() => {
    mocks.getGroupAccounts.mockReset().mockResolvedValue({
      computed_at: '',
      items: [{ group_id: 3, group_name: 'g3', platform: 'openai', total: 2, available: 1, limited: 1, unavailable: 0 }],
    })
    mocks.getGroupAccountMatrix.mockReset().mockResolvedValue(accountsPayload(['acc-1']))
  })

  it('loads per-group counts for the visible group rows', async () => {
    const { api } = setup([row(3)], false)
    await flushPromises()
    expect(mocks.getGroupAccounts).toHaveBeenCalledWith({ platforms: ['openai'], groupIds: [3] }, false, expect.any(AbortSignal))
    expect(api.summaryFor(row(3))?.available).toBe(1)
    expect(api.summaryFor(row(4))).toBeUndefined()
  })

  it('skips the count request when no row carries a group', async () => {
    setup([row(undefined)])
    await flushPromises()
    expect(mocks.getGroupAccounts).not.toHaveBeenCalled()
  })

  it('never lets ordinary users expand', async () => {
    const { api } = setup([row(3)], false)
    await flushPromises()
    expect(api.canExpand(row(3))).toBe(false)
    api.toggle(row(3))
    expect(api.isExpanded(row(3))).toBe(false)
    expect(mocks.getGroupAccountMatrix).not.toHaveBeenCalled()
  })

  it('loads account rows for the expanded row and reuses them while collapsed', async () => {
    const { api } = setup([row(3, 'gpt-5')])
    await flushPromises()
    expect(api.canExpand(row(undefined))).toBe(false)

    api.toggle(row(3, 'gpt-5'))
    expect(api.isExpanded(row(3, 'gpt-5'))).toBe(true)
    expect(api.rowsFor(row(3, 'gpt-5'))?.loading).toBe(true)
    await flushPromises()
    expect(mocks.getGroupAccountMatrix).toHaveBeenCalledWith(
      { groupId: 3, platform: 'openai', model: 'gpt-5' },
      expect.objectContaining({ range: '24h', models: ['gpt-5'] }),
      expect.any(AbortSignal),
    )
    const state = api.rowsFor(row(3, 'gpt-5'))
    expect(state?.loading).toBe(false)
    expect(state?.items.map((item) => item.name)).toEqual(['acc-1'])

    api.toggle(row(3, 'gpt-5'))
    expect(api.isExpanded(row(3, 'gpt-5'))).toBe(false)
    api.toggle(row(3, 'gpt-5'))
    await flushPromises()
    expect(mocks.getGroupAccountMatrix).toHaveBeenCalledOnce()
  })

  it('reloads expanded rows with the matrix and drops stale state', async () => {
    const { api, rows } = setup([row(3), row(4)])
    await flushPromises()
    api.toggle(row(3))
    api.toggle(row(4))
    await flushPromises()
    api.toggle(row(4)) // collapsed: cached rows go stale on the next refresh
    expect(mocks.getGroupAccountMatrix).toHaveBeenCalledTimes(2)

    mocks.getGroupAccountMatrix.mockResolvedValue(accountsPayload(['acc-1', 'acc-2']))
    rows.value = [row(3), row(4)]
    // While refreshing, the previous rows stay on screen.
    expect(api.rowsFor(row(3))?.items).toHaveLength(1)
    await flushPromises()
    expect(mocks.getGroupAccountMatrix).toHaveBeenCalledTimes(3)
    expect(mocks.getGroupAccounts).toHaveBeenCalledTimes(2)
    expect(api.rowsFor(row(3))?.items).toHaveLength(2)
    expect(api.rowsFor(row(4))).toBeUndefined()

    // A row that disappears (filter / grouping change) is no longer expanded.
    rows.value = [row(4)]
    await flushPromises()
    expect(api.isExpanded(row(3))).toBe(false)
    expect(mocks.getGroupAccountMatrix).toHaveBeenCalledTimes(3)
  })

  it('reports load failures on the row', async () => {
    mocks.getGroupAccountMatrix.mockRejectedValue(new Error('boom'))
    const { api } = setup([row(3)])
    api.toggle(row(3))
    await flushPromises()
    expect(api.rowsFor(row(3))).toMatchObject({ loading: false, error: true, items: [] })
  })

  it('aborts in-flight requests on unmount', async () => {
    let signal: AbortSignal | undefined
    mocks.getGroupAccountMatrix.mockImplementation((_t, _f, s: AbortSignal) => {
      signal = s
      return new Promise(() => {})
    })
    const { api, wrapper } = setup([row(3)])
    api.toggle(row(3))
    wrapper.unmount()
    expect(signal?.aborted).toBe(true)
  })
})
