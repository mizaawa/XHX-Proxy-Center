import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'

import RaccoonTasksView from '../RaccoonTasksView.vue'
import AccountsView from '../AccountsView.vue'

const {
  getOverview,
  startRun,
  getSchedule,
  updateSchedule,
  listRuns,
  showError,
  showSuccess,
  showWarning,
  listAccounts,
  listWithEtag,
  getById,
  getBatchTodayStats,
  getBatchUsage,
  getUpstreamBillingProbeSettings,
  getAllProxies,
  getAllGroups
} = vi.hoisted(() => ({
  getOverview: vi.fn(),
  startRun: vi.fn(),
  getSchedule: vi.fn(),
  updateSchedule: vi.fn(),
  listRuns: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
  showWarning: vi.fn(),
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getById: vi.fn(),
  getBatchTodayStats: vi.fn(),
  getBatchUsage: vi.fn(),
  getUpstreamBillingProbeSettings: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    raccoonTasks: {
      getOverview,
      startRun,
      getSchedule,
      updateSchedule,
      listRuns
    },
    accounts: {
      list: listAccounts,
      listWithEtag,
      getById,
      getBatchTodayStats,
      getBatchUsage,
      getUpstreamBillingProbeSettings,
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      toggleSchedulable: vi.fn(),
      refreshCredentials: vi.fn(),
      previewUpstreamGroup: vi.fn(),
      update: vi.fn()
    },
    proxies: { getAllWithCount: getAllProxies },
    groups: { getAll: getAllGroups }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError, showSuccess, showWarning, showInfo: vi.fn() })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ token: 'test-token', isSimpleMode: false })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) => {
        if (!params) return key
        return `${key}:${JSON.stringify(params)}`
      }
    })
  }
})

const IconStub = defineComponent({ template: '<span data-test="icon" />' })
const ToggleStub = defineComponent({
  props: { modelValue: Boolean },
  emits: ['update:modelValue'],
  template: '<button type="button" data-test="toggle" @click="$emit(\'update:modelValue\', !modelValue)">{{ modelValue }}</button>'
})

const overviewFixture = {
  date: '2026-12-20',
  schedule: { enabled: true, time: '08:30' },
  accounts: [
    { account_id: 1, account_name: '小浣熊一号', checked_in: true, status: 'success', receipt_id: '777', message: '签到成功', checked_at: '2026-12-20T01:00:00Z' },
    { account_id: 2, account_name: '小浣熊二号', checked_in: false, status: 'unchecked' }
  ],
  summary: { total: 2, checked_in: 1, unchecked: 1 },
  active_run: null
}

const runsFixture = [
  {
    id: 11,
    trigger: 'manual',
    checkin_date: '2026-12-20',
    status: 'running',
    total: 2,
    succeeded: 0,
    skipped: 1,
    failed: 0,
    started_at: '2026-12-20T01:00:00Z',
    items: [
      { id: 101, run_id: 11, account_id: 1, account_name: '小浣熊一号', status: 'skipped', message: '今日已签到，自动跳过' },
      { id: 102, run_id: 11, account_id: 2, account_name: '小浣熊二号', status: 'running', message: '' }
    ]
  },
  {
    id: 10,
    trigger: 'scheduled',
    checkin_date: '2026-12-19',
    status: 'completed',
    total: 2,
    succeeded: 2,
    skipped: 0,
    failed: 0,
    started_at: '2026-12-19T01:00:00Z',
    finished_at: '2026-12-19T01:01:00Z',
    items: []
  }
]

function mountTasksView() {
  return mount(RaccoonTasksView, {
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        Icon: IconStub,
        Toggle: ToggleStub
      }
    }
  })
}

describe('admin RaccoonTasksView', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    getOverview.mockReset().mockResolvedValue(JSON.parse(JSON.stringify(overviewFixture)))
    listRuns.mockReset().mockResolvedValue(JSON.parse(JSON.stringify(runsFixture)))
    startRun.mockReset()
    updateSchedule.mockReset()
    showError.mockReset()
    showSuccess.mockReset()
    showWarning.mockReset()
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('renders summary, accounts with badges and separated tabs for running/completed/all', async () => {
    const wrapper = mountTasksView()
    await flushPromises()

    expect(getOverview).toHaveBeenCalledTimes(1)
    expect(listRuns).toHaveBeenCalledWith('all', 20)
    expect(wrapper.get('[data-testid="raccoon-tasks-date"]').text()).toContain('2026-12-20')
    expect(wrapper.get('[data-testid="raccoon-tasks-total"]').text()).toBe('2')
    expect(wrapper.get('[data-testid="raccoon-tasks-checked"]').text()).toBe('1')
    expect(wrapper.get('[data-testid="raccoon-tasks-unchecked"]').text()).toBe('1')
    expect(wrapper.get('[data-testid="raccoon-account-status-1"]').text()).toContain('admin.raccoonTasks.checkedIn')
    expect(wrapper.get('[data-testid="raccoon-account-status-2"]').text()).toContain('admin.raccoonTasks.unchecked')
    // Schedule form is loaded from overview.
    expect((wrapper.get('[data-testid="raccoon-schedule-time"]').element as HTMLInputElement).value).toBe('08:30')

    // "全部" tab shows both runs.
    expect(wrapper.find('[data-testid="raccoon-run-11"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="raccoon-run-10"]').exists()).toBe(true)

    // "正在完成" tab only shows the running run.
    await wrapper.get('[data-testid="raccoon-runs-tab-active"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="raccoon-run-11"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="raccoon-run-10"]').exists()).toBe(false)

    // "已完成" tab only shows the completed run.
    await wrapper.get('[data-testid="raccoon-runs-tab-completed"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="raccoon-run-11"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="raccoon-run-10"]').exists()).toBe(true)

    // Expand account details.
    await wrapper.get('[data-testid="raccoon-runs-tab-all"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="raccoon-run-toggle-11"]').trigger('click')
    expect(wrapper.get('[data-testid="raccoon-run-11-item-1"]').text()).toContain('admin.raccoonTasks.itemSkipped')
    expect(wrapper.get('[data-testid="raccoon-run-11-item-2"]').text()).toContain('admin.raccoonTasks.itemRunning')

    // The running banner is visible while a run is active.
    expect(wrapper.find('[data-testid="raccoon-tasks-running-banner"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('starts a manual run without waiting and polls until completion', async () => {
    // Start from an idle state (no running run in the initial list).
    getOverview.mockResolvedValue({ ...overviewFixture, active_run: null })
    listRuns.mockResolvedValue([runsFixture[1]])
    const startedRun = {
      id: 12,
      trigger: 'manual',
      checkin_date: '2026-12-20',
      status: 'running',
      total: 2,
      succeeded: 0,
      skipped: 1,
      failed: 0,
      started_at: '2026-12-20T01:01:00Z',
      items: []
    }
    startRun.mockResolvedValue({ run: startedRun })

    const wrapper = mountTasksView()
    await flushPromises()

    // Clear the initial auto-loaded runs so the running tab shows the new run after start.
    listRuns.mockResolvedValueOnce([startedRun, ...runsFixture])

    await wrapper.get('[data-testid="raccoon-tasks-run-now"]').trigger('click')
    await flushPromises()
    expect(startRun).toHaveBeenCalledTimes(1)
    expect(showSuccess).toHaveBeenCalled()
    expect(wrapper.get('[data-testid="raccoon-tasks-running-banner"]').exists()).toBe(true)

    // Poll: next refresh reports completion.
    const completedRun = { ...startedRun, status: 'completed', finished_at: '2026-12-20T01:02:00Z', succeeded: 1, items: runsFixture[0].items.map(i => ({ ...i, status: i.status === 'running' ? 'success' : i.status })) }
    getOverview.mockResolvedValue({ ...overviewFixture, active_run: null, summary: { total: 2, checked_in: 2, unchecked: 0 }, accounts: overviewFixture.accounts.map(a => a.account_id === 2 ? { ...a, checked_in: true, status: 'success' } : a) })
    listRuns.mockResolvedValue([completedRun, runsFixture[1]])
    await vi.advanceTimersByTimeAsync(2100)
    await flushPromises()

    expect(wrapper.find('[data-testid="raccoon-tasks-running-banner"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="raccoon-tasks-checked"]').text()).toBe('2')
    wrapper.unmount()
  })

  it('handles run conflict and no-account errors with localized warnings', async () => {
    getOverview.mockResolvedValue({ ...overviewFixture, active_run: null })
    listRuns.mockResolvedValue([runsFixture[1]])
    startRun.mockRejectedValueOnce({ status: 409, reason: 'RACCOON_TASK_RUN_IN_PROGRESS', message: 'busy' })
    const wrapper = mountTasksView()
    await flushPromises()
    await wrapper.get('[data-testid="raccoon-tasks-run-now"]').trigger('click')
    await flushPromises()
    expect(showWarning).toHaveBeenCalledWith('admin.raccoonTasks.runConflict')

    startRun.mockRejectedValueOnce({ status: 400, reason: 'RACCOON_TASK_NO_ACCOUNTS', message: 'none' })
    await wrapper.get('[data-testid="raccoon-tasks-run-now"]').trigger('click')
    await flushPromises()
    expect(showWarning).toHaveBeenCalledWith('admin.raccoonTasks.runNoAccounts')
    wrapper.unmount()
  })

  it('validates and saves the Beijing-time schedule', async () => {
    updateSchedule.mockResolvedValue({ enabled: false, time: '07:05' })
    const wrapper = mountTasksView()
    await flushPromises()

    const timeInput = wrapper.get('[data-testid="raccoon-schedule-time"]')
    await timeInput.setValue('25:99')
    await wrapper.get('[data-testid="raccoon-schedule-save"]').trigger('click')
    await flushPromises()
    expect(updateSchedule).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="raccoon-schedule-error"]').text()).toContain('admin.raccoonTasks.scheduleInvalidTime')

    await timeInput.setValue('07:05')
    await wrapper.get('[data-testid="raccoon-schedule-save"]').trigger('click')
    await flushPromises()
    expect(updateSchedule).toHaveBeenCalledWith({ enabled: true, time: '07:05' })
    expect(showSuccess).toHaveBeenCalledWith('admin.raccoonTasks.scheduleSaved')
    wrapper.unmount()
  })

  it('disables run button when there are no accounts', async () => {
    getOverview.mockResolvedValue({ ...overviewFixture, accounts: [], summary: { total: 0, checked_in: 0, unchecked: 0 } })
    listRuns.mockResolvedValue([])
    const wrapper = mountTasksView()
    await flushPromises()
    expect(wrapper.get('[data-testid="raccoon-tasks-accounts-empty"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="raccoon-tasks-run-now"]').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })
})

const DataTableStub = defineComponent({
  props: { data: { type: Array, default: () => [] }, loading: Boolean },
  template: `
    <div>
      <template v-if="!loading"><div v-for="row in data" :key="row.id" :data-account-name="row.name">
        <slot name="cell-platform_type" :row="row" />
      </div></template>
    </div>
  `
})

function mountAccountsView() {
  return mount(AccountsView, {
    attachTo: document.body,
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: { template: '<div><slot name="table" /></div>' },
        DataTable: DataTableStub,
        AccountTableActions: true,
        AccountTableFilters: true,
        AccountBulkActionsBar: true,
        Pagination: true,
        ConfirmDialog: true,
        AccountActionMenu: true,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: true,
        AccountStatsModal: true,
        ScheduledTestsPanel: true,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: true,
        EditAccountModal: true,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: true,
        AccountTodayStatsCell: true,
        AccountGroupsCell: true,
        AccountUsageCell: true,
        UpstreamBillingRateCell: true,
        HelpTooltip: true,
        Icon: true,
        Teleport: true
      }
    }
  })
}

describe('admin AccountsView raccoon check-in badge', () => {
  beforeEach(() => {
    localStorage.clear()
    listAccounts.mockReset().mockResolvedValue({
      items: [
        { id: 1, name: '小浣熊一号', platform: 'raccoon', type: 'oauth', status: 'active', schedulable: true, concurrency: 2, priority: 1, extra: {}, credentials: {}, raccoon_checkin: { date: '2026-12-20', checked_in: true, status: 'success', receipt_id: '777' } },
        { id: 2, name: '小浣熊二号', platform: 'raccoon', type: 'oauth', status: 'active', schedulable: true, concurrency: 2, priority: 1, extra: {}, credentials: {}, raccoon_checkin: { date: '2026-12-20', checked_in: false, status: 'unchecked' } }
      ],
      total: 2,
      page: 1,
      page_size: 20,
      pages: 1
    })
    listWithEtag.mockReset().mockResolvedValue({ notModified: true, etag: 'etag', data: null })
    getBatchTodayStats.mockReset().mockResolvedValue({ stats: {} })
    getBatchUsage.mockReset().mockResolvedValue({ usage: {}, errors: {} })
    getUpstreamBillingProbeSettings.mockReset().mockResolvedValue({ enabled: false })
    getAllProxies.mockReset().mockResolvedValue([])
    getAllGroups.mockReset().mockResolvedValue([])
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('shows 已签到 and 未签到 labels on raccoon accounts', async () => {
    const wrapper = mountAccountsView()
    await flushPromises()
    expect(wrapper.get('[data-testid="raccoon-checkin-badge-1"]').text()).toContain('admin.accounts.raccoonCheckin.checkedIn')
    expect(wrapper.get('[data-testid="raccoon-checkin-badge-2"]').text()).toContain('admin.accounts.raccoonCheckin.unchecked')
    wrapper.unmount()
  })
})
