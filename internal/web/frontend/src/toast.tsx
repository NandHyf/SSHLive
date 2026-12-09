// 应用级 toast(ADR-0051):中间下滑、小色块+文字、最多 3 条、X + 默认 5s 自动消除(按 code 可覆盖)。
// 模块级 hub 与 React 树解耦;SSE app_notify 与各页面本地成功事件共用同一入口。
// 容器背景/文字/边框/阴影全部复用主题 token(--panel/--text/--divider/--shadow),无 toast 专用 token;
// level→tone 由 tone.ts:toneOfLevel 唯一决策,与主题兼容色板同源。
import { useEffect, useSyncExternalStore } from 'react'
import { useT } from './i18n'
import { toneOfLevel } from './tone'

export type ToastLevel = 'warning' | 'error' | 'success' | 'info'
export type ToastArgs = Record<string, string | number>

// ADR-0059:通知 code 决定 i18n key 与停留时长;summary 只作回落。
const TTL_BY_CODE: Record<string, number> = { passwd_changed: 3000 }

export interface ToastItem {
  id: number
  level: ToastLevel
  code: string
  args: ToastArgs
  summary: string
  ttl: number
}

let nextID = 1
let toasts: ToastItem[] = []
const listeners = new Set<() => void>()

function emit() { for (const fn of listeners) fn() }
function snapshot(): ToastItem[] { return toasts }

export function pushToast(summary: string, level: ToastLevel, code = '', args: ToastArgs = {}, ttl?: number): void {
  if (!summary && !code) return
  // 同类去重:同 level+code+summary 已显示则不重复弹
  if (toasts.some((t) => t.level === level && t.code === code && t.summary === summary)) return
  const item: ToastItem = {
    id: nextID++, level, code, args, summary,
    ttl: ttl ?? TTL_BY_CODE[code] ?? 5000,
  }
  toasts = [item, ...toasts].slice(0, 3) // 最新在最上,最多 3 条
  emit()
}

export function dismissToast(id: number): void {
  const next = toasts.filter((t) => t.id !== id)
  if (next.length !== toasts.length) { toasts = next; emit() }
}

export function useToasts(): ToastItem[] {
  return useSyncExternalStore((fn) => { listeners.add(fn); return () => listeners.delete(fn) }, snapshot, snapshot)
}

function ToastRow({ item, text, closeLabel }: { item: ToastItem; text: string; closeLabel: string }) {
  useEffect(() => {
    const timer = window.setTimeout(() => dismissToast(item.id), item.ttl)
    return () => window.clearTimeout(timer)
  }, [item.id, item.ttl])
  return (
    <div className={'toast toast-' + toneOfLevel(item.level)} role="status">
      <span className="toast-text">{text}</span>
      <button className="toast-close" type="button" aria-label={closeLabel}
        onClick={() => dismissToast(item.id)}>×</button>
    </div>
  )
}

export function ToastStack() {
  const items = useToasts()
  const t = useT()
  if (items.length === 0) return null
  return (
    <div className="toast-stack" aria-live="polite">
      {items.map((item) => {
        // ADR-0059:按 code 查 toast.<code>;找不到 key 时回落后端 summary。
        const key = 'toast.' + item.code
        const translated = item.code ? t(key, item.args) : key
        const text = item.code && translated !== key ? translated : item.summary
        return <ToastRow key={item.id} item={item} text={text} closeLabel={t('toast.close')} />
      })}
    </div>
  )
}
