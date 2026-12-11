import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, BarChart3, CalendarDays, Check, ChevronDown, Columns3, Crosshair, Download, Gauge, LineChart, RefreshCw, RotateCcw, Search, Server, Table2, Wifi, WifiOff } from 'lucide-react'
import { api } from './api/client'
import { UNAUTHORIZED_EVENT } from './auth'
import { TokenGate } from './TokenGate'
import { BoardCombobox } from './BoardCombobox'
import { EmptyState, InlineNotice } from './components/Notice'
import { Pagination } from './components/Pagination'
import type { BoardQuoteMeta, BoardStockQuote, FocusResult, FocusScanRequest, RankRecord, RankType, SystemStatus } from './api/types'
import { continuousMetricValues } from './continuousSeries'
import { firstArchivedDayInRange, latestArchivedDay, shiftISODate } from './historyWindow'
import { chartMetricValue, metricAvailable } from './chartMetrics'
import { compareControlRanks, compareMonitorRecords, controlRankChangeDisplay, controlRate, derivedBoardTurnover } from './monitorRankings'
import type { ControlRankChange, MonitorSortKey } from './monitorRankings'
import { quoteRefreshInterval, refreshMonitorQueries, shouldRefreshMonitorOnVisible } from './monitorRefresh'
import { compareConstituents, constituentLimitUpRate, constituentLimitUpSort, constituentSort, showConstituentDarkData } from './constituents'
import type { ConstituentSortKey } from './constituents'
import { matchesSearchText } from './pinyinSearch'
import {
  formatMoney,
  formatNumber,
  formatShanghaiTime,
  getShanghaiDateString,
  shanghaiDateTimeKey,
  shanghaiTime,
  signedClass,
} from './utils/format'
import {
  applyLinkageURL,
  buildViewSearchParams,
  createLinkageContext,
  isLinkageSourceView,
  readLinkageContext,
  resolveMonitorResearchAsOf,
  resolveHistoricalLinkageAsOf,
  sourceLinkageAsOf,
  type LinkageContext,
  type LinkageQuickTarget,
  type LinkageSourceView,
} from './linkageNavigation'

const LazyFocusView = lazy(() =>
  import('./views/FocusView').then((module) => ({ default: module.FocusView })),
)
const LazyQualityView = lazy(() =>
  import('./views/QualityView').then((module) => ({ default: module.QualityView })),
)
const LazyLinkageView = lazy(() =>
  import('./views/LinkageView').then((module) => ({ default: module.LinkageView })),
)
const LazyLinkageQuickPanel = lazy(() =>
  import('./LinkageQuickPanel').then((module) => ({ default: module.LinkageQuickPanel })),
)

type BoardType = Exclude<RankType, 'stock'>
type View = 'monitor' | 'focus' | 'linkage' | 'history' | 'stocks' | 'quality'
type Metric = 'dark_money' | 'regular_money' | 'main_money_inflow' | 'dark_activity' | 'dark_inflow_ratio' | 'change_pct' | 'rank' | 'up_count'
type SortDirection = 'asc' | 'desc'
type SortState<Key extends string> = { key: Key; direction: SortDirection }
type ColumnOption<Key extends string> = { key: Key; label: string; className?: string }
type MonitorColumnKey = Exclude<MonitorSortKey, 'control_rank_change'>
type StockColumnKey = keyof RankRecord | 'control_rate'
type AppScrollState = {
  scrollY?: number
  scrollToConstituents?: boolean
  monitorPage?: number
  constituentPage?: number
  focusScrollY?: number
  stockDate?: string
  stockPage?: number
  stockQuery?: string
}

const MONITOR_PAGE_SIZE = 25
const CONSTITUENT_PAGE_SIZE = 25

const MONITOR_COLUMNS: ColumnOption<MonitorColumnKey>[] = [
  { key: 'rank', label: '暗盘排名' },
  { key: 'control_rank', label: '控盘度排名' },
  { key: 'name', label: '板块/概念', className: 'rank-name-column' },
  { key: 'code', label: '代码', className: 'rank-code-column' },
  { key: 'dark_money', label: '暗盘资金' },
  { key: 'regular_money', label: '明盘资金' },
  { key: 'main_money_inflow', label: '主力净流入（含暗盘）', className: 'rank-main-money-column' },
  { key: 'derived_turnover', label: '成交额' },
  { key: 'control_rate', label: '控盘度' },
  { key: 'change_pct', label: '涨跌幅' },
  { key: 'dark_activity', label: '暗盘活跃度' },
  { key: 'dark_inflow_ratio', label: '暗盘流入家数比例' },
]
const STOCK_COLUMNS: ColumnOption<StockColumnKey>[] = [
  { key: 'rank', label: '排名' }, { key: 'name', label: '股票' }, { key: 'code', label: '代码' },
  { key: 'close_price', label: '收盘' }, { key: 'change_pct', label: '涨跌幅' },
  { key: 'open_price', label: '开盘' }, { key: 'high_price', label: '最高' },
  { key: 'low_price', label: '最低' }, { key: 'previous_close', label: '前收' },
  { key: 'turnover_rate', label: '换手率' }, { key: 'turnover', label: '成交额' },
  { key: 'dark_money', label: '暗盘资金' }, { key: 'main_money_inflow', label: '主力净流入' },
  { key: 'control_rate', label: '控盘度' }, { key: 'dark_activity', label: '活跃度' },
]

const BOARD_LABELS: Record<BoardType, string> = { industry: '行业', concept: '概念' }
const METRIC_LABELS: Record<Metric, string> = {
  dark_money: '暗盘资金', regular_money: '明盘资金', main_money_inflow: '主力净流入（含暗盘）',
  dark_activity: '暗盘活跃度', dark_inflow_ratio: '暗盘流入家数比例', change_pct: '涨跌幅', rank: '榜单排名', up_count: '上涨家数',
}
const METRICS: Metric[] = ['dark_money', 'regular_money', 'main_money_inflow', 'dark_activity', 'dark_inflow_ratio', 'change_pct', 'rank', 'up_count']
const RESEARCH_METRICS: Metric[] = ['dark_money', 'regular_money', 'main_money_inflow']


const DEFAULT_FOCUS_REQUEST: FocusScanRequest = {
  as_of: '', consecutive_days: 3, concept_match: 'all', stock_match: 'all',
  concept_conditions: [
    { field: 'turnover', operator: 'gt', value: 50_000_000_000 },
    { field: 'turnover_rate', operator: 'gt', value: 0.03 },
    { field: 'change_pct', operator: 'between', value: 0.01, max_value: 0.06 },
    { field: 'control_coefficient', operator: 'between', value: 1.5, max_value: 6 },
  ],
  stock_conditions: [
    { field: 'turnover', operator: 'gt', value: 200_000_000 },
    { field: 'turnover_rate', operator: 'gt', value: 0.03 },
    { field: 'change_pct', operator: 'between', value: 0.01, max_value: 0.06 },
    { field: 'control_coefficient', operator: 'between', value: 1.5, max_value: 6 },
  ],
  stock_scope: { main_board_only: true, exclude_st: true, require_qualified_concepts: true },
}

// Interval detection must use the Shanghai wall clock, not the browser's
// local minutes, and an unparseable timestamp (NaN) must not masquerade as
// one-minute evidence — that would stretch an archived 48-point series over
// a 240-slot grid and render an almost-empty chart.
function isFiveMinuteSeries(series: RankRecord[]) {
  return !series.some((item) => {
    const minute = Number(shanghaiTime(item.snapshot_at).slice(3))
    return Number.isFinite(minute) && minute % 5 !== 0
  })
}

function formatLimitUpRate(value: number | null) {
  return value === null ? '--' : `${formatNumber(value * 100, 1)}%`
}

function metricValue(record: RankRecord, metric: Metric) {
  return record[metric]
}

function jitterInterval(base: number) {
  const factor = base * 0.2
  return Math.round(base - factor + Math.random() * factor * 2)
}

function useStoredColumns<Key extends string>(storageKey: string, columns: ColumnOption<Key>[]) {
  const [visible, setVisible] = useState<Key[]>(() => {
    const defaults = columns.map((column) => column.key)
    try {
      const saved: unknown = JSON.parse(localStorage.getItem(storageKey) ?? 'null')
      if (!Array.isArray(saved)) return defaults
      const selected = defaults.filter((key) => saved.includes(key))
      return selected.length ? selected : defaults
    } catch {
      return defaults
    }
  })
  useEffect(() => {
    try {
      localStorage.setItem(storageKey, JSON.stringify(visible))
    } catch {
      // Storage may be disabled; the current tab can still customize columns.
    }
  }, [storageKey, visible])
  return [visible, setVisible] as const
}

function ColumnPicker<Key extends string>({ label, columns, visible, onChange }: { label: string; columns: ColumnOption<Key>[]; visible: Key[]; onChange: (keys: Key[]) => void }) {
  const [open, setOpen] = useState(false)
  const element = useRef<HTMLDivElement>(null)
  const trigger = useRef<HTMLButtonElement>(null)
  useEffect(() => {
    if (!open) return
    const closeOutside = (event: PointerEvent) => {
      if (!element.current?.contains(event.target as Node)) setOpen(false)
    }
    const closeOnEscape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        setOpen(false)
        trigger.current?.focus()
      }
    }
    document.addEventListener('pointerdown', closeOutside)
    document.addEventListener('keydown', closeOnEscape)
    return () => {
      document.removeEventListener('pointerdown', closeOutside)
      document.removeEventListener('keydown', closeOnEscape)
    }
  }, [open])
  return <div className="column-picker" ref={element} onBlur={(event) => {
    if (!event.currentTarget.contains(event.relatedTarget)) setOpen(false)
  }}>
    <button ref={trigger} type="button" className={`icon-button ${open ? 'active' : ''}`} title={`${label}显示字段`} aria-label={`${label}显示字段`} aria-expanded={open} onClick={() => setOpen((current) => !current)}><Columns3 size={16} /></button>
    {open && <div className="column-picker-menu" role="group" aria-label={`${label}显示字段`}>
      <div className="column-picker-heading"><strong>显示字段</strong><button type="button" className="icon-button" title="恢复默认字段" aria-label="恢复默认字段" onClick={() => onChange(columns.map((column) => column.key))}><RotateCcw size={14} /></button></div>
      <div className="column-picker-options">{columns.map((column) => {
        const checked = visible.includes(column.key)
        return <label key={column.key}><input type="checkbox" checked={checked} disabled={checked && visible.length === 1} onChange={() => onChange(checked ? visible.filter((key) => key !== column.key) : [...visible, column.key])} /><span>{column.label}</span></label>
      })}</div>
    </div>}
  </div>
}

function initialAppState() {
  const searchParams = new URLSearchParams(window.location.search)
  const requestedView = searchParams.get('view')
  const view: View = requestedView === 'focus' || requestedView === 'linkage' || requestedView === 'history' || requestedView === 'stocks' || requestedView === 'quality'
    ? requestedView
    : 'monitor'
  const linkageContext = readLinkageContext(searchParams) ?? createLinkageContext()
  const sourceView = view === 'linkage' && isLinkageSourceView(searchParams.get('source'))
    ? searchParams.get('source') as LinkageSourceView
    : null
  return { view, linkageContext, sourceView }
}

function App() {
  const [authRequired, setAuthRequired] = useState(false)
  const queryClient = useQueryClient()

  useEffect(() => {
    const listener = () => setAuthRequired(true)
    window.addEventListener(UNAUTHORIZED_EVENT, listener)
    return () => window.removeEventListener(UNAUTHORIZED_EVENT, listener)
  }, [])
  const [initialState] = useState(initialAppState)
  const [view, setView] = useState<View>(initialState.view)
  const [linkageContext, setLinkageContext] = useState<LinkageContext>(initialState.linkageContext)
  const [linkageSourceView, setLinkageSourceView] = useState<LinkageSourceView | null>(initialState.sourceView)
  const [quickTarget, setQuickTarget] = useState<LinkageQuickTarget | null>(null)
  const [quickPanelMounted, setQuickPanelMounted] = useState(false)
  const [monitorMounted, setMonitorMounted] = useState(initialState.view === 'monitor')
  const [focusMounted, setFocusMounted] = useState(initialState.view === 'focus')
  const quickReturnFocusRef = useRef<HTMLElement | null>(null)
  const [sourcePages, setSourcePages] = useState({ monitor: 1, constituent: 1 })
  const sourcePagesRef = useRef(sourcePages)
  const focusScrollRef = useRef(0)
  const lastMonitorRefreshRef = useRef(0)
  const stockDateTouchedRef = useRef(false)
  const qualityDateTouchedRef = useRef(false)
  const focusDateTouchedRef = useRef(false)
  const [boardType, setBoardType] = useState<BoardType>('industry')
  const [selectedCodes, setSelectedCodes] = useState<Record<BoardType, string>>({ industry: '', concept: '' })
  const selectedCode = selectedCodes[boardType]
  const [mobilePane, setMobilePane] = useState<'ranks' | 'trend'>('ranks')
  const [query, setQuery] = useState('')
  const [sort, setSort] = useState<SortState<MonitorSortKey>>({ key: 'rank', direction: 'asc' })
  const [metric, setMetric] = useState<Metric>('dark_money')
  const [secondaryMetric, setSecondaryMetric] = useState<Metric | 'none'>('main_money_inflow')
  const [autoRefresh, setAutoRefresh] = useState(true)
  const [refreshSeconds, setRefreshSeconds] = useState(60)
  const [qualityDate, setQualityDate] = useState('')
  const [qualityScope, setQualityScope] = useState('')
  const [focusRequest, setFocusRequest] = useState<FocusScanRequest>(DEFAULT_FOCUS_REQUEST)
  const [historyFrom, setHistoryFrom] = useState('')
  const [historyDate, setHistoryDate] = useState('')
  const [historyAt, setHistoryAt] = useState('15:00')
  const [historyCode, setHistoryCode] = useState('')
  const [stockDate, setStockDate] = useState('')
  const [stockQuery, setStockQuery] = useState('')
  const [stockSort, setStockSort] = useState<SortState<keyof RankRecord>>({ key: 'rank', direction: 'asc' })
  const [stockPage, setStockPage] = useState(1)
  const [debouncedStockQuery, setDebouncedStockQuery] = useState('')

  useEffect(() => {
    sourcePagesRef.current = sourcePages
  }, [sourcePages])

  useEffect(() => {
    if (quickTarget) {
      setQuickPanelMounted(true)
    }
  }, [quickTarget])

  useEffect(() => {
    if (view === 'monitor') {
      setMonitorMounted(true)
    }
    if (view === 'focus') {
      setFocusMounted(true)
    }
  }, [view])

  const handleSourcePagesChange = useCallback((pages: { monitor: number; constituent: number }) => {
    sourcePagesRef.current = pages
    setSourcePages((current) =>
      current.monitor === pages.monitor && current.constituent === pages.constituent
        ? current
        : pages,
    )
  }, [])

  const refreshInterval = useMemo(() => autoRefresh ? jitterInterval(refreshSeconds * 1000) : false, [autoRefresh, refreshSeconds])
  // While the Token Gate is shown every query keeps polling into 401s (and
  // the retry doubles them), needlessly consuming the backend rate budget;
  // gate all queries on !authRequired.
  const statusQuery = useQuery({ queryKey: ['system-status'], queryFn: async ({ signal }) => (await api.status(signal)).data as SystemStatus, enabled: !authRequired })
  const latestTradingDay = statusQuery.data?.latest_trading_day ?? ''
  const rankQuery = useQuery({ queryKey: ['latest', boardType], queryFn: async ({ signal }) => { const started = performance.now(); const result = await api.latest(boardType, signal); return { records: result.data ?? [], previousDate: result.meta?.previous_trade_date ?? '', requestMs: Math.round(performance.now() - started) } }, enabled: !authRequired })
  useEffect(() => {
    if (rankQuery.dataUpdatedAt > lastMonitorRefreshRef.current) {
      lastMonitorRefreshRef.current = rankQuery.dataUpdatedAt
    }
  }, [rankQuery.dataUpdatedAt])
  const records = useMemo(() => rankQuery.data?.records ?? [], [rankQuery.data?.records])
  const selected = records.find((item) => item.code === selectedCode) ?? records[0]
  const selectedId = selected?.code ?? ''
  const monitorDate = selected?.trade_date ?? records[0]?.trade_date ?? latestTradingDay
  const staleSnapshot = Boolean(records.length && latestTradingDay && monitorDate !== latestTradingDay)
  const nonTradingToday = statusQuery.data?.trading_day === false
  const previousDate = rankQuery.data?.previousDate ?? ''
  const previousCloseQuery = useQuery({
    queryKey: ['monitor-previous-close', boardType, previousDate],
    queryFn: ({ signal }) => api.boardDailyClose(boardType, previousDate, signal),
    enabled: !authRequired && view === 'monitor' && records.length > 0 && Boolean(previousDate),
    staleTime: 5 * 60_000,
  })
  const rankChanges = useMemo(() => compareControlRanks(records, previousCloseQuery.isError ? undefined : previousCloseQuery.data, boardType), [records, previousCloseQuery.data, previousCloseQuery.isError, boardType])
  const intradayQuery = useQuery({
    queryKey: ['intraday', boardType, selectedId, monitorDate],
    queryFn: async ({ signal }) => (await api.intraday(boardType, selectedId, monitorDate, signal)).data ?? [],
    enabled: !authRequired && Boolean(selectedId && monitorDate) && view === 'monitor',
  })
  const boardQuotesQuery = useQuery({
    queryKey: ['board-quotes', boardType, selectedId, monitorDate],
    queryFn: async ({ signal }) => api.boardQuotes(boardType, selectedId, monitorDate, signal),
    enabled: !authRequired && Boolean(selectedId && monitorDate) && view === 'monitor',
    // Re-selecting a recently visited board must still request a fresh quote.
    staleTime: 0,
    refetchInterval: (query) => quoteRefreshInterval(query.state.data?.meta, query.state.status === 'error'),
    refetchIntervalInBackground: false,
  })
  const historyToday = getShanghaiDateString()
  const historyArchiveStart = shiftISODate(historyToday, -365)
  const historyArchiveDaysQuery = useQuery({
    queryKey: ['history-archive-days', historyArchiveStart, historyToday],
    queryFn: async ({ signal }) => (await api.tradingDays(historyArchiveStart, historyToday, signal)).data ?? [],
    enabled:
      !authRequired &&
      (view === 'history' || view === 'stocks' || view === 'focus' || view === 'quality'),
    staleTime: 5 * 60_000,
  })
  const historyArchiveDays = useMemo(() => historyArchiveDaysQuery.data ?? [], [historyArchiveDaysQuery.data])
  const latestArchivedHistoryDay = latestArchivedDay(historyArchiveDays)
  const trendQuery = useQuery({
    queryKey: ['trend', boardType, historyCode, historyFrom, historyDate],
    queryFn: async ({ signal }) => (await api.trend(boardType, historyCode, historyFrom, historyDate, undefined, signal)).data ?? [],
    enabled: !authRequired && Boolean(historyCode && historyFrom && historyDate && historyFrom <= historyDate) && view === 'history',
  })
  const historyRanksQuery = useQuery({
    queryKey: ['history-ranks', boardType, historyDate, historyAt],
    queryFn: async ({ signal }) => (await api.rankAt(boardType, historyDate, historyAt, signal)).data ?? [],
    enabled: !authRequired && view === 'history' && Boolean(historyDate),
  })
  const historyStartDate = firstArchivedDayInRange(historyArchiveDays, historyFrom, historyDate)
  const historyStartRanksQuery = useQuery({
    queryKey: ['history-start-ranks', boardType, historyStartDate, historyAt],
    queryFn: async ({ signal }) => (await api.rankAt(boardType, historyStartDate, historyAt, signal)).data ?? [],
    enabled: !authRequired && view === 'history' && Boolean(historyStartDate),
  })
  const stocksQuery = useQuery({
    queryKey: ['daily-close', stockDate, debouncedStockQuery, stockSort.key, stockSort.direction, stockPage],
    queryFn: async ({ signal }) => api.dailyClose('stock', stockDate, debouncedStockQuery, stockSort.key, stockSort.direction, stockPage, 100, undefined, signal),
    enabled: !authRequired && view === 'stocks' && Boolean(stockDate),
    placeholderData: (previous) => previous,
  })
  const qualityQuery = useQuery({ queryKey: ['quality', qualityDate], queryFn: async ({ signal }) => api.quality(qualityDate, signal), enabled: !authRequired && view === 'quality' && Boolean(qualityDate) })
  const runsQuery = useQuery({ queryKey: ['runs', qualityDate], queryFn: async ({ signal }) => (await api.runs(qualityDate, signal)).data ?? [], enabled: !authRequired && view === 'quality' && Boolean(qualityDate) })
  const focusScan = useMutation({
    mutationFn: async (request: FocusScanRequest) => (await api.focusScan(request)).data as FocusResult,
  })
  const monitorLinkageAsOf = resolveMonitorResearchAsOf(statusQuery.data, previousDate)
  const focusLinkageAsOf = resolveHistoricalLinkageAsOf(focusScan.data?.as_of ?? focusRequest.as_of)
  const stockLinkageAsOf = resolveHistoricalLinkageAsOf(stockDate)

  useEffect(() => {
    if (authRequired || refreshInterval === false || view !== 'monitor') return
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'visible') {
        lastMonitorRefreshRef.current = Date.now()
        void refreshMonitorQueries(queryClient, false, 'active')
      }
    }, refreshInterval)
    return () => window.clearInterval(timer)
  }, [authRequired, refreshInterval, queryClient, view])

  useEffect(() => {
    const onVisible = () => {
      if (
        document.visibilityState === 'visible' &&
        !authRequired &&
        view === 'monitor' &&
        shouldRefreshMonitorOnVisible(lastMonitorRefreshRef.current)
      ) {
        lastMonitorRefreshRef.current = Date.now()
        void refreshMonitorQueries(queryClient, false, 'active')
      }
    }
    document.addEventListener('visibilitychange', onVisible)
    return () => document.removeEventListener('visibilitychange', onVisible)
  }, [queryClient, authRequired, view])

  const preferredCompletedCloseDay = useMemo(() => {
    const status = statusQuery.data
    const explicitCloseAsOf = (status as { daily_close_as_of?: string } | undefined)?.daily_close_as_of
    if (explicitCloseAsOf) return explicitCloseAsOf
    if (latestArchivedHistoryDay) return latestArchivedHistoryDay
    if (status?.trading_day && status.market_status !== 'closed') {
      return status.event_research_as_of || previousDate || latestTradingDay
    }
    return latestTradingDay
  }, [statusQuery.data, latestArchivedHistoryDay, previousDate, latestTradingDay])

  useEffect(() => {
    if (!preferredCompletedCloseDay) return
    setStockDate((current) => (!stockDateTouchedRef.current || !current ? preferredCompletedCloseDay : current))
    setQualityDate((current) => (!qualityDateTouchedRef.current || !current ? preferredCompletedCloseDay : current))
    setFocusRequest((current) =>
      !focusDateTouchedRef.current || !current.as_of
        ? { ...current, as_of: preferredCompletedCloseDay }
        : current,
    )
  }, [preferredCompletedCloseDay])

  useEffect(() => {
    if (!latestArchivedHistoryDay || historyDate) return
    setHistoryDate(latestArchivedHistoryDay)
    setHistoryFrom((current) => current || firstArchivedDayInRange(historyArchiveDays, shiftISODate(latestArchivedHistoryDay, -30), latestArchivedHistoryDay) || latestArchivedHistoryDay)
  }, [latestArchivedHistoryDay, historyDate, historyArchiveDays])

  useEffect(() => {
    if (historyFrom && historyDate && historyFrom > historyDate) setHistoryFrom(historyDate)
  }, [historyFrom, historyDate])

  useEffect(() => {
    if (initialState.linkageContext.asOf) {
      return
    }
    const preferredDate = resolveMonitorResearchAsOf(statusQuery.data, previousDate)
    if (!preferredDate) {
      return
    }
    setLinkageContext((current) => current.asOf ? current : { ...current, asOf: preferredDate })
  }, [initialState.linkageContext.asOf, previousDate, statusQuery.data])

  const syncURL = useCallback((nextView: View, nextContext: LinkageContext, nextSource: LinkageSourceView | null, mode: 'push' | 'replace') => {
    if (nextView === 'linkage' && !nextContext.asOf) {
      return
    }
    const params = buildViewSearchParams(nextView, nextContext, nextSource)
    const nextSearch = params.toString()
    const currentSearch = window.location.search.replace(/^\?/, '')
    if (nextSearch === currentSearch) {
      return
    }
    const nextURL = nextView === 'linkage'
      ? applyLinkageURL(window.location.href, nextContext, nextSource ?? undefined)
      : `${window.location.pathname}?${nextSearch}`
    if (mode === 'push') {
      window.history.pushState(window.history.state, '', nextURL)
    } else {
      window.history.replaceState(window.history.state, '', nextURL)
    }
  }, [])

  useEffect(() => {
    syncURL(view, linkageContext, linkageSourceView, 'replace')
  }, [view, linkageContext, linkageSourceView, syncURL])

  useEffect(() => {
    const restoreFromHistory = () => {
      const params = new URLSearchParams(window.location.search)
      const requestedView = params.get('view')
      const nextView: View = requestedView === 'focus' || requestedView === 'linkage' || requestedView === 'history' || requestedView === 'stocks' || requestedView === 'quality'
        ? requestedView
        : 'monitor'
      const nextContext = readLinkageContext(params)
      const source = nextView === 'linkage' ? params.get('source') : null
      setView(nextView)
      if (nextView === 'monitor') {
        setMonitorMounted(true)
      }
      if (nextView === 'focus') {
        setFocusMounted(true)
      }
      if (nextContext) {
        setLinkageContext(nextContext)
      }
      setLinkageSourceView(isLinkageSourceView(source) ? source : null)
      setQuickTarget(null)
      const appScroll = window.history.state?.appScroll as AppScrollState | undefined
      if (appScroll) {
        if (nextView === 'monitor') {
          setSourcePages({
            monitor: appScroll.monitorPage ?? 1,
            constituent: appScroll.constituentPage ?? 1,
          })
          window.requestAnimationFrame(() => {
            if (appScroll.scrollToConstituents) {
              document.querySelector('.constituent-panel')?.scrollIntoView({ block: 'start' })
            } else {
              window.scrollTo({ top: appScroll.scrollY ?? 0 })
            }
          })
        } else if (nextView === 'focus') {
          window.requestAnimationFrame(() =>
            window.scrollTo({ top: appScroll.focusScrollY ?? appScroll.scrollY ?? 0 }),
          )
        } else if (nextView === 'stocks') {
          if (appScroll.stockDate) {
            stockDateTouchedRef.current = true
            setStockDate(appScroll.stockDate)
          }
          if (appScroll.stockQuery !== undefined) {
            setStockQuery(appScroll.stockQuery)
            setDebouncedStockQuery(appScroll.stockQuery.trim())
          }
          if (appScroll.stockPage) {
            setStockPage(appScroll.stockPage)
          }
          window.requestAnimationFrame(() => window.scrollTo({ top: appScroll.scrollY ?? 0 }))
        } else {
          window.requestAnimationFrame(() => window.scrollTo({ top: appScroll.scrollY ?? 0 }))
        }
      }
    }
    window.addEventListener('popstate', restoreFromHistory)
    return () => window.removeEventListener('popstate', restoreFromHistory)
  }, [])

  const navigateToView = (
    nextView: View,
    options?: {
      context?: LinkageContext
      source?: LinkageSourceView | null
      replace?: boolean
      appScroll?: AppScrollState
      outgoingScroll?: AppScrollState
      fromInAppSource?: boolean
    },
  ) => {
    if (view === 'focus') {
      focusScrollRef.current = window.scrollY
    }
    const nextContext = options?.context ?? linkageContext
    const nextSource = options?.source === undefined
      ? (nextView === 'linkage' && linkageContext.stockCode ? linkageSourceView : null)
      : options.source
    const params = buildViewSearchParams(nextView, nextContext, nextSource)
    const method = options?.replace ? 'replaceState' : 'pushState'
    const currentScroll: AppScrollState = {
      scrollY: window.scrollY,
      scrollToConstituents: false,
      monitorPage: sourcePagesRef.current.monitor,
      constituentPage: sourcePagesRef.current.constituent,
      focusScrollY: view === 'focus' ? window.scrollY : focusScrollRef.current,
      stockDate,
      stockPage,
      stockQuery,
    }
    if (nextView !== view) {
      window.history.replaceState(
        { ...window.history.state, view, appScroll: options?.outgoingScroll ?? currentScroll },
        '',
        window.location.href,
      )
    }
    window.history[method](
      {
        view: nextView,
        fromInAppSource: options?.fromInAppSource ?? false,
        appScroll: options?.appScroll ?? { ...currentScroll, scrollY: 0, scrollToConstituents: false },
      },
      '',
      `${window.location.pathname}?${params.toString()}`,
    )
    setView(nextView)
    if (nextView === 'monitor') {
      setMonitorMounted(true)
    }
    if (nextView === 'focus') {
      setFocusMounted(true)
    }
    setLinkageContext(nextContext)
    setLinkageSourceView(nextSource)
  }

  const returnToSourcePage = () => {
    const sourceView = linkageSourceView
    if (!sourceView) {
      navigateToView('monitor')
      return
    }
    if (window.history.state?.fromInAppSource === true && window.history.length > 1) {
      window.history.back()
      return
    }
    const appScroll: AppScrollState = {
      monitorPage: sourcePagesRef.current.monitor,
      constituentPage: sourcePagesRef.current.constituent,
      focusScrollY: focusScrollRef.current,
      stockDate,
      stockPage,
      stockQuery,
    }
    navigateToView(sourceView, {
      source: null,
      replace: true,
      appScroll,
    })
    if (sourceView === 'monitor') {
      window.requestAnimationFrame(() => {
        document.querySelector('.constituent-panel')?.scrollIntoView({ block: 'start' })
      })
    } else if (sourceView === 'focus') {
      window.requestAnimationFrame(() => window.scrollTo({ top: appScroll.focusScrollY ?? 0 }))
    }
  }

  useEffect(() => {
    if (records.length && !records.some((item) => item.code === selectedCode)) {
      setSelectedCodes((current) => ({ ...current, [boardType]: records[0].code }))
    }
  }, [records, selectedCode, boardType])

  useEffect(() => {
    const available = historyRanksQuery.data ?? []
    if (!available.length || !historyStartDate || !historyStartRanksQuery.data) return
    if (historyCode && available.some((item) => item.code === historyCode)) return
    const startCodes = new Set((historyStartRanksQuery.data ?? []).map((item) => item.code))
    const common = available.find((item) => startCodes.has(item.code))
    setHistoryCode((common ?? available[0]).code)
  }, [historyRanksQuery.data, historyStartDate, historyStartRanksQuery.data, historyCode])

  useEffect(() => {
    const trimmed = stockQuery.trim()
    if (trimmed === debouncedStockQuery) return
    const timer = window.setTimeout(() => {
      setDebouncedStockQuery(trimmed)
      setStockPage(1)
    }, 300)
    return () => window.clearTimeout(timer)
  }, [stockQuery, debouncedStockQuery])

  const visibleRecords = useMemo(() => {
    const normalized = query.trim().toLowerCase()
    return records.filter((item) => matchesSearchText(item.name, normalized) || matchesSearchText(item.code, normalized))
      .sort((a, b) => compareMonitorRecords(a, b, sort, rankChanges))
  }, [records, query, sort, rankChanges])

  const onSort = (key: MonitorSortKey) => setSort((current) => ({ key, direction: current.key === key ? (current.direction === 'asc' ? 'desc' : 'asc') : key === 'control_rate' ? 'desc' : 'asc' }))
  const refreshAll = () => {
    if (!authRequired) {
      lastMonitorRefreshRef.current = Date.now()
      void refreshMonitorQueries(queryClient, true, 'active')
    }
  }
  const setSelectedCode = (code: string) => {
    setSelectedCodes((current) => ({ ...current, [boardType]: code }))
    // Clicking the already-selected row does not change the query key. It is
    // nevertheless an explicit request to update that board's constituents.
    void queryClient.invalidateQueries({ queryKey: ['board-quotes', boardType, code, monitorDate], exact: true }, { cancelRefetch: false })
  }
  const historicalSelected = (historyRanksQuery.data ?? []).find((item) => item.code === historyCode) ?? historyRanksQuery.data?.[0]
  const stockRecords = stocksQuery.data?.data ?? []
  const stockMeta = stocksQuery.data?.meta
  const onStockSort = (key: keyof RankRecord) => { setStockSort((current) => ({ key, direction: current.key === key && current.direction === 'asc' ? 'desc' : 'asc' })); setStockPage(1) }
  const openQuickLinkage = (
    target: { code: string; name: string },
    source: LinkageSourceView,
    event: React.MouseEvent<HTMLButtonElement>,
  ) => {
    event.stopPropagation()
    quickReturnFocusRef.current = event.currentTarget
    sourcePagesRef.current = sourcePages
    if (source === 'focus') {
      focusScrollRef.current = window.scrollY
    }
    setQuickTarget({
      ...target,
      asOf: sourceLinkageAsOf(source, {
        monitorAsOf: monitorLinkageAsOf,
        focusAsOf: focusLinkageAsOf,
        stockAsOf: stockLinkageAsOf,
      }),
      source,
    })
  }
  const closeQuickLinkage = () => {
    setQuickTarget(null)
    window.requestAnimationFrame(() => quickReturnFocusRef.current?.focus())
  }
  const openFullLinkage = (nextContext: LinkageContext, source: LinkageSourceView) => {
    setQuickTarget(null)
    const sourceScroll: AppScrollState = {
      scrollY: window.scrollY,
      scrollToConstituents: source === 'monitor',
      monitorPage: sourcePagesRef.current.monitor,
      constituentPage: sourcePagesRef.current.constituent,
      focusScrollY: focusScrollRef.current,
      stockDate,
      stockPage,
      stockQuery,
    }
    navigateToView('linkage', {
      context: nextContext,
      source,
      fromInAppSource: true,
      outgoingScroll: sourceScroll,
      appScroll: { ...sourceScroll, scrollY: 0, scrollToConstituents: false },
    })
  }

  if (authRequired) {
    return <TokenGate onAuthenticated={() => { setAuthRequired(false); void queryClient.invalidateQueries() }} />
  }

  return <div className="app-shell">
    <header className="topbar">
      <div className="brand-lockup"><div className="brand-mark"><Activity size={18} /></div><div><strong>ShadowFlow 暗流</strong><span>板块资金监控台</span></div></div>
      <div className="topbar-actions">
        <MarketStatus status={statusQuery.data} />
        <div className={`live-chip ${staleSnapshot ? 'stale' : ''}`}><span className={`live-dot ${rankQuery.isFetching ? 'is-fetching' : ''}`} />{records.length ? `${nonTradingToday ? '最近交易日' : staleSnapshot ? '最近可用' : '最新'} ${(nonTradingToday || staleSnapshot) ? `${monitorDate} ` : ''}${formatShanghaiTime(records[0].snapshot_at)}` : '等待数据'}</div>
        <label className="refresh-control"><RefreshCw size={14} /><select value={refreshSeconds} onChange={(event) => setRefreshSeconds(Number(event.target.value))}><option value={30}>30 秒</option><option value={60}>60 秒</option><option value={300}>5 分钟</option></select></label>
        <button className={`icon-button ${autoRefresh ? 'active' : ''}`} title="切换自动刷新" onClick={() => setAutoRefresh((value) => !value)}>{autoRefresh ? <Wifi size={17} /> : <WifiOff size={17} />}</button>
        <button className="icon-button" title="立即刷新" onClick={refreshAll} disabled={rankQuery.isFetching}><RefreshCw size={17} className={rankQuery.isFetching ? 'spin' : ''} /></button>
      </div>
    </header>

    <main className="main-content">
      <div className="view-tabs" role="tablist">
        <button className={view === 'monitor' ? 'selected' : ''} onClick={() => navigateToView('monitor')}><Gauge size={16} />今日监控</button>
        <button className={view === 'focus' ? 'selected' : ''} onClick={() => navigateToView('focus')}><Crosshair size={16} />动态筛选</button>
        <button className={view === 'linkage' ? 'selected' : ''} onClick={() => navigateToView('linkage')}><Activity size={16} />股票联动</button>
        <button className={view === 'history' ? 'selected' : ''} onClick={() => navigateToView('history')}><LineChart size={16} />历史回看</button>
        <button className={view === 'stocks' ? 'selected' : ''} onClick={() => navigateToView('stocks')}><Table2 size={16} />收盘个股</button>
        <button className={view === 'quality' ? 'selected' : ''} onClick={() => { setQualityScope(''); navigateToView('quality') }}><Server size={16} />采集质量</button>
      </div>
      {monitorMounted && (
        <div hidden={view !== 'monitor'}>
          <MonitorView previousDate={previousDate} rankChanges={rankChanges} previousLoading={previousCloseQuery.isLoading} previousError={previousCloseQuery.error} previousAvailable={Boolean(previousCloseQuery.data?.length) && !previousCloseQuery.isError} boardType={boardType} setBoardType={setBoardType} records={visibleRecords} allRecords={records} selected={selected} selectedCode={selectedId} setSelectedCode={setSelectedCode} query={query} setQuery={setQuery} onSort={onSort} sort={sort} metric={metric} setMetric={setMetric} secondaryMetric={secondaryMetric} setSecondaryMetric={setSecondaryMetric} series={intradayQuery.data ?? []} loading={intradayQuery.isLoading} rankError={rankQuery.error} seriesError={intradayQuery.error} requestMs={rankQuery.data?.requestMs} status={statusQuery.data} tradeDate={monitorDate} staleSnapshot={staleSnapshot} mobilePane={mobilePane} setMobilePane={setMobilePane} stocks={boardQuotesQuery.data?.data ?? []} stocksLoading={boardQuotesQuery.isLoading || boardQuotesQuery.isFetching} stocksError={boardQuotesQuery.error} quoteMeta={boardQuotesQuery.data?.meta} linkageAsOf={monitorLinkageAsOf} onQuickLinkage={(stock, event) => openQuickLinkage(stock, 'monitor', event)} sourcePages={sourcePages} onSourcePagesChange={handleSourcePagesChange} />
        </div>
      )}
      {focusMounted && (
        <div hidden={view !== 'focus'}>
          <Suspense fallback={<div className="loading-block">正在加载动态筛选…</div>}>
            <LazyFocusView request={focusRequest} onScan={(value) => { focusDateTouchedRef.current = true; setFocusRequest(value); focusScan.mutate(value) }} result={focusScan.data} loading={focusScan.isPending} error={focusScan.error} linkageAsOf={focusLinkageAsOf} onQuickLinkage={(stock, event) => openQuickLinkage(stock, 'focus', event)} />
          </Suspense>
        </div>
      )}
      {view === 'linkage' && (
        <Suspense fallback={<div className="loading-block">正在加载股票联动…</div>}>
          <LazyLinkageView authRequired={authRequired} context={linkageContext} onContextChange={setLinkageContext} onBackToSource={linkageSourceView ? returnToSourcePage : undefined} onOpenQuality={() => { if (linkageContext.asOf) { qualityDateTouchedRef.current = true; setQualityDate(linkageContext.asOf); setQualityScope(linkageContext.scope); } navigateToView('quality', { source: linkageSourceView }); }} />
        </Suspense>
      )}
      {view === 'history' && <HistoryView boardType={boardType} setBoardType={setBoardType} selected={historicalSelected} historyRanks={historyRanksQuery.data ?? []} historyCode={historyCode} setHistoryCode={setHistoryCode} historyDate={historyDate} setHistoryDate={setHistoryDate} historyAt={historyAt} setHistoryAt={setHistoryAt} metric={metric} setMetric={setMetric} secondaryMetric={secondaryMetric} setSecondaryMetric={setSecondaryMetric} series={trendQuery.data ?? []} loading={trendQuery.isLoading || historyRanksQuery.isLoading || historyArchiveDaysQuery.isLoading} error={trendQuery.error ?? historyRanksQuery.error ?? historyArchiveDaysQuery.error} from={historyFrom} setFrom={setHistoryFrom} to={historyDate} historyDays={historyArchiveDays} latestHistoryDay={latestArchivedHistoryDay} historyDaysLoading={historyArchiveDaysQuery.isLoading} />}
      {view === 'stocks' && <StockView date={stockDate} setDate={(value) => { stockDateTouchedRef.current = true; setStockDate(value); setStockPage(1) }} records={stockRecords} total={stockMeta?.total ?? 0} query={stockQuery} setQuery={setStockQuery} sort={stockSort} onSort={onStockSort} page={stockPage} pages={stockMeta?.pages ?? 0} setPage={setStockPage} loading={stocksQuery.isLoading || stocksQuery.isFetching} error={stocksQuery.error} linkageAsOf={stockLinkageAsOf} onQuickLinkage={(stock, event) => openQuickLinkage(stock, 'stocks', event)} />}
      {view === 'quality' && (
        <Suspense fallback={<div className="loading-block">正在加载采集质量…</div>}>
          <LazyQualityView date={qualityDate} setDate={(value) => { qualityDateTouchedRef.current = true; setQualityDate(value) }} limitUpScope={qualityScope} setLimitUpScope={setQualityScope} quality={(qualityQuery.data?.data ?? []).filter((item): item is NonNullable<typeof item> & { rank_type: BoardType } => item.rank_type !== 'stock')} stockQuality={qualityQuery.data?.meta?.stock_archive} manifest={qualityQuery.data?.meta?.archive_manifest} runs={runsQuery.data ?? []} loading={qualityQuery.isLoading || runsQuery.isLoading} error={qualityQuery.error ?? runsQuery.error} />
        </Suspense>
      )}
    </main>
    {quickPanelMounted && (
      <Suspense fallback={null}>
        <LazyLinkageQuickPanel
          authRequired={authRequired}
          target={quickTarget ?? { code: '', name: '', asOf: '', source: 'monitor' }}
          open={Boolean(quickTarget)}
          onClose={closeQuickLinkage}
          onOpenFull={(nextContext) => {
            if (quickTarget) {
              openFullLinkage(nextContext, quickTarget.source)
            }
          }}
        />
      </Suspense>
    )}
  </div>
}

function MarketStatus({ status }: { status?: SystemStatus }) {
  const labels: Record<NonNullable<SystemStatus['market_status']>, string> = { pre_open: '盘前', open: '交易中', lunch_break: '午间休市', closed: '已收市' }
  return <div className={`market-status ${status?.market_status ?? 'closed'}`}><span className="status-dot" />{status ? labels[status.market_status] : '连接中'}</div>
}

type MonitorProps = {
  previousDate: string; rankChanges: ReadonlyMap<string, ControlRankChange>; previousLoading: boolean; previousError: Error | null; previousAvailable: boolean
	  boardType: BoardType; setBoardType: (value: BoardType) => void; records: RankRecord[]; allRecords: RankRecord[]; selected?: RankRecord; selectedCode: string; setSelectedCode: (value: string) => void; query: string; setQuery: (value: string) => void; onSort: (key: MonitorSortKey) => void; sort: SortState<MonitorSortKey>; metric: Metric; setMetric: (value: Metric) => void; secondaryMetric: Metric | 'none'; setSecondaryMetric: (value: Metric | 'none') => void; series: RankRecord[]; loading: boolean; rankError: Error | null; seriesError: Error | null; requestMs?: number; status?: SystemStatus; tradeDate: string; staleSnapshot: boolean; mobilePane: 'ranks' | 'trend'; setMobilePane: (value: 'ranks' | 'trend') => void; stocks: BoardStockQuote[]; stocksLoading: boolean; stocksError: Error | null; quoteMeta?: BoardQuoteMeta; linkageAsOf: string; onQuickLinkage: (stock: { code: string; name: string }, event: React.MouseEvent<HTMLButtonElement>) => void; sourcePages: { monitor: number; constituent: number }; onSourcePagesChange: (pages: { monitor: number; constituent: number }) => void
}

function MonitorView(props: MonitorProps) {
	  const { previousDate, rankChanges, previousLoading, previousError, previousAvailable, boardType, setBoardType, records, allRecords, selected, selectedCode, setSelectedCode, query, setQuery, onSort, sort, metric, setMetric, secondaryMetric, setSecondaryMetric, series, loading, rankError, seriesError, requestMs, status, tradeDate, staleSnapshot, mobilePane, setMobilePane, stocks, stocksLoading, stocksError, quoteMeta, linkageAsOf, onQuickLinkage, sourcePages, onSourcePagesChange } = props
  const nonTradingDay = status?.trading_day === false
  const [visibleColumns, setVisibleColumns] = useStoredColumns('shadowflow.monitor.columns.v1', MONITOR_COLUMNS)
  const show = (key: MonitorColumnKey) => visibleColumns.includes(key)
  const [page, setPage] = useState(sourcePages.monitor)
  const previousMonitorFiltersRef = useRef({ boardType, query, sortKey: sort.key, sortDirection: sort.direction })
  const pages = Math.ceil(records.length / MONITOR_PAGE_SIZE)
  const pageRecords = records.slice((page - 1) * MONITOR_PAGE_SIZE, page * MONITOR_PAGE_SIZE)
  useEffect(() => {
    const previousFilters = previousMonitorFiltersRef.current
    const filterChanged =
      previousFilters.boardType !== boardType ||
      previousFilters.query !== query ||
      previousFilters.sortKey !== sort.key ||
      previousFilters.sortDirection !== sort.direction
    previousMonitorFiltersRef.current = { boardType, query, sortKey: sort.key, sortDirection: sort.direction }
    if (!filterChanged) {
      return
    }
    setPage(1)
  }, [boardType, query, sort.key, sort.direction])
  useEffect(() => setPage((current) => Math.max(1, Math.min(current, pages || 1))), [pages])
  useEffect(() => onSourcePagesChange({ monitor: page, constituent: sourcePages.constituent }), [page, onSourcePagesChange, sourcePages.constituent])
  return <section className="workspace-grid">
    <div className="mobile-pane-tabs"><button className={mobilePane === 'ranks' ? 'active' : ''} onClick={() => setMobilePane('ranks')}><Table2 size={14} />榜单</button><button className={mobilePane === 'trend' ? 'active' : ''} onClick={() => setMobilePane('trend')}><LineChart size={14} />趋势</button></div>
    <section className={`rank-panel panel-section ${mobilePane === 'trend' ? 'mobile-hidden' : ''}`}>
      <div className="section-heading"><div><p className="eyebrow">实时榜单</p><h1>{BOARD_LABELS[boardType]}暗盘榜</h1></div><div className="section-actions"><span className="record-count">{records.length}/{allRecords.length || '--'} 条</span><ColumnPicker label="今日监控" columns={MONITOR_COLUMNS} visible={visibleColumns} onChange={setVisibleColumns} /></div></div>
      {nonTradingDay && tradeDate && <InlineNotice kind={staleSnapshot ? 'warning' : 'info'} text={staleSnapshot ? `今天不是交易日，最近交易日为 ${status.latest_trading_day}；当前仅有 ${tradeDate} 的快照。` : `今天不是交易日，当前展示 ${tradeDate} 的最近交易日数据。`} />}
      {!nonTradingDay && staleSnapshot && <InlineNotice kind="warning" text={`当前展示 ${tradeDate} 的最近可用快照，并非今日数据。`} />}
      <div className="segmented"><button className={boardType === 'industry' ? 'active' : ''} onClick={() => setBoardType('industry')}>行业</button><button className={boardType === 'concept' ? 'active' : ''} onClick={() => setBoardType('concept')}>概念</button></div>
      <label className="search-field"><Search size={16} /><input value={query} onChange={(event) => setQuery(event.target.value)} placeholder="搜索名称、代码或拼音" /><kbd>/</kbd></label>
      {rankError && <InlineNotice kind="error" text="榜单读取失败，请检查后端服务。" />}
      {show('control_rank') && <>
        <div className="rank-comparison-note"><span>控盘度排名 · {tradeDate || '当前截面'} 最新</span><span>变动基准：{previousDate ? `${previousDate} 收盘` : '上一个交易日收盘'}</span></div>
        {previousLoading && <InlineNotice kind="info" text="正在读取上一个交易日完整收盘榜…" />}
        {previousError && <InlineNotice kind="warning" text="昨收榜单读取失败或不完整，排名变化暂显示 --。" />}
        {!previousLoading && !previousError && records.length > 0 && !previousAvailable && <InlineNotice kind="info" text={previousDate ? `${previousDate} 暂无完整收盘榜，排名变化显示 --。` : '暂未取得上一交易日日期，排名变化显示 --。'} />}
      </>}
      <div className="table-wrap"><table className="rank-table"><thead><tr>
        {MONITOR_COLUMNS.filter((column) => show(column.key)).map((column) => <SortHead key={column.key} label={column.label} sortKey={column.key} sort={sort} onSort={onSort} className={column.className} />)}
      </tr></thead><tbody>{pageRecords.map((record) => {
        const turnover = derivedBoardTurnover(record)
        const control = controlRate(record)
        const controlRank = rankChanges.get(record.code)
        const currentRank = controlRank?.currentRank ?? null
        const change = controlRankChangeDisplay(controlRank, tradeDate, previousDate, previousLoading)
        return <tr key={record.code} className={selectedCode === record.code ? 'selected' : ''} onClick={() => { setSelectedCode(record.code); setMobilePane('trend') }}>
          {show('rank') && <td><span className={`rank-number rank-${record.rank}`}>{record.rank}</span></td>}
          {show('control_rank') && <td className="control-rank-cell"><span className="control-rank"><span className={`control-rank-number ${currentRank === null ? 'muted' : ''}`} title={currentRank === null ? '当前控盘度不可用' : `当前控盘度第 ${currentRank} 名`}>{currentRank ?? '--'}</span>{currentRank !== null && <span className={`rank-change ${change.tone}`} title={change.title} aria-label={change.title} tabIndex={0}>{change.label}</span>}</span></td>}
          {show('name') && <td className="rank-name-column"><strong>{record.name || '未命名'}</strong><small>{record.leader_name ? `领涨 ${record.leader_name}` : '板块'}</small></td>}
          {show('code') && <td className="muted rank-code-column">{record.code}</td>}
          {show('dark_money') && <td className={signedClass(record.dark_money)}>{formatMoney(record.dark_money)}</td>}
          {show('regular_money') && <td className={signedClass(record.regular_money)}>{formatMoney(record.regular_money)}</td>}
          {show('main_money_inflow') && <td className={`rank-main-money-column ${signedClass(record.main_money_inflow)}`}>{formatMoney(record.main_money_inflow)}</td>}
          {show('derived_turnover') && <td title="估算成交额 = |暗盘资金| ÷ 暗盘活跃度（原始小数）">{turnover !== null ? formatMoney(turnover) : '--'}</td>}
          {show('control_rate') && <td className={control === null ? 'muted' : signedClass(control)} title="控盘度 = 主力净流入（含暗盘）÷ 估算成交额 × 100">{control !== null ? formatNumber(control, 2) : '--'}</td>}
          {show('change_pct') && <td className={metricAvailable(record, 'change_pct') ? signedClass(record.change_pct) : 'muted'}>{metricAvailable(record, 'change_pct') ? `${record.change_pct > 0 ? '+' : ''}${formatNumber(record.change_pct * 100, 2)}%` : '--'}</td>}
          {show('dark_activity') && <td>{metricAvailable(record, 'dark_activity') ? `${formatNumber(record.dark_activity * 100, 2)}%` : '--'}</td>}
          {show('dark_inflow_ratio') && <td>{metricAvailable(record, 'dark_inflow_ratio') ? `${formatNumber(record.dark_inflow_ratio * 100, 2)}%` : '--'}</td>}
        </tr>
      })}</tbody></table>{!records.length && <EmptyState icon={<Table2 size={22} />} title="暂无榜单数据" detail="后端将在交易时段采集完整行业和概念榜单。" />}</div>
      {pages > 1 && <Pagination page={page} pages={pages} setPage={setPage} />}
      <div className="table-footer"><span><Check size={14} />全量{BOARD_LABELS[boardType]}榜</span><span>{requestMs !== undefined ? `${requestMs} ms · ` : ''}筛选后 {records.length} 条</span></div>
    </section>
    <section className={`trend-panel panel-section ${mobilePane === 'ranks' ? 'mobile-hidden' : ''}`}>
	  <div className="section-heading trend-heading"><div><p className="eyebrow">分钟序列</p><h2>{selected?.name ?? '选择一个板块'}</h2><span className="subline">{selected ? `${selected.code} · ${BOARD_LABELS[boardType]} · ${tradeDate} 采集至 ${formatShanghaiTime(series.at(-1)?.snapshot_at ?? selected.snapshot_at)}${series.at(-1) && shanghaiTime(series.at(-1)!.snapshot_at) === '15:00' ? '（日终快照）' : ''}` : '点击左侧榜单查看当日连续序列'}</span></div><ExportLink href={selected ? api.exportURL(boardType, selected.code, tradeDate, tradeDate) : undefined} title="导出研究数据"><Download size={15} />导出</ExportLink></div>
      <MetricToolbar metric={metric} setMetric={setMetric} secondaryMetric={secondaryMetric} setSecondaryMetric={setSecondaryMetric} />
      {seriesError && <InlineNotice kind="error" text="分钟序列读取失败，请稍后重试。" />}
	      <Chart series={series} metric={metric} secondaryMetric={secondaryMetric} loading={loading} emptyLabel={seriesError ? '分钟序列读取失败' : '选择板块后加载分钟数据'} />
	      <TrendStats selected={selected} series={series} status={status} />
	      <ConstituentPanel
        board={selected}
        boardType={boardType}
        tradeDate={tradeDate}
        stocks={stocks}
        loading={stocksLoading}
        error={stocksError}
        quoteMeta={quoteMeta}
        status={status}
        linkageAsOf={linkageAsOf}
        onQuickLinkage={onQuickLinkage}
        initialPage={sourcePages.constituent}
        onPageChange={(constituentPage) => onSourcePagesChange({ monitor: page, constituent: constituentPage })}
      />
	    </section>
  </section>
}

function ConstituentPanel({ board, boardType, tradeDate, stocks, loading, error, quoteMeta, status, linkageAsOf, onQuickLinkage, initialPage, onPageChange }: { board?: RankRecord; boardType: BoardType; tradeDate: string; stocks: BoardStockQuote[]; loading: boolean; error: Error | null; quoteMeta?: BoardQuoteMeta; status?: SystemStatus; linkageAsOf: string; onQuickLinkage: (stock: { code: string; name: string }, event: React.MouseEvent<HTMLButtonElement>) => void; initialPage: number; onPageChange: (page: number) => void }) {
  const [query, setQuery] = useState('')
  const [sort, setSort] = useState<SortState<ConstituentSortKey>>(() => constituentLimitUpSort(Boolean(quoteMeta?.limit_up_stats_available)))
  const [page, setPage] = useState(initialPage)
  const darkReady = showConstituentDarkData(stocks, quoteMeta, status)
  const limitUpReady = quoteMeta?.limit_up_stats_available === true
  const limitUpScopeLabel = quoteMeta?.limit_up_stats_scope === 'HS,GEM2STAR,ST,NEW' ? '含ST/新股' : '沪深及双创'
  useEffect(() => {
    setSort(constituentLimitUpSort(limitUpReady))
  }, [board?.code, limitUpReady])
  const displaySort = useMemo(() => constituentSort(sort, darkReady), [sort, darkReady])
  const previousConstituentFiltersRef = useRef({
    boardCode: board?.code,
    query,
    sortKey: displaySort.key,
    sortDirection: displaySort.direction,
  })
  const visibleStocks = useMemo(() => {
    const normalized = query.trim().toLowerCase()
    return stocks
      .filter((stock) => matchesSearchText(stock.stock_name, normalized) || stock.stock_code.includes(normalized))
      .sort((left, right) => compareConstituents(left, right, displaySort))
  }, [stocks, query, displaySort])
  const pages = Math.ceil(visibleStocks.length / CONSTITUENT_PAGE_SIZE)
  const pageStocks = visibleStocks.slice((page - 1) * CONSTITUENT_PAGE_SIZE, page * CONSTITUENT_PAGE_SIZE)
  useEffect(() => {
    const previousFilters = previousConstituentFiltersRef.current
    const filterChanged =
      previousFilters.boardCode !== board?.code ||
      previousFilters.query !== query ||
      previousFilters.sortKey !== displaySort.key ||
      previousFilters.sortDirection !== displaySort.direction
    previousConstituentFiltersRef.current = {
      boardCode: board?.code,
      query,
      sortKey: displaySort.key,
      sortDirection: displaySort.direction,
    }
    if (!filterChanged) {
      return
    }
    setPage(1)
  }, [board?.code, query, displaySort.key, displaySort.direction])
  useEffect(() => setPage((current) => Math.max(1, Math.min(current, pages || 1))), [pages])
  useEffect(() => onPageChange(page), [page, onPageChange])
  if (quoteMeta?.membership_excluded) {
    return <section className="constituent-panel">
      <div className="constituent-heading"><div><p className="eyebrow">级联成分股</p><h3>{board?.name ?? quoteMeta.board_code}</h3></div></div>
      <InlineNotice kind="info" text="行情/筛选标签，不纳入所属成分。" />
    </section>
  }
  const onSort = (key: ConstituentSortKey) => setSort((current) => ({ key, direction: current.key === key && current.direction === 'asc' ? 'desc' : 'asc' }))
  const quoteTime = stocks.find((stock) => stock.quote_available && stock.quote_time)?.quote_time
  const quoteReady = Boolean(quoteMeta?.quote_available && stocks.some((stock) => stock.quote_available))
  const quoteRefreshing = quoteRefreshInterval(quoteMeta, Boolean(error)) !== false
  const badgeLabel = quoteRefreshing ? '行情更新中…' : quoteReady && darkReady ? '盘后 · 暗盘榜 + 行情' : darkReady ? '盘后 · 暗盘榜已关联' : quoteReady ? `行情 ${quoteTime ? formatShanghaiTime(quoteTime) : '已更新'}` : '仅成分关系'
  const moneyNotice = status?.market_status === 'closed' ? '盘后个股资金数据尚未采集，暂仅显示行情。'
    : status?.market_status === 'pre_open' ? '盘前仅展示行情；个股暗盘及资金字段在盘后采集完成后显示。'
      : '盘中仅展示实时行情；个股暗盘及资金字段在盘后采集完成后显示。'
  return <section className="constituent-panel">
    <div className="constituent-heading"><div><p className="eyebrow">级联成分股</p><h3>{board?.name ?? '选择一个板块'} · 个股</h3><span className="subline">{board ? `${board.code} · ${BOARD_LABELS[boardType]} · ${tradeDate} 归属` : '选择板块后加载成分股'}</span>{board && <span className="subline">默认按近365日涨停次数降序 · 股性来自本地三池归档 · {limitUpScopeLabel}</span>}</div><span className={`quote-badge ${quoteReady || darkReady ? 'available' : ''}`}>{badgeLabel}</span></div>
    {quoteMeta?.quote_error && <InlineNotice kind="warning" text="实时行情更新失败，已保留可用缓存及成分股关系。" />}
    {quoteMeta?.limit_up_stats_error && <InlineNotice kind="warning" text={quoteMeta.limit_up_stats_error} />}
    {error && <InlineNotice kind="error" text="成分股读取失败，请稍后重试。" />}
    {board && !darkReady && status && <InlineNotice kind="info" text={moneyNotice} />}
    <label className="constituent-search"><Search size={14} /><input value={query} onChange={(event) => setQuery(event.target.value)} placeholder="搜索成分股、代码或拼音" /></label>
    <div className={`constituent-table-wrap ${loading ? 'is-loading' : ''}`}>
      {loading && !stocks.length ? <div className="loading-block">正在读取成分股行情…</div> : <table className="constituent-table">
        <thead><tr>
          <SortHead label="股票" sortKey="stock_name" sort={displaySort} onSort={onSort} />
          <SortHead label="代码" sortKey="stock_code" sort={displaySort} onSort={onSort} />
          <SortHead label="近365日涨停" sortKey="limit_up_seal_days" sort={displaySort} onSort={onSort} />
          <SortHead label="触板" sortKey="limit_up_touch_days" sort={displaySort} onSort={onSort} />
          <SortHead label="炸板" sortKey="limit_up_broken_days" sort={displaySort} onSort={onSort} />
          <SortHead label="封板率" sortKey="limit_up_seal_rate" sort={displaySort} onSort={onSort} />
          <SortHead label="跌停" sortKey="limit_up_down_days" sort={displaySort} onSort={onSort} />
          {darkReady && <>
            <SortHead label="暗盘排名" sortKey="dark_rank" sort={displaySort} onSort={onSort} />
            <SortHead label="暗盘资金" sortKey="dark_money" sort={displaySort} onSort={onSort} />
            <SortHead label="主力净流入（含暗盘）" sortKey="main_money_inflow" sort={displaySort} onSort={onSort} />
            <SortHead label="暗盘活跃度" sortKey="dark_activity" sort={displaySort} onSort={onSort} />
          </>}
          <SortHead label="最新价" sortKey="latest_price" sort={displaySort} onSort={onSort} />
          <SortHead label="涨跌幅" sortKey="change_pct" sort={displaySort} onSort={onSort} />
          <SortHead label="成交额" sortKey="turnover" sort={displaySort} onSort={onSort} />
          <th>联动</th>
        </tr></thead>
        <tbody>{pageStocks.map((stock) => <tr key={stock.stock_code}>
          <td><strong>{stock.stock_name || '未命名'}</strong></td>
          <td className="stock-code">{stock.stock_code}</td>
          <td className="limit-up-seal-cell"><strong>{stock.limit_up_stats_available ? stock.limit_up_seal_days : '--'}</strong></td>
          <td>{stock.limit_up_stats_available ? stock.limit_up_touch_days : '--'}</td>
          <td>{stock.limit_up_stats_available ? stock.limit_up_broken_days : '--'}</td>
          <td>{stock.limit_up_stats_available ? formatLimitUpRate(constituentLimitUpRate(stock)) : '--'}</td>
          <td>{stock.limit_up_stats_available ? stock.limit_up_down_days : '--'}</td>
          {darkReady && <>
            <td>{stock.dark_data_available ? stock.dark_rank : '--'}</td>
            <td className={stock.dark_data_available ? signedClass(stock.dark_money) : 'muted'}>{stock.dark_data_available ? formatMoney(stock.dark_money) : '--'}</td>
            <td className={stock.dark_data_available ? signedClass(stock.main_money_inflow) : 'muted'}>{stock.dark_data_available ? formatMoney(stock.main_money_inflow) : '--'}</td>
            <td>{stock.dark_data_available ? `${formatNumber(stock.dark_activity * 100, 2)}%` : '--'}</td>
          </>}
          <td>{stock.quote_available ? formatNumber(stock.latest_price, 2) : '--'}</td>
          <td className={stock.quote_available ? signedClass(stock.change_pct) : 'muted'}>{stock.quote_available ? `${stock.change_pct > 0 ? '+' : ''}${formatNumber(stock.change_pct * 100, 2)}%` : '--'}</td>
          <td>{stock.quote_available ? formatMoney(stock.turnover) : '--'}</td>
          <td className="linkage-entry-cell">
            <button
              type="button"
              className="linkage-entry-button"
              disabled={!linkageAsOf}
              title={linkageAsOf ? `查看 ${stock.stock_name} 近365日联动与股性（样本截止 ${linkageAsOf}）` : '上一交易日尚未确定'}
              onClick={(pointerEvent) => {
                pointerEvent.stopPropagation()
                onQuickLinkage({ code: stock.stock_code, name: stock.stock_name }, pointerEvent)
              }}
            >
              联动/股性
            </button>
          </td>
        </tr>)}</tbody>
      </table>}
      {!loading && !visibleStocks.length && <EmptyState icon={<Table2 size={19} />} title="暂无成分股" detail={board ? '当前截面日没有可展示的归属关系。' : '选择板块后查看成分股。'} />}
    </div>
    {pages > 1 && <Pagination page={page} pages={pages} setPage={setPage} compact />}
    <div className="constituent-footer"><span>{visibleStocks.length}{query ? ` / ${stocks.length}` : ''} 只</span><span>{limitUpReady ? `近365日三池归档 ${quoteMeta?.limit_up_stats_first_date ?? '--'} ~ ${quoteMeta?.limit_up_stats_latest_date ?? '--'} · 完整样本日 ${quoteMeta?.limit_up_stats_observed_days ?? 0} 天 · 封板率 = 收盘涨停日 / 触板日` : '近365日涨停事件归档暂不可用'}</span><span>{darkReady ? `暗盘榜 ${quoteMeta?.dark_data_count ?? 0} 只 · 暗盘活跃度 = |暗盘资金| / 成交额` : quoteRefreshing ? '正在查询最新价、涨跌幅和成交额…' : quoteReady ? '行情来自东方财富最新快照' : '行情服务未返回数据'}</span></div>
  </section>
}

function SortHead<Key extends string>({ label, sortKey, sort, onSort, className }: { label: string; sortKey: Key; sort: SortState<Key>; onSort: (key: Key) => void; className?: string }) {
  const active = sort.key === sortKey
  return <th className={className} aria-sort={active ? (sort.direction === 'asc' ? 'ascending' : 'descending') : 'none'}><button className={`sort-button ${active ? 'active' : ''}`} onClick={() => onSort(sortKey)}>{label}<ChevronDown size={13} className={active && sort.direction === 'asc' ? 'flipped' : ''} /></button></th>
}

function MetricToolbar({ metric, setMetric, secondaryMetric, setSecondaryMetric, metrics = METRICS }: { metric: Metric; setMetric: (value: Metric) => void; secondaryMetric: Metric | 'none'; setSecondaryMetric: (value: Metric | 'none') => void; metrics?: Metric[] }) {
  // Switching the primary metric onto the current overlay must demote the
  // overlay: otherwise the overlay <select> holds a value absent from its
  // option list (rendered blank) and the chart draws two identical series.
  const changeMetric = (value: Metric) => {
    setMetric(value)
    if (secondaryMetric === value) setSecondaryMetric('none')
  }
  return <div className="metric-toolbar"><label><span>主指标</span><select value={metric} onChange={(event) => changeMetric(event.target.value as Metric)}>{metrics.map((item) => <option key={item} value={item}>{METRIC_LABELS[item]}</option>)}</select></label><label><span>叠加指标</span><select value={secondaryMetric} onChange={(event) => setSecondaryMetric(event.target.value as Metric | 'none')}><option value="none">不叠加</option>{metrics.filter((item) => item !== metric).map((item) => <option key={item} value={item}>{METRIC_LABELS[item]}</option>)}</select></label></div>
}

function Chart({ series, metric, secondaryMetric, loading, emptyLabel }: { series: RankRecord[]; metric: Metric; secondaryMetric: Metric | 'none'; loading: boolean; emptyLabel: string }) {
  const [element, setElement] = useState<HTMLDivElement | null>(null)
  const handleRef = useRef<import('./chartRuntime').LineChartHandle | null>(null)
  const elementRef = useRef<HTMLDivElement | null>(null)
  useEffect(() => {
	if (!element || !series.length) return
	let cancelled = false
	const intervalMinutes = isFiveMinuteSeries(series) ? 5 : 1
	const points = completeTimeline(series, intervalMinutes)
	const primaryValues = continuousMetricValues(points, metric, chartMetricValue)
	const secondaryValues = secondaryMetric === 'none' ? [] : continuousMetricValues(points, secondaryMetric, chartMetricValue)
	const options = { points, primaryValues, secondaryValues, metric, secondaryMetric }
	void import('./chartRuntime').then(({ createLineChart }) => {
	  if (cancelled) return
	  // Reuse the live instance when only the data changed: disposing and
	  // re-initializing on every poll flashed the chart and reset tooltip
	  // state once a minute.
	  if (handleRef.current && elementRef.current === element) {
		handleRef.current.update(options)
		return
	  }
	  handleRef.current?.dispose()
	  elementRef.current = element
	  handleRef.current = createLineChart(element, options)
	})
	return () => { cancelled = true }
  }, [element, series, metric, secondaryMetric])
  useEffect(() => () => { handleRef.current?.dispose(); handleRef.current = null; elementRef.current = null }, [])
  return <div className="chart-frame">{loading && <div className="chart-overlay">正在读取分钟序列…</div>}{!loading && !series.length && <EmptyState icon={<BarChart3 size={24} />} title={emptyLabel} detail="盘中数据按分钟积累；盘后保留 48 个五分钟资金点。" />}{series.length > 0 && <div className="chart-canvas" ref={setElement} />}</div>
}

function completeTimeline(series: RankRecord[], intervalMinutes: number) {
  const byTime = new Map(series.map((item) => [shanghaiDateTimeKey(item.snapshot_at), item]))
  const tradeDates = [...new Set(series.map((item) => item.trade_date))]
  const multiDay = tradeDates.length > 1
  const points: Array<{ label: string; record: RankRecord | null }> = []
  // Judge the 15:00 close per trade date: one day having a close point must
  // not append an empty 15:00 slot to every other day in a multi-day trend.
  const closeDates = new Set(series.filter((item) => shanghaiTime(item.snapshot_at) === '15:00').map((item) => item.trade_date))
  for (const date of tradeDates) {
    const ranges = intervalMinutes === 1 ? [['09:31', '11:30'], ['13:01', '15:00']] : [['09:35', '11:30'], ['13:05', closeDates.has(date) ? '15:00' : '14:55']]
    for (const [start, end] of ranges) {
      let current = new Date(`${date}T${start}:00+08:00`)
      const finish = new Date(`${date}T${end}:00+08:00`)
      while (current <= finish) {
        const key = current.toLocaleString('sv-SE', { timeZone: 'Asia/Shanghai', hour12: false }).slice(0, 16)
        const time = key.slice(11, 16)
        points.push({ label: multiDay ? `${key.slice(5, 10)} ${time}` : time, record: byTime.get(key.replace(' ', 'T')) ?? null })
        current = new Date(current.getTime() + intervalMinutes * 60000)
      }
    }
  }
  return points
}

function TrendStats({ selected, series, status }: { selected?: RankRecord; series: RankRecord[]; status?: SystemStatus }) {
  const first = series[0]
  const last = series.at(-1)
  const delta = first?.money_available && last?.money_available ? metricValue(last, 'dark_money') - metricValue(first, 'dark_money') : Number.NaN
	const fiveMinuteSeries = series.length > 0 && isFiveMinuteSeries(series)
	const expectedPoints = fiveMinuteSeries ? 48 : 240
  return <div className="stat-strip"><div><span>当前排名</span><strong>{selected?.rank ?? '--'}</strong></div><div><span>暗盘资金</span><strong className={signedClass(selected?.dark_money ?? 0)}>{selected ? formatMoney(selected.dark_money) : '--'}</strong></div><div><span>日内变化</span><strong className={signedClass(delta)}>{series.length ? `${delta > 0 ? '+' : ''}${formatMoney(delta)}` : '--'}</strong></div><div><span>有效点数</span><strong>{series.length || '--'}<small> / {expectedPoints}</small></strong></div><div><span>市场状态</span><strong>{status?.market_status === 'open' ? '交易中' : status?.market_status === 'lunch_break' ? '午休' : '已收市'}</strong></div></div>
}

function HistoryView({ boardType, setBoardType, selected, historyRanks, historyCode, setHistoryCode, historyDate, setHistoryDate, historyAt, setHistoryAt, metric, setMetric, secondaryMetric, setSecondaryMetric, series, loading, error, from, setFrom, to, historyDays, latestHistoryDay, historyDaysLoading }: { boardType: BoardType; setBoardType: (value: BoardType) => void; selected?: RankRecord; historyRanks: RankRecord[]; historyCode: string; setHistoryCode: (value: string) => void; historyDate: string; setHistoryDate: (value: string) => void; historyAt: string; setHistoryAt: (value: string) => void; metric: Metric; setMetric: (value: Metric) => void; secondaryMetric: Metric | 'none'; setSecondaryMetric: (value: Metric | 'none') => void; series: RankRecord[]; loading: boolean; error: Error | null; from: string; setFrom: (value: string) => void; to: string; historyDays: string[]; latestHistoryDay: string; historyDaysLoading: boolean }) {
  const historyOptions = useMemo(() => historyRanks.map((item) => ({ value: item.code, name: item.name, code: item.code })), [historyRanks])
  const archivedDayCount = historyDays.filter((day) => day >= from && day <= historyDate).length
  const unavailableDay = Boolean(historyDate && latestHistoryDay && historyDate > latestHistoryDay)
  const emptyNotice = unavailableDay
    ? `所选 ${historyDate} 没有已归档的历史数据，最近可用交易日为 ${latestHistoryDay}。`
    : historyDate && !historyRanks.length && !loading
      ? `${historyDate} 没有完整的${historyAt === '15:00' ? '日终榜单' : ` ${historyAt} 快照`}；请改选有数据的交易日。`
      : ''
	useEffect(() => {
		if (!RESEARCH_METRICS.includes(metric)) setMetric('dark_money')
		if (secondaryMetric !== 'none' && !RESEARCH_METRICS.includes(secondaryMetric)) {
			// Pick a research metric that differs from the primary; hardcoding one
			// could collide with it and duplicate the series in the chart.
			setSecondaryMetric(RESEARCH_METRICS.find((item) => item !== metric) ?? 'none')
		}
	}, [metric, secondaryMetric, setMetric, setSecondaryMetric])
	  return <section className="history-page panel-section"><div className="section-heading"><div><p className="eyebrow">研究数据</p><h1>板块趋势回看</h1><span className="subline">交易日决定查看哪一天的榜单和日终快照；趋势起点决定资金曲线向前回看多远，趋势终点固定跟随所选交易日。</span></div><div className="section-actions"><ExportLink href={selected ? api.exportURL(boardType, selected.code, from, to) : undefined}><Download size={15} />研究序列</ExportLink><ExportLink href={api.dailyCloseExportURL(historyDate)}><Download size={15} />日终三榜</ExportLink></div></div><div className="history-controls"><label>榜单<select value={boardType} onChange={(event) => setBoardType(event.target.value as BoardType)}><option value="industry">行业</option><option value="concept">概念</option></select></label><label>交易日<select value={historyDate} onChange={(event) => setHistoryDate(event.target.value)} disabled={historyDaysLoading || !latestHistoryDay} aria-label="交易日">{historyDays.slice().reverse().map((day) => <option key={day} value={day}>{day}{day === latestHistoryDay ? '（最近归档）' : ''}</option>)}</select></label><label>快照<select value={historyAt} onChange={(event) => setHistoryAt(event.target.value)}><option value="09:35">09:35</option><option value="10:00">10:00</option><option value="11:30">11:30</option><option value="13:05">13:05</option><option value="14:00">14:00</option><option value="15:00">15:00（日终截面）</option></select></label><label>板块<BoardCombobox value={historyCode} options={historyOptions} onChange={setHistoryCode} placeholder={loading ? '正在读取历史榜单' : '输入名称、代码或拼音筛选'} /></label><label>趋势起点<input type="date" value={from} max={historyDate} onChange={(event) => setFrom(event.target.value)} aria-label="趋势起点" /></label><span className="history-hint">{selected ? `${historyAt === '15:00' ? '日终截面' : '资金点'}排名 ${selected.rank > 0 ? selected.rank : '--'} · ${selected.money_available ? formatMoney(selected.dark_money) : '--'} · 覆盖 ${archivedDayCount} 个交易日` : latestHistoryDay ? `最近归档交易日 ${latestHistoryDay}${unavailableDay ? `，当前所选日期无数据` : '，正在读取榜单'}` : historyDaysLoading ? '正在读取归档交易日' : '暂无可回看的完整归档'}</span></div>{error && <InlineNotice kind="error" text="历史数据读取失败。" />}{emptyNotice && <InlineNotice kind="warning" text={emptyNotice} />}{latestHistoryDay && historyDate < latestHistoryDay && historyAt === '15:00' && <InlineNotice kind="info" text={`当前查看历史日期 ${historyDate}；如需最新完整日终快照，请选择 ${latestHistoryDay}。`} />}<MetricToolbar metric={metric} setMetric={setMetric} secondaryMetric={secondaryMetric} setSecondaryMetric={setSecondaryMetric} metrics={RESEARCH_METRICS} /><Chart series={series} metric={metric} secondaryMetric={secondaryMetric} loading={loading} emptyLabel={unavailableDay ? '所选日期没有归档数据' : '暂无历史研究数据'} /><div className="history-summary"><span><CalendarDays size={15} />趋势 {from} 至 {to}</span><span>{series.length} 个盘后修订五分钟资金点</span></div></section>
}

function StockView({ date, setDate, records, total, query, setQuery, sort, onSort, page, pages, setPage, loading, error, linkageAsOf, onQuickLinkage }: { date: string; setDate: (value: string) => void; records: RankRecord[]; total: number; query: string; setQuery: (value: string) => void; sort: SortState<keyof RankRecord>; onSort: (key: keyof RankRecord) => void; page: number; pages: number; setPage: (value: number) => void; loading: boolean; error: Error | null; linkageAsOf: string; onQuickLinkage: (stock: { code: string; name: string }, event: React.MouseEvent<HTMLButtonElement>) => void }) {
  const [visibleColumns, setVisibleColumns] = useStoredColumns('shadowflow.stocks.columns.v1', STOCK_COLUMNS)
  const show = (key: StockColumnKey) => visibleColumns.includes(key)
  return <section className="stocks-page panel-section">
    <div className="section-heading"><div><p className="eyebrow">日级快照</p><h1>收盘个股榜</h1><span className="subline">同日沉淀个股暗盘榜、OHLC、前收盘、成交额和换手率。</span></div><div className="section-actions"><ExportLink href={api.dailyCloseExportURL(date)}><Download size={15} />导出日终三榜</ExportLink><label className="date-picker"><CalendarDays size={15} /><input type="date" value={date} onChange={(event) => setDate(event.target.value)} /></label></div></div>
    <div className="stocks-toolbar"><label className="search-field"><Search size={16} /><input value={query} onChange={(event) => setQuery(event.target.value)} placeholder="搜索股票、代码或拼音" /></label><span>共 {total || '--'} 条</span><ColumnPicker label="收盘个股" columns={STOCK_COLUMNS} visible={visibleColumns} onChange={setVisibleColumns} /></div>
    {error && <InlineNotice kind="error" text="收盘榜读取失败。" />}
    <div className="stock-table-wrap">{loading && !records.length ? <div className="loading-block">正在读取收盘榜…</div> : <table className={`stock-table ${loading ? 'is-loading' : ''}`}>
      <thead><tr>{STOCK_COLUMNS.filter((column) => show(column.key)).map((column) => column.key === 'control_rate'
        ? <th key={column.key} title="控盘度 = 主力净流入（含暗盘）÷ 日终成交额 × 100">{column.label}</th>
        : <SortHead key={column.key} label={column.label} sortKey={column.key} sort={sort} onSort={onSort} />)}<th>联动</th></tr></thead>
      <tbody>{records.map((record) => {
        const control = controlRate(record, record.quote_available ? record.turnover : null)
        return <tr key={`${record.market}-${record.code}`}>
          {show('rank') && <td><span className="rank-number">{record.rank}</span></td>}
          {show('name') && <td><strong>{record.name || '未命名'}</strong></td>}
          {show('code') && <td className="stock-code">{record.code}</td>}
          {show('close_price') && <td>{record.quote_available ? formatNumber(record.close_price, 2) : '--'}</td>}
          {show('change_pct') && <td className={signedClass(record.change_pct)}>{record.change_pct > 0 ? '+' : ''}{formatNumber(record.change_pct * 100, 2)}%</td>}
          {show('open_price') && <td>{record.quote_available ? formatNumber(record.open_price, 2) : '--'}</td>}
          {show('high_price') && <td>{record.quote_available ? formatNumber(record.high_price, 2) : '--'}</td>}
          {show('low_price') && <td>{record.quote_available ? formatNumber(record.low_price, 2) : '--'}</td>}
          {show('previous_close') && <td>{record.previous_close > 0 ? formatNumber(record.previous_close, 2) : '--'}</td>}
          {show('turnover_rate') && <td>{record.quote_available ? `${formatNumber(record.turnover_rate * 100, 2)}%` : '--'}</td>}
          {show('turnover') && <td>{record.quote_available ? formatMoney(record.turnover) : '--'}</td>}
          {show('dark_money') && <td className={signedClass(record.dark_money)}>{formatMoney(record.dark_money)}</td>}
          {show('main_money_inflow') && <td className={signedClass(record.main_money_inflow)}>{formatMoney(record.main_money_inflow)}</td>}
          {show('control_rate') && <td className={control === null ? 'muted' : signedClass(control)}>{control === null ? '--' : formatNumber(control, 2)}</td>}
          {show('dark_activity') && <td>{formatNumber(record.dark_activity * 100, 2)}%</td>}
          <td className="linkage-entry-cell">
            <button
              type="button"
              className="linkage-entry-button"
              disabled={!linkageAsOf}
              title={linkageAsOf ? `查看 ${record.name} 联动与股性（样本截止 ${linkageAsOf}）` : '尚未确定所选收盘日期'}
              onClick={(pointerEvent) => {
                pointerEvent.stopPropagation()
                onQuickLinkage({ code: record.code, name: record.name }, pointerEvent)
              }}
            >
              联动/股性
            </button>
          </td>
        </tr>
      })}</tbody>
    </table>}{!loading && !records.length && <EmptyState icon={<Table2 size={22} />} title="暂无收盘榜" detail="选择一个已完成个股收盘采集的交易日。" />}</div>
    {pages > 0 && <Pagination page={page} pages={pages} setPage={setPage} />}
  </section>
}

function ExportLink({ href, title, children }: { href?: string; title?: string; children: React.ReactNode }) {
  const [error, setError] = useState('')
  // Deliberately not a real hyperlink: an href would let middle-click, "open
  // in new tab" or "copy link" bypass the token-bearing fetch and land on a
  // bare 401 page (or navigate the SPA away). Running the download even
  // without a stored token lets the 401 trigger the Token Gate properly.
  const run = () => {
    if (!href) return
    setError('')
    api.download(href).catch((downloadError: unknown) => setError(downloadError instanceof Error ? downloadError.message : '导出失败'))
  }
  return (
    <a
      className="export-link"
      role="button"
      tabIndex={href ? 0 : -1}
      aria-disabled={!href}
      title={error || title}
      onClick={(event) => {
        event.preventDefault()
        run()
      }}
      onKeyDown={(event) => {
        if (event.key === 'Enter' || event.key === ' ') {
          event.preventDefault()
          run()
        }
      }}
    >
      {children}
    </a>
  )
}

export default App
