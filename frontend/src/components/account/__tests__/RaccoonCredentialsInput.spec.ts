import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { beforeEach, describe, expect, it, vi } from 'vitest'
const prepareMock = vi.hoisted(() => vi.fn())
vi.mock('@/api/admin/accounts', () => ({ prepareRaccoonCredentials: prepareMock }))
import RaccoonCredentialsInput from '../RaccoonCredentialsInput.vue'
describe('Raccoon native credentials input', () => {
  beforeEach(() => prepareMock.mockReset().mockResolvedValue({ access_token: 'synthetic-access', auth_mode: 'native_desktop' }))
  it('validates JSON via the selected proxy without storing it in browser storage', async () => {
    const storage = vi.spyOn(Storage.prototype, 'setItem')
    const wrapper = mount(RaccoonCredentialsInput, { props: { proxyId: 7 } })
    await wrapper.get('textarea').setValue('{"access_token":"synthetic-access","office_identity":"personal"}')
    const result = await wrapper.vm.prepare()
    expect(result?.auth_mode).toBe('native_desktop')
    expect(prepareMock).toHaveBeenCalledWith({ credentials: { access_token: 'synthetic-access', office_identity: 'personal' }, proxy_id: 7 })
    expect(storage).not.toHaveBeenCalled()
    wrapper.vm.clear()
    await nextTick()
    expect((wrapper.get('textarea').element as HTMLTextAreaElement).value).toBe('')
    storage.mockRestore()
  })
  it('submits explicit native callbacks, not invented PKCE or device parameters', async () => {
    const wrapper = mount(RaccoonCredentialsInput)
    const url = new URL(wrapper.get('a').attributes('href'))
    expect(url.origin).toBe('https://xiaohuanxiong.com')
    expect([...url.searchParams.keys()].sort()).toEqual(['appname', 'login_source'])
    await wrapper.get('input[value="callback"]').setValue()
    await wrapper.get('input[type="password"]').setValue('office-raccoon://auth/callback?code=synthetic')
    await wrapper.vm.prepare()
    expect(prepareMock).toHaveBeenCalledWith({ callback: 'office-raccoon://auth/callback?code=synthetic', proxy_id: undefined })
  })
  it('rejects bad input locally and preserves an empty optional edit', async () => {
    const wrapper = mount(RaccoonCredentialsInput, { props: { optional: true } })
    expect(await wrapper.vm.prepare()).toBeNull()
    for (const text of ['{', 'null', '[]']) {
      await wrapper.get('textarea').setValue(text)
      await expect(wrapper.vm.prepare()).rejects.toThrow()
    }
    expect(prepareMock).not.toHaveBeenCalled()
  })
})


describe('Raccoon delivery-file isolation', () => {
  const csv = '账号,密码,登录态JSON\r\n' +
    'account-a,never-send-a,"{\"\"access_token\"\":\"\"token-a\"\",\"\"office_identity\"\":\"\"personal\"\"}"\r\n' +
    'account-b,never-send-b,"{\"\"access_token\"\":\"\"token-b\"\",\"\"office_identity\"\":\"\"personal\"\"}"\r\n'
  async function upload(wrapper: ReturnType<typeof mount>, text: string) {
    const file = new File([text], 'delivery.csv.bak', { type: 'text/csv' })
    Object.defineProperty(file, 'text', { value: async () => text })
    const element = wrapper.get('input[type="file"]')
    Object.defineProperty(element.element, 'files', { configurable: true, value: [file] })
    await element.trigger('change')
    await flushPromises()
  }
  beforeEach(() => prepareMock.mockReset().mockResolvedValue({ access_token: 'prepared' }))
  it('requires an explicit row and sends only that credential', async () => {
    const wrapper = mount(RaccoonCredentialsInput)
    await upload(wrapper, csv)
    expect(wrapper.text()).toContain('共 2 条')
    expect(prepareMock).not.toHaveBeenCalled()
    await expect(wrapper.vm.prepare()).rejects.toThrow('请选择一条凭证'.replace('请选择', '请先选择'))
    await wrapper.get('[data-testid="raccoon-credential-record"]').setValue('1')
    await wrapper.vm.prepare()
    expect(prepareMock).toHaveBeenCalledTimes(1)
    expect(prepareMock).toHaveBeenCalledWith({ credentials: { access_token: 'token-b', office_identity: 'personal' }, proxy_id: undefined })
    expect(JSON.stringify(prepareMock.mock.calls)).not.toMatch(/token-a|never-send|account-/)
    wrapper.vm.clear()
    await nextTick()
    expect(wrapper.find('[data-testid="raccoon-credential-record"]').exists()).toBe(false)
  })
  it('clears stale credentials when the next file is invalid', async () => {
    const wrapper = mount(RaccoonCredentialsInput, { props: { optional: true } })
    await upload(wrapper, '{"access_token":"old"}')
    await upload(wrapper, 'invalid-file')
    expect((wrapper.get('textarea').element as HTMLTextAreaElement).value).toBe('')
    await expect(wrapper.vm.prepare()).rejects.toThrow('CSV')
    expect(prepareMock).not.toHaveBeenCalled()
  })
})
