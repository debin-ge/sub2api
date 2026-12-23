import {
  mTokToToken,
  tokenToMTok,
  type VideoBillingUnit,
  type VideoPricingConditions,
  type VideoPricingConfig,
  type VideoPricingRule,
} from '@/api/admin/modelPrices'

/**
 * 视频价格表。主流视频模型的价格都是「计费单位 + 一张表」：行是分辨率（老款海螺再分时长），
 * 列是有无声音、有无参考视频。这里负责价格表与后端规则（video_pricing）的互转；
 * 表格表达不了的配置 parse 返回 null，由编辑器改用 JSON 展示，绝不静默改写。
 */

/** 价格列。audio / reference 为 undefined 表示价格不区分该维度。 */
export interface VideoPriceColumn {
  key: string
  audio?: boolean
  reference?: boolean
}

export interface VideoPriceRow {
  /** 空字符串表示不分分辨率。 */
  resolution: string
  /** 逗号分隔的秒数，空表示任意时长。 */
  seconds: string
  /** 列 key → 输入框原文（token 计费为每百万 token 价），空表示不支持该组合。 */
  prices: Record<string, string>
}

export interface VideoPriceTable {
  billingUnit: VideoBillingUnit
  splitResolution: boolean
  splitAudio: boolean
  splitReference: boolean
  splitSeconds: boolean
  rows: VideoPriceRow[]
  /** 请求没写时的取值。 */
  defaultResolution: string
  defaultAudio: boolean
  /** 参考视频预扣秒数（仅 token 计费），0 表示预扣不计入参考视频。 */
  referenceHoldSeconds: string
  /** 固定的每秒 token 数；空表示按官方公式由分辨率推算。 */
  tokensPerSecond: string
  /** 旧配置里的限制：只接受这些操作。空表示不限。 */
  operations: string[]
  /** 旧配置声明过的分辨率尺寸，原样保留。 */
  sizes: Record<string, string[]>
}

export type VideoPriceTableError = 'empty' | 'price' | 'seconds' | 'duplicate' | 'holdSeconds' | 'tokensPerSecond'

const ESTIMATOR = 'auto'
/** 火山方舟公布的公式：(输入时长 + 输出时长) × 宽 × 高 × 帧率 / 1024。 */
const TOKEN_FPS = 24
const TOKEN_DIVISOR = 1024
const DEFAULT_REFERENCE_HOLD_SECONDS = '15'

/**
 * 各档位的 16:9 与 9:16 尺寸。同档位的其他比例由后端按面积归档，不必列全；
 * 768p / 2k 这类非标准档位只能靠这里的精确尺寸或请求里的分辨率名识别。
 */
const STANDARD_SIZES: Record<string, string[]> = {
  '360p': ['640x360', '360x640'],
  '480p': ['864x496', '496x864'],
  '540p': ['960x540', '540x960'],
  '720p': ['1280x720', '720x1280'],
  '768p': ['1366x768', '768x1366'],
  '1080p': ['1920x1080', '1080x1920'],
  '2k': ['2560x1440', '1440x2560'],
  '4k': ['3840x2160', '2160x3840'],
}

export const STANDARD_RESOLUTIONS = Object.keys(STANDARD_SIZES)

const lower = (value: string) => value.trim().toLowerCase()

function columnKey(audio?: boolean, reference?: boolean): string {
  const flag = (value?: boolean) => (value == null ? '*' : value ? '1' : '0')
  return flag(audio) + flag(reference)
}

export function priceColumns(table: Pick<VideoPriceTable, 'splitAudio' | 'splitReference'>): VideoPriceColumn[] {
  const audios = table.splitAudio ? [false, true] : [undefined]
  const references = table.splitReference ? [false, true] : [undefined]
  return references.flatMap((reference) =>
    audios.map((audio) => ({ key: columnKey(audio, reference), audio, reference })))
}

export function emptyRow(resolution = ''): VideoPriceRow {
  return { resolution, seconds: '', prices: {} }
}

export function createVideoPriceTable(): VideoPriceTable {
  return {
    billingUnit: 'second',
    splitResolution: false,
    splitAudio: false,
    splitReference: false,
    splitSeconds: false,
    rows: [emptyRow()],
    defaultResolution: '720p',
    defaultAudio: true,
    referenceHoldSeconds: DEFAULT_REFERENCE_HOLD_SECONDS,
    tokensPerSecond: '',
    operations: [],
    sizes: {},
  }
}

export type VideoPriceSplit = 'splitResolution' | 'splitAudio' | 'splitReference' | 'splitSeconds'

/** 勾选 / 取消一个维度，已填的价格尽量带过去。 */
export function toggleSplit(table: VideoPriceTable, split: VideoPriceSplit, enabled: boolean): VideoPriceTable {
  const next: VideoPriceTable = { ...table, [split]: enabled }
  if (split === 'splitAudio' || split === 'splitReference') {
    const before = priceColumns(table)
    next.rows = table.rows.map((row) => ({
      ...row,
      prices: Object.fromEntries(priceColumns(next).map((column) => {
        const source = before.find((candidate) =>
          (candidate.audio == null || column.audio == null || candidate.audio === column.audio) &&
          (candidate.reference == null || column.reference == null || candidate.reference === column.reference) &&
          (row.prices[candidate.key] ?? '') !== '')
        return [column.key, source ? row.prices[source.key] : '']
      })),
    }))
  } else if (split === 'splitResolution') {
    if (enabled) {
      const declared = Object.keys(table.sizes)
      const [first, ...others] = declared.length ? declared : ['720p', '1080p']
      next.rows = [
        ...table.rows.map((row) => ({ ...row, resolution: first })),
        ...others.map((name) => emptyRow(name)),
      ]
    } else {
      // 不分分辨率后只能留一档的价格；时长行也随之只保留这一档的。
      const first = table.rows[0]?.resolution
      next.rows = table.rows.filter((row) => row.resolution === first).map((row) => ({ ...row, resolution: '' }))
      next.sizes = {}
    }
  } else if (!enabled) {
    const seen = new Set<string>()
    next.rows = table.rows
      .filter((row) => !seen.has(row.resolution) && seen.add(row.resolution))
      .map((row) => ({ ...row, seconds: '' }))
  }
  if (!next.rows.length) next.rows = [emptyRow()]
  return next
}

/** 输入框原文 → 后端单价；空返回 undefined，非法返回 NaN。 */
function parsePrice(raw: string | undefined, unit: VideoBillingUnit): number | undefined {
  if (raw == null || raw.trim() === '') return undefined
  const value = Number(raw)
  if (!Number.isFinite(value) || value < 0) return NaN
  return unit === 'video_token' ? mTokToToken(value) : value
}

function parseSeconds(raw: string): number[] {
  return raw.split(/[,，\s]+/).filter(Boolean).map(Number)
}

function positive(raw: string): boolean {
  const value = Number(raw)
  return Number.isFinite(value) && value > 0
}

function rowHasPrice(table: VideoPriceTable, row: VideoPriceRow): boolean {
  return priceColumns(table).some((column) => (row.prices[column.key] ?? '').trim() !== '')
}

export function validateVideoPriceTable(table: VideoPriceTable): VideoPriceTableError[] {
  const errors = new Set<VideoPriceTableError>()
  const rows = table.rows.filter((row) => rowHasPrice(table, row))
  if (!rows.length) errors.add('empty')
  const used = new Set<string>()
  for (const row of rows) {
    if (priceColumns(table).some((column) => Number.isNaN(parsePrice(row.prices[column.key], table.billingUnit)))) errors.add('price')
    const seconds = table.splitSeconds ? parseSeconds(row.seconds) : []
    if (seconds.some((value) => !Number.isInteger(value) || value <= 0)) errors.add('seconds')
    for (const value of seconds.length ? new Set(seconds) : ['*']) {
      const key = `${table.splitResolution ? lower(row.resolution) : ''}|${value}`
      if (used.has(key)) errors.add('duplicate')
      used.add(key)
    }
  }
  if (table.billingUnit === 'video_token') {
    if (table.tokensPerSecond.trim() !== '') {
      if (!positive(table.tokensPerSecond)) errors.add('tokensPerSecond')
    } else if (table.referenceHoldSeconds.trim() === '' || !(Number(table.referenceHoldSeconds) >= 0)) {
      errors.add('holdSeconds')
    }
  }
  return [...errors]
}

export function buildVideoPricingConfig(table: VideoPriceTable): VideoPricingConfig {
  const rows = table.rows.filter((row) => rowHasPrice(table, row))
  const rules: VideoPricingRule[] = []
  const usedKeys = new Set<string>()
  for (const row of rows) {
    const seconds = table.splitSeconds ? [...new Set(parseSeconds(row.seconds))] : []
    for (const column of priceColumns(table)) {
      const price = parsePrice(row.prices[column.key], table.billingUnit)
      if (price == null) continue
      const conditions: VideoPricingConditions = {}
      if (table.operations.length) conditions.operations = [...table.operations]
      if (table.splitResolution) conditions.resolutions = [row.resolution]
      if (seconds.length) conditions.seconds = seconds
      if (column.reference != null) conditions.input_has_video = column.reference
      if (column.audio != null) conditions.generate_audio = column.audio
      const base = [
        table.splitResolution ? row.resolution : '',
        seconds.length ? `${seconds.join('-')}s` : '',
        column.reference == null ? '' : column.reference ? 'ref-video' : 'no-ref-video',
        column.audio == null ? '' : column.audio ? 'audio' : 'silent',
      ].filter(Boolean).join('-') || 'default'
      let key = base
      for (let index = 2; usedKeys.has(lower(key)); index++) key = `${base}-${index}`
      usedKeys.add(lower(key))
      rules.push({
        key,
        billing_unit: table.billingUnit,
        unit_price_usd: price,
        ...(table.billingUnit === 'video_token' ? { estimator: ESTIMATOR } : {}),
        ...(Object.keys(conditions).length ? { conditions } : {}),
      })
    }
  }

  const names = table.splitResolution ? [...new Set(rows.map((row) => row.resolution))] : Object.keys(table.sizes)
  const defaultResolution = names.find((name) => lower(name) === lower(table.defaultResolution)) ?? names[0]
  const defaults = {
    ...(defaultResolution ? { resolution: defaultResolution } : {}),
    ...(table.splitAudio && table.defaultAudio ? { generate_audio: true } : {}),
  }
  const config: VideoPricingConfig = { version: 1, enabled: true, currency: 'USD' }
  if (Object.keys(defaults).length) config.defaults = defaults
  if (names.length) {
    config.resolutions = Object.fromEntries(names.map((name) => [
      name, { sizes: [...(table.sizes[name] ?? STANDARD_SIZES[lower(name)] ?? [])] },
    ]))
  }
  if (table.billingUnit === 'video_token') {
    const holdSeconds = Number(table.referenceHoldSeconds)
    config.estimators = {
      [ESTIMATOR]: table.tokensPerSecond.trim() !== ''
        ? { type: 'fixed_tokens_per_second', tokens_per_second: Number(table.tokensPerSecond) }
        : {
            type: 'pixel_frame', fps: TOKEN_FPS, divisor: TOKEN_DIVISOR,
            ...(holdSeconds > 0
              ? { token_scope: 'input_plus_output' as const, max_input_video_seconds: holdSeconds }
              : { token_scope: 'output_only' as const }),
          },
    }
  }
  config.rules = rules
  return config
}

const TABLE_CONDITIONS = new Set([
  'operations', 'resolutions', 'seconds', 'input_has_video', 'generate_audio', 'audio_enabled', 'request_modes', 'inference_modes',
])

function audioCondition(conditions: VideoPricingConditions): boolean | undefined {
  return conditions.generate_audio ?? conditions.audio_enabled
}

/** 网关只受理 standard + online 请求，条件里含这个值就等于不限。 */
function acceptsOnly(values: string[] | undefined, active: string): boolean {
  return !values?.length || values.some((value) => lower(value) === active)
}

/** 所有规则要么都带某个维度，要么都不带；混用时返回 null。 */
function uniform(flags: boolean[]): boolean | null {
  if (flags.every(Boolean)) return true
  return flags.some(Boolean) ? null : false
}

export function parseVideoPricingConfig(config: VideoPricingConfig | null | undefined): VideoPriceTable | null {
  const rules = config?.rules
  if (!config?.enabled || config.version !== 1 || config.currency !== 'USD' || !rules?.length) return null
  if (!acceptsOnly([config.defaults?.request_mode || 'standard'], 'standard')) return null
  if (!acceptsOnly([config.defaults?.inference_mode || 'online'], 'online')) return null

  const table = createVideoPriceTable()
  table.billingUnit = rules[0].billing_unit
  table.defaultAudio = Boolean(config.defaults?.generate_audio)
  table.defaultResolution = config.defaults?.resolution ?? ''
  table.sizes = Object.fromEntries(Object.entries(config.resolutions ?? {}).map(([name, spec]) => [name, [...spec.sizes]]))
  const operationsKey = (rule: VideoPricingRule) => (rule.conditions?.operations ?? []).map(lower).sort().join(',')
  table.operations = [...(rules[0].conditions?.operations ?? [])]

  for (const rule of rules) {
    const conditions = rule.conditions ?? {}
    if (
      rule.billing_unit !== table.billingUnit || rule.valid_from || rule.valid_until ||
      (rule.priority ?? 0) !== (rules[0].priority ?? 0) ||
      Object.keys(conditions).some((key) => !TABLE_CONDITIONS.has(key)) ||
      operationsKey(rule) !== operationsKey(rules[0]) ||
      !acceptsOnly(conditions.request_modes, 'standard') || !acceptsOnly(conditions.inference_modes, 'online')
    ) return null
  }

  const splitResolution = uniform(rules.map((rule) => Boolean(rule.conditions?.resolutions?.length)))
  const splitAudio = uniform(rules.map((rule) => audioCondition(rule.conditions ?? {}) != null))
  const splitReference = uniform(rules.map((rule) => rule.conditions?.input_has_video != null))
  if (splitResolution == null || splitAudio == null || splitReference == null) return null
  Object.assign(table, { splitResolution, splitAudio, splitReference })
  table.splitSeconds = rules.some((rule) => Boolean(rule.conditions?.seconds?.length))

  const estimators = Object.entries(config.estimators ?? {})
  if (table.billingUnit !== 'video_token') {
    if (estimators.length) return null
  } else {
    if (estimators.length !== 1 || rules.some((rule) => lower(rule.estimator ?? '') !== lower(estimators[0][0]))) return null
    const estimator = estimators[0][1]
    if (estimator.minimum_units?.length) return null
    if (estimator.type === 'fixed_tokens_per_second') {
      table.tokensPerSecond = String(estimator.tokens_per_second ?? '')
    } else if (estimator.type === 'pixel_frame' && estimator.fps === TOKEN_FPS && estimator.divisor === TOKEN_DIVISOR) {
      table.referenceHoldSeconds = estimator.token_scope === 'input_plus_output' ? String(estimator.max_input_video_seconds ?? '') : '0'
    } else {
      return null
    }
  }

  const declaredName = (name: string) => Object.keys(table.sizes).find((candidate) => lower(candidate) === lower(name)) ?? name
  const rows = new Map<string, VideoPriceRow>()
  for (const rule of rules) {
    const conditions = rule.conditions ?? {}
    const seconds = [...(conditions.seconds ?? [])].sort((a, b) => a - b).join(', ')
    const key = columnKey(audioCondition(conditions), conditions.input_has_video)
    const price = table.billingUnit === 'video_token' ? tokenToMTok(rule.unit_price_usd) : rule.unit_price_usd
    for (const resolution of splitResolution ? conditions.resolutions!.map(declaredName) : ['']) {
      const id = `${lower(resolution)}|${seconds}`
      const row = rows.get(id) ?? { resolution, seconds, prices: {} }
      if (row.prices[key] != null) return null
      row.prices[key] = String(price)
      rows.set(id, row)
    }
  }
  table.rows = [...rows.values()]
  // 声明了却没配价的分辨率也列出来：请求会被拒，运营应该看得到。
  if (splitResolution) {
    for (const name of Object.keys(table.sizes)) {
      if (!table.rows.some((row) => lower(row.resolution) === lower(name))) table.rows.push(emptyRow(name))
    }
  }
  return validateVideoPriceTable(table).length ? null : table
}

/** 表格表达不了的配置转成表格时的起点：只保留计费单位和各分辨率，价格留空由运营重填。 */
export function suggestVideoPriceTable(config: VideoPricingConfig): VideoPriceTable {
  const table = createVideoPriceTable()
  table.billingUnit = config.rules?.[0]?.billing_unit ?? 'second'
  const names = Object.keys(config.resolutions ?? {})
  if (names.length) {
    table.splitResolution = true
    table.sizes = Object.fromEntries(names.map((name) => [name, [...config.resolutions![name].sizes]]))
    table.rows = names.map((name) => emptyRow(name))
    table.defaultResolution = config.defaults?.resolution ?? names[0]
  }
  return table
}

/** 单元格旁的「约 $x / 秒」：token 计费时按 16:9 尺寸折算，不含参考视频时长。 */
export function estimatedPricePerSecond(table: VideoPriceTable, row: VideoPriceRow, column: VideoPriceColumn): number | null {
  if (table.billingUnit !== 'video_token') return null
  const price = parsePrice(row.prices[column.key], 'video_token')
  if (price == null || Number.isNaN(price)) return null
  let tokens = Number(table.tokensPerSecond)
  if (table.tokensPerSecond.trim() === '') {
    const name = table.splitResolution ? row.resolution : '720p'
    const [width, height] = (table.sizes[name]?.[0] ?? STANDARD_SIZES[lower(name)]?.[0] ?? '').split('x').map(Number)
    tokens = (width * height * TOKEN_FPS) / TOKEN_DIVISOR
  }
  return Number.isFinite(tokens) && tokens > 0 ? Number((tokens * price).toPrecision(3)) : null
}
