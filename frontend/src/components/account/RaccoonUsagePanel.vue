<template>
  <div class="w-52 max-w-full space-y-1.5 text-xs tabular-nums" data-testid="raccoon-usage" :aria-busy="loading">
    <div class="flex items-center justify-between gap-2">
      <span class="flex min-w-0 items-center gap-1 text-gray-500 dark:text-gray-400" :title="pointsHint">
        {{ t('admin.accounts.usageWindow.raccoonUsedRatio') }}
        <span class="font-semibold text-gray-900 dark:text-gray-100" data-testid="used-percent">{{ progress ? percent(progress.percent) + '%' : '—' }}</span>
        <span v-if="warnings" class="text-amber-600" :title="warnings" :aria-label="warnings">!</span>
      </span>
      <button type="button" class="shrink-0 rounded p-1 text-gray-400 hover:bg-gray-100 hover:text-primary-600 focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-500 disabled:opacity-50 dark:hover:bg-dark-700"
        :title="refreshHint" :aria-label="t('admin.accounts.usageWindow.activeQuery')" :disabled="loading" @click="$emit('refresh')">
        <svg class="h-3 w-3" :class="{ 'animate-spin': loading }" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true">
          <path stroke-linecap="round" stroke-linejoin="round" d="M20 7v5h-5M4 17v-5h5M6.1 7a7 7 0 0 1 11.5-2L20 8M4 16l2.4 3A7 7 0 0 0 17.9 17" />
        </svg>
      </button>
    </div>
    <div v-if="progress" role="progressbar" :aria-label="t('admin.accounts.usageWindow.raccoonUsedRatio')"
      :aria-valuenow="progress.percent" :aria-valuemin="0" :aria-valuemax="100" :title="pointsHint"
      class="h-1.5 overflow-hidden rounded-full bg-gray-100 dark:bg-gray-700">
      <div class="h-full rounded-full transition-[width]" :class="progress.percent >= 80 ? 'bg-amber-500' : 'bg-emerald-500'" :style="{ width: progress.percent + '%' }"></div>
    </div>
    <div v-else role="status" class="truncate text-[10px] text-amber-600 dark:text-amber-400" :title="statusText">{{ statusText }}</div>
    <div v-if="points && (usage?.raccoon_points_cached || error)" class="text-[10px] leading-4 text-amber-600 dark:text-amber-400" data-testid="cached-points">
      {{ t('admin.accounts.usageWindow.raccoonCachedPoints') }}<template v-if="usage?.updated_at"> · <time :datetime="usage.updated_at">{{ formatDateTime(usage.updated_at) }}</time></template>
    </div>
    <div v-if="points && !progress && breakdown.length" class="grid grid-cols-2 gap-x-2 gap-y-0.5 text-[10px] leading-4 text-gray-500 dark:text-gray-400" data-testid="raccoon-balance-breakdown">
      <div v-for="item in breakdown" :key="item.key" class="flex min-w-0 items-center justify-between gap-1" :data-testid="'balance-' + item.key">
        <span class="truncate">{{ t('admin.accounts.usageWindow.' + item.key) }}</span>
        <span class="shrink-0 font-medium text-gray-700 dark:text-gray-300">{{ number(item.value) }}</span>
      </div>
    </div>
    <dl class="grid grid-cols-2 gap-x-3 gap-y-1.5" data-testid="raccoon-metrics">
      <div class="min-w-0" :title="pointsHint">
        <dt class="text-[10px] leading-4 text-gray-400">{{ t('admin.accounts.usageWindow.raccoonUsedPoints') }}</dt>
        <dd class="truncate font-medium leading-4 text-gray-900 dark:text-gray-100" data-testid="used-points">{{ number(progress?.used) }}</dd>
      </div>
      <div class="min-w-0" :title="pointsHint">
        <dt class="text-[10px] leading-4 text-gray-400">{{ t('admin.accounts.usageWindow.raccoonRemainingPoints') }}</dt>
        <dd class="truncate font-medium leading-4 text-gray-900 dark:text-gray-100" data-testid="available-points">{{ number(points?.available_points) }}</dd>
      </div>
      <div class="min-w-0" :title="outputHint">
        <dt class="text-[10px] leading-4 text-gray-400">{{ t('admin.accounts.usageWindow.raccoonOutputTokens') }}</dt>
        <dd class="truncate font-medium leading-4 text-gray-900 dark:text-gray-100" data-testid="output-tokens">{{ compact(tokens?.output_tokens) }}</dd>
      </div>
      <div class="min-w-0" :title="cacheHint">
        <dt class="text-[10px] leading-4 text-gray-400">{{ t('admin.accounts.usageWindow.raccoonCacheTokens') }}</dt>
        <dd class="truncate font-medium leading-4 text-gray-900 dark:text-gray-100" data-testid="cache-tokens">{{ compact(cacheTotal) }}</dd>
      </div>
    </dl>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { AccountUsageInfo } from '@/types'
import { formatDateTime } from '@/utils/format'

const props = defineProps<{ usage: AccountUsageInfo | null; loading: boolean; error: string | null }>()
defineEmits<{ refresh: [] }>()
const { t, locale } = useI18n()
const errorKey = computed(() => {
  const labels: Record<string, string> = {
    unauthenticated: 'raccoonLoginExpired',
    rate_limited: 'raccoonRateLimited',
    account_restricted: 'raccoonRestricted',
    forbidden: 'raccoonForbidden',
    upstream_error: 'raccoonUpstreamError',
    network_error: 'raccoonNetworkError',
    invalid_response: 'raccoonInvalidResponse',
    configuration_error: 'raccoonConfigError',
    account_unavailable: 'raccoonAccountUnavailable'
  }
  return 'admin.accounts.usageWindow.' + (labels[props.usage?.error_code || ''] || 'raccoonUnavailable')
})
const valid = (value: unknown): value is number => typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
const number = (value: unknown) => valid(value) ? new Intl.NumberFormat(locale?.value || 'en-US').format(value) : '—'
const compact = (value: unknown) => valid(value) ? new Intl.NumberFormat(locale?.value || 'en-US', { notation: 'compact', maximumFractionDigits: 2 }).format(value) : '—'
const percent = (value: number) => new Intl.NumberFormat(locale?.value || 'en-US', { maximumFractionDigits: 1 }).format(value)
const points = computed(() => props.usage?.raccoon_points)
const tokens = computed(() => props.usage?.raccoon_token_usage?.source === 'local_usage_logs' ? props.usage.raccoon_token_usage : undefined)
const breakdown = computed(() => {
  const balance = points.value
  if (!balance) return []
  const values: Array<{ key: string; value: unknown }> = [
    { key: 'raccoonDaily', value: balance.daily_points },
    { key: 'raccoonMonthly', value: balance.monthly_points },
    { key: 'raccoonReward', value: balance.reward_points },
    { key: 'raccoonTopup', value: balance.topup_points },
    { key: 'raccoonEnterprise', value: balance.enterprise_topup_points },
    { key: 'raccoonChargeable', value: balance.total_chargeable_points }
  ]
  return values.filter((item): item is { key: string; value: number } => valid(item.value))
})
const progress = computed(() => {
  const used = points.value?.used_points
  const remaining = points.value?.available_points
  if (!points.value?.usage_complete || !valid(used) || !valid(remaining)) return null
  const total = used + remaining
  if (!Number.isSafeInteger(total)) return null
  return { used, remaining, percent: total > 0 ? used / total * 100 : 0 }
})
const cacheTotal = computed(() => {
  const read = tokens.value?.cache_read_tokens
  const write = tokens.value?.cache_creation_tokens
  return valid(read) && valid(write) && valid(read + write) ? read + write : undefined
})
const statusText = computed(() => {
  if (props.loading && !props.usage) return t('common.loading')
  if (props.error || props.usage?.error) return t(errorKey.value)
  return t('admin.accounts.usageWindow.' + (points.value ? 'raccoonHistoryIncomplete' : 'raccoonUnknown'))
})
const warnings = computed(() => [
  (props.error || props.usage?.raccoon_stale) && (points.value || tokens.value) ? t('admin.accounts.usageWindow.raccoonCachedSnapshot') : '',
  props.usage?.raccoon_stale && props.usage.error_code ? t(errorKey.value) : '',
  points.value?.topup_frozen ? t('admin.accounts.usageWindow.raccoonFrozen') : '',
  points.value?.enterprise_reserved ? t('admin.accounts.usageWindow.raccoonReserved') : ''
].filter(Boolean).join(' · '))
const pointsHint = computed(() => {
  const lines = [`${t('admin.accounts.usageWindow.raccoonUsedPoints')}: ${number(progress.value?.used)} · ${t('admin.accounts.usageWindow.raccoonRemainingPoints')}: ${number(points.value?.available_points)}`, t('admin.accounts.usageWindow.raccoonFormula'), t('admin.accounts.usageWindow.raccoonBalanceHint')]
  const balance = points.value
  if (balance) {
    for (const [label, value] of [
      ['raccoonDaily', balance.daily_points], ['raccoonMonthly', balance.monthly_points],
      ['raccoonReward', balance.reward_points], ['raccoonTopup', balance.topup_points],
      ['raccoonEnterprise', balance.enterprise_topup_points], ['raccoonChargeable', balance.total_chargeable_points]
    ] as const) {
      if (valid(value)) lines.push(`${t('admin.accounts.usageWindow.' + label)}: ${number(value)}`)
    }
  }
  if (props.usage?.updated_at) lines.push(formatDateTime(props.usage.updated_at))
  if (points.value?.usage_window_start && points.value.usage_window_end) lines.push(`${formatDateTime(points.value.usage_window_start)} — ${formatDateTime(points.value.usage_window_end)}`)
  return lines.join('\n')
})
const tokenScope = computed(() => [t('admin.accounts.usageWindow.raccoonTokenScope'), tokens.value?.updated_at ? formatDateTime(tokens.value.updated_at) : ''].filter(Boolean).join('\n'))
const outputHint = computed(() => `${tokenScope.value}
${t('admin.accounts.usageWindow.raccoonOutputTokens')}: ${number(tokens.value?.output_tokens)}`)
const cacheHint = computed(() => `${tokenScope.value}
${t('admin.accounts.usageWindow.raccoonCacheDetail', { read: number(tokens.value?.cache_read_tokens), write: number(tokens.value?.cache_creation_tokens) })}`)
const refreshHint = computed(() => [t('admin.accounts.usageWindow.activeQuery'), props.usage?.updated_at ? formatDateTime(props.usage.updated_at) : ''].filter(Boolean).join(' · '))
</script>
