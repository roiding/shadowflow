import { ChevronLeft, ChevronRight } from 'lucide-react'

export function Pagination({
  page,
  pages,
  setPage,
  compact = false,
}: {
  page: number
  pages: number
  setPage: (value: number) => void
  compact?: boolean
}) {
  return (
    <nav className={`pagination${compact ? ' compact' : ''}`} aria-label="分页">
      <button
        type="button"
        title="上一页"
        aria-label="上一页"
        disabled={page <= 1}
        onClick={() => setPage(page - 1)}
      >
        <ChevronLeft size={15} />
      </button>
      <span>第 {page} / {pages} 页</span>
      <button
        type="button"
        title="下一页"
        aria-label="下一页"
        disabled={page >= pages}
        onClick={() => setPage(page + 1)}
      >
        <ChevronRight size={15} />
      </button>
    </nav>
  )
}
