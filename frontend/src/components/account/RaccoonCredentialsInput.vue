<template>
  <section class="space-y-3 rounded-lg border border-gray-200 p-4 dark:border-dark-600" data-testid="raccoon-credentials">
    <h3 class="font-medium">商汤小浣熊 · 原生 OAuth 凭证</h3>
    <p class="text-sm text-gray-500">导入客户端 auth.json 或交付 CSV（含 .csv.bak），或在官方页面登录后提交回调链接。不是 API Key；IAM 会话到期后需要重新登录。</p>
    <div class="flex flex-wrap gap-3">
      <a :href="loginURL" target="_blank" rel="noopener noreferrer" class="text-primary-600 underline">打开小浣熊登录页面</a>
      <label><input v-model="mode" type="radio" value="json" /> 凭证 JSON</label>
      <label><input v-model="mode" type="radio" value="callback" /> 登录回调 / 授权码</label>
    </div>
    <template v-if="mode === 'json'">
      <label class="input-label" for="raccoon-credential-json">客户端凭证 JSON{{ optional ? '（留空保留原凭证）' : '' }}</label>
      <textarea id="raccoon-credential-json" v-model="input" rows="4" class="input font-mono" autocomplete="off" spellcheck="false" placeholder='{"access_token":"…","office_identity":"personal"}' />
      <input type="file" accept=".json,.csv,.bak,application/json,text/csv" aria-label="选择小浣熊凭证文件" @change="readFile" />
      <div v-if="entries.length > 1" class="space-y-2">
        <label for="raccoon-credential-record" class="input-label">选择一条凭证（共 {{ entries.length }} 条）</label>
        <select id="raccoon-credential-record" v-model="selectedEntry" class="input" data-testid="raccoon-credential-record" @change="selectEntry">
          <option value="">请选择；不会批量导入</option>
          <option v-for="(entry, index) in entries" :key="index" :value="String(index)">{{ entry.label }}</option>
        </select>
        <p class="text-xs text-gray-500">文件只在本地解析。保存时仅发送所选凭证，不发送密码、其他账号或交付信息。</p>
      </div>
    </template>
    <template v-else>
      <label class="input-label" for="raccoon-callback">登录回调链接或一次性授权码</label>
      <input id="raccoon-callback" v-model="input" type="password" class="input" autocomplete="off" placeholder="office-raccoon://auth/callback?code=…" />
    </template>
    <p class="text-xs text-gray-500">保存时通过下方选择的代理向官方接口校验。不会改写本机客户端文件；未完成官方验证的回调不能凭空生成。</p>
    <p v-if="fileError" role="alert" class="text-sm text-red-600">{{ fileError }}</p>
  </section>
</template>
<script setup lang="ts">
import { onBeforeUnmount, ref, watch } from 'vue'
import { prepareRaccoonCredentials } from '@/api/admin/accounts'
import { parseRaccoonCredentialFile, RACCOON_CREDENTIAL_FILE_LIMIT, type RaccoonCredentialEntry } from '@/utils/raccoonCredentials'
const props = defineProps<{ proxyId?: number | null; optional?: boolean }>()
const mode = ref('json')
const input = ref('')
const fileError = ref('')
const entries = ref<RaccoonCredentialEntry[]>([])
const selectedEntry = ref('')
let fileReadVersion = 0
const loginURL = 'https://xiaohuanxiong.com/authorize?login_source=desktop&appname=' + encodeURIComponent('商汤小浣熊客户端')
watch(mode, clear)
onBeforeUnmount(clear)
function selectEntry() {
  const entry = selectedEntry.value === '' ? undefined : entries.value[Number(selectedEntry.value)]
  input.value = entry ? JSON.stringify(entry.credentials, null, 2) : ''
}
async function readFile(event: Event) {
  const element = event.target as HTMLInputElement
  const file = element.files?.[0]
  if (!file) return
  clear()
  const version = fileReadVersion
  try {
    if (file.size > RACCOON_CREDENTIAL_FILE_LIMIT) throw new Error('凭证文件不能超过 1 MiB')
    const text = await file.text()
    if (version !== fileReadVersion) return
    entries.value = parseRaccoonCredentialFile(text)
    if (entries.value.length === 1) { selectedEntry.value = '0'; selectEntry() }
  } catch (error) {
    if (version === fileReadVersion) fileError.value = error instanceof Error ? error.message : '无法读取凭证文件'
  } finally { element.value = '' }
}
async function prepare(): Promise<Record<string, unknown> | null> {
  if (fileError.value) throw new Error(fileError.value)
  if (entries.value.length > 1 && selectedEntry.value === '') throw new Error('请先选择一条凭证')
  if (!input.value.trim()) {
    if (props.optional) return null
    throw new Error('请先导入小浣熊凭证或提交登录回调')
  }
  if (mode.value === 'callback') return prepareRaccoonCredentials({ callback: input.value.trim(), proxy_id: props.proxyId })
  let credentials: unknown
  try { credentials = JSON.parse(input.value) } catch { throw new Error('小浣熊凭证不是有效 JSON') }
  if (!credentials || typeof credentials !== 'object' || Array.isArray(credentials)) throw new Error('凭证 JSON 必须是对象')
  return prepareRaccoonCredentials({ credentials: credentials as Record<string, unknown>, proxy_id: props.proxyId })
}
function clear() {
  fileReadVersion++
  input.value = ''; fileError.value = ''; entries.value = []; selectedEntry.value = ''
}
defineExpose({ prepare, clear })
</script>
