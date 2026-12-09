/** Local-only credential parsing. Never send an entire delivery file to the server. */
export interface RaccoonCredentialEntry {
  label: string
  credentials: Record<string, unknown>
}

export const RACCOON_CREDENTIAL_FILE_LIMIT = 1024 * 1024

function credentialObject(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw new Error('凭证 JSON 必须是对象')
  }
  const object = value as Record<string, unknown>
  if (typeof object.access_token !== 'string' || !object.access_token.trim()) {
    throw new Error('凭证缺少 access_token')
  }
  // Delivery metadata, passwords and unrelated columns never become credentials.
  const credentials: Record<string, unknown> = {}
  for (const key of ['access_token', 'refresh_token', 'office_identity', 'office_org_name', 'office_org_role']) {
    if (object[key] !== undefined) credentials[key] = object[key]
  }
  return credentials
}

// RFC 4180 quoting, including escaped quotes, CRLF and quoted multiline fields.
function csvRows(text: string): string[][] {
  const rows: string[][] = []
  let row: string[] = []
  let field = ''
  let quoted = false
  let closed = false
  const finishField = () => { row.push(field); field = ''; closed = false }
  const finishRow = () => {
    finishField()
    if (row.some(value => value.trim())) rows.push(row)
    row = []
    if (rows.length > 1001) throw new Error('交付文件最多支持 1000 条记录')
  }
  for (let i = 0; i < text.length; i++) {
    const ch = text[i]
    if (quoted) {
      if (ch === '"') {
        if (text[i + 1] === '"') { field += '"'; i++ } else { quoted = false; closed = true }
      } else field += ch
    } else if (ch === ',') finishField()
    else if (ch === '\r' || ch === '\n') {
      if (ch === '\r' && text[i + 1] === '\n') i++
      finishRow()
    } else if (ch === '"' && !field && !closed) quoted = true
    else {
      if (closed || ch === '"') throw new Error('CSV 引号格式不正确')
      field += ch
    }
  }
  if (quoted) throw new Error('CSV 引号未闭合')
  if (field || closed || row.length) finishRow()
  return rows
}

export function parseRaccoonCredentialFile(input: string): RaccoonCredentialEntry[] {
  if (new TextEncoder().encode(input).length > RACCOON_CREDENTIAL_FILE_LIMIT) {
    throw new Error('凭证文件不能超过 1 MiB')
  }
  const text = input.replace(/^\uFEFF/, '').trim()
  if (!text) throw new Error('凭证文件为空')
  if (text.startsWith('{') || text.startsWith('[')) {
    let value: unknown
    try { value = JSON.parse(text) } catch { throw new Error('小浣熊凭证不是有效 JSON') }
    return [{ label: '记录 1', credentials: credentialObject(value) }]
  }
  const rows = csvRows(text)
  const header = rows.shift()?.map(value => value.trim()) ?? []
  const columns = header.flatMap((value, index) => ['登录态JSON', 'credentials', 'credential_json'].includes(value) ? [index] : [])
  if (columns.length !== 1) throw new Error('CSV 必须包含唯一的“登录态JSON”或 credentials 列')
  if (!rows.length) throw new Error('交付文件没有账号记录')
  return rows.map((row, index) => {
    if (row.length !== header.length) throw new Error('CSV 第 ' + (index + 2) + ' 行列数不一致')
    let value: unknown
    try { value = JSON.parse(row[columns[0]]) } catch { throw new Error('CSV 第 ' + (index + 2) + ' 行凭证不是有效 JSON') }
    try {
      return { label: '记录 ' + (index + 1), credentials: credentialObject(value) }
    } catch { throw new Error('CSV 第 ' + (index + 2) + ' 行凭证缺少有效 access_token') }
  })
}
