import type { ReactNode } from 'react'
import { AlertTriangle, Info } from 'lucide-react'

export function InlineNotice({
  kind = 'error',
  text,
}: {
  kind?: 'error' | 'info' | 'warning'
  text: string
}) {
  return (
    <div className={`inline-notice ${kind}`}>
      {kind === 'info' ? <Info size={15} /> : <AlertTriangle size={15} />}
      {text}
    </div>
  )
}

export function EmptyState({
  icon,
  title,
  detail,
}: {
  icon: ReactNode
  title: string
  detail: string
}) {
  return (
    <div className="empty-state">
      {icon}
      <strong>{title}</strong>
      <span>{detail}</span>
    </div>
  )
}
