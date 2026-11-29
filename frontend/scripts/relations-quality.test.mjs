import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test, { after } from 'node:test'
import { compileModules } from './support/compile.mjs'

const panelSource = readFileSync(new URL('../src/views/RelationQualityPanel.tsx', import.meta.url), 'utf8')
const qualityViewSource = readFileSync(new URL('../src/views/QualityView.tsx', import.meta.url), 'utf8')
const relationsApiSource = readFileSync(new URL('../src/api/relations.ts', import.meta.url), 'utf8')
const clientSource = readFileSync(new URL('../src/api/client.ts', import.meta.url), 'utf8')
const { urls, cleanup } = compileModules([new URL('../src/api/relations.ts', import.meta.url)])
after(cleanup)
const { relationChangesNotice, relationChangesQueryKey, relationStatusQueryKey, relationRunStatusLabel } = await import(urls.relations)

test('relation quality panel stays mounted outside quality loading and error branches', () => {
  const panelIndex = qualityViewSource.indexOf('<RelationQualityPanel')
  const qualityConditionalIndex = qualityViewSource.indexOf('{error ?')
  assert.ok(panelIndex >= 0)
  assert.ok(qualityConditionalIndex > panelIndex)
  assert.ok(qualityViewSource.includes('<RelationQualityPanel date={date} />'))
})

test('relation freshness is surfaced with last successful observation', () => {
  assert.ok(panelSource.includes("RELATION_FRESHNESS_DISPLAY_LABELS[freshnessDisplay]"))
  assert.ok(panelSource.includes('last_success_trade_date'))
  assert.ok(panelSource.includes('last_success_finished_at'))
  assert.ok(panelSource.includes('stale_trading_days'))
  assert.ok(panelSource.includes('历史滞后'))
  assert.ok(panelSource.includes('stale_trading_days_available'))
  assert.ok(relationsApiSource.includes("unavailable: '状态不可用'"))
  assert.ok(panelSource.includes("freshness === 'stale'"))
  assert.ok(panelSource.includes("freshnessDisplay === 'current' ? <CheckCircle2"))
})

test('recent relation runs are summarized with status and counts', () => {
  assert.equal(relationRunStatusLabel('success'), '成功')
  assert.equal(relationRunStatusLabel('partial'), '部分成功')
  assert.equal(relationRunStatusLabel('failed'), '失败')
  assert.equal(relationRunStatusLabel('future_status'), 'future_status')
  assert.ok(panelSource.includes('statusData.recent_runs.map'))
  assert.ok(panelSource.includes('run.relation_count'))
  assert.ok(panelSource.includes('run.error_code'))
})

test('same-day relation sync failure is visible in the panel', () => {
  assert.ok(panelSource.includes('lastAttemptFailed'))
  assert.ok(panelSource.includes('role="alert"'))
  assert.ok(panelSource.includes('error_message'))
  assert.ok(panelSource.includes('最近失败'))
  assert.ok(panelSource.includes('当日已有成功观测'))
  assert.ok(panelSource.includes('随后一次尝试失败'))
})

test('relation panel does not infer a freshness conclusion from a failed request', () => {
  assert.ok(panelSource.includes("statusQuery.isError\n    ? 'unavailable'"))
  assert.ok(panelSource.includes('RELATION_FRESHNESS_DISPLAY_LABELS[freshnessDisplay]'))
})

test('empty relation changes distinguish no changes from sync failure', () => {
  assert.match(relationChangesNotice({ sync_status: 'failed', data_status: 'unknown', last_failure: { error_message: 'HTTP 429' } }), /HTTP 429.*不可作为完整依据/)
  assert.match(relationChangesNotice({ sync_status: 'no_run', data_status: 'unknown' }), /没有执行.*不完整/)
  assert.match(relationChangesNotice({ sync_status: 'running', data_status: 'unknown' }), /正在进行.*不可作为完整依据/)
  assert.equal(relationChangesNotice({ sync_status: 'success', data_status: 'no_changes' }), '同步成功，当日板块成分无增删。')
  assert.doesNotMatch(relationChangesNotice(), /无增删|同步成功/)
  assert.ok(panelSource.includes('relationChangesNotice(changes)'))
  assert.ok(panelSource.includes("changes?.sync_status === 'running'"))
})

test('client exposes both relation freshness endpoints', () => {
  assert.ok(clientSource.includes('/api/v1/relations/status'))
  assert.ok(clientSource.includes('/api/v1/relations/changes'))
  assert.ok(clientSource.includes('relationChangesParams(date)'))
})

test('relation caches isolate the requested observation date and endpoint', () => {
  assert.notDeepEqual(relationStatusQueryKey('2026-11-12'), relationStatusQueryKey('2026-11-13'))
  assert.notDeepEqual(relationChangesQueryKey('2026-11-12'), relationChangesQueryKey('2026-11-13'))
  assert.notDeepEqual(relationChangesQueryKey('2026-11-13'), relationStatusQueryKey('2026-11-13'))
})
