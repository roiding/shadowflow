export type RankType = 'industry' | 'concept' | 'stock'

import type { components } from './schema'

export type BoardStockQuote = components['schemas']['BoardStockQuote']
export type BoardQuoteMeta = components['schemas']['BoardQuoteMeta']

export interface RankRecord {
  trade_date: string
  snapshot_at: string
  rank_type: RankType
  rank: number
  market: number
  code: string
  name: string
  quote_time: string
  latest_price_raw: number
  open_price: number
  high_price: number
  low_price: number
  close_price: number
  previous_close: number
  change_value: number
  change_pct: number
  volume: number
  turnover: number
  turnover_rate: number
  amplitude: number
  quote_available: boolean
  money_available: boolean
  dark_money: number
  regular_money: number
  main_money_inflow: number
  dark_activity: number
  dark_inflow_ratio: number
  up_count: number
  flat_count: number
  down_count: number
  leader_name: string
  leader_code: string
  source_version: number
  fetched_at: string
}

export interface ApiEnvelope<T, M = Record<string, unknown>> {
  data?: T
  meta?: M
  error?: { code: string; message: string }
}

export interface PageMeta {
  count: number
  total: number
  page: number
  page_size: number
  pages: number
  trade_date: string
  rank_type: RankType
  snapshot_kind: 'daily_close'
  revision_id?: string
}

export interface SystemStatus {
  server_time: string
  timezone: string
  market_status: 'pre_open' | 'open' | 'lunch_break' | 'closed'
  trading_day: boolean
  latest_trading_day: string
  daily_close_as_of?: string
  event_research_as_of?: string
  uptime_seconds: number
  trading_calendar: {
    valid_through?: string
    updated_at?: string
    source?: string
    days_remaining: number
    expired: boolean
  }
  proxy_pool: {
    enabled: boolean
    proxy_count: number
    available_count: number
    cooling_count: number
    expired_count: number
    by_protocol: Record<string, number>
    refreshing: boolean
    last_refresh_at?: string
    last_refresh_error?: string
    refresh_successes: number
    refresh_errors: number
    requests: number
    proxy_failures: number
    direct_fallbacks: number
    direct_fallback: boolean
    strategy: 'round_robin' | 'random' | 'sticky'
    max_attempts: number
    cooling_until?: string
    workers?: number
    busy_workers?: number
    lease_acquires?: number
    lease_renewals?: number
    session_changes?: number
    cleanup_errors?: number
    prewarms?: {
      target: string
      mode: 'basic' | 'tls'
      job_id?: string
      state: string
      requested: number
      minimum: number
      ready: number
      probed: number
      failed: number
      reason?: string
      completed_at?: string
    }[]
  }
}

export interface QualitySummary {
  trade_date: string
  rank_type: RankType
  expected_minutes: number
  collected_minutes: number
  expected_research_snapshots: number
  collected_research_snapshots: number
  expected_daily_close_snapshots: number
  collected_daily_close_snapshots: number
  missing_minutes: string[]
  missing_research_snapshots: string[]
  missing_daily_close_snapshots: string[]
  compacted_at?: string
}

export interface StockArchiveQuality {
  trade_date: string
  expected_stocks: number
  expected_points: number
  expected_kline_stocks: number
  kline_stocks: number
  money_rows: number
  kline_rows: number
  daily_close_rows: number
  daily_kline_rows: number
  money_archived_at?: string
  kline_archived_at?: string
}

export interface DailyArchiveManifest {
  trade_date: string
  status: 'incomplete' | 'complete'
  industry_close_rows: number
  industry_money_rows: number
  concept_close_rows: number
  concept_money_rows: number
  stock_close_rows: number
  stock_money_rows: number
  stock_kline_rows: number
  stock_daily_kline_rows: number
  expected_stock_rows: number
  expected_stock_kline_rows: number
  code_count: number
  code_set_sha256: string
  kline_source_counts: Record<string, number>
  darktrade_contract: string
  darktradetick_contract: string
  stock_kline_contract: string
  parser_version: string
  validation_errors: string[]
  completed_at?: string
  updated_at?: string
  current_revision_id?: string
  revision_no?: number
}

export interface QualityMeta {
  trade_date: string
  stock_archive: StockArchiveQuality
  archive_manifest: DailyArchiveManifest
}

export interface CollectionRun {
  run_id: string
  snapshot_at: string
  snapshot_kind: string
  rank_type: RankType
  status: string
  requested_date: string
  actual_trade_date: string
  expected_total: number
  fetched_total: number
  page_count: number
  attempt_count: number
  started_at: string
  finished_at?: string
  duration_ms: number
  error_code: string
  error_message: string
}

export type MarketStatus = SystemStatus['market_status']

export interface FocusDailyMetric {
  trade_date: string
  turnover: number
  turnover_rate: number
  change_pct: number
  dark_money: number
  regular_money: number
  main_money_inflow: number
  dark_activity: number
  dark_inflow_ratio: number
  rank: number
  close_price: number
  amplitude: number
  volume: number
  up_count: number
  flat_count: number
  down_count: number
  control_coefficient: number
  money_available: boolean
  rank_available: boolean
}

export type FocusCondition = components['schemas']['FocusCondition']
export type FocusField = FocusCondition['field']
export type FocusOperator = FocusCondition['operator']
export type FocusScanRequest = components['schemas']['FocusScanRequest']
export type FocusMatchMode = FocusScanRequest['concept_match']

export interface FocusConceptRef {
  code: string
  name: string
}

export interface FocusConceptCandidate {
  code: string
  name: string
  days: FocusDailyMetric[]
  evaluations: FocusDayEvaluation[]
}

export interface FocusStockCandidate {
  market: number
  code: string
  name: string
  concepts: FocusConceptRef[]
  days: FocusDailyMetric[]
  evaluations: FocusDayEvaluation[]
}

export interface FocusConditionEvaluation {
  condition: FocusCondition
  actual_value: number
  available: boolean
  passed: boolean
}

export interface FocusDayEvaluation {
  trade_date: string
  matched: boolean
  conditions: FocusConditionEvaluation[]
}

export interface FocusRejection {
  kind: 'concept' | 'stock'
  market?: number
  code: string
  name: string
  reason: 'condition_failed' | 'non_main_board' | 'st_excluded' | 'missing_daily_close'
  failed_date?: string
  evaluation?: FocusDayEvaluation
}

export interface FocusResult {
  requested_as_of: string
  as_of?: string
  ready: boolean
  trade_dates: string[]
  required_days: number
  request: FocusScanRequest
  concepts: FocusConceptCandidate[]
  stocks: FocusStockCandidate[]
  rejections: FocusRejection[]
  rejections_truncated: boolean
  stats: {
    concepts_evaluated: number
    concepts_qualified: number
    stocks_evaluated: number
    stocks_qualified: number
    non_main_board_excluded: number
    st_excluded: number
    missing_record_excluded: number
  }
}
