import type { ApiEnvelope, PageMeta, RankRecord, RankType } from './types'

// Do not rank the first 200 concepts as if they were the whole universe.
// Every page must belong to the requested date/type and have consistent totals.
export async function loadCompleteBoardClose(
  boardType: Exclude<RankType, 'stock'>,
  tradeDate: string,
  fetchPage: (page: number) => Promise<ApiEnvelope<RankRecord[], PageMeta>>,
): Promise<RankRecord[]> {
  const validatePage = (
    page: number,
    result: ApiEnvelope<RankRecord[], PageMeta>,
    expectedTotal?: number,
  ) => {
    const meta = result.meta
    const rows = result.data ?? []
    if (
      !meta ||
      meta.trade_date !== tradeDate ||
      meta.rank_type !== boardType ||
      meta.snapshot_kind !== 'daily_close' ||
      meta.page !== page ||
      meta.page_size !== 200 ||
      !Number.isInteger(meta.total) ||
      meta.total < 0 ||
      meta.pages !== Math.ceil(meta.total / 200) ||
      (expectedTotal !== undefined && expectedTotal !== meta.total) ||
      rows.length !== Math.min(200, Math.max(0, meta.total - (page - 1) * 200)) ||
      meta.count !== rows.length
    ) {
      throw new Error('昨收榜单分页不完整或截面已变化，请刷新后重试')
    }
    return { meta, rows }
  }

  const first = validatePage(1, await fetchPage(1))
  const total = first.meta.total
  const totalPages = first.meta.pages
  const remainingResults =
    totalPages > 1
      ? await Promise.all(
          Array.from({ length: totalPages - 1 }, (_, idx) => idx + 2).map(async (page) =>
            validatePage(page, await fetchPage(page), total),
          ),
        )
      : []

  const records: RankRecord[] = []
  const codes = new Set<string>()
  for (const { rows } of [first, ...remainingResults]) {
    for (const row of rows) {
      if (row.trade_date !== tradeDate || row.rank_type !== boardType || !row.code || codes.has(row.code)) {
        throw new Error('昨收榜单包含重复记录或错误截面，无法比较控盘排名')
      }
      codes.add(row.code)
      records.push(row)
    }
  }
  return records
}
