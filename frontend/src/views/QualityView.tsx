import { useEffect, useState, type ReactNode } from 'react'
import { AlertTriangle, CalendarDays, Check, ChevronLeft, ChevronRight, Info, Server } from 'lucide-react'

import type { CollectionRun, DailyArchiveManifest, QualitySummary, StockArchiveQuality } from '../api/types'
import { collectionRunLabel } from '../qualityStatus'
import { LimitUpArchivePanel } from './LimitUpArchivePanel'
import { RelationQualityPanel } from './RelationQualityPanel'

type BoardType = 'industry' | 'concept'

const BOARD_LABELS: Record<BoardType, string> = { industry: '行业', concept: '概念' }
const RUN_PAGE_SIZE = 20

function formatTime(value?: string) {
  if (!value) return '--'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value.slice(11, 16) : date.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false, timeZone: 'Asia/Shanghai' })
}

function formatNumber(value: number, digits = 0) {
  if (!Number.isFinite(value)) return '--'
  return new Intl.NumberFormat('zh-CN', { maximumFractionDigits: digits, minimumFractionDigits: digits }).format(value)
}

export function QualityView({ date, setDate, limitUpScope, setLimitUpScope, quality, stockQuality, manifest, runs, loading, error }: {
  date: string
  setDate: (value: string) => void
  limitUpScope: string
  setLimitUpScope: (value: string) => void
  quality: Array<QualitySummary & { rank_type: BoardType }>
  stockQuality?: StockArchiveQuality
  manifest?: DailyArchiveManifest
  runs: CollectionRun[]
  loading: boolean
  error: Error | null
}) {
  const [runPage, setRunPage] = useState(1)
  const archiveRuns = runs.filter((run) => !['minute_work', 'stock_kline_5m'].includes(run.snapshot_kind))
  const runPages = Math.ceil(archiveRuns.length / RUN_PAGE_SIZE)
  const pageRuns = archiveRuns.slice((runPage - 1) * RUN_PAGE_SIZE, runPage * RUN_PAGE_SIZE)
  useEffect(() => setRunPage(1), [date])
  useEffect(() => setRunPage((current) => Math.max(1, Math.min(current, runPages || 1))), [runPages])
  // `||` instead of `??`: an expected_points of 0 would divide to NaN and
  // emit an invalid width style.
  const expectedPoints = stockQuality?.expected_points || 48
  const expectedStocks = stockQuality?.expected_stocks ?? 0
  const moneyOK = expectedStocks > 0 && stockQuality?.money_rows === expectedStocks * expectedPoints
  const closeOK = expectedStocks > 0 && stockQuality?.daily_close_rows === expectedStocks
  const stockAllOK = moneyOK && closeOK
  const moneyPoints = expectedStocks ? Math.floor((stockQuality?.money_rows ?? 0) / expectedStocks) : 0

  return (
    <section className="quality-page">
      <div className="section-heading">
        <div>
          <p className="eyebrow">运行记录</p>
          <h1>采集质量</h1>
          <span className="subline">查看板块、概念与个股的日终资金归档、涨跌停事件和成分同步状态。</span>
        </div>
        <label className="date-picker">
          <CalendarDays size={15} />
          <input type="date" value={date} onChange={(event) => setDate(event.target.value)} />
        </label>
      </div>

      <LimitUpArchivePanel date={date} scope={limitUpScope} onScopeChange={setLimitUpScope} />
      <RelationQualityPanel date={date} />

      {error ? (
        <InlineNotice text="采集质量读取失败，请检查后端服务后重试。" />
      ) : loading ? (
        <div className="loading-block">正在读取质量摘要…</div>
      ) : (
        <>
          <ArchiveManifestPanel manifest={manifest} />
          <div className="quality-grid">
            {(['industry', 'concept'] as BoardType[]).map((type) => {
              const item = quality.find((row) => row.rank_type === type)
              const researchPct = item ? Math.round(item.collected_research_snapshots / Math.max(1, item.expected_research_snapshots) * 100) : 0
              const boardCloseOK = item?.collected_daily_close_snapshots === item?.expected_daily_close_snapshots && Boolean(item?.expected_daily_close_snapshots)
              const closeRows = type === 'industry' ? manifest?.industry_close_rows ?? 0 : manifest?.concept_close_rows ?? 0
              const moneyRows = type === 'industry' ? manifest?.industry_money_rows ?? 0 : manifest?.concept_money_rows ?? 0
              const expectedMoneyRows = closeRows * (item?.expected_research_snapshots ?? 48)
              const moneyCoverageOK = expectedMoneyRows > 0 && moneyRows === expectedMoneyRows
              const allOK = researchPct === 100 && boardCloseOK && moneyCoverageOK
              return (
                <article className="quality-card" key={type}>
                  <div className="quality-card-head">
                    <span className="type-tag">{BOARD_LABELS[type]}</span>
                    <span className={allOK ? 'ok-label' : 'warn-label'}>
                      {allOK ? <Check size={14} /> : <AlertTriangle size={14} />}
                      {allOK ? '完整' : '待完成'}
                    </span>
                  </div>
                  <div className="quality-metric">
                    <span>五分钟资金点</span>
                    <strong>{item?.collected_research_snapshots ?? 0}<small> / {item?.expected_research_snapshots ?? 48}</small></strong>
                    <div className="progress orange"><i style={{ width: `${Math.min(researchPct, 100)}%` }} /></div>
                  </div>
                  <div className="quality-metric">
                    <span>完整日终截面</span>
                    <strong>{item?.collected_daily_close_snapshots ?? 0}<small> / {item?.expected_daily_close_snapshots ?? 1}</small></strong>
                    <div className="progress"><i style={{ width: boardCloseOK ? '100%' : '0%' }} /></div>
                  </div>
                  <div className="missing-list">
                    {!item ? '该交易日暂无归档数据' : item.missing_daily_close_snapshots?.length ? '日终截面缺失' : item.missing_research_snapshots?.length ? `缺失资金点 ${item.missing_research_snapshots.slice(0, 5).join('、')}` : !moneyCoverageOK ? `五分钟资金覆盖 ${formatNumber(moneyRows)} / ${formatNumber(expectedMoneyRows)} 行` : '五分钟资金及日终截面完整'}
                  </div>
                </article>
              )
            })}
            <article className="quality-card">
              <div className="quality-card-head">
                <span className="type-tag">个股资金</span>
                <span className={stockAllOK ? 'ok-label' : 'warn-label'}>
                  {stockAllOK ? <Check size={14} /> : <AlertTriangle size={14} />}
                  {stockAllOK ? '完整' : '待完成'}
                </span>
              </div>
              <div className="quality-metric">
                <span>五分钟资金点</span>
                <strong>{Math.min(moneyPoints, expectedPoints)}<small> / {expectedPoints}</small></strong>
                <div className="progress orange"><i style={{ width: moneyOK ? '100%' : `${Math.min(100, moneyPoints / expectedPoints * 100)}%` }} /></div>
              </div>
              <div className="quality-metric">
                <span>完整日终截面</span>
                <strong>{closeOK ? 1 : 0}<small> / 1</small></strong>
                <div className="progress"><i style={{ width: closeOK ? '100%' : '0%' }} /></div>
              </div>
              <div className="missing-list">
                {stockAllOK ? `${expectedStocks} 只个股资金曲线与日终截面完整` : '资金曲线或日终截面尚未完整'}
              </div>
            </article>
          </div>
          <section className="runs-section">
            <div className="subsection-heading"><h2>最近日终任务</h2><span>{archiveRuns.length} 条</span></div>
            <div className="run-table-wrap">
              <table className="run-table">
                <thead>
                  <tr><th>时间</th><th>类型</th><th>榜单</th><th>状态</th><th>记录数</th><th>耗时</th><th>错误</th></tr>
                </thead>
                <tbody>
                  {pageRuns.map((run) => (
                    <tr key={run.run_id}>
                      <td>{formatTime(run.started_at)}</td>
                      <td>{collectionRunLabel(run.snapshot_kind)}</td>
                      <td>{run.rank_type === 'stock' ? '个股' : BOARD_LABELS[run.rank_type as BoardType]}</td>
                      <td><span className={`run-status ${run.status}`}><span />{run.status === 'success' ? '成功' : run.status === 'partial' ? '部分完成' : run.status === 'failed' ? '失败' : run.status}</span></td>
                      <td>{formatNumber(run.fetched_total)}</td>
                      <td>{formatNumber(run.duration_ms)} ms</td>
                      <td className="muted">{run.error_message || '--'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              {!archiveRuns.length && <EmptyState icon={<Server size={22} />} title="暂无日终任务" detail="选择一个已归档的交易日查看任务状态。" />}
            </div>
            {runPages > 1 && <Pagination page={runPage} pages={runPages} setPage={setRunPage} />}
          </section>
        </>
      )}
    </section>
  )
}

function ArchiveManifestPanel({ manifest }: { manifest?: DailyArchiveManifest }) {
  const complete = manifest?.status === 'complete'
  const persisted = Boolean(manifest?.updated_at)
  const hash = manifest?.code_set_sha256 ? `${manifest.code_set_sha256.slice(0, 12)}…${manifest.code_set_sha256.slice(-8)}` : '--'
  return <section className="manifest-panel"><div className="manifest-heading"><div><span className="type-tag">每日归档清单</span><strong className={complete ? 'ok-label' : 'warn-label'}>{complete ? <Check size={14} /> : <AlertTriangle size={14} />}{complete ? `完整 · v${manifest?.revision_no ?? 0}` : '待完成'}</strong></div><span>{manifest?.updated_at ? `更新 ${formatTime(manifest.updated_at)}` : '暂无清单'}</span></div><div className="manifest-stats"><div><span>代码集合</span><strong>{formatNumber(manifest?.code_count ?? 0)}</strong></div><div><span>集合摘要</span><code title={manifest?.code_set_sha256}>{hash}</code></div><div><span>解析口径</span><code>{manifest?.parser_version ?? '--'}</code></div></div>{!persisted ? <div className="manifest-pending"><Info size={13} />该交易日尚未生成归档清单</div> : manifest?.validation_errors?.length ? <div className="manifest-errors">{manifest.validation_errors.map((item, index) => <span key={`${index}-${item}`}><AlertTriangle size={13} />{item}</span>)}</div> : <div className="manifest-ok"><Check size={13} />资金归档清单校验通过</div>}</section>
}

function Pagination({ page, pages, setPage }: { page: number; pages: number; setPage: (value: number) => void }) {
  return <nav className="pagination" aria-label="分页"><button type="button" title="上一页" aria-label="上一页" disabled={page <= 1} onClick={() => setPage(page - 1)}><ChevronLeft size={15} /></button><span>{page} / {pages}</span><button type="button" title="下一页" aria-label="下一页" disabled={page >= pages} onClick={() => setPage(page + 1)}><ChevronRight size={15} /></button></nav>
}

function InlineNotice({ text }: { text: string }) {
  return <div className="inline-notice error"><AlertTriangle size={15} />{text}</div>
}

function EmptyState({ icon, title, detail }: { icon: ReactNode; title: string; detail: string }) {
  return <div className="empty-state">{icon}<strong>{title}</strong><span>{detail}</span></div>
}
