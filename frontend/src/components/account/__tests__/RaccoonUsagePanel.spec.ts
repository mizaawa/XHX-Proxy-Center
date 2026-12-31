import { readFileSync } from 'node:fs'
import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import RaccoonUsagePanel from '../RaccoonUsagePanel.vue'
import type { AccountUsageInfo } from '@/types'
vi.mock('vue-i18n', async () => ({ ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'), useI18n: () => ({ t: (key: string) => key, locale: { value: 'en-US' } }) }))
const usage = (points: Record<string, unknown>) => ({ source: 'active', updated_at: null, raccoon_points: points }) as unknown as AccountUsageInfo

describe('Raccoon native balance', () => {
 it('shows real zero and omits absent buckets and inferred percentage', () => {
  const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: 0, daily_points: 0 }), loading: false, error: null } })
  expect(w.get('[data-testid="available-points"]').text()).toBe('0')
  expect(w.get('[data-testid="balance-raccoonDaily"]').text()).toContain('0')
  expect(w.text()).not.toContain('raccoonMonthly')
  expect(w.text()).not.toContain('%')
  expect(w.text()).not.toContain('$')
 })
 it('retains a marked cached balance on failure and never shows upstream error text', () => {
  const value = { ...usage({ available_points: 6540 }), raccoon_stale: true, error: 'private-server-message' }
  const w = mount(RaccoonUsagePanel, { props: { usage: value, loading: false, error: null } })
  expect(w.text()).toContain('raccoonUnavailable')
  expect(w.get('[data-testid="available-points"]').text()).toBe('6,540')
  expect(w.get('[aria-label*="raccoonCachedSnapshot"]').exists()).toBe(true)
  expect(w.text()).not.toContain('private-server-message')
 })
 it('shows freeze/reservation flags and emits a readonly refresh', async () => {
  const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: 12, topup_frozen: true, enterprise_reserved: true }), loading: false, error: null } })
  expect(w.get('[aria-label*="raccoonFrozen"]').attributes('title')).toContain('raccoonFrozen')
  expect(w.get('[aria-label*="raccoonReserved"]').attributes('title')).toContain('raccoonReserved')
  await w.get('button').trigger('click'); expect(w.emitted('refresh')).toHaveLength(1)
  await w.setProps({ loading: true }); expect(w.get('button').attributes('disabled')).toBeDefined()
 })
 it('distinguishes an unknown balance from zero', () => {
  const w = mount(RaccoonUsagePanel, { props: { usage: null, loading: false, error: null } })
  expect(w.text()).toContain('raccoonUnknown'); expect(w.get('[data-testid="available-points"]').text()).toBe('—')
 })
})

const liveResult = process.env.RACCOON_USAGE_RESULT_FILE
it.skipIf(!liveResult)('renders the sanitized real-service usage response', () => {
  const result = JSON.parse(readFileSync(liveResult!, 'utf8')) as AccountUsageInfo
  expect(result.error).toBeUndefined()
  expect(result.raccoon_points).toBeDefined()
  const w = mount(RaccoonUsagePanel, { props: { usage: result, loading: false, error: null } })
  expect(w.get('[data-testid="available-points"]').text()).toBe(new Intl.NumberFormat('en-US').format(result.raccoon_points!.available_points))
  const points = result.raccoon_points!
  expect(points.usage_complete).toBe(true)
  expect(points.used_points).toBeDefined()
  const total = points.used_points! + points.available_points
  const percentage = total > 0 ? points.used_points! / total * 100 : 0
  expect(Number(w.get('[role="progressbar"]').attributes('aria-valuenow'))).toBeCloseTo(percentage, 8)
  expect(w.get('[data-testid="used-percent"]').text()).toBe(new Intl.NumberFormat('en-US', { maximumFractionDigits: 1 }).format(percentage) + '%')
  expect(w.text()).not.toContain('NaN')
})

 it.each([[60, 6540, '0.9%'], [0, 0, '0%'], [100, 0, '100%'], [50, 50, '50%']])('computes bill usage %s and remaining %s as %s', (used, remaining, expected) => {
  const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: remaining, used_points: used, usage_complete: true }), loading: false, error: null } })
  expect(w.get('[data-testid="used-percent"]').text()).toBe(expected)
  expect(Number(w.get('[role="progressbar"]').attributes('aria-valuenow'))).toBeGreaterThanOrEqual(0)
  expect(w.text()).not.toContain('NaN')
 })
 it('never displays a partial bill scan as complete usage', () => {
  const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: 6540, used_points: 20, usage_complete: false }), loading: false, error: null } })
  expect(w.find('[role="progressbar"]').exists()).toBe(false)
  expect(w.text()).toContain('raccoonHistoryIncomplete')
 })

 it.each([[NaN, 2], [-1, 2], [Infinity, 2], [0.5, 1.5], [1, Number.MAX_SAFE_INTEGER]])('hides invalid usage %s and remaining %s', (used, remaining) => {
  const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: remaining, used_points: used, usage_complete: true }), loading: false, error: null } })
  expect(w.find('[role="progressbar"]').exists()).toBe(false)
 })


it('compact transaction: one bar and four account metrics', () => {
 const value = { ...usage({ available_points: 6540, used_points: 60, usage_complete: true, daily_points: 540, reward_points: 6000 }), raccoon_token_usage: { output_tokens: 1234567, cache_creation_tokens: 40000, cache_read_tokens: 160000, source: 'local_usage_logs', updated_at: '2026-12-10T00:00:00Z' } } as AccountUsageInfo
 const w = mount(RaccoonUsagePanel, { props: { usage: value, loading: false, error: null } })
 const metric = (id: string) => w.find(`[data-testid="${id}"]`).exists() ? w.get(`[data-testid="${id}"]`).text() : null
 expect(w.findAll('[role="progressbar"]')).toHaveLength(1)
 expect(metric('used-percent')).toBe('0.9%')
 expect(metric('used-points')).toBe('60')
 expect(metric('available-points')).toBe('6,540')
 expect(metric('output-tokens')).toBe('1.23M')
 expect(metric('cache-tokens')).toBe('200K')
 expect(w.text()).not.toContain('raccoonDaily')
 expect(w.text()).not.toContain('raccoonFormula')
 expect(w.get('[data-testid="raccoon-metrics"]').classes()).toContain('grid-cols-2')
})


it('distinguishes missing token statistics from a real zero', async () => {
 const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: 12 }), loading: false, error: null } })
 expect(w.get('[data-testid="output-tokens"]').text()).toBe('—')
 expect(w.get('[data-testid="cache-tokens"]').text()).toBe('—')
 await w.setProps({ usage: { ...usage({ available_points: 12 }), raccoon_token_usage: { output_tokens: 0, cache_creation_tokens: 0, cache_read_tokens: 0, source: 'local_usage_logs', updated_at: '2026-12-10T00:00:00Z' } } })
 expect(w.get('[data-testid="output-tokens"]').text()).toBe('0')
 expect(w.get('[data-testid="cache-tokens"]').text()).toBe('0')
})

it('keeps local token totals visible when upstream points are unavailable', () => {
 const w = mount(RaccoonUsagePanel, { props: { usage: { ...usage({}), raccoon_points: undefined, error: 'private', error_code: 'rate_limited', raccoon_token_usage: { output_tokens: 1234, cache_creation_tokens: 10, cache_read_tokens: 20, source: 'local_usage_logs', updated_at: '2026-12-10T00:00:00Z' } }, loading: false, error: null } })
 expect(w.get('[data-testid="output-tokens"]').text()).toBe('1.23K')
 expect(w.get('[data-testid="cache-tokens"]').text()).toBe('30')
 expect(w.get('[data-testid="available-points"]').text()).toBe('—')
 expect(w.text()).toContain('raccoonRateLimited')
 expect(w.text()).not.toContain('private')
 expect(w.find('[role="progressbar"]').exists()).toBe(false)
})

it.each([[-1, 20, 10], [NaN, 20, 10], [1, Number.MAX_SAFE_INTEGER, 1], [1, 1.5, 1]])('handles invalid token counts without NaN or overflow (%s, %s, %s)', (output, read, write) => {
 const w = mount(RaccoonUsagePanel, { props: { usage: { ...usage({ available_points: 12 }), raccoon_token_usage: { output_tokens: output, cache_read_tokens: read, cache_creation_tokens: write, source: 'local_usage_logs', updated_at: '2026-12-10T00:00:00Z' } }, loading: false, error: null } })
 expect(w.text()).not.toContain('NaN')
 expect(w.text()).not.toContain('Infinity')
 expect(w.text()).not.toContain('-1')
 if (output < 0 || Number.isNaN(output)) expect(w.get('[data-testid="output-tokens"]').text()).toBe('—')
 else expect(w.get('[data-testid="cache-tokens"]').text()).toBe('—')
})


it('preserves the last token counts on transport failure and marks them stale', async () => {
 const w = mount(RaccoonUsagePanel, { props: { usage: { ...usage({ available_points: 12 }), raccoon_token_usage: { output_tokens: 2000, cache_creation_tokens: 1, cache_read_tokens: 2, source: 'local_usage_logs', updated_at: '2026-12-10T00:00:00Z' } }, loading: false, error: null } })
 await w.setProps({ error: 'private network details' })
 expect(w.get('[data-testid="output-tokens"]').text()).toBe('2K')
 expect(w.get('[data-testid="cache-tokens"]').text()).toBe('3')
 expect(w.get('[aria-label*="raccoonCachedSnapshot"]').exists()).toBe(true)
 expect(w.text()).not.toContain('private network details')
})

it('keeps the full quota card after provider quarantine and explains the stale warning', () => {
 const snapshot = {
  ...usage({ available_points: 90, used_points: 10, usage_complete: true }),
  raccoon_stale: true, error_code: 'account_restricted', error: 'private upstream detail',
  raccoon_token_usage: { output_tokens: 812, cache_read_tokens: 1245, cache_creation_tokens: 0, source: 'local_usage_logs' as const, updated_at: '2026-12-10T00:00:00Z' }
 }
 const w = mount(RaccoonUsagePanel, { props: { usage: snapshot, loading: false, error: null } })
 expect(w.findAll('[role="progressbar"]')).toHaveLength(1)
 expect(w.get('[data-testid="used-percent"]').text()).toBe('10%')
 expect(w.get('[data-testid="used-points"]').text()).toBe('10')
 expect(w.get('[data-testid="available-points"]').text()).toBe('90')
 expect(w.get('[data-testid="output-tokens"]').text()).toBe('812')
 expect(w.get('[data-testid="cache-tokens"]').text()).toBe('1.25K')
 expect(w.get('[aria-label*="raccoonCachedSnapshot"]').attributes('title')).toContain('raccoonRestricted')
 expect(w.html()).not.toContain('private upstream detail')
})

it('labels local points with their original observation time and clears the label on recovery', async () => {
  const updated_at = '2026-12-10T01:02:03Z'
  const snapshot = { ...usage({ available_points: 90, used_points: 10, usage_complete: true, daily_points: 0, reward_points: 90 }), updated_at }
  const w = mount(RaccoonUsagePanel, { props: { usage: { ...snapshot, raccoon_stale: true, raccoon_points_cached: true }, loading: false, error: null } })
  expect(w.get('[data-testid="cached-points"] time').attributes('datetime')).toBe(updated_at)
  expect(w.get('[data-testid="available-points"]').text()).toBe('90')
  expect(w.get('[data-testid="used-points"]').text()).toBe('10')
  expect(w.get('[role="progressbar"]').attributes('title')).toContain('raccoonDaily: 0')
  expect(w.get('[role="progressbar"]').attributes('title')).not.toContain('raccoonMonthly')
  await w.setProps({ usage: { ...snapshot, raccoon_stale: true } }) // Only local token stats are stale.
  expect(w.find('[data-testid="cached-points"]').exists()).toBe(false)
  await w.setProps({ error: 'network error' }) // Client still has the last successful response.
  expect(w.find('[data-testid="cached-points"]').exists()).toBe(true)
  await w.setProps({ usage: snapshot, error: null })
  expect(w.find('[data-testid="cached-points"]').exists()).toBe(false)
})

it.each([
 ['forbidden', 'raccoonForbidden'],
 ['upstream_error', 'raccoonUpstreamError'],
 ['network_error', 'raccoonNetworkError'],
 ['invalid_response', 'raccoonInvalidResponse'],
 ['configuration_error', 'raccoonConfigError'],
 ['account_unavailable', 'raccoonAccountUnavailable']
])('shows a specific message for %s without a false login hint', (code, key) => {
 const value = { ...usage({ available_points: 8980 }), error_code: code, error: 'private upstream detail' }
 const w = mount(RaccoonUsagePanel, { props: { usage: value, loading: false, error: null } })
 expect(w.text()).toContain(key)
 expect(w.text()).not.toContain('raccoonUnavailable')
 expect(w.get('[data-testid="available-points"]').text()).toBe('8,980')
 expect(w.find('[role="progressbar"]').exists()).toBe(false)
 expect(w.html()).not.toContain('private upstream detail')
})

it('keeps a live balance visible when bill history fails and labels the reason', () => {
 const value = { ...usage({ available_points: 8980, usage_complete: false, daily_points: 0, monthly_points: 0, reward_points: 8980, topup_points: 0, enterprise_topup_points: 0, total_chargeable_points: 8980 }), error_code: 'forbidden', error: 'private' }
 const w = mount(RaccoonUsagePanel, { props: { usage: value, loading: false, error: null } })
 expect(w.get('[data-testid="available-points"]').text()).toBe('8,980')
 expect(w.get('[data-testid="used-points"]').text()).toBe('—')
 expect(w.text()).toContain('raccoonForbidden')
 expect(w.find('[role="progressbar"]').exists()).toBe(false)
 const breakdown = w.get('[data-testid="raccoon-balance-breakdown"]')
 expect(breakdown.exists()).toBe(true)
 expect(w.get('[data-testid="balance-raccoonDaily"]').text()).toContain('0')
 expect(w.get('[data-testid="balance-raccoonReward"]').text()).toContain('8,980')
 expect(w.get('[data-testid="balance-raccoonChargeable"]').text()).toContain('8,980')
 expect(w.html()).not.toContain('private')
})

it('uses the neutral fallback for a client-side batch failure', () => {
 const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: 12 }), loading: false, error: 'Failed' } })
 expect(w.text()).toContain('raccoonUnavailable')
 expect(w.text()).not.toContain('raccoonLoginExpired')
 expect(w.get('[data-testid="available-points"]').text()).toBe('12')
})
