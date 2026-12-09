import { describe, expect, it } from 'vitest'
import { parseRaccoonCredentialFile } from '../raccoonCredentials'
const quote = (value: string) => '"' + value.replace(/"/g, '""') + '"'
describe('Raccoon credential file parser', () => {
  it('accepts BOM, quoted JSON and multiline metadata without forwarding passwords', () => {
    const csv = '\uFEFF账号,密码,说明,登录态JSON\r\n' + ['account', 'secret', 'line1\nline2', JSON.stringify({ access_token: 'synthetic', office_identity: 'personal', password: 'discard' })].map(quote).join(',')
    expect(parseRaccoonCredentialFile(csv)).toEqual([{ label: '记录 1', credentials: { access_token: 'synthetic', office_identity: 'personal' } }])
  })
  it.each(['', '[]', 'null', '{', '{}', 'credentials,credentials\n{},{}', 'credentials\n"unclosed', 'credentials\n"{}"x', 'credentials,name\n{}'])('rejects malformed input without echoing its values (%#)', input => {
    expect(() => parseRaccoonCredentialFile(input)).toThrow()
  })
  it('enforces UTF-8 byte size', () => {
    expect(() => parseRaccoonCredentialFile('熊'.repeat(350000))).toThrow('1 MiB')
  })
})
