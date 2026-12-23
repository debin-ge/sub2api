<template>
  <AppLayout>
    <TablePageLayout>
      <template #filters>
        <div class="space-y-3">
          <div class="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-900 dark:border-amber-900/40 dark:bg-amber-950/40 dark:text-amber-100">
            <p>{{ t('admin.modelPrices.noticeSalePrice') }}</p>
            <p class="mt-1">{{ t('admin.modelPrices.noticeCurrentPrice') }}</p>
            <p class="mt-1">{{ t('admin.modelPrices.noticeCallable') }}</p>
            <p class="mt-1">{{ t('admin.modelPrices.noticeDeepSeekTime') }}</p>
          </div>
          <div class="flex flex-wrap items-center gap-3">
            <div class="text-sm zt-ink-2">
              {{ t('admin.modelPrices.catalogCount') }}:
              <span class="font-medium zt-ink">{{ status.catalog_model_count ?? 0 }}</span>
            </div>
            <div class="text-sm zt-ink-2">
              {{ t('admin.modelPrices.overrideCount') }}:
              <span class="font-medium zt-ink">{{ status.override_count ?? 0 }}</span>
            </div>
            <div class="text-sm zt-ink-2">
              {{ t('admin.modelPrices.lastUpdated') }}:
              <span class="font-medium zt-ink">{{ lastUpdatedLabel }}</span>
            </div>
          </div>
          <div class="flex flex-wrap items-center gap-3">
            <div class="flex-1 sm:max-w-64">
              <input
                v-model="filters.q"
                type="text"
                class="input"
                :placeholder="t('admin.modelPrices.search')"
                @input="handleSearch"
              />
            </div>
            <Select v-model="filters.platform" :options="platformOptions" class="w-40" @change="reload" />
            <Select v-model="filters.status" :options="statusOptions" class="w-40" @change="reload" />
            <div class="flex flex-1 flex-wrap items-center justify-end gap-2">
              <button class="btn btn-secondary" :disabled="loading || syncing" @click="handleSync">
                <Icon name="refresh" size="md" :class="syncing ? 'animate-spin' : ''" />
                <span class="ml-2">{{ t('admin.modelPrices.syncNow') }}</span>
              </button>
              <button class="btn btn-primary" @click="openCreate">
                <Icon name="plus" size="sm" />
                {{ t('admin.modelPrices.addModel') }}
              </button>
            </div>
          </div>
        </div>
      </template>

      <template #table>
        <DataTable :columns="columns" :data="items" :loading="loading">
          <template #cell-model="{ row }">
            <div class="flex flex-col gap-1">
              <span class="font-medium zt-ink">{{ row.model }}</span>
              <div class="flex flex-wrap gap-1">
                <span v-if="row.token_pricing_absent && !row.has_image_pricing && !row.has_video_pricing" class="badge-warn">{{ t('admin.modelPrices.missing') }}</span>
                <span v-if="row.billing_mode === 'image'" class="badge-info">{{ t('admin.modelPrices.billingMode.label') }}: {{ t('admin.modelPrices.tabs.image') }}</span>
                <span v-else-if="row.billing_mode === 'video'" class="badge-video">{{ t('admin.modelPrices.billingMode.label') }}: {{ t('admin.modelPrices.tabs.video') }}</span>
                <span v-else-if="row.has_image_pricing && row.token_pricing_absent && !row.has_video_pricing" class="badge-info">{{ t('admin.modelPrices.imageOnly') }}</span>
                <span v-if="row.has_video_pricing" class="badge-video">{{ t('admin.modelPrices.video.badge', { count: row.video_rule_count || 0 }) }}</span>
                <span v-if="row.video_pricing_error" class="badge-danger">{{ t('admin.modelPrices.video.invalid') }}</span>
                <span v-if="row.sync_invalidated" class="badge-danger">{{ t('admin.modelPrices.syncInvalidated') }}</span>
                <span v-if="row.redundant" class="badge-muted">{{ t('admin.modelPrices.redundant') }}</span>
                <span v-if="row.ignored_fields?.length" class="badge-warn">{{ t('admin.modelPrices.ignoredFields.badge') }}</span>
                <span v-if="row.enabled === false" class="badge-muted">{{ t('admin.modelPrices.disabled') }}</span>
              </div>
            </div>
          </template>
          <template #cell-source="{ row }">
            <div class="flex flex-col items-start gap-1">
              <span class="badge-muted">{{ sourceLabel(row.source) }}</span>
              <span class="text-[11px] zt-ink-3">{{ row.currency }}</span>
            </div>
          </template>
          <template #cell-input="{ row }">
            <div class="flex flex-col gap-0.5 text-xs">
              <span>{{ scheduledPriceLabel(row.effective?.input_cost_per_token, row.time_schedule, 'peak', row.currency) }}</span>
              <span v-if="row.time_schedule" class="zt-ink-3">
                {{ scheduledPriceLabel(row.effective?.input_cost_per_token, row.time_schedule, 'offPeak', row.currency) }}
              </span>
            </div>
          </template>
          <template #cell-output="{ row }">
            <div class="flex flex-col gap-0.5 text-xs">
              <span>{{ scheduledPriceLabel(row.effective?.output_cost_per_token, row.time_schedule, 'peak', row.currency) }}</span>
              <span v-if="row.time_schedule" class="zt-ink-3">
                {{ scheduledPriceLabel(row.effective?.output_cost_per_token, row.time_schedule, 'offPeak', row.currency) }}
              </span>
              <span v-if="row.has_video_pricing" class="zt-ink-3">
                {{ row.video_billing_units?.join(' / ') }} · {{ row.video_resolutions?.join(', ') }}
              </span>
            </div>
          </template>
          <template #cell-imageBilling="{ row }">
            <span class="text-xs">{{ imageBillingModeLabel(row.image_billing_mode) }}</span>
          </template>
          <template #cell-actions="{ row }">
            <div class="flex items-center gap-1">
              <button class="action-btn" @click="openEdit(row)">
                <Icon name="edit" size="sm" />
                <span class="text-xs">{{ row.source === 'catalog' ? t('admin.modelPrices.fill') : t('admin.modelPrices.edit') }}</span>
              </button>
              <button
                v-if="row.override_platform"
                class="action-btn action-danger"
                @click="askDelete(row)"
              >
                <Icon name="trash" size="sm" />
                <span class="text-xs">{{ t('admin.modelPrices.delete') }}</span>
              </button>
            </div>
          </template>
          <template #empty>
            <EmptyState :message="t('admin.modelPrices.empty')" />
          </template>
        </DataTable>
      </template>

      <template #pagination>
        <Pagination
          v-if="pagination.total > 0"
          :page="pagination.page"
          :total="pagination.total"
          :page-size="pagination.pageSize"
          @update:page="handlePageChange"
          @update:pageSize="handlePageSizeChange"
        />
      </template>
    </TablePageLayout>

    <BaseDialog :show="showEditor" :title="editorTitle" width="wide" @close="showEditor = false">
      <div class="space-y-4">
        <div class="grid gap-3 sm:grid-cols-2">
          <label class="block text-sm">
            <span class="mb-1 block zt-ink-2">{{ t('admin.modelPrices.modelName') }}</span>
            <input v-model="form.model" class="input" :disabled="!creating" />
          </label>
          <label class="block text-sm">
            <span class="mb-1 block zt-ink-2">{{ t('admin.modelPrices.platform') }}</span>
            <Select v-model="form.platform" :options="writePlatformOptions" :disabled="!creating" />
          </label>
        </div>
        <label class="block text-sm">
          <span class="mb-1 block zt-ink-2">{{ t('admin.modelPrices.currency') }}</span>
          <Select v-model="form.currency" :options="currencyOptions" />
        </label>
        <p v-if="form.videoPricing !== null" class="text-xs zt-ink-3">{{ t('admin.modelPrices.video.usdOnly') }}</p>
        <p
          v-if="detail?.catalog_currency && detail.catalog_currency !== form.currency"
          class="rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs leading-relaxed text-amber-800 dark:border-amber-900/50 dark:bg-amber-950/30 dark:text-amber-200"
        >
          {{ t('admin.modelPrices.crossCurrencyWarning', { catalog: detail.catalog_currency, currency: form.currency }) }}
        </p>
        <label class="flex items-center gap-2 text-sm zt-ink-2">
          <input v-model="form.enabled" type="checkbox" class="rounded zt-border-c2" />
          {{ t('admin.modelPrices.enabled') }}
        </label>
        <div>
          <span class="mb-1 block text-sm zt-ink-2">{{ t('admin.modelPrices.billingMode.label') }}</span>
          <div class="flex border-b zt-border-c2" role="tablist">
            <button v-for="tab in editorTabs" :key="tab.value" type="button" class="editor-tab" :class="billingMode === tab.value ? 'editor-tab-active' : ''" @click="billingMode = tab.value">
              {{ tab.label }}
            </button>
          </div>
          <p class="mt-2 text-xs zt-ink-3">{{ t(`admin.modelPrices.billingMode.hint.${billingMode}`) }}</p>
          <p
            v-if="discardedFieldCount > 0"
            class="mt-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs leading-relaxed text-amber-800 dark:border-amber-900/50 dark:bg-amber-950/30 dark:text-amber-200"
          >
            {{ t('admin.modelPrices.billingMode.discardNotice', { count: discardedFieldCount }) }}
          </p>
          <p
            v-if="detail?.ignored_fields?.length"
            class="mt-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs leading-relaxed text-amber-800 dark:border-amber-900/50 dark:bg-amber-950/30 dark:text-amber-200"
          >
            {{ t('admin.modelPrices.ignoredFields.notice', { fields: detail.ignored_fields.map(ignoredFieldLabel).join(', ') }) }}
          </p>
        </div>
        <div v-if="billingMode !== 'video'" class="space-y-3">
          <div
            v-for="group in priceFieldGroups"
            :key="group.key"
            :class="group.boxed ? 'space-y-3 rounded-lg border border-sky-200 bg-sky-50/40 p-3 dark:border-sky-900/40 dark:bg-sky-950/20' : 'space-y-3'"
          >
            <div v-if="group.title">
              <div class="text-sm font-medium zt-ink">{{ group.title }}</div>
              <div class="mt-1 text-xs zt-ink-3">{{ group.hint }}</div>
            </div>
            <div v-for="field in group.fields" :key="field" class="grid items-end gap-2 sm:grid-cols-[1fr,1fr,1fr,auto]">
              <div class="text-xs zt-ink-3">
                <div class="font-medium zt-ink">{{ fieldLabel(field) }}</div>
                <div>{{ t('admin.modelPrices.catalogValue') }}: {{ formatFieldPrice(detail?.catalog?.[field], field, detail?.catalog_currency) }}</div>
              </div>
              <input
                v-model="form.fields[field]"
                class="input"
                :placeholder="fieldPlaceholder(field)"
              />
              <div class="text-xs zt-ink-3">
                {{ t('admin.modelPrices.effectiveValue') }}:
                {{ formatFieldPrice(detail?.effective?.[field], field, detail?.currency) }}
                <span v-if="detail?.time_schedule && !isUnscaledField(field)" class="ml-1">
                  / {{ t('admin.modelPrices.peakPrice') }}
                  {{ scheduledPrice(detail?.effective?.[field], detail.time_schedule, 'peak', detail.currency) }}
                  / {{ t('admin.modelPrices.offPeakPrice') }}
                  {{ scheduledPrice(detail?.effective?.[field], detail.time_schedule, 'offPeak', detail.currency) }}
                </span>
              </div>
              <button type="button" class="btn btn-secondary btn-sm" @click="form.fields[field] = ''">
                {{ t('admin.modelPrices.clearField') }}
              </button>
            </div>
          </div>
        </div>
        <div v-if="billingMode === 'image'" class="space-y-3 rounded-lg border border-fuchsia-200 bg-fuchsia-50/40 p-3 dark:border-fuchsia-900/40 dark:bg-fuchsia-950/20">
          <div>
            <div class="text-sm font-medium zt-ink">{{ t('admin.modelPrices.imageTiers.title') }}</div>
            <div class="mt-1 text-xs zt-ink-3">{{ t('admin.modelPrices.imageTiers.hint') }}</div>
          </div>
          <div v-for="tier in IMAGE_TIERS" :key="tier" class="grid items-end gap-2 sm:grid-cols-[1fr,1fr,1fr,auto]">
            <div class="text-xs zt-ink-3">
              <div class="font-medium zt-ink">{{ t('admin.modelPrices.imageTiers.label', { tier }) }}</div>
              <div>{{ t('admin.modelPrices.catalogValue') }}: {{ formatImageTierValue(detail?.catalog?.intervals, tier, detail?.catalog_currency) }}</div>
            </div>
            <input v-model="form.imageIntervals[tier]" class="input" type="number" min="0" step="any" :placeholder="t('admin.modelPrices.imageTiers.inherit')" />
            <div class="text-xs zt-ink-3">
              {{ t('admin.modelPrices.effectiveValue') }}:
              {{ formatImageTierValue(detail?.effective?.intervals, tier, detail?.currency) }}
            </div>
            <button type="button" class="btn btn-secondary btn-sm" @click="form.imageIntervals[tier] = ''">
              {{ t('admin.modelPrices.clearField') }}
            </button>
          </div>
        </div>
        <p
          v-if="billingMode === 'token' && legacyTokenExtras.video"
          class="rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs leading-relaxed text-amber-800 dark:border-amber-900/50 dark:bg-amber-950/30 dark:text-amber-200"
        >
          {{ t('admin.modelPrices.billingMode.legacyVideoNotice') }}
        </p>
        <VideoPricingEditor
          v-if="billingMode === 'video' || (billingMode === 'token' && legacyTokenExtras.video)"
          v-model="form.videoPricing"
          :inherited-value="inheritedVideoPricing"
          @validation-change="videoPricingErrors = $event"
        />
        <label class="block text-sm">
          <span class="mb-1 block zt-ink-2">{{ t('admin.modelPrices.note') }}</span>
          <textarea v-model="form.note" class="input min-h-20" />
        </label>
      </div>
      <template #footer>
        <div class="flex justify-end gap-3">
          <button class="btn btn-secondary" @click="showEditor = false">{{ t('admin.modelPrices.cancel') }}</button>
          <button class="btn btn-primary" :disabled="saving" @click="saveOverride(false)">{{ t('admin.modelPrices.save') }}</button>
        </div>
      </template>
    </BaseDialog>

    <ConfirmDialog
      :show="showDelete"
      :title="t('admin.modelPrices.delete')"
      :message="t('admin.modelPrices.confirmDelete')"
      danger
      @confirm="confirmDelete"
      @cancel="showDelete = false"
    />
    <ConfirmDialog
      :show="showMagnitude"
      :title="t('admin.modelPrices.save')"
      :message="t('admin.modelPrices.confirmMagnitude')"
      @confirm="saveOverride(true)"
      @cancel="showMagnitude = false"
    />
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { extractI18nErrorMessage } from '@/utils/apiError'
import { formatDateTime } from '@/utils/format'
import type { Column } from '@/components/common/types'
import AppLayout from '@/components/layout/AppLayout.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import DataTable from '@/components/common/DataTable.vue'
import Pagination from '@/components/common/Pagination.vue'
import Select from '@/components/common/Select.vue'
import Icon from '@/components/icons/Icon.vue'
import EmptyState from '@/components/common/EmptyState.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import VideoPricingEditor from '@/components/admin/model-price/VideoPricingEditor.vue'
import { prepareVideoPricingForSave } from '@/components/admin/model-price/videoPricingForm'
import {
  FIELDS_BY_BILLING_MODE,
  IMAGE_TOKEN_PRICE_FIELDS,
  PRICE_FIELDS,
  deleteModelPrice,
  getModelPriceEntry,
  getModelPriceSyncStatus,
  isImageField,
  isImageTokenField,
  isRawNumberField,
  isUnscaledField,
  listModelPricePlatforms,
  listModelPrices,
  mTokToToken,
  syncModelPrices,
  tokenToMTok,
  upsertModelPrice,
  type ModelPriceBillingMode,
  type ModelPriceDetail,
  type ModelPriceCurrency,
  type ModelPriceListItem,
  type ModelPriceSyncStatus,
  type ModelPriceTimeSchedule,
  type ModelPricePayload,
  type ModelPriceInterval,
  type PriceField,
  type VideoPricingConfig,
} from '@/api/admin/modelPrices'

const { t } = useI18n()
const appStore = useAppStore()

const loading = ref(false)
const syncing = ref(false)
const saving = ref(false)
const items = ref<ModelPriceListItem[]>([])
const platforms = ref<string[]>(['*'])
const status = ref<ModelPriceSyncStatus>({})
const showEditor = ref(false)
const showDelete = ref(false)
const showMagnitude = ref(false)
const creating = ref(false)
const detail = ref<ModelPriceDetail | null>(null)
const pendingDelete = ref<ModelPriceListItem | null>(null)
// 计费方式是权威字段：只提交当前方式的价格，其余方式的继承价由后端屏蔽。
const billingMode = ref<ModelPriceBillingMode>('token')
const IMAGE_TIERS = ['1K', '2K', '4K', '8K'] as const
const videoPricingErrors = ref<string[]>([])
let searchTimer: ReturnType<typeof setTimeout> | null = null

const pagination = reactive({ page: 1, pageSize: 50, total: 0 })
const filters = reactive({ q: '', platform: '', status: '' })
const form = reactive({
  platform: '*',
  model: '',
  currency: 'USD' as ModelPriceCurrency,
  enabled: true,
  note: '',
  fields: Object.fromEntries(PRICE_FIELDS.map((field) => [field, ''])) as Record<PriceField, string>,
  imageIntervals: Object.fromEntries(IMAGE_TIERS.map((tier) => [tier, ''])) as Record<(typeof IMAGE_TIERS)[number], string>,
  videoPricing: null as VideoPricingConfig | null,
})

// 迁移 275 把存量覆盖行一律标成 token，而旧行可能带着 video_pricing。后端 token 档
// 仍放行它并让它生效，所以编辑这类行时必须原样带回去；否则只是改个备注再保存，
// 就会悄悄删掉已生效的视频价。旧行里的按张价不同：图片按张与按 token 二选一后，
// token 档运行时已忽略按张价（后端 ignored_fields），保存时按当前方式清除。
const legacyTokenExtras = reactive({
  video: false,
})
const activePriceFields = computed(() => FIELDS_BY_BILLING_MODE[billingMode.value])
// token 档的出图两项价单独成组，提示「提示词和缓存都按图片输入价」。
const priceFieldGroups = computed(() => {
  const fields = activePriceFields.value
  const groups = [{
    key: 'main',
    title: '',
    hint: '',
    boxed: false,
    fields: fields.filter((field) => billingMode.value !== 'token' || !isImageTokenField(field)),
  }]
  if (billingMode.value === 'token') {
    groups.push({
      key: 'imageToken',
      title: t('admin.modelPrices.imageTokenGroup.title'),
      hint: t('admin.modelPrices.imageTokenGroup.hint'),
      boxed: true,
      fields: IMAGE_TOKEN_PRICE_FIELDS.filter((field) => fields.includes(field)),
    })
  }
  return groups
})
const videoPricingSubmitted = computed(() =>
  billingMode.value === 'video' || (billingMode.value === 'token' && legacyTokenExtras.video),
)
// 其他计费方式下仍留在表单里的值：切换方式不清空，但保存时会被丢弃。
const discardedFieldCount = computed(() => {
  const active = new Set<PriceField>(activePriceFields.value)
  const fields = PRICE_FIELDS.filter((field) => !active.has(field) && form.fields[field].trim() !== '').length
  return fields + (!videoPricingSubmitted.value && form.videoPricing !== null ? 1 : 0)
})
const editorTabs = computed(() => [
  { value: 'token' as const, label: t('admin.modelPrices.tabs.token') },
  { value: 'image' as const, label: t('admin.modelPrices.tabs.image') },
  { value: 'video' as const, label: t('admin.modelPrices.tabs.video') },
])
const inheritedVideoPricing = computed(() => {
	const value = detail.value?.catalog?.video_pricing
	return value && typeof value === 'object' ? value as VideoPricingConfig : null
})

const currencyOptions = [
  { value: 'USD', label: 'USD ($)' },
  { value: 'CNY', label: 'CNY (¥)' },
]

const columns = computed<Column[]>(() => [
  { key: 'model', label: t('admin.modelPrices.columns.model') },
  { key: 'platform', label: t('admin.modelPrices.columns.platform') },
  { key: 'source', label: t('admin.modelPrices.columns.source') },
  { key: 'input', label: t('admin.modelPrices.columns.input') },
  { key: 'output', label: t('admin.modelPrices.columns.output') },
  { key: 'imageBilling', label: t('admin.modelPrices.columns.imageBillingMode') },
  { key: 'actions', label: t('admin.modelPrices.columns.actions') },
])

const platformOptions = computed(() => [
  { value: '', label: t('admin.modelPrices.allPlatforms') },
  ...platforms.value
    .filter((platform) => platform !== '*')
    .map((platform) => ({
      value: platform,
      label: platform,
    })),
])

const writePlatformOptions = computed(() =>
  platforms.value.map((platform) => ({
    value: platform,
    label: platform === '*' ? t('admin.modelPrices.wildcard') : platform,
  })),
)

const statusOptions = computed(() => [
  { value: '', label: t('admin.modelPrices.statusAll') },
  { value: 'overridden', label: t('admin.modelPrices.statusOverridden') },
  { value: 'missing', label: t('admin.modelPrices.statusMissing') },
  { value: 'sync_invalidated', label: t('admin.modelPrices.statusInvalidated') },
])

const lastUpdatedLabel = computed(() => {
  if (!status.value.last_updated) return '-'
  return formatDateTime(status.value.last_updated)
})

const editorTitle = computed(() =>
  creating.value ? t('admin.modelPrices.addModel') : t('admin.modelPrices.edit'),
)

function fieldLabel(field: PriceField): string {
  return t(`admin.modelPrices.fields.${field}`)
}

function imageBillingModeLabel(mode: string | undefined): string {
  if (mode === 'image') return t('admin.modelPrices.imageBillingMode.image')
  if (mode === 'token') return t('admin.modelPrices.imageBillingMode.token')
  return t('admin.modelPrices.imageBillingMode.none')
}

function ignoredFieldLabel(field: string): string {
  if ((PRICE_FIELDS as readonly string[]).includes(field)) return fieldLabel(field as PriceField)
  if (field === 'intervals') return t('admin.modelPrices.imageTiers.title')
  if (field === 'video_pricing') return t('admin.modelPrices.tabs.video')
  return field
}

function sourceLabel(source: string): string {
  if (source === 'override') return t('admin.modelPrices.sourceOverride')
  if (source === 'merged') return t('admin.modelPrices.sourceMerged')
  if (source === 'official') return t('admin.modelPrices.sourceOfficial')
  return t('admin.modelPrices.sourceCatalog')
}

function formatPrice(value: unknown, image: boolean, currency: ModelPriceCurrency = 'USD'): string {
  if (value == null || value === '') return t('admin.modelPrices.inherit')
  const n = Number(value)
  if (Number.isNaN(n)) return String(value)
  if (image) return `${currency === 'CNY' ? '¥' : '$'}${n}`
  const shown = tokenToMTok(n)
  return shown === '' ? t('admin.modelPrices.inherit') : `${currency === 'CNY' ? '¥' : '$'}${shown}`
}

function formatFieldPrice(value: unknown, field: PriceField, currency?: string): string {
  if (isRawNumberField(field)) {
    if (value == null || value === '') return t('admin.modelPrices.inherit')
    return String(value)
  }
  return formatPrice(value, isImageField(field), currency === 'CNY' ? 'CNY' : 'USD')
}

function formatImageTierValue(value: unknown, tier: (typeof IMAGE_TIERS)[number], currency?: string): string {
  if (!Array.isArray(value)) return t('admin.modelPrices.inherit')
  const interval = value.find((item): item is ModelPriceInterval => item?.tier_label === tier)
  if (!interval || interval.per_request_price == null) return t('admin.modelPrices.inherit')
  return `${currency === 'CNY' ? '¥' : '$'}${interval.per_request_price}`
}

// 生效价可能是空闲价（目录 / 手动覆盖）也可能是高峰价（官方兜底表），
// 两档一律按后端给的倍率换算，不要假设生效价本身是哪一档。
function scheduledPrice(
  value: unknown,
  schedule: ModelPriceTimeSchedule | undefined,
  kind: 'peak' | 'offPeak',
  currency: string = 'USD',
): string {
  if (value == null || value === '' || !schedule) return t('admin.modelPrices.inherit')
  const n = Number(value)
  if (Number.isNaN(n)) return String(value)
  const multiplier = kind === 'peak' ? schedule.peak_multiplier : schedule.off_peak_multiplier
  if (typeof multiplier !== 'number' || !Number.isFinite(multiplier)) return formatPrice(n, false, currency === 'CNY' ? 'CNY' : 'USD')
  return formatPrice(n * multiplier, false, currency === 'CNY' ? 'CNY' : 'USD')
}

function scheduledPriceLabel(
  value: unknown,
  schedule: ModelPriceTimeSchedule | undefined,
  kind: 'peak' | 'offPeak',
  currency: string = 'USD',
): string {
  if (!schedule) return formatPrice(value, false, currency === 'CNY' ? 'CNY' : 'USD')
  const label = kind === 'peak' ? t('admin.modelPrices.peakPrice') : t('admin.modelPrices.offPeakPrice')
  return `${label} ${scheduledPrice(value, schedule, kind, currency)}`
}

function handleSearch() {
  if (searchTimer) clearTimeout(searchTimer)
  searchTimer = setTimeout(() => {
    pagination.page = 1
    void reload()
  }, 300)
}

function handlePageChange(page: number) {
  pagination.page = page
  void reload()
}

function handlePageSizeChange(pageSize: number) {
  pagination.pageSize = pageSize
  pagination.page = 1
  void reload()
}

async function reload() {
  loading.value = true
  try {
    const [list, syncStatus] = await Promise.all([
      listModelPrices({
        platform: filters.platform || undefined,
        q: filters.q || undefined,
        status: filters.status || undefined,
        page: pagination.page,
        page_size: pagination.pageSize,
      }),
      getModelPriceSyncStatus(),
    ])
    items.value = list.items || []
    pagination.total = list.total || 0
    status.value = syncStatus
  } catch (error) {
    appStore.showError(extractI18nErrorMessage(error, t, 'admin.modelPrices.errors', t('common.error')))
  } finally {
    loading.value = false
  }
}

async function handleSync() {
  syncing.value = true
  try {
    const result = await syncModelPrices()
    status.value = result
    appStore.showSuccess(t('admin.modelPrices.syncDone', { count: result.overrides_reapplied ?? 0 }))
    await reload()
  } catch (error) {
    appStore.showError(extractI18nErrorMessage(error, t, 'admin.modelPrices.errors', t('common.error')))
  } finally {
    syncing.value = false
  }
}

function resetForm() {
  form.platform = '*'
  form.model = ''
  form.currency = 'USD'
  form.enabled = true
  form.note = ''
  form.videoPricing = null
  for (const tier of IMAGE_TIERS) form.imageIntervals[tier] = ''
  videoPricingErrors.value = []
  billingMode.value = 'token'
  legacyTokenExtras.video = false
  for (const field of PRICE_FIELDS) {
    form.fields[field] = ''
  }
}

function fillFormFromDetail(entry: ModelPriceDetail) {
  form.platform = entry.platform || '*'
  form.model = entry.model
  form.currency = entry.override_currency ?? entry.currency ?? 'USD'
  form.enabled = entry.enabled
  form.note = entry.note || ''
  billingMode.value = entry.billing_mode ?? 'token'
  form.videoPricing = entry.override?.video_pricing ? JSON.parse(JSON.stringify(entry.override.video_pricing)) : null
  for (const tier of IMAGE_TIERS) form.imageIntervals[tier] = ''
  for (const interval of entry.override?.intervals ?? []) {
    if (IMAGE_TIERS.includes(interval.tier_label)) form.imageIntervals[interval.tier_label] = String(interval.per_request_price)
  }
  videoPricingErrors.value = []
  for (const field of PRICE_FIELDS) {
    const raw = entry.override ? entry.override[field] : undefined
    if (raw == null) {
      form.fields[field] = ''
      continue
    }
    form.fields[field] = isUnscaledField(field) ? String(raw) : String(tokenToMTok(Number(raw)))
  }
  legacyTokenExtras.video = billingMode.value === 'token' && form.videoPricing !== null
}

function openCreate() {
  creating.value = true
  detail.value = null
  resetForm()
  showEditor.value = true
}

async function openEdit(row: ModelPriceListItem) {
  creating.value = false
  try {
    const entry = await getModelPriceEntry(row.platform, row.model)
    detail.value = entry
    fillFormFromDetail(entry)
    showEditor.value = true
  } catch (error) {
    appStore.showError(extractI18nErrorMessage(error, t, 'admin.modelPrices.errors', t('common.error')))
  }
}

function fieldPlaceholder(field: PriceField): string {
  if (isRawNumberField(field)) return ''
  return isImageField(field)
    ? t('admin.modelPrices.perImage', { currency: form.currency })
    : t('admin.modelPrices.perMTok', { currency: form.currency })
}

// 输错的数字不能静默跳过：跳过等于"继承目录价"，运营者以为改了价，实际没生效。
function invalidPriceField(): PriceField | null {
  for (const field of activePriceFields.value) {
    const raw = form.fields[field].trim()
    if (raw === '') continue
    const value = Number(raw)
    if (!Number.isFinite(value) || value < 0) return field
  }
  return null
}

function hasInvalidImageInterval(): boolean {
  if (billingMode.value !== 'image') return false
  return IMAGE_TIERS.some((tier) => {
    const raw = String(form.imageIntervals[tier] ?? '').trim()
    if (raw === '') return false
    const value = Number(raw)
    return !Number.isFinite(value) || value < 0
  })
}

function buildPayload(): ModelPricePayload {
  const payload: ModelPricePayload = {}
  for (const field of activePriceFields.value) {
    const raw = form.fields[field].trim()
    if (raw === '') continue
    const value = isUnscaledField(field) ? Number(raw) : mTokToToken(raw)
    if (value == null || Number.isNaN(value)) continue
    payload[field] = value
  }
  if (billingMode.value === 'image') {
    const intervals = IMAGE_TIERS.flatMap((tier) => {
      const raw = String(form.imageIntervals[tier] ?? '').trim()
      if (raw === '') return []
      const value = Number(raw)
      return Number.isFinite(value) && value >= 0 ? [{ tier_label: tier, per_request_price: value }] : []
    })
    if (intervals.length) payload.intervals = intervals
  }
  if (videoPricingSubmitted.value && form.videoPricing !== null) payload.video_pricing = prepareVideoPricingForSave(form.videoPricing)
  return payload
}

function hasMagnitudeRisk(payload: ModelPricePayload): boolean {
  return PRICE_FIELDS.some((field) => !isUnscaledField(field) && payload[field] != null && Number(payload[field]) > 1) ||
    (payload.intervals ?? []).some((interval) => interval.per_request_price > 1)
}

async function saveOverride(confirmed: boolean) {
  if (videoPricingSubmitted.value && videoPricingErrors.value.length) {
    appStore.showError(videoPricingErrors.value[0])
    return
  }
  const invalidField = invalidPriceField()
  if (invalidField || hasInvalidImageInterval()) {
    appStore.showError(t('admin.modelPrices.invalidNumber', { field: invalidField ? fieldLabel(invalidField) : t('admin.modelPrices.imageTiers.title') }))
    return
  }
  const payload = buildPayload()
  if (!confirmed && hasMagnitudeRisk(payload)) {
    showMagnitude.value = true
    return
  }
  showMagnitude.value = false
  saving.value = true
  try {
    const result = await upsertModelPrice({
      platform: form.platform,
      model: form.model,
      currency: form.currency,
      billing_mode: billingMode.value,
      payload,
      enabled: form.enabled,
      note: form.note || undefined,
    })
    if (result?.warnings?.some((warning) => warning.code === 'BILLING_MODE_SUPPRESSES_TOKEN')) {
      appStore.showWarning(t('admin.modelPrices.billingMode.suppressesTokenWarning'), 8000)
    }
    showEditor.value = false
    await reload()
  } catch (error) {
    appStore.showError(extractI18nErrorMessage(error, t, 'admin.modelPrices.errors', t('common.error')))
  } finally {
    saving.value = false
  }
}

function askDelete(row: ModelPriceListItem) {
  pendingDelete.value = row
  showDelete.value = true
}

async function confirmDelete() {
  const row = pendingDelete.value
  showDelete.value = false
  if (!row?.override_platform) return
  try {
    await deleteModelPrice(row.override_platform, row.model)
    await reload()
  } catch (error) {
    appStore.showError(extractI18nErrorMessage(error, t, 'admin.modelPrices.errors', t('common.error')))
  }
}

onMounted(async () => {
  try {
    platforms.value = await listModelPricePlatforms()
  } catch {
    platforms.value = ['*']
  }
  await reload()
})

</script>

<style scoped>
.badge-warn {
  @apply inline-flex rounded bg-amber-100 px-2 py-0.5 text-xs text-amber-800 dark:bg-amber-900/40 dark:text-amber-100;
}
.badge-info {
  @apply inline-flex rounded bg-sky-100 px-2 py-0.5 text-xs text-sky-800 dark:bg-sky-900/40 dark:text-sky-100;
}
.badge-video {
  @apply inline-flex rounded bg-emerald-100 px-2 py-0.5 text-xs text-emerald-800 dark:bg-emerald-900/40 dark:text-emerald-100;
}
.badge-danger {
  @apply inline-flex rounded bg-red-100 px-2 py-0.5 text-xs text-red-800 dark:bg-red-900/40 dark:text-red-100;
}
.badge-muted {
  @apply inline-flex rounded bg-gray-100 px-2 py-0.5 text-xs text-gray-700 dark:bg-dark-600 dark:text-gray-200;
}
.action-btn {
  @apply flex flex-col items-center gap-0.5 rounded-lg p-1.5 text-gray-500 transition-colors hover:bg-gray-100 hover:text-primary-600 dark:hover:bg-dark-700 dark:hover:text-primary-400;
}
.action-danger {
  @apply hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-900/20 dark:hover:text-red-400;
}
.editor-tab {
  @apply min-h-10 border-b-2 border-transparent px-4 text-sm text-gray-500 hover:text-gray-900 dark:text-gray-400 dark:hover:text-white;
}
.editor-tab-active {
  @apply border-primary-500 font-medium text-primary-600 dark:text-primary-300;
}
</style>
