import type { components } from './schema'

export type RelationFreshness = components['schemas']['RelationFreshnessMeta']['freshness']
export type RelationFreshnessDisplay = RelationFreshness | 'unavailable'
export type RelationSyncStatus = components['schemas']['RelationChangesMeta']['sync_status']
export type RelationSyncRunStatus = components['schemas']['RelationSyncRun']['status']
export type RelationDataStatus = components['schemas']['RelationChangesMeta']['data_status']
export type RelationSyncRunInfo = components['schemas']['RelationSyncRun']
export type RelationFailureInfo = components['schemas']['RelationFailure']
export type RelationAttemptInfo = components['schemas']['RelationAttempt']
export type RelationSyncStatusPayload = components['schemas']['RelationSyncStatus']
export type RelationSyncStatusMeta = components['schemas']['RelationFreshnessMeta']
export type RelationChangeInfo = components['schemas']['StockBoardRelationChange']
export type RelationChangesMeta = components['schemas']['RelationChangesMeta']

export const RELATION_FRESHNESS_LABELS: Record<RelationFreshness, string> = {
  no_data: '从未成功同步',
  current: '截面最新',
  stale: '已过期',
}

export const RELATION_FRESHNESS_DISPLAY_LABELS: Record<RelationFreshnessDisplay, string> = {
  ...RELATION_FRESHNESS_LABELS,
  unavailable: '状态不可用',
}

export const RELATION_SYNC_STATUS_LABELS: Record<RelationSyncStatus, string> = {
  success: '同步成功',
  failed: '同步失败',
  running: '同步进行中',
  no_run: '当日无同步记录',
}

export const RELATION_RUN_STATUS_LABELS: Record<RelationSyncRunStatus, string> = {
  running: '进行中',
  success: '成功',
  partial: '部分成功',
  failed: '失败',
  skipped: '已跳过',
}

export function relationRunStatusLabel(status: string): string {
  return RELATION_RUN_STATUS_LABELS[status as RelationSyncRunStatus] ?? status
}

export function relationStatusQueryKey(asOf: string) {
  return ['relation-sync-status', asOf] as const
}

export function relationChangesQueryKey(date: string) {
  return ['relation-changes', date] as const
}

export function relationChangesParams(date: string): URLSearchParams {
  return new URLSearchParams({ trade_date: date })
}

// An empty change list only means "no membership changes" when the sync for
// that date succeeded; a failed or missing run leaves the data unknown.
export function relationChangesNotice(meta?: Partial<RelationChangesMeta> | null): string {
  if (!meta) return '尚未加载关系同步状态'
  if (meta.sync_status === 'failed') {
    const reason = meta.last_failure?.error_message || '未提供错误原因'
    return `当日成分同步失败（${reason}），变更列表不可作为完整依据。`
  }
  if (meta.sync_status === 'running') return '当日成分同步正在进行，完成前变更列表不可作为完整依据。'
  if (meta.sync_status === 'no_run') return '当日没有执行成分同步，变更列表不完整。'
  if (meta.data_status === 'no_changes') return '同步成功，当日板块成分无增删。'
  return `当日记录 ${meta.data_status === 'changes' ? '有' : '可能缺失'}成分变更。`
}
