import { pinyin } from 'pinyin-pro'

export type PinyinIndex = { full: string; initials: string }

const MAX_PINYIN_CACHE_SIZE = 10_000
const pinyinCache = new Map<string, PinyinIndex>()

export function pinyinIndexOf(text: string): PinyinIndex {
  const cached = pinyinCache.get(text)
  if (cached) return cached
  const tokens = pinyin(text, { toneType: 'none', type: 'array', nonZh: 'spaced' })
  const full = tokens.join('').toLowerCase()
  const initials = tokens.map((token) => token[0] ?? '').join('').toLowerCase()
  const entry = { full, initials }
  if (pinyinCache.size >= MAX_PINYIN_CACHE_SIZE) {
    const oldestKey = pinyinCache.keys().next().value
    if (oldestKey !== undefined) {
      pinyinCache.delete(oldestKey)
    }
  }
  pinyinCache.set(text, entry)
  return entry
}

export function matchesSearchText(text: string, query: string): boolean {
  const normalized = query.trim().toLowerCase()
  if (!normalized) return true
  if (text.toLowerCase().includes(normalized)) return true
  if (!/[a-z]/.test(normalized)) return false
  const index = pinyinIndexOf(text)
  return index.full.includes(normalized) || index.initials.includes(normalized)
}
