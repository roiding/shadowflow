import { useQuery } from '@tanstack/react-query'
import { AlertTriangle, CheckCircle2, Clock } from 'lucide-react'

import { api } from '../api/client'
import {
  RELATION_FRESHNESS_DISPLAY_LABELS,
  RELATION_SYNC_STATUS_LABELS,
  relationChangesNotice,
  relationChangesQueryKey,
  relationStatusQueryKey,
  relationRunStatusLabel,
  type RelationChangesMeta,
  type RelationFreshness,
  type RelationFreshnessDisplay,
  type RelationSyncStatusMeta,
  type RelationSyncStatusPayload,
  type RelationSyncRunInfo,
} from '../api/relations'
import './relations-quality.css'

function formatMoment(value?: string | null) {
  if (!value) return '--'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString('zh-CN', { timeZone: 'Asia/Shanghai', hour12: false })
}

const FRESHNESS_CLASS: Record<RelationFreshnessDisplay, string> = {
  no_data: 'relation-badge danger',
  current: 'relation-badge ok',
  stale: 'relation-badge warn',
  unavailable: 'relation-badge unavailable',
}

export function RelationQualityPanel({ date }: { date: string }) {
  const statusQuery = useQuery({
    queryKey: relationStatusQueryKey(date),
    queryFn: async ({ signal }) => {
      const envelope = await api.relationSyncStatus(date, signal)
      return { meta: envelope.meta, data: envelope.data }
    },
  })
  const changesQuery = useQuery({
    queryKey: relationChangesQueryKey(date),
    queryFn: async ({ signal }) => (await api.relationChanges(date, signal)).meta,
  })
  const status = statusQuery.data?.meta as RelationSyncStatusMeta | undefined
  const statusData = statusQuery.data?.data as RelationSyncStatusPayload | undefined
  const changes = changesQuery.data as RelationChangesMeta | undefined
  const freshness: RelationFreshness =
    status?.freshness === 'no_data' || status?.freshness === 'current' || status?.freshness === 'stale'
      ? status.freshness
      : 'no_data'
  const freshnessDisplay: RelationFreshnessDisplay = statusQuery.isError
    ? 'unavailable'
    : status
      ? freshness
      : 'unavailable'
  const latestFailure = changes?.last_failure
    ? changes.last_failure
    : status?.last_failure
  const hasSameDaySuccess = changes?.has_successful_scan === true
  const lastAttemptFailed = changes?.last_attempt?.status === 'failed' || changes?.last_attempt?.status === 'partial'
  const staleTradingDays = status?.stale_trading_days
  const syncStatusLabel = changes ? RELATION_SYNC_STATUS_LABELS[changes.sync_status] : '--'
  const syncStatusDetail = changes?.sync_status === 'success'
    ? `本次成功观察于 ${formatMoment(changes.last_success_finished_at)}`
    : changes?.sync_status === 'running'
      ? '扫描尚在执行，空变更列表暂不可用'
      : changes?.sync_status === 'failed'
        ? '本次失败，继续读取最后一次成功截面'
        : changes?.sync_status === 'no_run'
          ? '当日没有完整或失败的运行记录'
          : '等待同步记录'

  return (
    <article className="quality-card relation-quality-card" aria-label="板块成分关系同步质量">
      <div className="quality-card-head">
        <h2>板块成分关系</h2>
        <span className={FRESHNESS_CLASS[freshnessDisplay]}>
          {freshnessDisplay === 'current' ? <CheckCircle2 size={13} /> : <AlertTriangle size={13} />}
          {RELATION_FRESHNESS_DISPLAY_LABELS[freshnessDisplay]}
        </span>
      </div>
      <div className="relation-status-grid">
        <div className="relation-metric">
          <span className="relation-metric-label">最后成功截面</span>
          <strong>{status?.last_success_trade_date ?? '--'}</strong>
          <span className="relation-metric-sub">{formatMoment(status?.last_success_finished_at)}</span>
        </div>
        <div className="relation-metric">
          <span className="relation-metric-label">当日同步状态</span>
          <strong data-sync-status={changes?.sync_status ?? 'loading'}>{syncStatusLabel}</strong>
          <span className="relation-metric-sub">{syncStatusDetail}</span>
        </div>
        <div className="relation-metric">
          <span className="relation-metric-label">历史滞后</span>
          <strong>{status?.stale_trading_days_available ? `${staleTradingDays} 个交易日` : '未知'}</strong>
          <span className="relation-metric-sub">
            {status?.stale_trading_days_available
              ? freshness === 'current' ? '目标日已有成功观察' : '按最后成功截面回看'
              : '交易日历未覆盖，不能确认滞后天数'}
          </span>
        </div>
      </div>
      {statusData?.checkpoint && (
        <p className="relation-stale-note" role="status">
          <Clock size={13} /> 已保存进度：{statusData.checkpoint.completed_boards} / {statusData.checkpoint.total_boards} 个板块，
          {statusData.checkpoint.relation_count} 条关系；中断后继续未完成的板块，全部完成才发布。
          {statusData.checkpoint.first_observed_at && statusData.checkpoint.last_observed_at
            ? ` 本次观察区间 ${formatMoment(statusData.checkpoint.first_observed_at)} ~ ${formatMoment(statusData.checkpoint.last_observed_at)}；不同板块可能在当天不同时间取得。`
            : ' 尚无完整板块结果。'}
        </p>
      )}
      {lastAttemptFailed && hasSameDaySuccess && (
        <p className="relation-failure" role="status">
          <AlertTriangle size={13} /> 当日已有成功观测，成分变更可继续使用；随后一次尝试失败
          {changes?.last_attempt?.error_message || latestFailure?.error_message
            ? `：${changes?.last_attempt?.error_message || latestFailure?.error_message}`
            : '，原因未记录'}。
        </p>
      )}
      {lastAttemptFailed && !hasSameDaySuccess && (
        <p className="relation-failure" role="alert">
          <AlertTriangle size={13} /> {date} 同步失败：{changes?.last_attempt?.error_message || latestFailure?.error_message || '未提供错误原因'}
        </p>
      )}
      {latestFailure && !lastAttemptFailed && (
        <p className="relation-failure" role="status">
          <AlertTriangle size={13} /> 最近失败：{latestFailure.trade_date} {latestFailure.error_message || latestFailure.error_code || '未提供错误原因'}
        </p>
      )}
      {freshnessDisplay === 'stale' && status?.last_success_trade_date && (
        <p className="relation-stale-note">
          <Clock size={13} /> 最后成功为 {status.last_success_trade_date}，
          {status.stale_trading_days_available
            ? `距请求日已有 ${staleTradingDays} 个交易日未确认`
            : '交易日历无法覆盖该区间，具体滞后天数未知'}
          ，成分按旧截面显示，可能缺少后续变动。
        </p>
      )}
      <p
        className={`relation-changes-note ${changes && changes.data_status !== 'no_changes' ? 'attention' : ''}`}
        data-status={changes?.data_status ?? 'loading'}
        data-sync-status={changes?.sync_status ?? 'loading'}
      >
        {changesQuery.isLoading ? '正在读取成分变更…' : relationChangesNotice(changes)}
      </p>
      {statusData?.recent_runs && statusData.recent_runs.length > 0 && (
        <div className="relation-runs">
          <span className="relation-metric-label">最近运行</span>
          {statusData.recent_runs.map((run: RelationSyncRunInfo) => (
            <div className="relation-run-row" key={run.run_id} data-status={run.status}>
              <span>{run.trade_date} {formatMoment(run.started_at)}</span>
              <strong>{relationRunStatusLabel(run.status)}</strong>
              <span>{run.relation_count} 条关系</span>
              {run.status === 'failed' && <span className="relation-run-error">{run.error_code || run.error_message || '同步失败'}</span>}
            </div>
          ))}
        </div>
      )}
      {(statusQuery.isError || changesQuery.isError) && (
        <p className="relation-failure" role="alert">关系质量读取失败，请检查后端服务后重试。</p>
      )}
    </article>
  )
}
