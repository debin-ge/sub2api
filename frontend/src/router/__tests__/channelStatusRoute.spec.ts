import { beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

type NavigationGuard = (
  to: Record<string, any>,
  from: Record<string, any>,
  next: ReturnType<typeof vi.fn>
) => Promise<void>

const routerHarness = vi.hoisted(() => ({
  guard: null as NavigationGuard | null,
  routes: [] as Array<{ path: string; meta?: Record<string, unknown> }>,
}))

const authStore = vi.hoisted(() => ({
  checkAuth: vi.fn(),
  isAuthenticated: true,
  isAdmin: false,
  isSimpleMode: false,
  hasPendingAuthSession: false,
}))

const appStore = vi.hoisted(() => ({
  siteName: 'Sub2API',
  backendModeEnabled: false,
  publicSettingsLoaded: false,
  cachedPublicSettings: null as null | {
    channel_monitor_user_visible?: boolean
    custom_menu_items?: []
  },
  fetchPublicSettings: vi.fn(),
}))

vi.mock('vue-router', () => ({
  createWebHistory: vi.fn(() => ({})),
  createRouter: vi.fn((options: { routes: typeof routerHarness.routes }) => {
    routerHarness.routes = options.routes
    return {
      beforeEach: vi.fn((guard: NavigationGuard) => {
        routerHarness.guard = guard
      }),
      afterEach: vi.fn(),
      onError: vi.fn(),
    }
  }),
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => authStore,
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => appStore,
}))

vi.mock('@/stores/adminSettings', () => ({
  useAdminSettingsStore: () => ({ customMenuItems: [] }),
}))

vi.mock('@/stores/adminCompliance', () => ({
  useAdminComplianceStore: () => ({
    initialized: true,
    fetchStatus: vi.fn(),
    requireAcknowledgement: vi.fn(),
  }),
}))

vi.mock('@/composables/useNavigationLoading', () => ({
  useNavigationLoadingState: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false },
  }),
}))

vi.mock('@/composables/useRoutePrefetch', () => ({
  useRoutePrefetch: () => ({
    triggerPrefetch: vi.fn(),
    cancelPendingPrefetch: vi.fn(),
    resetPrefetchState: vi.fn(),
  }),
}))

function monitorRoute() {
  const route = routerHarness.routes.find((item) => item.path === '/monitor')
  if (!route) throw new Error('/monitor route is not registered')
  return route
}

function runGuard() {
  if (!routerHarness.guard) throw new Error('router guard was not registered')
  const route = monitorRoute()
  const next = vi.fn()
  const navigation = routerHarness.guard(
    // Drop titleKey: title resolution is irrelevant here and only logs i18n misses.
    { path: route.path, fullPath: route.path, name: 'ChannelStatus', params: {}, meta: { ...route.meta, titleKey: undefined } },
    {},
    next
  )
  return { navigation, next }
}

describe('channel status route (channel_monitor_user_visible)', () => {
  beforeAll(async () => {
    await import('@/router')
  })

  beforeEach(() => {
    authStore.isAuthenticated = true
    authStore.isAdmin = false
    appStore.publicSettingsLoaded = true
    appStore.cachedPublicSettings = {}
    appStore.fetchPublicSettings.mockReset()
  })

  it('marks /monitor as gated by the user visibility switch', () => {
    expect(monitorRoute().meta?.requiresChannelStatusUserAccess).toBe(true)
  })

  it('redirects ordinary users when the switch is explicitly off', async () => {
    appStore.cachedPublicSettings = { channel_monitor_user_visible: false }
    const { navigation, next } = runGuard()
    await navigation
    expect(next).toHaveBeenCalledOnce()
    expect(next).toHaveBeenCalledWith('/dashboard')
  })

  it.each([
    ['missing key', {}],
    ['explicit true', { channel_monitor_user_visible: true }],
  ])('lets ordinary users in when the switch is %s', async (_name, settings) => {
    appStore.cachedPublicSettings = settings
    const { navigation, next } = runGuard()
    await navigation
    expect(next).toHaveBeenCalledWith()
  })

  it('always lets admins in', async () => {
    authStore.isAdmin = true
    appStore.cachedPublicSettings = { channel_monitor_user_visible: false }
    const { navigation, next } = runGuard()
    await navigation
    expect(next).toHaveBeenCalledWith()
  })

  it('loads public settings before deciding on a cold start', async () => {
    appStore.publicSettingsLoaded = false
    appStore.cachedPublicSettings = null
    appStore.fetchPublicSettings.mockImplementation(async () => {
      appStore.cachedPublicSettings = { channel_monitor_user_visible: false }
      appStore.publicSettingsLoaded = true
    })
    const { navigation, next } = runGuard()
    await navigation
    expect(appStore.fetchPublicSettings).toHaveBeenCalledOnce()
    expect(next).toHaveBeenCalledWith('/dashboard')
  })

  it('does not treat a failed settings load as hidden', async () => {
    appStore.publicSettingsLoaded = false
    appStore.cachedPublicSettings = null
    appStore.fetchPublicSettings.mockResolvedValue(null)
    const { navigation, next } = runGuard()
    await navigation
    expect(next).toHaveBeenCalledWith()
  })
})
