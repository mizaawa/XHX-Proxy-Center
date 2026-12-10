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
  expect(w.text()).toContain('raccoonDaily')
  expect(w.text()).not.toContain('raccoonMonthly')
  expect(w.text()).not.toContain('%')
  expect(w.text()).not.toContain('$')
 })
 it('hides stale balances on failure and never shows upstream error text', () => {
  const value = { ...usage({ available_points: 6540 }), error: 'private-server-message' }
  const w = mount(RaccoonUsagePanel, { props: { usage: value, loading: false, error: null } })
  expect(w.text()).toContain('raccoonUnavailable')
  expect(w.text()).not.toContain('6,540')
  expect(w.text()).not.toContain('private-server-message')
 })
 it('shows freeze/reservation flags and emits a readonly refresh', async () => {
  const w = mount(RaccoonUsagePanel, { props: { usage: usage({ available_points: 12, topup_frozen: true, enterprise_reserved: true }), loading: false, error: null } })
  expect(w.text()).toContain('raccoonFrozen')
  expect(w.text()).toContain('raccoonReserved')
  await w.get('button').trigger('click'); expect(w.emitted('refresh')).toHaveLength(1)
  await w.setProps({ loading: true }); expect(w.get('button').attributes('disabled')).toBeDefined()
 })
 it('distinguishes an unknown balance from zero', () => {
  const w = mount(RaccoonUsagePanel, { props: { usage: null, loading: false, error: null } })
  expect(w.text()).toContain('raccoonUnknown'); expect(w.find('[data-testid="available-points"]').exists()).toBe(false)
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
