import { describe, expect, it } from 'vitest'

import type { VideoPricingConditions, VideoPricingConfig } from '@/api/admin/modelPrices'
import {
  buildVideoPricingConfig,
  createVideoPriceTable,
  emptyRow,
  estimatedPricePerSecond,
  parseVideoPricingConfig,
  priceColumns,
  suggestVideoPriceTable,
  toggleSplit,
  validateVideoPriceTable,
  type VideoPriceTable,
} from '../videoPriceTable'

function table(patch: Partial<VideoPriceTable>): VideoPriceTable {
  return { ...createVideoPriceTable(), ...patch }
}

function secondRule(key: string, price: number, conditions?: VideoPricingConditions) {
  return { key, billing_unit: 'second' as const, unit_price_usd: price, ...(conditions ? { conditions } : {}) }
}

function config(patch: Partial<VideoPricingConfig>): VideoPricingConfig {
  return { version: 1, enabled: true, currency: 'USD', rules: [secondRule('default', 0.1)], ...patch }
}

/** 主流模型的真实价目结构，全部应该能用表格表达并无损往返。 */
const REAL_WORLD: Record<string, VideoPriceTable> = {
  'Grok：每秒一口价': table({ rows: [{ resolution: '', seconds: '', prices: { '**': '0.05' } }] }),
  'Veo：按秒 × 分辨率': table({
    splitResolution: true,
    rows: [['720p', '0.4'], ['1080p', '0.4'], ['4k', '0.6']].map(([resolution, price]) => ({ resolution, seconds: '', prices: { '**': price } })),
  }),
  'Kling：按秒 × 分辨率 × 声音 × 参考视频': table({
    splitResolution: true, splitAudio: true, splitReference: true,
    rows: [
      { resolution: '720p', seconds: '', prices: { '00': '0.084', '10': '0.112', '01': '0.126' } },
      { resolution: '1080p', seconds: '', prices: { '00': '0.112', '10': '0.14', '01': '0.168' } },
    ],
  }),
  'Seedance：按 token × 分辨率 × 参考视频': table({
    billingUnit: 'video_token', splitResolution: true, splitReference: true,
    rows: [
      { resolution: '720p', seconds: '', prices: { '*0': '6.4', '*1': '3.9' } },
      { resolution: '1080p', seconds: '', prices: { '*0': '7.1', '*1': '4.3' } },
    ],
  }),
  '海螺 2.3：按次 × 分辨率 × 时长': table({
    billingUnit: 'request', splitResolution: true, splitSeconds: true, defaultResolution: '768p',
    rows: [
      { resolution: '768p', seconds: '6', prices: { '**': '0.28' } },
      { resolution: '768p', seconds: '10', prices: { '**': '0.56' } },
      { resolution: '1080p', seconds: '6', prices: { '**': '0.49' } },
    ],
  }),
}

describe('video price table', () => {
  it.each(Object.entries(REAL_WORLD))('round-trips %s', (_, source) => {
    expect(validateVideoPriceTable(source)).toEqual([])
    const built = buildVideoPricingConfig(source)
    const parsed = parseVideoPricingConfig(built)!
    expect(parsed.rows).toEqual(source.rows)
    expect(buildVideoPricingConfig(parsed)).toEqual(built)
  })

  it('emits one rule per filled cell and none for blank cells', () => {
    const built = buildVideoPricingConfig(REAL_WORLD['Kling：按秒 × 分辨率 × 声音 × 参考视频'])
    expect(built.rules).toHaveLength(6)
    expect(built.rules![2]).toEqual(secondRule('720p-ref-video-silent', 0.126, {
      resolutions: ['720p'], input_has_video: true, generate_audio: false,
    }))
    expect(built.defaults).toEqual({ resolution: '720p', generate_audio: true })
  })

  it('only declares resolutions that have a price', () => {
    const built = buildVideoPricingConfig(table({
      splitResolution: true, defaultResolution: '1080p',
      rows: [{ resolution: '720p', seconds: '', prices: { '**': '0.1' } }, emptyRow('1080p')],
    }))
    expect(Object.keys(built.resolutions!)).toEqual(['720p'])
    expect(built.defaults).toEqual({ resolution: '720p' })
  })

  it('carries prices over when a dimension is toggled', () => {
    let current = table({ rows: [{ resolution: '', seconds: '', prices: { '**': '0.2' } }] })
    current = toggleSplit(current, 'splitAudio', true)
    expect(current.rows[0].prices).toEqual({ '0*': '0.2', '1*': '0.2' })
    current = toggleSplit(current, 'splitResolution', true)
    expect(current.rows.map((row) => [row.resolution, row.prices['0*'] ?? ''])).toEqual([['720p', '0.2'], ['1080p', '']])
    current = toggleSplit(toggleSplit(current, 'splitResolution', false), 'splitAudio', false)
    expect(current.rows).toEqual([{ resolution: '', seconds: '', prices: { '**': '0.2' } }])
  })

  it.each([
    ['empty', table({})],
    ['price', table({ rows: [{ resolution: '', seconds: '', prices: { '**': '-1' } }] })],
    ['seconds', table({ splitSeconds: true, rows: [{ resolution: '', seconds: '5.5', prices: { '**': '1' } }] })],
    ['duplicate', table({
      splitSeconds: true,
      rows: [{ resolution: '', seconds: '5, 6', prices: { '**': '1' } }, { resolution: '', seconds: '6', prices: { '**': '2' } }],
    })],
    ['holdSeconds', table({ billingUnit: 'video_token', referenceHoldSeconds: '', rows: [{ resolution: '', seconds: '', prices: { '**': '1' } }] })],
    ['tokensPerSecond', table({ billingUnit: 'video_token', tokensPerSecond: '0', rows: [{ resolution: '', seconds: '', prices: { '**': '1' } }] })],
  ])('reports %s errors', (error, source) => {
    expect(validateVideoPriceTable(source)).toEqual([error])
  })

  it('accepts an explicit zero price as free', () => {
    const source = table({ rows: [{ resolution: '', seconds: '', prices: { '**': '0' } }] })
    expect(validateVideoPriceTable(source)).toEqual([])
    expect(buildVideoPricingConfig(source).rules).toEqual([secondRule('default', 0)])
  })

  it('keeps the operation and resolution limits of an existing profile', () => {
    const source = config({
      defaults: { resolution: '720p' },
      resolutions: { '720p': { sizes: ['1280x720', '960x960'] } },
      rules: [secondRule('standard', 0.1, { operations: ['generate'], request_modes: ['standard'], inference_modes: ['online'] })],
    })
    const built = buildVideoPricingConfig(parseVideoPricingConfig(source)!)
    expect(built.resolutions).toEqual(source.resolutions)
    expect(built.rules![0].conditions).toEqual({ operations: ['generate'] })
  })

  it('expands a rule that covers several resolutions', () => {
    const parsed = parseVideoPricingConfig(config({
      resolutions: { '480p': { sizes: ['864x480'] }, '720p': { sizes: ['1280x720'] }, '1080p': { sizes: ['1920x1080'] } },
      rules: [secondRule('sd', 0.1, { resolutions: ['480P', '720p'] })],
    }))!
    expect(parsed.rows.map((row) => [row.resolution, row.prices['**'] ?? ''])).toEqual([['480p', '0.1'], ['720p', '0.1'], ['1080p', '']])
  })

  it.each<[string, Partial<VideoPricingConfig>]>([
    ['a limited-time price', { rules: [{ ...secondRule('sale', 0.1), valid_until: '2027-01-31T16:00:00Z' }] }],
    ['a service tier', { rules: [secondRule('flex', 0.05, { service_tiers: ['flex'] })] }],
    ['different priorities', { rules: [secondRule('a', 0.1), { ...secondRule('b', 0.2), priority: 1 }] }],
    ['mixed billing units', { rules: [secondRule('a', 0.1), { ...secondRule('b', 0.2), billing_unit: 'request' }] }],
    ['a dimension only some rules use', { rules: [secondRule('a', 0.1), secondRule('b', 0.2, { generate_audio: true })] }],
    ['batch-only rules', { rules: [secondRule('batch', 0.1, { request_modes: ['batch'] })] }],
  ])('does not pretend to show %s as a table', (_, patch) => {
    expect(parseVideoPricingConfig(config(patch))).toBeNull()
  })

  it('leaves prices blank when converting custom rules', () => {
    const suggested = suggestVideoPriceTable(config({
      resolutions: { '720p': { sizes: ['1280x720'] } }, rules: [secondRule('flex', 0.05, { service_tiers: ['flex'] })],
    }))
    expect(suggested.rows).toEqual([emptyRow('720p')])
    expect(validateVideoPriceTable(suggested)).toEqual(['empty'])
  })

  it('estimates the per-second price of token billing', () => {
    const source = REAL_WORLD['Seedance：按 token × 分辨率 × 参考视频']
    const [column] = priceColumns(source)
    // 1280×720×24÷1024 = 21600 token/s × $6.4/M
    expect(estimatedPricePerSecond(source, source.rows[0], column)).toBe(0.138)
  })
})
