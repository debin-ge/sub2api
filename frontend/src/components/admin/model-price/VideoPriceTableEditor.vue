<template>
  <section class="space-y-4" data-test="video-price-table">
    <div class="grid gap-3 sm:grid-cols-[14rem,1fr]">
      <label class="field-label">
        <span>{{ t('admin.modelPrices.video.billingUnit') }}</span>
        <select class="input" data-test="video-billing-unit" :value="table.billingUnit" @change="setBillingUnit(inputValue($event) as VideoBillingUnit)">
          <option value="second">{{ t('admin.modelPrices.video.unit.second') }}</option>
          <option value="video_token">{{ t('admin.modelPrices.video.unit.video_token') }}</option>
          <option value="request">{{ t('admin.modelPrices.video.unit.request') }}</option>
        </select>
      </label>
      <p class="self-end pb-2 text-xs leading-relaxed zt-ink-3">{{ t(`admin.modelPrices.video.unitHint.${table.billingUnit}`) }}</p>
    </div>

    <fieldset class="flex flex-wrap items-center gap-x-5 gap-y-2 text-sm">
      <legend class="mb-1 text-xs font-medium zt-ink-2">{{ t('admin.modelPrices.video.splitBy') }}</legend>
      <label v-for="split in splits" :key="split" class="flex items-center gap-2 zt-ink-2">
        <input
          type="checkbox"
          class="rounded zt-border-c2"
          :data-test="`video-${split}`"
          :checked="table[split]"
          @change="emit('update:table', toggleSplit(table, split, checkedValue($event)))"
        />
        {{ t(`admin.modelPrices.video.${split}`) }}
      </label>
    </fieldset>

    <div class="overflow-x-auto">
      <table class="w-full text-left text-sm">
        <thead class="text-xs zt-ink-3">
          <tr>
            <th v-if="table.splitResolution" class="w-32 pb-2 pr-3 font-medium">{{ t('admin.modelPrices.video.splitResolution') }}</th>
            <th v-if="table.splitSeconds" class="w-32 pb-2 pr-3 font-medium">{{ t('admin.modelPrices.video.secondsColumn') }}</th>
            <th v-for="column in columns" :key="column.key" class="pb-2 pr-3 font-medium">
              {{ columnLabel(column) }}
              <span class="font-normal">({{ t(`admin.modelPrices.video.priceUnit.${table.billingUnit}`) }})</span>
            </th>
            <th v-if="multipleRows" class="w-10"></th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(row, index) in table.rows" :key="index" class="align-top" data-test="video-price-row">
            <td v-if="table.splitResolution" class="pb-2 pr-3">
              <select class="input" :aria-label="t('admin.modelPrices.video.splitResolution')" :value="row.resolution" @change="updateRow(index, { resolution: inputValue($event) })">
                <option v-for="name in resolutionOptions" :key="name" :value="name">{{ name }}</option>
              </select>
            </td>
            <td v-if="table.splitSeconds" class="pb-2 pr-3">
              <input
                class="input"
                data-test="video-seconds"
                :aria-label="t('admin.modelPrices.video.secondsColumn')"
                :value="row.seconds"
                :placeholder="t('admin.modelPrices.video.anySeconds')"
                @input="updateRow(index, { seconds: inputValue($event) })"
              />
            </td>
            <td v-for="column in columns" :key="column.key" class="min-w-[8rem] pb-2 pr-3">
              <input
                class="input"
                type="number"
                min="0"
                step="any"
                :data-test="`video-price-${column.key}`"
                :aria-label="columnLabel(column)"
                :value="row.prices[column.key] ?? ''"
                :placeholder="t('admin.modelPrices.video.unsupported')"
                @input="updateRow(index, { prices: { ...row.prices, [column.key]: inputValue($event) } })"
              />
              <p v-if="estimatedPricePerSecond(table, row, column) != null" class="mt-1 text-xs zt-ink-3">
                {{ t('admin.modelPrices.video.approxPerSecond', { price: estimatedPricePerSecond(table, row, column) }) }}
              </p>
            </td>
            <td v-if="multipleRows" class="pb-2">
              <button
                type="button"
                class="flex h-10 w-10 items-center justify-center rounded zt-ink-3 hover:text-red-600 disabled:opacity-40"
                :title="t('admin.modelPrices.video.remove')"
                :disabled="table.rows.length === 1"
                @click="patch({ rows: table.rows.filter((_, i) => i !== index) })"
              >
                <Icon name="trash" size="sm" />
              </button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <div class="flex flex-wrap items-center justify-between gap-2">
      <p class="text-xs zt-ink-3">{{ t('admin.modelPrices.video.blankHint') }}</p>
      <button v-if="multipleRows" type="button" class="btn btn-secondary btn-sm" data-test="video-add-row" @click="addRow">
        <Icon name="plus" size="sm" />
        <span>{{ t('admin.modelPrices.video.addRow') }}</span>
      </button>
    </div>

    <div v-if="table.splitResolution || table.splitAudio" class="flex flex-wrap items-center gap-2 text-sm zt-ink-2">
      <span>{{ t('admin.modelPrices.video.whenOmitted') }}</span>
      <select
        v-if="table.splitResolution"
        class="input !w-28"
        data-test="video-default-resolution"
        :aria-label="t('admin.modelPrices.video.splitResolution')"
        :value="effectiveDefaultResolution"
        @change="patch({ defaultResolution: inputValue($event) })"
      >
        <option v-for="name in rowResolutions" :key="name" :value="name">{{ name }}</option>
      </select>
      <select
        v-if="table.splitAudio"
        class="input !w-28"
        data-test="video-default-audio"
        :aria-label="t('admin.modelPrices.video.splitAudio')"
        :value="String(table.defaultAudio)"
        @change="patch({ defaultAudio: inputValue($event) === 'true' })"
      >
        <option value="true">{{ t('admin.modelPrices.video.withAudio') }}</option>
        <option value="false">{{ t('admin.modelPrices.video.withoutAudio') }}</option>
      </select>
    </div>

    <div v-if="table.billingUnit === 'video_token'" class="space-y-3 border-t zt-border-c2 pt-3">
      <p class="text-xs leading-relaxed zt-ink-3">{{ t('admin.modelPrices.video.tokenHoldHint') }}</p>
      <div class="grid gap-3 sm:grid-cols-2">
        <label v-if="table.tokensPerSecond.trim() === ''" class="field-label">
          <span>{{ t('admin.modelPrices.video.referenceHoldSeconds') }}</span>
          <input class="input" type="number" min="0" step="any" data-test="video-reference-hold" :value="table.referenceHoldSeconds" @input="patch({ referenceHoldSeconds: inputValue($event) })" />
        </label>
        <label class="field-label">
          <span>{{ t('admin.modelPrices.video.tokensPerSecond') }}</span>
          <input class="input" type="number" min="0" step="any" data-test="video-tokens-per-second" :value="table.tokensPerSecond" :placeholder="t('admin.modelPrices.video.tokensPerSecondAuto')" @input="patch({ tokensPerSecond: inputValue($event) })" />
        </label>
      </div>
    </div>

    <div v-if="restriction" class="flex flex-wrap items-center gap-2 text-xs zt-ink-3" data-test="video-restriction">
      <span>{{ t('admin.modelPrices.video.restriction', { scope: restriction }) }}</span>
      <button type="button" class="text-primary-600 hover:underline dark:text-primary-300" @click="clearRestriction">
        {{ t('admin.modelPrices.video.clearRestriction') }}
      </button>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import type { VideoBillingUnit } from '@/api/admin/modelPrices'
import {
  STANDARD_RESOLUTIONS,
  emptyRow,
  estimatedPricePerSecond,
  priceColumns,
  toggleSplit,
  type VideoPriceColumn,
  type VideoPriceRow,
  type VideoPriceSplit,
  type VideoPriceTable,
} from './videoPriceTable'

const props = defineProps<{ table: VideoPriceTable }>()
const emit = defineEmits<{ 'update:table': [value: VideoPriceTable] }>()
const { t } = useI18n()

const splits: VideoPriceSplit[] = ['splitResolution', 'splitAudio', 'splitReference', 'splitSeconds']
const columns = computed(() => priceColumns(props.table))
const multipleRows = computed(() => props.table.splitResolution || props.table.splitSeconds)
const rowResolutions = computed(() => [...new Set(props.table.rows.map((row) => row.resolution))])
const resolutionOptions = computed(() => [...new Set([...rowResolutions.value, ...STANDARD_RESOLUTIONS])])
const effectiveDefaultResolution = computed(() =>
  rowResolutions.value.includes(props.table.defaultResolution) ? props.table.defaultResolution : rowResolutions.value[0])

const restriction = computed(() => [
  props.table.operations.join(', '),
  props.table.splitResolution ? '' : Object.keys(props.table.sizes).join(', '),
].filter(Boolean).join(' · '))

function patch(value: Partial<VideoPriceTable>) {
  emit('update:table', { ...props.table, ...value })
}

function updateRow(index: number, value: Partial<VideoPriceRow>) {
  patch({ rows: props.table.rows.map((row, i) => (i === index ? { ...row, ...value } : row)) })
}

// 换单位后旧数字的含义完全不同（$/秒 与 $/百万 token），清空以免误存。
function setBillingUnit(billingUnit: VideoBillingUnit) {
  patch({ billingUnit, rows: props.table.rows.map((row) => ({ ...row, prices: {} })) })
}

function addRow() {
  const last = props.table.rows[props.table.rows.length - 1]
  let resolution = ''
  if (props.table.splitResolution) {
    // 只分分辨率时每档一行；同时分时长时同一档会有多行，沿用上一行。
    resolution = props.table.splitSeconds
      ? last?.resolution ?? '720p'
      : STANDARD_RESOLUTIONS.find((name) => !rowResolutions.value.includes(name)) ?? '720p'
  }
  patch({ rows: [...props.table.rows, emptyRow(resolution)] })
}

function clearRestriction() {
  patch({ operations: [], ...(props.table.splitResolution ? {} : { sizes: {} }) })
}

function columnLabel(column: VideoPriceColumn): string {
  return [
    column.audio == null ? '' : t(column.audio ? 'admin.modelPrices.video.withAudio' : 'admin.modelPrices.video.withoutAudio'),
    column.reference == null ? '' : t(column.reference ? 'admin.modelPrices.video.withInputVideo' : 'admin.modelPrices.video.withoutInputVideo'),
  ].filter(Boolean).join(' · ') || t('admin.modelPrices.video.price')
}

function inputValue(event: Event): string { return (event.target as HTMLInputElement).value }
function checkedValue(event: Event): boolean { return (event.target as HTMLInputElement).checked }
</script>

<style scoped>
.field-label {
  @apply text-xs font-medium text-gray-600 dark:text-gray-300;
}
.field-label > span {
  @apply mb-1 block;
}
</style>
