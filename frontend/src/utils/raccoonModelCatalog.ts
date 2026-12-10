import { accountsAPI } from '@/api/admin/accounts'

// Each request uses its own saved account and proxy. Do not retry using another account.
const CATALOG_CONCURRENCY = 3

export async function pullRaccoonCatalogs(accountIds: readonly number[], isCurrent: () => boolean) {
  const ids = [...new Set(accountIds)]
  const models = new Set<string>()
  let next = 0
  let failed = 0
  const worker = async () => {
    while (isCurrent() && next < ids.length) {
      const id = ids[next++]
      try {
        const catalog = await accountsAPI.syncUpstreamModels(id)
        if (catalog.discovery_source === 'configured_fallback') {
          failed++
          continue
        }
        for (const raw of catalog.models) {
          const model = raw.trim()
          if (model) models.add(model)
        }
      } catch {
        failed++
      }
    }
  }
  await Promise.all(Array.from({ length: Math.min(CATALOG_CONCURRENCY, ids.length) }, worker))
  return { models: [...models].sort(), failed, total: ids.length }
}
