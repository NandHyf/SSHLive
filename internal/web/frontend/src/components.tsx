// 通用 UI 组件(§10.1)。图标统一 lucide;几何基准 258px 侧栏 / 52px 窄栏 / 768px 断点。

import { useEffect, useRef, useState, type MouseEvent as ReactMouseEvent, type ReactNode } from 'react'
import {
  ChevronDown, CircleX, Copy, Database, Eye, EyeOff, FileClock, KeyRound, LoaderCircle,
  LogIn, LockKeyhole, Monitor, Palette, PanelLeftClose, PanelLeftOpen, Power, Search,
  SearchX, ServerOff, Settings, ShieldAlert, X,
} from 'lucide-react'
import { useT } from './i18n'
import type { DeviceState } from './api'
import type { Tone } from './tone'

// setup 是 ADR-0027 的全屏页面;ADR-0070 删除 reset 命令/页面后 PageKey 不再保留该值。
export type PageKey = 'devices' | 'logs' | 'themes' | 'settings' | 'setup'
export type IconName =
  | 'monitor' | 'file-clock' | 'palette' | 'settings' | 'power' | 'search' | 'search-x' | 'x'
  | 'database' | 'chevron-down' | 'key-round' | 'rotate-ccw-key' | 'log-in' | 'lock-keyhole'
  | 'server-off' | 'loader-circle' | 'circle-x' | 'shield-alert'

const iconMap = {
  monitor: Monitor, 'file-clock': FileClock, palette: Palette, settings: Settings,
  power: Power, search: Search, 'search-x': SearchX, x: X,
  database: Database, 'chevron-down': ChevronDown,
  'key-round': KeyRound,
  // lucide-react@0.454 无 RotateCcwKey 导出;which-icon 的 rotate-ccw-key 以 KeyRound 回退。
  'rotate-ccw-key': KeyRound,
  'log-in': LogIn, 'lock-keyhole': LockKeyhole, 'server-off': ServerOff,
  'loader-circle': LoaderCircle, 'circle-x': CircleX, 'shield-alert': ShieldAlert,
}

export function Icon({ name, size = 18 }: { name: IconName; size?: number }) {
  const Cmp = iconMap[name]
  return <Cmp size={size} strokeWidth={2} />
}

// ---- 导航 ----

interface NavDef {
  key: PageKey | 'exit' // exit 是 Shell 层弹窗,不是路由页
  icon: IconName
  labelKey: string
}

const navDefs: NavDef[] = [
  { key: 'devices', icon: 'monitor', labelKey: 'devices.title' },
  { key: 'logs', icon: 'file-clock', labelKey: 'logs.title' },
  { key: 'themes', icon: 'palette', labelKey: 'themes.title' },
  { key: 'settings', icon: 'settings', labelKey: 'settings.title' },
]

function NavItem({ item, active, showLabel, onPick }: {
  item: NavDef
  active: boolean
  showLabel: boolean
  onPick: (k: PageKey | 'exit') => void
}) {
  const t = useT()
  return (
    <button
      className={'nav-item' + (active ? ' active' : '') + (showLabel ? '' : ' justify')}
      title={showLabel ? undefined : t(item.labelKey)}
      onClick={() => onPick(item.key)}
    >
      <span className="nav-item-inner">
        <Icon name={item.icon} />
        {showLabel && t(item.labelKey)}
      </span>
    </button>
  )
}

export function NavShell({ page, mode, collapsed, onNavigate, onToggle, onExit }: {
  page: PageKey
  mode: 'pc' | 'mini'
  collapsed: boolean
  onNavigate: (k: PageKey) => void
  onToggle: () => void
  onExit: () => void
}) {
  const t = useT()
  const showLabel = mode === 'pc' && !collapsed
  const cls = 'sidebar' + (mode === 'mini' ? ' mini' : collapsed ? ' collapsed' : '')
  return (
    <nav className={cls}>
      <div className="nav-rail">
        {mode === 'pc' && (
          <button className="nav-toggle" onClick={onToggle} title={collapsed ? t('devices.title') : undefined}>
            {collapsed ? <PanelLeftOpen size={18} /> : <PanelLeftClose size={18} />}
          </button>
        )}
        {navDefs.map((d) => (
          <NavItem key={d.key} item={d} active={page === d.key} showLabel={showLabel}
            onPick={(k) => onNavigate(k as PageKey)} />
        ))}
        <div className="nav-spacer" />
        <NavItem
          item={{ key: 'exit', icon: 'power', labelKey: 'exit.title' }}
          active={false}
          showLabel={showLabel}
          onPick={() => onExit()}
        />
      </div>
    </nav>
  )
}

// ---- 筛选 ----

export function SearchInput({ value, placeholder, onChange, onClear, onBlur, iconSide = 'right', autoFocus }: {
  value: string
  placeholder?: string
  onChange: (v: string) => void
  onClear?: () => void
  onBlur?: () => void
  iconSide?: 'left' | 'right'
  autoFocus?: boolean
}) {
  // ADR-0073:右侧图标按 value 切换——空=放大镜,有内容=x(同一位置),不再并排。
  // x 用 onMouseDown preventDefault 阻止焦点转移,避免 blur 抢在 clear 前误判为"非空失焦"。
  const clearButton = value && onClear ? (
    <button className="icon-btn search-clear" onMouseDown={(e) => e.preventDefault()} onClick={onClear} aria-label="clear">
      <X size={14} />
    </button>
  ) : null

  return (
    <div className={
      'search-wrap'
      + (iconSide === 'left' ? ' icon-left' : '')
      + (value ? ' has-value' : '')
      + (iconSide === 'left' ? ' fill' : '')
    }>
      {iconSide === 'left' && <Search size={16} className="search-icon" />}
      <input
        className="search-input"
        value={value}
        placeholder={placeholder}
        title={value || placeholder} // 搜索框缩窄后完整内容靠 tooltip 显示(1.2)
        autoFocus={autoFocus}
        onChange={(e) => onChange(e.target.value)}
        onBlur={onBlur}
      />
      {iconSide === 'right' ? (clearButton ?? <Search size={16} className="search-icon" />) : clearButton}
    </div>
  )
}

export type StatusLabel = DeviceState

const statusOrder: StatusLabel[] = ['in-use', 'idle', 'retrying', 'failed', 'stopped']

// 筛选条鼠标拖拽横滚:仅用 Mouse Events,触屏仍走浏览器原生 touch 滚动(不拦截 touch/pointer)。
// 拖动超过阈值视为拖拽、抑制随后的 click 以免误切换 tab;无横向溢出时不启用。
export function useDragScroll<T extends HTMLElement>() {
  const ref = useRef<T>(null)
  const drag = useRef<{ x: number; left: number; moved: boolean } | null>(null)
  const suppressClick = useRef(false)

  useEffect(() => {
    const el = ref.current
    if (!el) return
    const onMove = (e: MouseEvent) => {
      const d = drag.current
      if (!d) return
      const dx = e.clientX - d.x
      if (Math.abs(dx) > 4) {
        d.moved = true
        el.classList.add('dragging')
      }
      if (d.moved) el.scrollLeft = d.left - dx
    }
    const onUp = () => {
      const d = drag.current
      if (d?.moved) {
        suppressClick.current = true
        // click 在 mouseup 之后同步派发;下一宏任务再解除抑制
        window.setTimeout(() => { suppressClick.current = false }, 0)
      }
      drag.current = null
      el.classList.remove('dragging')
      window.removeEventListener('mousemove', onMove)
      window.removeEventListener('mouseup', onUp)
    }
    const onDown = (e: MouseEvent) => {
      if (e.button !== 0 || el.scrollWidth <= el.clientWidth) return
      drag.current = { x: e.clientX, left: el.scrollLeft, moved: false }
      window.addEventListener('mousemove', onMove)
      window.addEventListener('mouseup', onUp)
    }
    el.addEventListener('mousedown', onDown)
    return () => {
      el.removeEventListener('mousedown', onDown)
      window.removeEventListener('mousemove', onMove)
      window.removeEventListener('mouseup', onUp)
    }
  }, [])

  const onClickCapture = (e: ReactMouseEvent) => {
    if (suppressClick.current) {
      e.preventDefault()
      e.stopPropagation()
    }
  }
  return { ref, onClickCapture }
}

export function StatusTabs({ counts, active, onChange }: {
  counts: Record<StatusLabel, number>
  active: StatusLabel | 'all'
  onChange: (s: StatusLabel | 'all') => void
}) {
  const t = useT()
  const drag = useDragScroll<HTMLDivElement>()
  const tab = (key: StatusLabel | 'all', label: string, n: number) => (
    <button
      key={key}
      className={'tab' + (active === key ? ' active' : '')}
      onClick={() => onChange(key)}
    >
      {label}
      <span className="badge">{n}</span>
    </button>
  )
  const all = statusOrder.reduce((sum, s) => sum + counts[s], 0)
  return (
    <div className="tabs" ref={drag.ref} onClickCapture={drag.onClickCapture}>
      {tab('all', t('common.filter.all'), all)}
      {statusOrder.map((s) => tab(s, t('common.status.' + s), counts[s]))}
    </div>
  )
}

// 窄屏筛选栏:搜索独立一行 + 状态片 + 计数弱化;形态仅随宽度(Q4.5)
export function FilterBar({ query, onQuery, status, onStatus, counts, total, shown }: {
  query: string
  onQuery: (v: string) => void
  status: StatusLabel | 'all'
  onStatus: (s: StatusLabel | 'all') => void
  counts: Record<StatusLabel, number>
  total: number
  shown: number
}) {
  const t = useT()
  const filtered = query !== '' || status !== 'all'
  return (
    <div className="filter-bar">
      <SearchInput
        value={query}
        placeholder={t('devices.searchPlaceholder')}
        onChange={onQuery}
        onClear={() => onQuery('')}
        iconSide="left"
      />
      <StatusTabs counts={counts} active={status} onChange={onStatus} />
      <span className="count-note">
        {filtered ? t('devices.filterResult', { n: shown, total }) : t('devices.allCount', { total })}
      </span>
    </div>
  )
}

// ---- 基础元件 ----

export function EmptyState({ icon = 'search-x', text, hint }: { icon?: IconName; text: string; hint?: string }) {
  return (
    <div className="empty">
      <Icon name={icon} size={84} />
      <div>{text}</div>
      {hint && <div style={{ fontSize: 12 }}>{hint}</div>}
    </div>
  )
}

export function CopyButton({ text, className, disabled, tip }: {
  text: string; className?: string; disabled?: boolean; tip?: string
}) {
  const t = useT()
  const [ok, setOk] = useState(false)
  const copy = async () => {
    if (disabled) return
    try {
      await navigator.clipboard.writeText(text)
    } catch {
      // 剪贴板 API 不可用(非安全上下文等)降级 execCommand
      const ta = document.createElement('textarea')
      ta.value = text
      document.body.appendChild(ta)
      ta.select()
      document.execCommand('copy')
      document.body.removeChild(ta)
    }
    setOk(true)
    setTimeout(() => setOk(false), 1200)
  }
  return (
    <button
      className={'icon-btn' + (className ? ' ' + className : '')}
      disabled={disabled}
      onClick={copy}
      title={ok ? t('common.copied') : (tip || t('common.copy'))}
    >
      <Copy size={14} />
    </button>
  )
}

export function EyeToggle({ hidden, onToggle }: { hidden: boolean; onToggle: () => void }) {
  const t = useT()
  return (
    <button className="icon-btn" onClick={onToggle} aria-label={hidden ? t('common.show') : t('common.hide')}>
      {hidden ? <EyeOff size={14} /> : <Eye size={14} />}
    </button>
  )
}

// Q4.1:隐藏时固定 17 个星号;否则原样 addr
export function MaskedAddress({ addr, hidden }: { addr: string; hidden: boolean }) {
  return <span className="card-addr">{hidden ? '*'.repeat(17) : addr}</span>
}

// 全应用唯一色条出口(§9):颜色只由 tone 决定,几何由 variant 决定;
// PC 8px / 窄屏 4px 与 thin 6px 均由 CSS 控制,严格 0 圆角。
export function ColorBar({ tone, variant = 'row' }: { tone: Tone; variant?: 'row' | 'thin' }) {
  return <div className={'color-bar' + (variant === 'thin' ? ' thin' : '') + ' tone-' + tone} />
}

export function Dropdown({ value, options, onChange }: {
  value: string
  options: { value: string; label: string }[]
  onChange: (v: string) => void
}) {
  const [open, setOpen] = useState(false)
  const ref = useRef<HTMLDivElement>(null)

  // 点击外部关闭
  useEffect(() => {
    if (!open) return
    const close = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) setOpen(false)
    }
    document.addEventListener('mousedown', close)
    return () => document.removeEventListener('mousedown', close)
  }, [open])

  const label = options.find((o) => o.value === value)?.label ?? value
  return (
    <div className="dropdown" ref={ref}>
      <button className="select-box" onClick={() => setOpen(!open)}>
        <span>{label}</span>
        <span className="select-sep" />
        <ChevronDown size={16} />
      </button>
      {open && (
        <div className="dropdown-menu">
          {options.filter((o) => o.value !== value).map((o) => (
            <button
              key={o.value}
              onClick={() => {
                onChange(o.value)
                setOpen(false)
              }}
            >
              {o.label}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}

// ---- 格式化(Q9.4/Q9.5) ----

// 绝对时刻 HH:MM:SS(本地时区):用于「最后成功探活」这类冻结的时间戳,不随每秒 ticker 变化。
// 健康态不显示心跳;探活失败后该值冻结,绝对时刻才可被核对(空/非法 → '—')。
export function formatClock(iso: string): string {
  const ms = Date.parse(iso)
  if (Number.isNaN(ms)) return '—'
  const d = new Date(ms)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

// 时长(Q9.5 调整):1 年按 365 天整折算(不引入闰年浮点);卡片按天/年自适应并封顶,tooltip 给完整可读串。
const SEC_PER_DAY = 86400
const DAYS_PER_YEAR = 365
const CARD_YEAR_CAP = 99     // years > 99 → 卡片显示 >99y 前缀
const TOOLTIP_YEAR_CAP = 999 // years > 999 → tooltip 显示 >999y 前缀

type TFunc = (key: string, vars?: Record<string, string | number>) => string
type DurationParts = { years: number; days: number; hours: number; minutes: number; seconds: number }

const pad2 = (n: number) => String(n).padStart(2, '0')

// 拆分经过秒数;非有限/负数返回 null(调用方显示 '—')。全程整数运算,不涉及时区/闰年日历。
function splitDuration(sec: number): DurationParts | null {
  if (!Number.isFinite(sec) || sec < 0) return null
  const totalDays = Math.floor(sec / SEC_PER_DAY)
  const years = Math.floor(totalDays / DAYS_PER_YEAR)
  return {
    years,
    days: totalDays - years * DAYS_PER_YEAR,
    hours: Math.floor((sec % SEC_PER_DAY) / 3600),
    minutes: Math.floor((sec % 3600) / 60),
    seconds: Math.floor(sec % 60),
  }
}

// 规范串 HH:MM:SS,小时无限累加(如 744:05:12),供 tooltip 原始值使用
export function formatDurationRaw(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) return '—'
  return `${pad2(Math.floor(sec / 3600))}:${pad2(Math.floor((sec % 3600) / 60))}:${pad2(Math.floor(sec % 60))}`
}

// 卡片可见:随长度自动降精度到天/年;>99 年加前缀并保留天时分,宽度稳定在 12ch 内
export function formatDuration(sec: number, t: TFunc): string {
  const p = splitDuration(sec)
  if (!p) return '—'
  const day = t('common.duration.day')
  const year = t('common.duration.year')
  if (p.years > CARD_YEAR_CAP) return `${t('common.duration.over99')} ${p.days}${day} ${pad2(p.hours)}`
  if (p.years > 0) return `${p.years}${year} ${p.days}${day} ${pad2(p.hours)}`
  if (p.days > 0) return `${p.days}${day} ${pad2(p.hours)}:${pad2(p.minutes)}`
  return formatDurationRaw(sec)
}

// tooltip 可读串:带本地化单位;>999 年才封顶,其余给出具体年月日时分秒
export function formatDurationReadable(sec: number, t: TFunc): string {
  const p = splitDuration(sec)
  if (!p) return '—'
  const day = t('common.duration.day')
  const year = t('common.duration.year')
  const hour = t('common.duration.hour')
  const minute = t('common.duration.minute')
  const second = t('common.duration.second')
  if (p.years > TOOLTIP_YEAR_CAP) {
    return `${t('common.duration.over999')}${p.days}${day}${p.hours}${hour}${p.minutes}${minute}${p.seconds}${second}`
  }
  if (p.years > 0) {
    return `${p.years}${year}${p.days}${day}${p.hours}${hour}${p.minutes}${minute}${p.seconds}${second}`
  }
  if (p.days > 0) return `${p.days}${day}${p.hours}${hour}${p.minutes}${minute}${p.seconds}${second}`
  return `${p.hours}${hour}${p.minutes}${minute}${p.seconds}${second}`
}

export function truncate(s: string, n: number): string {
  return s.length > n ? s.slice(0, n) + '…' : s
}

// 布局模式(Q9.1):matchMedia 断点 768px;pc=可收起侧栏,mini=F 图标窄栏
export function useLayoutMode(): 'pc' | 'mini' {
  const get = () => (window.matchMedia('(min-width: 768px)').matches ? 'pc' : 'mini')
  const [mode, setMode] = useState<'pc' | 'mini'>(get)
  useEffect(() => {
    const mq = window.matchMedia('(min-width: 768px)')
    const onChange = () => setMode(get())
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  }, [])
  return mode
}

// 时间文本局部更新:每秒重渲染的 ticker hook(相对时间/时长换算用)
export function useTicker(intervalMs = 1000): number {
  const [now, setNow] = useState(Date.now())
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), intervalMs)
    return () => clearInterval(id)
  }, [intervalMs])
  return now
}

export function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section>
      <h2 style={{ fontSize: 16, marginTop: 0 }}>{title}</h2>
      {children}
    </section>
  )
}
