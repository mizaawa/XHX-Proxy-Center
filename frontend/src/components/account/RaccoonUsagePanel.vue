<template>
  <div class="space-y-1 text-xs" data-testid="raccoon-usage">
    <div v-if="loading && !usage" role="status">{{ t('common.loading') }}</div>
    <div v-else-if="error || usage?.error" role="status" class="text-amber-600 dark:text-amber-400">
      {{ error || t(errorKey) }}
    </div>
    <template v-else-if="usage?.raccoon_points">
      <div class="font-medium text-gray-900 dark:text-gray-100">
        {{ t('admin.accounts.usageWindow.raccoonAvailable') }}:
        <span data-testid="available-points">{{ number(usage.raccoon_points.available_points) }}</span>
        {{ t('admin.accounts.usageWindow.raccoonPoints') }}
      </div>
      <div v-if="progress" class="space-y-1" data-testid="raccoon-progress">
        <div class="flex justify-between gap-3">
          <span>{{ t('admin.accounts.usageWindow.raccoonUsed') }}: {{ number(progress.used) }}</span>
          <span data-testid="used-percent">{{ percent(progress.percent) }}%</span>
        </div>
        <div role="progressbar" :aria-label="t('admin.accounts.usageWindow.raccoonUsed')"
          :aria-valuenow="progress.percent" :aria-valuemin="0" :aria-valuemax="100"
          class="h-1.5 overflow-hidden rounded-full bg-gray-200 dark:bg-gray-700">
          <div class="h-full rounded-full" :class="progress.percent >= 80 ? 'bg-amber-500' : 'bg-emerald-500'" :style="{ width: progress.percent + '%' }"></div>
        </div>
        <div class="text-[10px] text-gray-400">{{ t('admin.accounts.usageWindow.raccoonFormula') }}</div>
        <div v-if="usage.raccoon_points.usage_window_start && usage.raccoon_points.usage_window_end" class="text-[10px] text-gray-400">
          {{ formatDateTime(usage.raccoon_points.usage_window_start) }} — {{ formatDateTime(usage.raccoon_points.usage_window_end) }}
        </div>
      </div>
      <div v-else class="text-[10px] text-amber-600">{{ t('admin.accounts.usageWindow.raccoonHistoryIncomplete') }}</div>
      <div v-for="bucket in buckets" :key="bucket.key" class="flex justify-between gap-3 text-gray-500 dark:text-gray-400">
        <span>{{ t('admin.accounts.usageWindow.' + bucket.label) }}</span><span>{{ number(bucket.value) }}</span>
      </div>
      <div v-if="usage.raccoon_points.topup_frozen" class="text-amber-600">{{ t('admin.accounts.usageWindow.raccoonFrozen') }}</div>
      <div v-if="usage.raccoon_points.enterprise_reserved" class="text-amber-600">{{ t('admin.accounts.usageWindow.raccoonReserved') }}</div>
      <div class="text-[10px] text-gray-400">{{ t('admin.accounts.usageWindow.raccoonBalanceHint') }}</div>
      <div v-if="usage.updated_at" class="text-[10px] text-gray-400">{{ formatDateTime(usage.updated_at) }}</div>
    </template>
    <div v-else class="text-gray-400">{{ t('admin.accounts.usageWindow.raccoonUnknown') }}</div>
    <button type="button" class="text-primary-600 hover:underline disabled:opacity-50" :disabled="loading" @click="$emit('refresh')">
      {{ t('admin.accounts.usageWindow.activeQuery') }}
    </button>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { AccountUsageInfo, RaccoonPointsBalance } from '@/types'
import { formatDateTime } from '@/utils/format'
const props = defineProps<{ usage: AccountUsageInfo | null; loading: boolean; error: string | null }>()
defineEmits<{ refresh: [] }>()
const { t, locale } = useI18n()
const errorKey = computed(() => {
  const labels: Record<string, string> = { unauthenticated: 'raccoonLoginExpired', rate_limited: 'raccoonRateLimited', account_restricted: 'raccoonRestricted' }
  const suffix = labels[props.usage?.error_code || '']
  return 'admin.accounts.usageWindow.' + (suffix || 'raccoonUnavailable')
})
const number = (value: number) => new Intl.NumberFormat(locale?.value || 'en-US').format(value)
const percent = (value: number) => new Intl.NumberFormat(locale?.value || 'en-US', { maximumFractionDigits: 1 }).format(value)
const progress = computed(() => {
  const points = props.usage?.raccoon_points
  const used = points?.used_points
  const remaining = points?.available_points
  if (!points?.usage_complete || typeof used !== 'number' || typeof remaining !== 'number' ||
    !Number.isSafeInteger(used) || !Number.isSafeInteger(remaining) || used < 0 || remaining < 0) return null
  const total = used + remaining
  if (!Number.isSafeInteger(total)) return null
  return { used, remaining, percent: total > 0 ? used / total * 100 : 0 }
})
const labels: [keyof RaccoonPointsBalance, string][] = [
  ['daily_points', 'raccoonDaily'], ['monthly_points', 'raccoonMonthly'],
  ['reward_points', 'raccoonReward'], ['topup_points', 'raccoonTopup'],
  ['enterprise_topup_points', 'raccoonEnterprise'], ['total_chargeable_points', 'raccoonChargeable']
]
const buckets = computed(() => labels.flatMap(([key, label]) => {
  const value = props.usage?.raccoon_points?.[key]
  return typeof value === 'number' && Number.isFinite(value) ? [{ key, label, value }] : []
}))
</script>
