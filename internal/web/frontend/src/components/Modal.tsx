// 统一弹窗(ADR-0056):所有 Modal 共用遮罩/关闭/焦点管理/状态样式。
// 状态 form/loading/success/error 原地切换,不新增路由、不引第三方依赖。

import { useEffect, useId, useRef, type ReactNode } from 'react'
import { X } from 'lucide-react'
import { useT } from '../i18n'

export type ModalStatus = 'form' | 'loading' | 'success' | 'error'
export type ModalVariant = 'neutral' | 'theme' | 'idle' | 'warn' | 'danger' | 'success'

export function Modal({
  title,
  note,
  status = 'form',
  statusText,
  variant = 'neutral',
  dismissible = true,
  children,
  actions,
  onClose,
}: {
  title: ReactNode
  note?: ReactNode
  status?: ModalStatus
  statusText?: string
  variant?: ModalVariant
  dismissible?: boolean
  children: ReactNode
  actions?: ReactNode
  onClose?: () => void
}) {
  const t = useT()
  const titleId = useId() // UI-11:对话框必须有可访问名称
  const dialogRef = useRef<HTMLDivElement>(null)
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose
  const closable = dismissible && status !== 'loading'

  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null
    const el = dialogRef.current
    const focusables = () => el
      ? Array.from(el.querySelectorAll<HTMLElement>(
          'input:not([disabled]), button:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])',
        ))
      : []
    // UI-11:初始焦点落在第一个「内容」可交互元素上,不让 X 抢先;
    // X 仍留在 Tab 循环里(键盘用户随时能关闭)。
    const contentFocusables = () => focusables().filter((node) => !node.classList.contains('confirm-close'))
    const id = window.setTimeout(() => (contentFocusables()[0] ?? el ?? previous)?.focus(), 0)
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && closable) {
        e.preventDefault()
        onCloseRef.current?.()
        return
      }
      if (e.key !== 'Tab') return
      const items = focusables()
      if (!items.length) return
      const first = items[0]
      const last = items[items.length - 1]
      if (e.shiftKey && document.activeElement === first) {
        e.preventDefault()
        last.focus()
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault()
        first.focus()
      }
    }
    document.addEventListener('keydown', onKey)
    return () => {
      window.clearTimeout(id)
      document.removeEventListener('keydown', onKey)
      previous?.focus()
    }
  }, [closable])

  const statusClass = status === 'form' ? '' : ` is-${status}`
  return (
    <div className="modal-overlay" onClick={() => closable && onCloseRef.current?.()}>
      <div
        ref={dialogRef}
        className={`confirm-modal modal-card modal-${variant}${statusClass}`}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-busy={status === 'loading'}
        onClick={e => e.stopPropagation()}
      >
        {closable && (
          <button className="confirm-close" onClick={onClose} aria-label={t('common.closeDialog')}>
            <X size={20} />
          </button>
        )}
        <div id={titleId} className={`exit-title modal-title modal-${variant}`}>
          <span>{title}</span>
          {statusText && <span className={`modal-status modal-status-${status}`}>{statusText}</span>}
          {note && <span className="exit-note">{note}</span>}
        </div>
        <div className="modal-body">{children}</div>
        {actions && <div className="exit-actions">{actions}</div>}
      </div>
    </div>
  )
}
