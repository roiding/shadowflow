const SHANGHAI_TIME_ZONE = 'Asia/Shanghai'

const numberFormatCache = new Map<number, Intl.NumberFormat>()

const shanghaiDateFormatter = new Intl.DateTimeFormat('en-CA', {
  timeZone: SHANGHAI_TIME_ZONE,
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
})

const shanghaiTimeFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: SHANGHAI_TIME_ZONE,
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false,
})

const shanghaiDateTimeFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: SHANGHAI_TIME_ZONE,
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false,
})

const shanghaiMinuteKeyFormatter = new Intl.DateTimeFormat('en-CA', {
  timeZone: SHANGHAI_TIME_ZONE,
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  hour12: false,
})

function getNumberFormatter(digits: number): Intl.NumberFormat {
  const safeDigits = Math.max(0, Math.min(20, Math.trunc(digits)))
  let formatter = numberFormatCache.get(safeDigits)
  if (!formatter) {
    formatter = new Intl.NumberFormat('zh-CN', {
      minimumFractionDigits: safeDigits,
      maximumFractionDigits: safeDigits,
    })
    numberFormatCache.set(safeDigits, formatter)
  }
  return formatter
}

export function formatNumber(value: number | null | undefined, digits = 0): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return '--'
  return getNumberFormatter(digits).format(value)
}

export function formatMoney(value: number | null | undefined, unitDigits = 2): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return '--'
  const abs = Math.abs(value)
  const unit = abs >= 100_000_000 ? '亿' : abs >= 10_000 ? '万' : ''
  const divisor = unit === '亿' ? 100_000_000 : unit === '万' ? 10_000 : 1
  return `${value < 0 ? '-' : ''}${formatNumber(abs / divisor, unit ? unitDigits : 0)}${unit}`
}

export function signedClass(value: number | null | undefined, neutralClass = 'neutral'): string {
  if (value === null || value === undefined || !Number.isFinite(value) || value === 0) return neutralClass
  return value > 0 ? 'positive' : 'negative'
}

export function getShanghaiDateString(targetDate: Date = new Date()): string {
  if (Number.isNaN(targetDate.getTime())) return '--'
  const parts = shanghaiDateFormatter.formatToParts(targetDate)
  const year = parts.find((part) => part.type === 'year')?.value ?? ''
  const month = parts.find((part) => part.type === 'month')?.value ?? ''
  const day = parts.find((part) => part.type === 'day')?.value ?? ''
  return year && month && day ? `${year}-${month}-${day}` : '--'
}

export function formatShanghaiTime(value?: string | null): string {
  if (!value) return '--'
  const trimmed = value.trim()
  if (!trimmed) return '--'
  if (/^\d{1,2}:\d{2}(:\d{2})?$/.test(trimmed)) return trimmed
  const parsed = new Date(trimmed)
  if (Number.isNaN(parsed.getTime())) {
    const fallback = trimmed.slice(11, 16).trim()
    return /^\d{2}:\d{2}$/.test(fallback) ? fallback : '--'
  }
  return shanghaiTimeFormatter.format(parsed)
}

export function formatShanghaiDateTime(
  value?: string | null,
  options?: { fallbackToRaw?: boolean },
): string {
  if (!value) return '--'
  const trimmed = value.trim()
  if (!trimmed) return '--'
  const parsed = new Date(trimmed)
  if (Number.isNaN(parsed.getTime())) {
    return options?.fallbackToRaw ? trimmed : '--'
  }
  return shanghaiDateTimeFormatter.format(parsed)
}

export function shanghaiDateTimeKey(value: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value.slice(0, 16).replace(' ', 'T')
  const parts = shanghaiMinuteKeyFormatter.formatToParts(date)
  const part = (type: string) => parts.find((item) => item.type === type)?.value ?? ''
  return `${part('year')}-${part('month')}-${part('day')}T${part('hour')}:${part('minute')}`
}

export function shanghaiTime(value: string): string {
  return shanghaiDateTimeKey(value).slice(11, 16)
}
