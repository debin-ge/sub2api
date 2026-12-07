import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import { beforeEach, describe, expect, it, vi } from 'vitest'

const appStore = vi.hoisted(() => ({
  cachedPublicSettings: null as null | Record<string, unknown>,
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => appStore,
}))

import { makeChannelStatusSidebarFlag, resolveChannelStatusVisible } from '@/utils/featureFlags'

const here = dirname(fileURLToPath(import.meta.url))

describe('resolveChannelStatusVisible', () => {
  it.each([
    ['settings not loaded', null, false, true],
    ['missing key (opt-out default)', {}, false, true],
    ['explicitly visible', { channel_monitor_user_visible: true }, false, true],
    ['hidden from users', { channel_monitor_user_visible: false }, false, false],
    ['hidden but viewer is admin', { channel_monitor_user_visible: false }, true, true],
    ['feature disabled for users', { channel_monitor_enabled: false }, false, false],
    ['feature disabled for admins', { channel_monitor_enabled: false, channel_monitor_user_visible: true }, true, false],
  ])('%s', (_name, settings, isAdmin, expected) => {
    expect(resolveChannelStatusVisible(settings as never, isAdmin)).toBe(expected)
  })
})

describe('makeChannelStatusSidebarFlag', () => {
  beforeEach(() => {
    appStore.cachedPublicSettings = null
  })

  it('tracks the live settings and admin role', () => {
    let admin = false
    const flag = makeChannelStatusSidebarFlag(() => admin)

    expect(flag()).toBe(true)
    appStore.cachedPublicSettings = { channel_monitor_enabled: true, channel_monitor_user_visible: false }
    expect(flag()).toBe(false)
    admin = true
    expect(flag()).toBe(true)
  })
})

describe('channel status nav wiring', () => {
  it('the console nav uses the user-visibility aware flag for /monitor', () => {
    // Guard against a merge restoring the plain feature flag, which would show
    // the menu to users even when channel_monitor_user_visible is off.
    const source = readFileSync(resolve(here, '../../composables/useConsoleNav.ts'), 'utf8')
    expect(source).toContain('makeChannelStatusSidebarFlag(')
    expect(source).toMatch(/channelMonitor:\s*flagChannelMonitor/)
    expect(source).not.toContain('makeSidebarFlag(FeatureFlags.channelMonitor)')
  })
})
