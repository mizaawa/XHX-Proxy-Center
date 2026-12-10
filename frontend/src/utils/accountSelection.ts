import type { AccountListItem } from '@/types'

export type AccountSelectionKind = Pick<AccountListItem, 'platform' | 'type'>
type AccountSelectionRow = AccountSelectionKind & { id: number }

interface AccountListPage {
  items: AccountSelectionRow[]
  total: number
  pages?: number
}

type AccountPageFetcher = (
  page: number,
  pageSize: number,
  filters: Record<string, unknown>
) => Promise<AccountListPage>

const SELECT_ALL_PAGE_SIZE = 1000

export async function fetchAccountSelection(
  fetchPage: AccountPageFetcher,
  filters: Record<string, unknown>
): Promise<Map<number, AccountSelectionKind>> {
  const requestFilters = {
    ...filters,
    lite: '1',
    include_scheduler_score: '0'
  }
  const firstPage = await fetchPage(1, SELECT_ALL_PAGE_SIZE, requestFilters)
  const pageCount = Math.max(
    firstPage.pages ?? 0,
    Math.ceil(firstPage.total / SELECT_ALL_PAGE_SIZE)
  )
  const selection = new Map<number, AccountSelectionKind>()
  const addPage = (items: AccountSelectionRow[]) => {
    for (const { id, platform, type } of items) selection.set(id, { platform, type })
  }
  addPage(firstPage.items)

  for (let page = 2; page <= pageCount; page++) {
    const result = await fetchPage(page, SELECT_ALL_PAGE_SIZE, requestFilters)
    addPage(result.items)
  }

  if (selection.size !== firstPage.total) {
    throw new Error('账号列表结果不完整')
  }
  return selection
}
