import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import UserApiKeysModal from '../UserApiKeysModal.vue'
import type { AdminUser } from '@/types'

const { getKeys } = vi.hoisted(() => ({ getKeys: vi.fn() }))
vi.mock('@/api/admin', () => ({ adminAPI: {
  users: { getUserApiKeys: getKeys }, groups: { getAll: vi.fn().mockResolvedValue([]) },
} }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: vi.fn(), showSuccess: vi.fn() }) }))
vi.mock('@/utils/format', () => ({ formatDateTime: (value: string) => value }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
enableAutoUnmount(afterEach)
beforeEach(() => { getKeys.mockReset(); vi.spyOn(console, 'error').mockImplementation(() => {}) })
afterEach(() => vi.restoreAllMocks())
function deferred() {
  let resolve!: (value: unknown) => void
  let reject!: (error: Error) => void
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}
const user = (id: number) => ({ id, email: `user${id}@example.com`, username: `user${id}` }) as AdminUser
const keys = (id: number, name: string) => ({ total: 1, items: [{ id, name, key: 'sk-example-key-value-for-tests', status: 'active', created_at: '2026-09-20', group_id: null }] })
async function open() {
  const wrapper = mount(UserApiKeysModal, {
    props: { show: false, user: user(1) },
    global: { stubs: {
      BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' },
      GroupBadge: true, GroupOptionItem: true,
      SearchInput: {
        props: ['modelValue'], emits: ['update:modelValue', 'search'],
        template: `<input data-test="search-input" :value="modelValue"
          @input="$emit('update:modelValue', $event.target.value)"
          @keyup.enter="$emit('search', $event.target.value)" />`,
      },
      Select: {
        props: ['modelValue', 'options'], emits: ['update:modelValue', 'change'],
        template: `<select data-test="status-select" :value="modelValue"
          @change="$emit('update:modelValue', $event.target.value); $emit('change', $event.target.value)">
          <option v-for="o in options" :key="o.value" :value="o.value">{{ o.label }}</option></select>`,
      },
      Pagination: {
        props: ['total', 'page', 'pageSize'], emits: ['update:page', 'update:pageSize'],
        template: `<div :data-total="total"><button data-test="pagination-next" @click="$emit('update:page', page + 1)" /></div>`,
      },
    } },
  })
  await wrapper.setProps({ show: true })
  return wrapper
}
async function switchUser(wrapper: Awaited<ReturnType<typeof open>>) {
  await wrapper.setProps({ show: false })
  await wrapper.setProps({ show: true, user: user(2) })
}

describe('user API key loading', () => {
  it('does not display the previous user keys when the next load fails', async () => {
    getKeys.mockResolvedValueOnce(keys(1, 'first-user-key')).mockRejectedValueOnce(new Error('unavailable'))
    const wrapper = await open(); await flushPromises()
    expect(wrapper.text()).toContain('first-user-key')
    await switchUser(wrapper); await flushPromises()
    expect(wrapper.text()).toContain('user2@example.com')
    expect(wrapper.text()).not.toContain('first-user-key')
  })

  it('does not replace current keys with a late previous response', async () => {
    const old = deferred()
    getKeys.mockReturnValueOnce(old.promise).mockResolvedValueOnce(keys(2, 'current-user-key'))
    const wrapper = await open()
    await switchUser(wrapper); await flushPromises()
    old.resolve(keys(1, 'old-user-key')); await flushPromises()
    expect(wrapper.text()).toContain('current-user-key')
    expect(wrapper.text()).not.toContain('old-user-key')
  })

  it('keeps the current request loading when an obsolete request fails', async () => {
    const old = deferred(); const current = deferred()
    getKeys.mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise)
    const wrapper = await open()
    await switchUser(wrapper)
    old.reject(new Error('obsolete')); await flushPromises()
    expect(wrapper.find('.animate-spin').exists()).toBe(true)
    current.resolve(keys(2, 'current-user-key')); await flushPromises()
    expect(wrapper.text()).toContain('current-user-key')
    expect(wrapper.find('.animate-spin').exists()).toBe(false)
  })

  it('loads keys when the selected user changes while the dialog is open', async () => {
    getKeys.mockResolvedValueOnce(keys(1, 'first-user-key')).mockResolvedValueOnce(keys(2, 'second-user-key'))
    const wrapper = await open(); await flushPromises()
    await wrapper.setProps({ user: user(2) }); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(2, { page: 1, page_size: 20 })
    expect(wrapper.text()).toContain('second-user-key')
    expect(wrapper.text()).not.toContain('first-user-key')
  })


  it('requests one server page with search and status filters, and pages on demand', async () => {
    getKeys.mockResolvedValue({ items: [], total: 0 })
    getKeys.mockResolvedValueOnce({ items: keys(1, 'newest-key').items, total: 45, page: 1, page_size: 20, pages: 3 })
    const wrapper = await open(); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(1, { page: 1, page_size: 20 })
    expect(wrapper.find('[data-test="api-key-pagination"]').attributes('data-total')).toBe('45')

    getKeys.mockResolvedValueOnce({ items: keys(30, 'older-key').items, total: 45 })
    await wrapper.find('[data-test="pagination-next"]').trigger('click'); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(1, { page: 2, page_size: 20 })
    expect(wrapper.text()).toContain('older-key')

    await wrapper.find('[data-test="search-input"]').setValue('  prod  ')
    await wrapper.find('[data-test="search-input"]').trigger('keyup.enter'); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(1, { page: 1, page_size: 20, search: 'prod' })

    await wrapper.find('[data-test="status-select"]').setValue('inactive'); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(1, { page: 1, page_size: 20, search: 'prod', status: 'inactive' })
    expect(wrapper.text()).toContain('admin.users.noMatchingApiKeys')
  })

  it('resets filters and page when reopened for another user', async () => {
    getKeys.mockResolvedValue({ items: [], total: 0 })
    const wrapper = await open(); await flushPromises()
    await wrapper.find('[data-test="status-select"]').setValue('expired'); await flushPromises()
    await switchUser(wrapper); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(2, { page: 1, page_size: 20 })
    expect(wrapper.text()).toContain('admin.users.noApiKeys')
  })
})
