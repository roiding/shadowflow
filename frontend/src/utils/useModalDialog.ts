import { useEffect, type RefObject } from 'react'

const FOCUSABLE_SELECTOR =
  'button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), summary, a[href], [tabindex]:not([tabindex="-1"])'

export function useModalDialog({
  open,
  onClose,
  containerRef,
  initialFocusRef,
  returnFocusRef,
}: {
  open: boolean
  onClose: () => void
  containerRef: RefObject<HTMLElement | null>
  initialFocusRef?: RefObject<HTMLElement | null>
  returnFocusRef?: RefObject<HTMLElement | null>
}) {
  useEffect(() => {
    if (!open) return
    initialFocusRef?.current?.focus()
  }, [open, initialFocusRef])

  useEffect(() => {
    if (!open) return
    const returnFocusElement = returnFocusRef?.current ?? null
    const previousOverflow = document.body.style.overflow
    document.body.style.overflow = 'hidden'
    const closeOnEscape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault()
        onClose()
      }
    }
    const keepFocusInside = (event: KeyboardEvent) => {
      if (event.key !== 'Tab' || !containerRef.current) return
      const focusable = Array.from(
        containerRef.current.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR),
      )
      if (focusable.length === 0) return
      const first = focusable[0]
      const last = focusable.at(-1)
      if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault()
        first.focus()
      } else if (event.shiftKey && document.activeElement === first) {
        event.preventDefault()
        last?.focus()
      }
    }
    document.addEventListener('keydown', closeOnEscape)
    document.addEventListener('keydown', keepFocusInside)
    return () => {
      document.removeEventListener('keydown', closeOnEscape)
      document.removeEventListener('keydown', keepFocusInside)
      document.body.style.overflow = previousOverflow
      if (returnFocusElement) {
        window.requestAnimationFrame(() => returnFocusElement.focus())
      }
    }
  }, [open, onClose, containerRef, returnFocusRef])
}
