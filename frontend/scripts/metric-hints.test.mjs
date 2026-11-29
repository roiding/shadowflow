import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'

const metricHintSource = readFileSync(new URL('../src/MetricHint.tsx', import.meta.url), 'utf8')
const linkageViewSource = readFileSync(new URL('../src/views/LinkageView.tsx', import.meta.url), 'utf8')
const quickPanelSource = readFileSync(new URL('../src/LinkageQuickPanel.tsx', import.meta.url), 'utf8')
const todayCoreSource = readFileSync(new URL('../src/TodayCorePanel.tsx', import.meta.url), 'utf8')
const linkageStyles = readFileSync(new URL('../src/views/linkage.css', import.meta.url), 'utf8')

const relationMetrics = [
  ['共同次数', 'c'],
  ['P(B|A) 条件共现率', 'c / a'],
  ['P(A|B) 反向共现率', 'c / b'],
  ['提升倍数 (Lift)', '(c / a) / (b / N) = cN / (ab)'],
  ['Jaccard', 'c / (a + b - c)'],
  ['热度折算共现', 'Σ 1 / max(1, 当天同池股票数 - 1)'],
  ['样本充分度', 'N ≥ 20 且 c ≥ 3'],
]

test('every linkage relation metric explains its formula and plain-language meaning', () => {
  for (const [label, formula] of relationMetrics) {
    const marker = `label="${label}" formula="${formula}"`
    const start = linkageViewSource.indexOf(marker)
    assert.ok(start >= 0, `missing hint for ${label}`)
    const block = linkageViewSource.slice(start, linkageViewSource.indexOf('</MetricHint>', start))
    assert.ok(block.split('\n').length >= 3, `${label} must include an explanation`)
  }
})

test('quick linkage cards explain the same conditional probability and lift', () => {
  for (const label of ['P(B|A) 条件共现率', '提升倍数 (Lift)']) {
    assert.ok(quickPanelSource.includes(`<MetricHint label="${label}"`), `missing quick hint for ${label}`)
  }
})

test('direct linkage search accepts code, Chinese and pinyin instead of numeric-only input', () => {
  assert.ok(linkageViewSource.includes('输入代码、名称、拼音首字母或全拼'))
  assert.ok(!linkageViewSource.includes('inputMode="numeric"'))
  assert.ok(linkageViewSource.includes('filterStockCandidates(sortedStocks, directStockInput)'))
  assert.ok(linkageViewSource.includes('linkage-direct-suggestions'))
})

test('hint supports hover, keyboard focus, pinned tap and escape', () => {
  for (const event of ['onMouseEnter', 'onMouseLeave', 'onFocus', 'onBlur', 'onClick']) {
    assert.ok(metricHintSource.includes(event), `missing ${event}`)
  }
  assert.ok(metricHintSource.includes("event.key === 'Escape'"))
  assert.ok(metricHintSource.includes('event.stopPropagation()'))
  assert.ok(metricHintSource.includes('aria-describedby={open ? tooltipId : undefined}'))
  assert.ok(metricHintSource.includes('role="tooltip"'))
})

test('today core explains its v2 score and historical relationship metrics', () => {
  for (const label of [
    '核心度',
    '共同封板',
    'P(B|A) 条件共现率',
    'P(A|B) 反向共现率',
    '提升倍数 (Lift)',
    'Jaccard',
    'Phi 相关系数',
    '热度折算共现',
    '样本充分度',
    '实时多主线',
    '方向证据',
    '外溢综合分',
    '行情展示',
    '风险提示',
    '去重共同涨停日',
  ]) {
    assert.ok(todayCoreSource.includes(`<MetricHint label="${label}"`), `missing today-core hint for ${label}`)
  }
  assert.ok(todayCoreSource.includes('封板质量 ='))
  assert.ok(todayCoreSource.includes('M = n/(n+3)'))
  assert.ok(todayCoreSource.includes('不再除以本次最强主线'))
  assert.ok(todayCoreSource.includes('K / (K + 5)'))
  assert.ok(todayCoreSource.includes('每条成员边至少要有两个共同日'))
  assert.ok(todayCoreSource.includes('同一只封板成员即使带多个标签，也只对候选提供最强的一份证据'))
  assert.ok(todayCoreSource.includes('不改变名次'))
  assert.ok(todayCoreSource.includes('暗盘不自动请求'))
  assert.ok(todayCoreSource.includes('非全市场成员全集'))
  assert.ok(!todayCoreSource.includes('近期度'))
  assert.ok(!todayCoreSource.includes('按理论上界分批读取'))
  assert.ok(todayCoreSource.includes('统一候选结果'))
  assert.ok(todayCoreSource.includes('不再按主线重复列表'))
  assert.ok(!todayCoreSource.includes('多主线备选'))
  assert.ok(todayCoreSource.includes('今日盘中快照不写入历史，也不进入历史分母'))
  assert.ok(todayCoreSource.includes('共现不代表因果、带动或未来收益'))
})

test('sticky table headers outrank hints and constrained popovers stay usable', () => {
  const headerStart = linkageStyles.indexOf('.linkage-table th {')
  const headerBlock = linkageStyles.slice(headerStart, linkageStyles.indexOf('}', headerStart) + 1)
  assert.match(headerBlock, /z-index:\s*3/)
  const popoverStart = linkageStyles.indexOf('.metric-hint-popover {')
  const popoverBlock = linkageStyles.slice(popoverStart, linkageStyles.indexOf('\n}', popoverStart) + 2)
  assert.match(popoverBlock, /position:\s*fixed/)
  assert.match(popoverBlock, /z-index:\s*120/)
  assert.match(popoverBlock, /max-width:\s*min\(360px, calc\(100vw - 16px\)\)/)
  assert.match(popoverBlock, /max-height:\s*60vh/)
  assert.match(popoverBlock, /white-space:\s*normal/)
  assert.ok(metricHintSource.includes('createPortal('))
})
