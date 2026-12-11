import assert from 'node:assert/strict'
import test, { after } from 'node:test'
import { compileModules } from './support/compile.mjs'

const { urls, cleanup } = await compileModules([new URL('../src/utils/format.ts', import.meta.url)])
after(cleanup)
const {
  formatMoney,
  formatNumber,
  formatShanghaiDateTime,
  formatShanghaiTime,
  getShanghaiDateString,
  shanghaiDateTimeKey,
  shanghaiTime,
  signedClass,
} = await import(urls.format)

test('formatShanghaiDateTime never leaks Invalid Date on empty or malformed timestamps', () => {
  assert.equal(formatShanghaiDateTime(''), '--')
  assert.equal(formatShanghaiDateTime('   '), '--')
  assert.equal(formatShanghaiDateTime(null), '--')
  assert.equal(formatShanghaiDateTime(undefined), '--')
  assert.equal(formatShanghaiDateTime('not-a-timestamp'), '--')
  assert.equal(formatShanghaiDateTime('not-a-timestamp', { fallbackToRaw: true }), 'not-a-timestamp')
  assert.match(formatShanghaiDateTime('2026-11-06T08:45:12Z'), /2026\/11\/06 16:45:12/)
})

test('formatShanghaiTime and minute keys convert UTC timestamps to Asia/Shanghai', () => {
  assert.equal(formatShanghaiTime(''), '--')
  assert.equal(formatShanghaiTime('invalid'), '--')
  assert.equal(formatShanghaiTime('09:35'), '09:35')
  assert.equal(formatShanghaiTime('2026-11-06T01:35:05Z'), '09:35:05')
  assert.equal(shanghaiDateTimeKey('2026-11-06T07:00:00Z'), '2026-11-06T15:00')
  assert.equal(shanghaiTime('2026-11-06T07:00:00Z'), '15:00')
  assert.equal(getShanghaiDateString(new Date('2026-11-06T18:30:00Z')), '2026-11-07')
  assert.equal(getShanghaiDateString(new Date('invalid')), '--')
})

test('formatMoney, formatNumber and signedClass format values consistently across views', () => {
  assert.equal(formatNumber(null), '--')
  assert.equal(formatNumber(Number.NaN), '--')
  assert.equal(formatNumber(12345.678, 2), '12,345.68')
  assert.equal(formatMoney(null), '--')
  assert.equal(formatMoney(0), '0')
  assert.equal(formatMoney(123_456), '12.35万')
  assert.equal(formatMoney(-250_000_000), '-2.50亿')
  assert.equal(signedClass(1.2), 'positive')
  assert.equal(signedClass(-0.1), 'negative')
  assert.equal(signedClass(0), 'neutral')
  assert.equal(signedClass(null, 'ths-focus-neutral'), 'ths-focus-neutral')
})
