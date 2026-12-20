<template>
  <AppLayout>
    <div class="space-y-6" data-testid="raccoon-tasks-view">
      <!-- Header -->
      <section
        class="flex flex-col gap-4 border-b border-gray-200 pb-5 dark:border-dark-700 sm:flex-row sm:items-end sm:justify-between"
      >
        <div class="min-w-0">
          <h2 class="text-lg font-semibold text-gray-900 dark:text-white">
            {{ t('admin.raccoonTasks.title') }}
          </h2>
          <p class="mt-1 max-w-3xl text-sm text-gray-500 dark:text-gray-400">
            {{ t('admin.raccoonTasks.description') }}
          </p>
        </div>
        <div class="flex flex-shrink-0 flex-wrap items-center gap-2">
          <button
            type="button"
            class="btn btn-secondary"
            :disabled="loading"
            :title="t('admin.raccoonTasks.refresh')"
            data-testid="raccoon-tasks-refresh"
            @click="loadAll"
          >
            <Icon name="refresh" size="sm" :class="loading ? 'animate-spin' : ''" />
            {{ t('admin.raccoonTasks.refresh') }}
          </button>
          <button
            type="button"
            class="btn btn-primary"
            :disabled="running || starting || overview?.summary.total === 0"
            data-testid="raccoon-tasks-run-now"
            @click="handleRunNow"
          >
            <Icon name="play" size="sm" />
            {{ starting ? t('admin.raccoonTasks.running') : t('admin.raccoonTasks.runNow') }}
          </button>
        </div>
      </section>

      <div
        v-if="running"
        class="flex items-center gap-2 rounded-lg border border-blue-200 bg-blue-50 px-4 py-2.5 text-sm text-blue-800 dark:border-blue-900/60 dark:bg-blue-950/30 dark:text-blue-200"
        data-testid="raccoon-tasks-running-banner"
      >
        <Icon name="refresh" size="sm" class="animate-spin" />
        {{ t('admin.raccoonTasks.livePolling') }}
      </div>

      <!-- Summary + Schedule -->
      <div class="grid grid-cols-1 gap-4 xl:grid-cols-3">
        <div class="card border border-gray-200 p-5 dark:border-dark-700 xl:col-span-2">
          <div class="flex items-center justify-between">
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">
              {{ t('admin.raccoonTasks.summaryTitle') }}
            </h3>
            <span class="text-xs text-gray-500 dark:text-gray-400" data-testid="raccoon-tasks-date">
              {{ t('admin.raccoonTasks.todayDate') }}：{{ overview?.date || '-' }}
            </span>
          </div>
          <div class="mt-4 grid grid-cols-3 gap-3">
            <div class="rounded-lg bg-gray-50 px-4 py-3 dark:bg-dark-700/60">
              <div class="text-xs text-gray-500 dark:text-gray-400">
                {{ t('admin.raccoonTasks.summaryTotal') }}
              </div>
              <div class="mt-1 text-2xl font-semibold text-gray-900 dark:text-white" data-testid="raccoon-tasks-total">
                {{ overview?.summary.total ?? 0 }}
              </div>
            </div>
            <div class="rounded-lg bg-emerald-50 px-4 py-3 dark:bg-emerald-900/20">
              <div class="text-xs text-emerald-700 dark:text-emerald-300">
                {{ t('admin.raccoonTasks.summaryCheckedIn') }}
              </div>
              <div class="mt-1 text-2xl font-semibold text-emerald-700 dark:text-emerald-300" data-testid="raccoon-tasks-checked">
                {{ overview?.summary.checked_in ?? 0 }}
              </div>
            </div>
            <div class="rounded-lg bg-amber-50 px-4 py-3 dark:bg-amber-900/20">
              <div class="text-xs text-amber-700 dark:text-amber-300">
                {{ t('admin.raccoonTasks.summaryUnchecked') }}
              </div>
              <div class="mt-1 text-2xl font-semibold text-amber-700 dark:text-amber-300" data-testid="raccoon-tasks-unchecked">
                {{ overview?.summary.unchecked ?? 0 }}
              </div>
            </div>
          </div>
          <p class="mt-3 text-xs text-gray-500 dark:text-gray-400">
            {{ t('admin.raccoonTasks.autoRefreshNote') }}
          </p>
        </div>

        <div class="card border border-gray-200 p-5 dark:border-dark-700">
          <h3 class="text-sm font-semibold text-gray-900 dark:text-white">
            {{ t('admin.raccoonTasks.scheduleTitle') }}
          </h3>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
            {{ t('admin.raccoonTasks.scheduleDescription') }}
          </p>
          <div class="mt-4 space-y-3">
            <label class="flex items-center justify-between gap-3 text-sm text-gray-700 dark:text-gray-300">
              <span>{{ t('admin.raccoonTasks.scheduleEnabled') }}</span>
              <Toggle v-model="scheduleForm.enabled" data-testid="raccoon-schedule-enabled" />
            </label>
            <div class="flex items-center justify-between gap-3">
              <label for="raccoon-task-time" class="text-sm text-gray-700 dark:text-gray-300">
                {{ t('admin.raccoonTasks.scheduleTime') }}
              </label>
              <input
                id="raccoon-task-time"
                v-model="scheduleForm.time"
                type="time"
                class="input w-32"
                data-testid="raccoon-schedule-time"
                :disabled="savingSchedule"
                @input="scheduleError = ''"
              />
            </div>
            <p class="text-xs text-gray-500 dark:text-gray-400">
              {{ t('admin.raccoonTasks.scheduleTimezoneHint') }}
            </p>
            <p v-if="scheduleError" class="text-xs text-red-600 dark:text-red-400" data-testid="raccoon-schedule-error">
              {{ scheduleError }}
            </p>
            <div class="flex items-center justify-end gap-2">
              <button
                type="button"
                class="btn btn-primary btn-sm"
                :disabled="savingSchedule"
                data-testid="raccoon-schedule-save"
                @click="handleSaveSchedule"
              >
                <Icon v-if="savingSchedule" name="refresh" size="sm" class="animate-spin" />
                {{ savingSchedule ? t('admin.raccoonTasks.scheduleSaving') : t('admin.raccoonTasks.scheduleSave') }}
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- Accounts status today -->
      <div class="card border border-gray-200 dark:border-dark-700">
        <div class="border-b border-gray-100 px-5 py-4 dark:border-dark-700">
          <h3 class="text-sm font-semibold text-gray-900 dark:text-white">
            {{ t('admin.raccoonTasks.accountsTitle') }}
          </h3>
        </div>
        <div v-if="loading && !overview" class="px-5 py-10 text-center text-sm text-gray-500">
          {{ t('common.loading') }}
        </div>
        <div
          v-else-if="!overview || overview.accounts.length === 0"
          class="px-5 py-10 text-center"
          data-testid="raccoon-tasks-accounts-empty"
        >
          <Icon name="users" size="lg" class="mx-auto text-gray-400" />
          <p class="mt-2 font-medium text-gray-800 dark:text-gray-200">{{ t('admin.raccoonTasks.accountsEmpty') }}</p>
          <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.raccoonTasks.accountsEmptyHint') }}</p>
        </div>
        <div v-else class="overflow-x-auto">
          <table class="w-full text-left text-sm">
            <thead class="bg-gray-50/80 text-xs uppercase text-gray-500 dark:bg-dark-800/80 dark:text-gray-400">
              <tr>
                <th class="px-5 py-2.5 font-medium">{{ t('admin.raccoonTasks.accountColName') }}</th>
                <th class="px-5 py-2.5 font-medium">{{ t('admin.raccoonTasks.accountColStatus') }}</th>
                <th class="px-5 py-2.5 font-medium">{{ t('admin.raccoonTasks.accountColReceipt') }}</th>
                <th class="px-5 py-2.5 font-medium">{{ t('admin.raccoonTasks.accountColCheckedAt') }}</th>
                <th class="px-5 py-2.5 font-medium">{{ t('admin.raccoonTasks.accountColMessage') }}</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
              <tr v-for="account in overview.accounts" :key="account.account_id" :data-testid="`raccoon-account-row-${account.account_id}`">
                <td class="px-5 py-3 font-medium text-gray-900 dark:text-white">{{ account.account_name }}</td>
                <td class="px-5 py-3">
                  <span :class="accountStatusClass(account)" class="badge text-xs" :data-testid="`raccoon-account-status-${account.account_id}`">
                    {{ accountStatusLabel(account) }}
                  </span>
                </td>
                <td class="px-5 py-3 font-mono text-xs text-gray-500 dark:text-gray-400">{{ account.receipt_id || '-' }}</td>
                <td class="px-5 py-3 text-xs text-gray-500 dark:text-gray-400">{{ account.checked_at ? formatDateTime(account.checked_at) : '-' }}</td>
                <td class="px-5 py-3 text-xs text-gray-500 dark:text-gray-400">{{ account.message || '-' }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Runs list with separated tabs -->
      <div class="card border border-gray-200 dark:border-dark-700">
        <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 px-5 py-4 dark:border-dark-700">
          <h3 class="text-sm font-semibold text-gray-900 dark:text-white">
            {{ t('admin.raccoonTasks.runsTitle') }}
          </h3>
          <div class="flex flex-wrap gap-1.5" role="tablist" data-testid="raccoon-runs-tabs">
            <button
              v-for="tab in runTabs"
              :key="tab.key"
              type="button"
              role="tab"
              :aria-selected="activeTab === tab.key"
              :data-testid="`raccoon-runs-tab-${tab.key}`"
              class="rounded-lg px-3 py-1.5 text-xs font-medium transition-colors"
              :class="
                activeTab === tab.key
                  ? 'bg-primary-500 text-white'
                  : 'bg-gray-100 text-gray-600 hover:bg-gray-200 dark:bg-dark-700 dark:text-gray-300 dark:hover:bg-dark-600'
              "
              @click="selectTab(tab.key)"
            >
              {{ tab.label }}
            </button>
          </div>
        </div>

        <div v-if="runsLoading && runs.length === 0" class="px-5 py-10 text-center text-sm text-gray-500">
          {{ t('common.loading') }}
        </div>
        <div v-else-if="visibleRuns.length === 0" class="px-5 py-10 text-center text-sm text-gray-500" data-testid="raccoon-runs-empty">
          {{ emptyRunsLabel }}
        </div>
        <div v-else class="space-y-3 p-4" data-testid="raccoon-runs-list">
          <article
            v-for="run in visibleRuns"
            :key="run.id"
            class="rounded-xl border border-gray-200 dark:border-dark-700"
            :data-testid="`raccoon-run-${run.id}`"
          >
            <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
              <div class="flex flex-wrap items-center gap-2">
                <span class="font-mono text-xs text-gray-500 dark:text-gray-400">#{{ run.id }}</span>
                <span class="badge text-xs" :class="runStatusClass(run)">
                  {{ runStatusLabel(run) }}
                </span>
                <span class="rounded bg-gray-100 px-2 py-0.5 text-xs text-gray-600 dark:bg-dark-700 dark:text-gray-300">
                  {{ run.trigger === 'scheduled' ? t('admin.raccoonTasks.runTriggerScheduled') : t('admin.raccoonTasks.runTriggerManual') }}
                </span>
                <span class="text-xs text-gray-500 dark:text-gray-400" :data-testid="`raccoon-run-counts-${run.id}`">
                  {{ t('admin.raccoonTasks.runCounts', { succeeded: run.succeeded, skipped: run.skipped, failed: run.failed }) }}
                </span>
              </div>
              <div class="flex flex-wrap items-center gap-3 text-xs text-gray-500 dark:text-gray-400">
                <span>{{ t('admin.raccoonTasks.runStartedAt') }}：{{ formatDateTime(run.started_at) }}</span>
                <span v-if="run.finished_at">{{ t('admin.raccoonTasks.runFinishedAt') }}：{{ formatDateTime(run.finished_at) }}</span>
                <button
                  type="button"
                  class="text-primary-600 hover:underline dark:text-primary-400"
                  :data-testid="`raccoon-run-toggle-${run.id}`"
                  @click="toggleExpanded(run.id)"
                >
                  {{ expandedRuns.has(run.id) ? t('admin.raccoonTasks.runItemsCollapse') : t('admin.raccoonTasks.runItemsExpand') }}
                </button>
              </div>
            </div>
            <div class="px-4 pb-3">
              <div class="h-1.5 w-full overflow-hidden rounded-full bg-gray-100 dark:bg-dark-700">
                <div
                  class="h-full rounded-full transition-all"
                  :class="run.status === 'failed' ? 'bg-red-500' : 'bg-primary-500'"
                  :style="{ width: runProgressPercent(run) + '%' }"
                />
              </div>
              <div class="mt-1 flex items-center justify-between text-[11px] text-gray-500 dark:text-gray-400">
                <span>{{ t('admin.raccoonTasks.runProgress', { done: runDoneCount(run), total: run.total }) }}</span>
                <span v-if="run.error_message" class="text-red-600 dark:text-red-400">{{ run.error_message }}</span>
              </div>
            </div>
            <div v-if="expandedRuns.has(run.id)" class="border-t border-gray-100 dark:border-dark-700">
              <div class="overflow-x-auto">
                <table class="w-full text-left text-xs">
                  <thead class="bg-gray-50/80 text-gray-500 dark:bg-dark-800/80 dark:text-gray-400">
                    <tr>
                      <th class="px-4 py-2 font-medium">{{ t('admin.raccoonTasks.itemAccount') }}</th>
                      <th class="px-4 py-2 font-medium">{{ t('admin.raccoonTasks.itemStatus') }}</th>
                      <th class="px-4 py-2 font-medium">{{ t('admin.raccoonTasks.itemMessage') }}</th>
                      <th class="px-4 py-2 font-medium">{{ t('admin.raccoonTasks.itemReceipt') }}</th>
                    </tr>
                  </thead>
                  <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                    <tr v-for="item in run.items" :key="`${run.id}-${item.id}`" :data-testid="`raccoon-run-${run.id}-item-${item.account_id}`">
                      <td class="px-4 py-2 text-gray-900 dark:text-white">{{ item.account_name }}</td>
                      <td class="px-4 py-2">
                        <span :class="itemStatusClass(item.status)" class="badge text-[11px]">{{ itemStatusLabel(item.status) }}</span>
                      </td>
                      <td class="px-4 py-2 text-gray-600 dark:text-gray-300">{{ item.message || '-' }}</td>
                      <td class="px-4 py-2 font-mono text-gray-500 dark:text-gray-400">{{ item.receipt_id || '-' }}</td>
                    </tr>
                    <tr v-if="run.items.length === 0">
                      <td colspan="4" class="px-4 py-3 text-center text-gray-500">{{ t('admin.raccoonTasks.runsEmptyAll') }}</td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>
          </article>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import type {
  RaccoonTaskAccountStatus,
  RaccoonTaskOverview,
  RaccoonTaskRun,
  RaccoonTaskRunFilter,
  RaccoonTaskRunItem,
  RaccoonTaskSchedule
} from '@/api/admin/raccoonTasks'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'
import { formatDateTime } from '@/utils/format'
import AppLayout from '@/components/layout/AppLayout.vue'
import Toggle from '@/components/common/Toggle.vue'
import Icon from '@/components/icons/Icon.vue'

const { t } = useI18n()
const appStore = useAppStore()

const overview = ref<RaccoonTaskOverview | null>(null)
const runs = ref<RaccoonTaskRun[]>([])
const loading = ref(false)
const runsLoading = ref(false)
const starting = ref(false)
const running = ref(false)
let pollTimer: ReturnType<typeof setInterval> | null = null

const activeTab = ref<RaccoonTaskRunFilter>('all')
const scheduleForm = reactive<RaccoonTaskSchedule>({ enabled: false, time: '09:00' })
const savingSchedule = ref(false)
const scheduleError = ref('')
const expandedRuns = reactive(new Set<number>())

const runTabs = computed(() => [
  { key: 'active' as const, label: t('admin.raccoonTasks.tabActiveCount', { count: runs.value.filter(r => r.status === 'running').length }) },
  { key: 'completed' as const, label: t('admin.raccoonTasks.tabCompletedCount', { count: runs.value.filter(r => r.status !== 'running').length }) },
  { key: 'all' as const, label: t('admin.raccoonTasks.tabAllCount', { count: runs.value.length }) }
])

const visibleRuns = computed(() => {
  const filter = activeTab.value
  if (filter === 'active') return runs.value.filter(r => r.status === 'running')
  if (filter === 'completed') return runs.value.filter(r => r.status !== 'running')
  return runs.value
})

const emptyRunsLabel = computed(() => {
  switch (activeTab.value) {
    case 'active':
      return t('admin.raccoonTasks.runsEmptyActive')
    case 'completed':
      return t('admin.raccoonTasks.runsEmptyCompleted')
    default:
      return t('admin.raccoonTasks.runsEmptyAll')
  }
})

function selectTab(tab: RaccoonTaskRunFilter) {
  activeTab.value = tab
  void loadRuns()
}

function runDoneCount(run: RaccoonTaskRun): number {
  return run.items.filter(i => i.status === 'success' || i.status === 'skipped' || i.status === 'failed').length
}

function runProgressPercent(run: RaccoonTaskRun): number {
  if (run.total <= 0) return run.status === 'running' ? 0 : 100
  return Math.min(100, Math.round((runDoneCount(run) / run.total) * 100))
}

function runStatusLabel(run: RaccoonTaskRun): string {
  switch (run.status) {
    case 'running':
      return t('admin.raccoonTasks.runStatusRunning')
    case 'failed':
      return t('admin.raccoonTasks.runStatusFailed')
    default:
      return t('admin.raccoonTasks.runStatusCompleted')
  }
}

function runStatusClass(run: RaccoonTaskRun): string {
  switch (run.status) {
    case 'running':
      return 'badge-info'
    case 'failed':
      return 'badge-danger'
    default:
      return 'badge-success'
  }
}

function itemStatusLabel(status: RaccoonTaskRunItem['status']): string {
  switch (status) {
    case 'pending':
      return t('admin.raccoonTasks.itemPending')
    case 'running':
      return t('admin.raccoonTasks.itemRunning')
    case 'success':
      return t('admin.raccoonTasks.itemSuccess')
    case 'skipped':
      return t('admin.raccoonTasks.itemSkipped')
    default:
      return t('admin.raccoonTasks.itemFailed')
  }
}

function itemStatusClass(status: RaccoonTaskRunItem['status']): string {
  switch (status) {
    case 'success':
      return 'badge-success'
    case 'skipped':
      return 'badge-warning'
    case 'failed':
      return 'badge-danger'
    case 'running':
      return 'badge-info'
    default:
      return 'inline-block rounded bg-gray-100 px-1.5 py-0.5 text-gray-600 dark:bg-dark-700 dark:text-gray-300'
  }
}

function accountStatusLabel(account: RaccoonTaskAccountStatus): string {
  if (account.checked_in) return t('admin.raccoonTasks.checkedIn')
  if (account.status === 'failed') return t('admin.raccoonTasks.checkinFailed')
  return t('admin.raccoonTasks.unchecked')
}

function accountStatusClass(account: RaccoonTaskAccountStatus): string {
  if (account.checked_in) return 'badge-success'
  if (account.status === 'failed') return 'badge-danger'
  return 'badge-warning'
}

function toggleExpanded(runID: number) {
  if (expandedRuns.has(runID)) expandedRuns.delete(runID)
  else expandedRuns.add(runID)
}

async function loadOverview() {
  const data = await adminAPI.raccoonTasks.getOverview()
  overview.value = data
  if (data.schedule) {
    scheduleForm.enabled = data.schedule.enabled
    scheduleForm.time = data.schedule.time || '09:00'
  }
  running.value = Boolean(data.active_run) || runs.value.some(r => r.status === 'running')
}

async function loadRuns() {
  runsLoading.value = true
  try {
    // Fetch all runs so tab counts stay accurate regardless of the active tab.
    const list = await adminAPI.raccoonTasks.listRuns('all', 20)
    runs.value = list
    running.value = list.some(r => r.status === 'running')
    if (running.value && overview.value) overview.value.active_run = list.find(r => r.status === 'running') ?? null
  } finally {
    runsLoading.value = false
  }
}

async function loadAll() {
  loading.value = true
  try {
    await Promise.all([loadOverview(), loadRuns()])
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('admin.raccoonTasks.loadFailed')))
  } finally {
    loading.value = false
    syncPolling()
  }
}

function syncPolling() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  if (running.value) {
    pollTimer = setInterval(() => {
      void refreshWhileRunning()
    }, 2000)
  }
}

async function refreshWhileRunning() {
  try {
    await Promise.all([loadOverview(), loadRuns()])
  } catch {
    // ignore transient polling errors
  }
  if (!running.value) {
    syncPolling()
    void loadAll()
  }
}

async function handleRunNow() {
  if (starting.value || running.value) return
  starting.value = true
  try {
    const result = await adminAPI.raccoonTasks.startRun()
    const run = result?.run
    if (run) {
      appStore.showSuccess(
        t('admin.raccoonTasks.runStartedCount', {
          pending: run.total - run.skipped,
          skipped: run.skipped
        })
      )
      expandedRuns.add(run.id)
      activeTab.value = 'active'
    } else {
      appStore.showSuccess(t('admin.raccoonTasks.runStarted'))
    }
    await loadAll()
  } catch (error) {
    const code = (error as { reason?: string; code?: string | number } | null)?.reason ??
      (error as { code?: string | number } | null)?.code
    if (code === 'RACCOON_TASK_RUN_IN_PROGRESS' || (error as { status?: number } | null)?.status === 409) {
      appStore.showWarning(t('admin.raccoonTasks.runConflict'))
      await loadAll()
    } else if (code === 'RACCOON_TASK_NO_ACCOUNTS') {
      appStore.showWarning(t('admin.raccoonTasks.runNoAccounts'))
    } else {
      appStore.showError(extractApiErrorMessage(error, t('admin.raccoonTasks.runFailed')))
    }
  } finally {
    starting.value = false
  }
}

function validTime(value: string): boolean {
  return /^([01]\d|2[0-3]):[0-5]\d$/.test(value)
}

async function handleSaveSchedule() {
  if (!validTime(scheduleForm.time)) {
    scheduleError.value = t('admin.raccoonTasks.scheduleInvalidTime')
    return
  }
  scheduleError.value = ''
  savingSchedule.value = true
  try {
    const saved = await adminAPI.raccoonTasks.updateSchedule({
      enabled: scheduleForm.enabled,
      time: scheduleForm.time
    })
    scheduleForm.enabled = saved.enabled
    scheduleForm.time = saved.time
    if (overview.value) overview.value.schedule = saved
    appStore.showSuccess(t('admin.raccoonTasks.scheduleSaved'))
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('admin.raccoonTasks.saveFailed')))
  } finally {
    savingSchedule.value = false
  }
}

onMounted(() => {
  void loadAll()
})

onUnmounted(() => {
  if (pollTimer) clearInterval(pollTimer)
})
</script>
