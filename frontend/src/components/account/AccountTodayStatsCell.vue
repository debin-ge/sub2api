<template>
  <div>
    <!-- Loading state -->
    <div v-if="props.loading && !props.stats" class="space-y-0.5">
      <div class="h-3 w-12 animate-pulse rounded zt-surface-3 dark:bg-gray-700"></div>
      <div class="h-3 w-16 animate-pulse rounded zt-surface-3 dark:bg-gray-700"></div>
      <div class="h-3 w-10 animate-pulse rounded zt-surface-3 dark:bg-gray-700"></div>
    </div>

    <!-- Error state -->
    <div v-else-if="props.error && !props.stats" class="text-xs text-red-500">
      {{ props.error }}
    </div>

    <!-- Stats data -->
    <div v-else-if="props.stats" class="space-y-0.5 text-xs">
      <!-- Requests -->
      <div class="flex items-center gap-1">
        <span class="zt-ink-3"
          >{{ t('admin.accounts.stats.requests') }}:</span
        >
        <span class="font-medium zt-ink-2">{{
          formatNumber(props.stats.requests)
        }}</span>
      </div>
      <!-- Tokens -->
      <div class="flex items-center gap-1">
        <span class="zt-ink-3"
          >{{ t('admin.accounts.stats.tokens') }}:</span
        >
        <span class="font-medium zt-ink-2">{{
          formatTokens(props.stats.tokens)
        }}</span>
      </div>
      <!-- Cost (Account) -->
      <div class="flex items-center gap-1">
        <span class="zt-ink-3">{{ t('usage.accountBilled') }}:</span>
        <span class="font-medium zt-good-text">{{
          formatCurrency(props.stats.cost, balanceCurrency)
        }}</span>
      </div>
      <!-- Cost (User/API Key) -->
      <div v-if="props.stats.user_cost != null" class="flex items-center gap-1">
        <span class="zt-ink-3">{{ t('usage.userBilled') }}:</span>
        <span class="font-medium zt-ink-2">{{
          formatCurrency(props.stats.user_cost, balanceCurrency)
        }}</span>
      </div>
      <!-- Upstream errors (absent when ops monitoring is disabled) -->
      <div
        v-if="props.stats.upstream_errors != null"
        class="flex items-center gap-1"
        data-testid="today-upstream-errors"
      >
        <span class="text-gray-500 dark:text-gray-400"
          >{{ t('admin.accounts.stats.upstreamErrors') }}:</span
        >
        <span
          :class="[
            'font-medium',
            props.stats.upstream_errors > 0
              ? 'text-red-600 dark:text-red-400'
              : 'text-gray-700 dark:text-gray-300'
          ]"
          >{{ formatNumber(props.stats.upstream_errors) }}</span
        >
      </div>
    </div>

    <!-- No data -->
    <div v-else class="text-xs zt-ink-3">-</div>
  </div>
</template>

<script setup lang="ts">
import { useBalanceCurrency } from '@/composables/useBalanceCurrency'
import { useI18n } from 'vue-i18n'
import type { WindowStats } from '@/types'
import { formatNumber, formatCurrency } from '@/utils/format'

const { balanceCurrency } = useBalanceCurrency()

const props = withDefaults(
  defineProps<{
    stats?: WindowStats | null
    loading?: boolean
    error?: string | null
  }>(),
  {
    stats: null,
    loading: false,
    error: null
  }
)

const { t } = useI18n()

// Format large token numbers (e.g., 1234567 -> 1.23M)
const formatTokens = (tokens: number): string => {
  if (tokens >= 1000000) {
    return `${(tokens / 1000000).toFixed(2)}M`
  } else if (tokens >= 1000) {
    return `${(tokens / 1000).toFixed(1)}K`
  }
  return tokens.toString()
}
</script>
