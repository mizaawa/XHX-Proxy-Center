import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AccountStatusIndicator from '../AccountStatusIndicator.vue'
import type { Account } from '@/types'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

vi.mock('@/utils/format', async () => {
  const actual = await vi.importActual<typeof import('@/utils/format')>('@/utils/format')
  return {
    ...actual,
    formatCountdown: () => '1h'
  }
})

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'account',
    platform: 'antigravity',
    type: 'oauth',
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: true,
    created_at: '2026-03-15T00:00:00Z',
    updated_at: '2026-03-15T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

describe('AccountStatusIndicator', () => {
  it('warns about missing group membership only when groups are required', async () => {
    const account = makeAccount({ platform: 'raccoon' })
    const wrapper = mount(AccountStatusIndicator, { props: { account, requireGroup: true } })
    expect(wrapper.text()).toBe('admin.accounts.status.ungrouped')
    await wrapper.setProps({ account: { ...account, group_ids: [2] } })
    expect(wrapper.text()).toBe('admin.accounts.status.active')
    await wrapper.setProps({ account: { ...account, group_ids: [], schedulable: false } })
    expect(wrapper.text()).toContain('admin.accounts.status.ungrouped')
    expect(wrapper.text()).toContain('admin.accounts.status.paused')
    await wrapper.setProps({ account, requireGroup: false })
    expect(wrapper.text()).toBe('admin.accounts.status.active')
  })

  it('does not diagnose an invalid login from a denial or a timeout', async () => {
    const account = makeAccount({
      platform: 'raccoon', status: 'error', credentials_status: { has_access_token: true },
      error_message: 'Raccoon upstream denied access (HTTP 403); scheduling disabled.'
    })
    const wrapper = mount(AccountStatusIndicator, { props: { account } })
    expect(wrapper.get('.badge').text()).toBe('admin.accounts.status.error')
    await wrapper.setProps({ account: { ...account, error_message: 'Raccoon credential refresh timed out after 401 ms' } })
    expect(wrapper.get('.badge').text()).toBe('admin.accounts.status.error')
    for (const error_message of ['raccoon session requires sign-in', 'Raccoon login expired', 'Authentication failed (401)', 'HTTP 401']) {
      await wrapper.setProps({ account: { ...account, error_message } })
      expect(wrapper.get('.badge').text()).toBe('admin.accounts.status.credentialsInvalid')
    }
    await wrapper.setProps({ account: makeAccount({ platform: 'raccoon', credentials_status: { has_refresh_token: true } }) })
    expect(wrapper.get('.badge').text()).toBe('admin.accounts.status.credentialsInvalid')
  })

  it('distinguishes a model mismatch from a model rate limit and expires the badge', async () => {
    const limit = { rate_limited_at: '2026-12-01T00:00:00Z', rate_limit_reset_at: '2026-12-01T00:30:00Z' }
    const account = makeAccount({
      platform: 'raccoon',
      extra: { model_rate_limits: {
        'sn-missing': { ...limit, reason: 'upstream_404_model_not_found' },
        'sn-throttled': limit
      } }
    })
    const wrapper = mount(AccountStatusIndicator, {
      props: { account, now: Date.parse(limit.rate_limited_at) }, global: { stubs: { Icon: true } }
    })
    expect(wrapper.text()).toContain('admin.accounts.status.active')
    expect(wrapper.text()).toContain('admin.accounts.status.modelMismatch')
    expect(wrapper.text()).toContain('sn-missing')
    expect(wrapper.text()).toContain('admin.accounts.status.modelRateLimitedUntil')
    await wrapper.setProps({ now: Date.parse(limit.rate_limit_reset_at) })
    expect(wrapper.text()).toBe('admin.accounts.status.active')
  })

  it('shows ordinary cooldown, pending validation and manual pause as distinct states', async () => {
    const account = makeAccount({ platform: 'raccoon', rate_limit_reset_at: '2099-01-01T00:00:00Z' })
    const wrapper = mount(AccountStatusIndicator, { props: { account } })
    expect(wrapper.text()).toContain('admin.accounts.status.cooldownUntil')
    expect(wrapper.text()).not.toContain('429')
    const pending = { ...account, credentials: { raccoon_validation_pending: true } }
    await wrapper.setProps({ account: pending })
    expect(wrapper.text()).toContain('admin.accounts.status.raccoonVerificationIn')
    expect(wrapper.text()).not.toContain('admin.accounts.status.rateLimitedUntil')
    await wrapper.setProps({ account: { ...pending, schedulable: false } })
    expect(wrapper.text()).toBe('admin.accounts.status.paused')
    await wrapper.setProps({ account: pending, now: Date.parse('2099-01-01T00:00:00Z') })
    expect(wrapper.text()).toBe('admin.accounts.status.raccoonVerifying')
    await wrapper.setProps({ account })
    expect(wrapper.text()).toBe('admin.accounts.status.active')
  })

  it('distinguishes a live Raccoon points hold from other temporary holds', async () => {
    const account = makeAccount({
      platform: 'raccoon', temp_unschedulable_until: '2099-01-01T00:00:00Z',
      temp_unschedulable_reason: 'raccoon_points_exhausted: 积分余额不足，暂时停止调度'
    })
    const wrapper = mount(AccountStatusIndicator, { props: { account }, global: { stubs: { Icon: true } } })
    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
    await wrapper.get('button').trigger('click')
    expect(wrapper.emitted('show-temp-unsched')).toHaveLength(1)
    await wrapper.setProps({ account: { ...account, temp_unschedulable_reason: 'unrelated' } })
    expect(wrapper.text()).toContain('admin.accounts.status.tempUnschedulable')
    await wrapper.setProps({ account: { ...account, temp_unschedulable_until: null } })
    expect(wrapper.text()).toContain('admin.accounts.status.active')
  })

  it('shows verified recovery rather than automatic scheduling on a Raccoon 429', async () => {
    const account = makeAccount({
      platform: 'raccoon', credentials: { raccoon_200109_pending: 'generation-1' },
      rate_limit_reset_at: '2099-01-01T00:00:00Z'
    })
    const wrapper = mount(AccountStatusIndicator, { props: { account }, global: { stubs: { Icon: true } } })
    expect(wrapper.text()).toContain('admin.accounts.status.raccoonVerificationIn')
    await wrapper.setProps({ account: { ...account, rate_limit_reset_at: '2000-01-01T00:00:00Z' } })
    expect(wrapper.text()).toContain('admin.accounts.status.raccoonVerifying')
    await wrapper.setProps({ account: { ...account, rate_limit_reset_at: null, credentials: {} } })
    expect(wrapper.text()).not.toContain('admin.accounts.status.raccoonVerifying')
  })

  it('Claude 5 系列模型限流时显示 Opus 和 Sonnet 的短别名', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          extra: {
            model_rate_limits: {
              'claude-opus-5': {
                rate_limited_at: '2026-07-28T00:00:00Z',
                rate_limit_reset_at: '2099-07-28T00:00:00Z'
              },
              'claude-sonnet-5': {
                rate_limited_at: '2026-07-28T00:00:00Z',
                rate_limit_reset_at: '2099-07-28T00:00:00Z'
              },
              'claude-sonnet-5-5': {
                rate_limited_at: '2026-09-28T00:00:00Z',
                rate_limit_reset_at: '2099-09-28T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('COpus5')
    expect(wrapper.text()).toContain('CSon5')
    expect(wrapper.text()).toContain('CSon55')
    expect(wrapper.text()).not.toContain('claude-sonnet-5')
  })

  it.each([
    ['claude-fable-5-2', 'CFable52'],
    ['claude-mythos-5-2', 'CMythos52']
  ])('shows a short rate-limit badge for %s', (model, alias) => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          platform: 'anthropic',
          extra: {
            model_rate_limits: {
              [model]: {
                rate_limited_at: '2026-11-10T00:00:00Z',
                rate_limit_reset_at: '2099-11-10T00:00:00Z'
              }
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(wrapper.text()).toContain(alias)
    expect(wrapper.text()).not.toContain(model)
  })

  it('Grok 账号额度限流时显示自动恢复时间而非临时不可调度', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 5,
          name: 'grok-free-1',
          platform: 'grok',
          rate_limited_at: '2026-07-11T12:00:00Z',
          rate_limit_reset_at: '2099-07-11T13:00:00Z',
          temp_unschedulable_until: '2099-07-11T12:30:00Z',
          temp_unschedulable_reason: 'legacy grok rate limited'
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.find('.badge-warning').text()).toBe('admin.accounts.status.rateLimited')
    expect(wrapper.text()).toContain('admin.accounts.status.rateLimitedAutoResume')
    expect(wrapper.text()).not.toContain('admin.accounts.status.tempUnschedulable')
  })

  it('模型限流 + overages 启用 + 无 AICredits key → 显示 ⚡ (credits_active)', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 1,
          name: 'ag-1',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('⚡')
    expect(wrapper.text()).toContain('CSon45')
  })

  it('模型限流 + overages 未启用 → 普通限流样式（无 ⚡）', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 2,
          name: 'ag-2',
          extra: {
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('CSon45')
    expect(wrapper.text()).not.toContain('⚡')
  })

  it('AICredits key 生效 → 显示积分已用尽 (credits_exhausted)', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 3,
          name: 'ag-3',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'AICredits': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
  })

  it('模型限流 + overages 启用 + AICredits key 生效 → 普通限流样式（积分耗尽，无 ⚡）', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 4,
          name: 'ag-4',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              },
              'AICredits': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    // 模型限流 + 积分耗尽 → 不应显示 ⚡
    expect(wrapper.text()).toContain('CSon45')
    expect(wrapper.text()).not.toContain('⚡')
    // AICredits 积分耗尽状态应显示
    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
  })
})
