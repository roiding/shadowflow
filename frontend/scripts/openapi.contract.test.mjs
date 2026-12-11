import test from 'node:test'
import { readFile } from 'node:fs/promises'
import assert from 'node:assert/strict'

const openapi = await readFile(new URL('../../backend/openapi.yaml', import.meta.url), 'utf8')
const schema = await readFile(new URL('../src/api/schema.d.ts', import.meta.url), 'utf8')

test('generated API schema tracks the OpenAPI contract', () => {
  for (const path of [
    '/api/v1/ranks/latest',
    '/api/v1/boards/{type}/{code}/quotes',
    '/api/v1/research/export',
    '/api/v1/focus/scan',
    '/api/v1/limit-up/today-network',
    '/api/v1/limit-up/stocks/{code}/dark-money',
    '/api/v1/relations/status',
    '/api/v1/relations/changes',
  ]) {
    assert.ok(openapi.includes(`  ${path}:`), `OpenAPI is missing ${path}`)
    assert.ok(schema.includes(`"${path}"`), `generated schema is missing ${path}`)
  }
  assert.match(openapi, /BearerAuth:/)
  assert.match(schema, /LatestRankMeta:/)
  assert.match(schema, /previous_trade_date\?: string/)
  assert.match(schema, /quote_status\?: "ready" \| "warming" \| "stale" \| "unavailable"/)
  assert.match(schema, /source_version\?: number/)
  assert.match(schema, /LimitUpTodayNetwork:/)
  assert.match(schema, /LimitUpTodayMainlineGroup:/)
  assert.match(schema, /mainline_candidates:/)
  assert.match(schema, /mainline_intersections:/)
  assert.match(schema, /history_excludes_today: true/)
  assert.match(schema, /daily_close_as_of\?: string/)
  assert.match(schema, /validation_status:.*"daily_ohlc_mismatch"/)
  assert.match(schema, /LimitUpCountCorrection:/)
  assert.match(schema, /ThsFocusArchive:/)
})
