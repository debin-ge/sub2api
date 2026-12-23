<template>
  <div class="space-y-4" data-test="video-pricing-editor">
    <div class="flex flex-wrap items-center">
      <button
        v-for="option in modeOptions"
        :key="option.value"
        type="button"
        class="mode-btn"
        :class="mode === option.value ? 'mode-btn-active' : ''"
        :data-test="`video-mode-${option.value}`"
        @click="setMode(option.value)"
      >
        {{ option.label }}
      </button>
    </div>

    <p v-if="mode === 'inherit'" class="text-sm zt-ink-3">
      {{ t('admin.modelPrices.video.inheritHint') }}
      <span v-if="inheritedValue?.enabled">{{ t('admin.modelPrices.video.inheritedSummary', { count: inheritedValue.rules?.length || 0 }) }}</span>
    </p>
    <p v-else-if="mode === 'disabled'" class="text-sm zt-ink-3">{{ t('admin.modelPrices.video.disabledHint') }}</p>

    <template v-else>
      <VideoPriceTableEditor v-if="table" :table="table" @update:table="applyTable" />
      <div
        v-else
        class="space-y-3 rounded border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-900/50 dark:bg-amber-950/30 dark:text-amber-100"
        data-test="video-custom-rules"
      >
        <p>{{ t('admin.modelPrices.video.customNotice', { count: modelValue?.rules?.length || 0 }) }}</p>
        <button type="button" class="btn btn-secondary btn-sm" data-test="video-convert-table" @click="convertToTable">
          {{ t('admin.modelPrices.video.convertToTable') }}
        </button>
      </div>

      <ul v-if="errors.length" class="text-sm text-red-600 dark:text-red-300" data-test="video-validation">
        <li v-for="error in errors" :key="error">{{ error }}</li>
      </ul>

      <details :open="!table" class="text-sm" data-test="video-json">
        <summary class="cursor-pointer select-none text-xs zt-ink-3">{{ t('admin.modelPrices.video.jsonTitle') }}</summary>
        <p class="my-2 text-xs zt-ink-3">{{ t('admin.modelPrices.video.jsonHint') }}</p>
        <textarea
          class="input min-h-48 font-mono text-xs"
          spellcheck="false"
          :aria-label="t('admin.modelPrices.video.jsonTitle')"
          :value="jsonDraft ?? JSON.stringify(modelValue, null, 2)"
          @input="applyJson(($event.target as HTMLTextAreaElement).value)"
          @blur="closeJsonDraft"
        />
      </details>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import VideoPriceTableEditor from './VideoPriceTableEditor.vue'
import type { VideoPricingConfig } from '@/api/admin/modelPrices'
import {
  buildVideoPricingConfig,
  createVideoPriceTable,
  parseVideoPricingConfig,
  suggestVideoPriceTable,
  validateVideoPriceTable,
  type VideoPriceTable,
} from './videoPriceTable'

const props = defineProps<{ modelValue: VideoPricingConfig | null; inheritedValue?: VideoPricingConfig | null }>()
const emit = defineEmits<{
  'update:modelValue': [value: VideoPricingConfig | null]
  'validation-change': [errors: string[]]
}>()
const { t } = useI18n()

type VideoMode = 'inherit' | 'enabled' | 'disabled'
const mode = computed<VideoMode>(() => props.modelValue == null ? 'inherit' : props.modelValue.enabled ? 'enabled' : 'disabled')
const modeOptions = computed(() => (['inherit', 'enabled', 'disabled'] as const).map((value) => ({
  value, label: t(`admin.modelPrices.video.${value}`),
})))

// 表格草稿允许有空行、半截数字，规则里表达不了，所以单独存；modelValue 始终是它的编译结果。
const table = ref<VideoPriceTable | null>(null)
const jsonDraft = ref<string | null>(null)
const jsonInvalid = ref(false)
let emitted = ''

watch(() => props.modelValue, (value) => {
  if (!value?.enabled || JSON.stringify(value) === emitted) return
  // 没有规则的启用配置只会是还没填价的草稿。
  table.value = value.rules?.length ? parseVideoPricingConfig(value) : createVideoPriceTable()
}, { immediate: true })

const errors = computed(() => {
  if (mode.value !== 'enabled') return []
  if (jsonInvalid.value) return [t('admin.modelPrices.video.error.json')]
  if (table.value) return validateVideoPriceTable(table.value).map((error) => t(`admin.modelPrices.video.error.${error}`))
  return []
})
watch(errors, (value) => emit('validation-change', value), { immediate: true })

function publish(value: VideoPricingConfig) {
  emitted = JSON.stringify(value)
  emit('update:modelValue', value)
}

function applyTable(value: VideoPriceTable) {
  table.value = value
  jsonDraft.value = null
  jsonInvalid.value = false
  publish(buildVideoPricingConfig(value))
}

function convertToTable() {
  if (props.modelValue) applyTable(suggestVideoPriceTable(props.modelValue))
}

function applyJson(raw: string) {
  jsonDraft.value = raw
  try {
    const value = JSON.parse(raw) as VideoPricingConfig
    jsonInvalid.value = !value || typeof value !== 'object' || value.enabled !== true || !Array.isArray(value.rules) || !value.rules.length
    if (jsonInvalid.value) return
    // 结构细节由后端保存时校验；这里只决定能不能用表格展示。
    try {
      table.value = parseVideoPricingConfig(value)
    } catch {
      table.value = null
    }
    publish(value)
  } catch {
    jsonInvalid.value = true
  }
}

function closeJsonDraft() {
  if (!jsonInvalid.value) jsonDraft.value = null
}

function setMode(value: VideoMode) {
  if (value === mode.value) return
  jsonDraft.value = null
  jsonInvalid.value = false
  if (value === 'inherit') {
    emitted = ''
    emit('update:modelValue', null)
    return
  }
  const source = props.modelValue ?? props.inheritedValue
  const next: VideoPricingConfig = source
    ? { ...(JSON.parse(JSON.stringify(source)) as VideoPricingConfig), enabled: value === 'enabled' }
    : value === 'enabled'
      ? buildVideoPricingConfig(createVideoPriceTable())
      : { version: 1, enabled: false, currency: 'USD' }
  emitted = ''
  emit('update:modelValue', next)
}
</script>

<style scoped>
.mode-btn {
  @apply min-h-9 border border-gray-300 bg-white px-3 text-sm text-gray-600 transition-colors first:rounded-l last:rounded-r hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-700 dark:text-gray-300 dark:hover:bg-dark-600;
}
.mode-btn-active {
  @apply border-primary-500 bg-primary-50 text-primary-700 dark:border-primary-400 dark:bg-primary-900/30 dark:text-primary-200;
}
</style>
