// 日志页(§10.4/Q5.1):分类 tabs(徽标取 /api/logs/view 的全库分类计数)+搜索;
// 条目=色条+时间+主机+分类名(非 log.level)+摘要+原文+复制。
// 色条由 category 经 tone.ts 唯一决策表下发(不再是 level→色的第二套体系)。
// ADR-0071/0072:游标分页 + SSE 断流横幅 + 首屏骨架 + append 按 id 去重 + 可见性过滤。
// ADR-0073:列表/计数分离传输;前端筛选 + 100 条阈值补拉 + 公共 500 页滚动翻页;搜索独立,清空/失焦恢复全库。

import { useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import {
  ColorBar, CopyButton, EmptyState, Icon, SearchInput, useDragScroll, useLayoutMode,
} from '../components'
import { useStream } from '../stream'
import { LangContext, renderEventText, useT } from '../i18n'
import { getLogsView, normalizeLogRecord, type LogRecord } from '../api'
import { toneOfCategory } from '../tone'
import { SessionLimitBanner, StreamBanner } from './DevicesPage'

const logCategories = ['idle', 'retrying', 'failed', 'stopped', 'app'] as const
type LogCategory = (typeof logCategories)[number] | 'all'
const PAGE_SIZE = 500
const MIN_CACHED = 100 // ADR-0073:切 tab 时缓存中该分类至少 100 条才不补拉

function LogEntry({ log, hostLabel }: { log: LogRecord; hostLabel: string }) {
  const t = useT()
  const lang = useContext(LangContext)
  const levelName = log.category === 'app' ? t('logs.app') : t(`common.status.${log.category}`)
  return (
    <div className="log-card">
      <ColorBar tone={toneOfCategory(log.category)} />
      <div className="log-body">
        <div className="log-meta">
          <span>{formatTs(log.ts)}  {hostLabel}</span>
        </div>
        <div className="log-summary">
          {levelName}: {renderEventText(lang, log.event_type, log.args, log.summary)}
        </div>
        {(log.raw || log.code) && <div className="log-raw">{[log.code, log.raw].filter(Boolean).join(' ')}</div>}
      </div>
      <CopyButton
        className="copy-abs"
        text={[formatTs(log.ts), hostLabel, log.summary, log.raw].filter(Boolean).join('\n')}
      />
    </div>
  )
}

// ts(unix 毫秒)→ 本地「YYYY-MM-DD HH:MM:SS」;非法值显示「—」
function formatTs(ms: number): string {
  const d = new Date(ms)
  if (Number.isNaN(d.getTime())) return '—'
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

// SSE 增量也要遵守当前搜索词;命中列与后端 logging.Query 一致(summary/raw/addr/code/event_type)。
// ADR-0072 LOGUI-01:先补默认空串再做判定,避免 omitempty 字段触发 undefined.toLowerCase。
function matchesKeyword(log: LogRecord, q: string): boolean {
  if (!q) return true
  const needle = q.toLowerCase()
  return [log.summary, log.raw, log.addr, log.code, log.event_type]
    .some((v) => (v ?? '').toLowerCase().includes(needle))
}

export function LogListPage() {
  const t = useT()
  const mode = useLayoutMode()
  const drag = useDragScroll<HTMLDivElement>()
  const { devices, degraded, sessionLimit, onLogAppend } = useStream()

  const [logs, setLogs] = useState<LogRecord[]>([]) // 跨分类累积的缓存池(ADR-0073)
  const [counts, setCounts] = useState<Record<string, number>>({}) // 全库分类计数,来自聚合端点
  const [total, setTotal] = useState(0)
  const [category, setCategory] = useState<LogCategory>('all')
  const [q, setQ] = useState('')
  const committedQ = useRef('') // 当前已下推后端的搜索词
  const queryGen = useRef(0) // 查询代次:新请求丢弃旧响应,避免污染缓存
  const [loading, setLoading] = useState(true)
  const [loadingMore, setLoadingMore] = useState(false)
  const [hasMore, setHasMore] = useState(false)
  const [searchOpen, setSearchOpen] = useState(false)
  const sentinelRef = useRef<HTMLDivElement>(null)

  const nameByAddr = useMemo(() => {
    const m = new Map<string, string>()
    for (const d of devices) m.set(d.addr, d.alias || d.name)
    return m
  }, [devices])

  const hostLabel = (addr: string) => {
    if (!addr) return '—'
    const name = nameByAddr.get(addr)
    return name ? `${name}(${addr})` : addr
  }

  // 统一拉取入口(ADR-0073):replace=true 替换缓存(首屏/搜索),false 追加(阈值补拉/滚动翻页)。
  const fetchView = useCallback((
    cat: LogCategory, keyword: string, limit: number, before: number, replace: boolean,
  ) => {
    const gen = ++queryGen.current
    if (replace) setLoading(true)
    else setLoadingMore(true)
    void getLogsView(cat, keyword, limit, before)
      .then((res) => {
        if (gen !== queryGen.current) return
        const items = res.items.map(normalizeLogRecord)
        setLogs((prev) => {
          if (replace) return items
          const seen = new Set(prev.map((l) => l.id))
          return [...prev, ...items.filter((r) => !seen.has(r.id))]
        })
        setCounts(res.counts)
        setTotal(res.total)
        setHasMore(res.hasMore)
      })
      .catch(() => {
        if (gen !== queryGen.current) return
        if (replace) { setLogs([]); setCounts({}); setTotal(0) }
        setHasMore(false)
      })
      .finally(() => {
        if (gen === queryGen.current) { setLoading(false); setLoadingMore(false) }
      })
  }, [])

  // 首屏:拉全部第一页 500 条 + 全库分类计数(ADR-0073)。
  useEffect(() => { fetchView('all', '', PAGE_SIZE, 0, true) }, [fetchView])

  // 搜索应用:非空 debounce 下推;删空不走这里,交给 blur/clear 恢复全库。
  const applySearch = useCallback((keyword: string) => {
    committedQ.current = keyword
    fetchView('all', keyword, PAGE_SIZE, 0, true)
  }, [fetchView])

  useEffect(() => {
    if (!q) return
    const id = window.setTimeout(() => applySearch(q), 300)
    return () => window.clearTimeout(id)
  }, [q, applySearch])

  // 切 tab:缓存足够则纯前端筛选不请求;不足且全库还有则补拉 100 条(ADR-0073)。
  const switchCategory = (k: LogCategory) => {
    setCategory(k)
    const cached = k === 'all' ? logs.length : logs.filter((l) => l.category === k).length
    const full = k === 'all' ? total : (counts[k] ?? 0)
    setHasMore(cached < full)
    if (k === 'all' || cached >= MIN_CACHED) return
    if (cached < full) void fetchView(k, committedQ.current, MIN_CACHED, 0, false)
  }

  // 前端筛选:分类只在渲染时过滤缓存,切 tab 不改 counts(ADR-0073)。
  const visible = useMemo(
    () => category === 'all' ? logs : logs.filter((l) => l.category === category),
    [logs, category],
  )

  // 公共 500 页滚动翻页(ADR-0073):以当前分类可见列表的最后一条 id 为游标。
  const loadPage = useCallback(() => {
    if (loadingMore || !hasMore || visible.length === 0) return
    fetchView(category, committedQ.current, PAGE_SIZE, visible[visible.length - 1].id, false)
  }, [fetchView, category, hasMore, loadingMore, visible])

  useEffect(() => {
    const el = sentinelRef.current
    if (!el || !hasMore || loadingMore) return
    const io = new IntersectionObserver((entries) => {
      if (entries[0]?.isIntersecting) loadPage()
    })
    io.observe(el)
    return () => io.disconnect()
  }, [hasMore, loadingMore, loadPage, loading])

  // SSE 增量:先按当前搜索词过滤,再进缓存(不按 category 丢弃),计数同步自增(ADR-0073)。
  useEffect(() => onLogAppend((raw) => {
    const rec = normalizeLogRecord(raw)
    if (!matchesKeyword(rec, committedQ.current)) return
    setLogs((prev) => (prev.some((l) => l.id === rec.id) ? prev : [rec, ...prev]))
    setCounts((prev) => ({ ...prev, [rec.category]: (prev[rec.category] ?? 0) + 1 }))
    setTotal((n) => n + 1)
  }), [onLogAppend])

  const catLabel = (k: string) => (k === 'app' ? t('logs.app') : t(`common.status.${k}`))

  const tabs = (
    <div className="tabs" ref={drag.ref} onClickCapture={drag.onClickCapture}>
      <button className={'tab' + (category === 'all' ? ' active' : '')} onClick={() => switchCategory('all')}>
        {t('common.filter.all')} <span className="badge">{total}</span>
      </button>
      {logCategories.map((k) => (
        <button key={k} className={'tab' + (category === k ? ' active' : '')} onClick={() => switchCategory(k)}>
          {catLabel(k)} <span className="badge">{counts[k] ?? 0}</span>
        </button>
      ))}
    </div>
  )

  const searchBox = (
    <SearchInput
      value={q}
      placeholder={t('logs.searchPlaceholder')}
      onChange={setQ}
      autoFocus={mode === 'pc'}
      iconSide={mode === 'pc' ? 'right' : 'left'}
      // ADR-0073 LOGUI-06:空且失焦才恢复全库;非空失焦仅收起,保留结果供查看。
      onBlur={() => {
        setSearchOpen(false)
        if (!q && committedQ.current) applySearch('')
      }}
      onClear={() => {
        setQ('')
        setSearchOpen(false)
        applySearch('')
      }}
    />
  )

  return (
    <div>
      {sessionLimit && <SessionLimitBanner />}
      {!sessionLimit && degraded !== 'none' && <StreamBanner degraded={degraded} />}
      {mode === 'pc' ? (
        <div className="toolbar page-head">
          {tabs}
          <span className="toolbar-spacer" />
          {searchOpen ? searchBox : (
            <button className="icon-btn" aria-label="search" onClick={() => setSearchOpen(true)}>
              <Icon name="search" />
            </button>
          )}
        </div>
      ) : (
        <div className="filter-bar">
          {searchBox}
          {tabs}
        </div>
      )}
      {loading && Array.from({ length: 6 }, (_, i) => <div key={i} className="log-skeleton" aria-hidden="true" />)}
      {!loading && visible.map((l) => <LogEntry key={l.id} log={l} hostLabel={hostLabel(l.addr)} />)}
      {!loading && visible.length === 0 && <EmptyState text={t('logs.empty')} />}
      {!loading && hasMore && (
        <div className="log-more" ref={sentinelRef}>
          <button type="button" className="link-btn" disabled={loadingMore} onClick={loadPage}>
            {loadingMore ? t('logs.loadingMore') : t('logs.loadMore')}
          </button>
        </div>
      )}
    </div>
  )
}
