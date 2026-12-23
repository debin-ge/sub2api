import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount, RouterLinkStub } from '@vue/test-utils'
import { nextTick, reactive } from 'vue'
import SideRail from '../SideRail.vue'

const auth = reactive({ isAdmin: true, isSimpleMode: true })
const route = reactive({ path: '/admin/channels/monitor' })
const app = reactive({
  sidebarScrollTop: 0,
  navCollapsedGroups: {} as Record<string, boolean>,
  publicSettingsLoaded: true,
  cachedPublicSettings: {
    available_channels_enabled: true,
    channel_monitor_enabled: true
  }
})

vi.mock('@/stores/app', () => ({ useAppStore: () => app }))
vi.mock('@/stores', () => ({
  useAppStore: () => app,
  useAuthStore: () => auth,
  useOnboardingStore: () => ({}),
  useAdminSettingsStore: () => ({ customMenuItems: [], fetch: vi.fn() })
}))
vi.mock('vue-router', () => ({
  useRoute: () => route,
  useRouter: () => ({})
}))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
vi.mock('@/composables/useBatchImageAccess', () => ({
  useBatchImageAccess: () => ({ canUseBatchImage: { value: false }, refreshBatchImageAccess: vi.fn() })
}))
vi.mock('@/composables/useVideoPlaygroundAccess', () => ({
  useVideoPlaygroundAccess: () => ({ canUseVideoPlayground: { value: false }, refreshVideoPlaygroundAccess: vi.fn() })
}))
vi.mock('../RailUserMenu.vue', () => ({ default: { template: '<span />' } }))

enableAutoUnmount(afterEach)

function renderLinks() {
  const wrapper = mount(SideRail, { global: { stubs: { RouterLink: RouterLinkStub } } })
  return () => wrapper.findAllComponents(RouterLinkStub).map((link) => link.props('to'))
}

describe('channel navigation', () => {
  beforeEach(() => {
    auth.isAdmin = true
    auth.isSimpleMode = true
    route.path = '/admin/channels/monitor'
    app.cachedPublicSettings = { available_channels_enabled: true, channel_monitor_enabled: true }
    vi.stubGlobal('matchMedia', () => ({ matches: false }))
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it.each([true, false])('honors both public switches independently in simple mode (admin=%s)', async (isAdmin) => {
    auth.isAdmin = isAdmin
    const links = renderLinks()
    expect(links()).toContain('/available-channels')
    expect(links()).toContain('/monitor')
    expect(links().includes('/admin/channels/monitor')).toBe(isAdmin)
    expect(links()).not.toContain('/admin/channels/pricing')
    expect(links()).not.toContain('/subscriptions')

    app.cachedPublicSettings.channel_monitor_enabled = false
    await nextTick()
    expect(links()).toContain('/available-channels')
    expect(links()).not.toContain('/monitor')
    expect(links()).not.toContain('/admin/channels/monitor')

    app.cachedPublicSettings = { available_channels_enabled: false, channel_monitor_enabled: true }
    await nextTick()
    expect(links()).not.toContain('/available-channels')
    expect(links()).toContain('/monitor')
    expect(links().includes('/admin/channels/monitor')).toBe(isAdmin)
  })

  // The console redesign splits the admin sidebar into two areas switched by route:
  // together they must still expose exactly one copy of every channel link.
  it('keeps one copy of each link across the full admin and console areas', async () => {
    auth.isSimpleMode = false
    const links = renderLinks()
    const adminLinks = [...links()]
    route.path = '/monitor'
    await nextTick()
    const allLinks = [...adminLinks, ...links()]
    for (const path of ['/available-channels', '/monitor', '/admin/channels/monitor', '/admin/channels/pricing']) {
      expect(allLinks.filter((link) => link === path)).toHaveLength(1)
    }
  })

  it('shows one copy of each channel link in the simple-mode admin menu', () => {
    const links = renderLinks()
    for (const path of ['/available-channels', '/monitor', '/admin/channels/monitor']) {
      expect(links().filter((link) => link === path)).toHaveLength(1)
    }
  })
})
