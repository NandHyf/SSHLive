// 设备列表页(§10.3/§2.1):PC tabs + 搜索展开;窄屏 FilterBar;卡片=色条+名称+备注+地址+状态。

import { useContext, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { PenLine } from 'lucide-react'
import {
  ColorBar, CopyButton, EmptyState, EyeToggle, FilterBar, Icon, MaskedAddress, SearchInput,
  StatusTabs, formatClock, formatDuration, formatDurationRaw, formatDurationReadable, truncate,
  useLayoutMode, useTicker, type StatusLabel,
} from '../components'
import { useStream } from '../stream'
import { LangContext, renderEventText, useT, type Lang } from '../i18n'
import { putAlias, startDevice, stopDevice, type Device, type TaskView } from '../api'

// 卡片内状态:显隐(默认隐藏,不记忆——重进页面重置 Q4.2)与详情展开(纯卡内 state)
function DeviceCard({ device, onRefresh }: { device: Device; onRefresh: () => void }) {
  const t = useT()
  const lang = useContext(LangContext)
  const now = useTicker() // 仅驱动「已连接」秒表;心跳用冻结的绝对时刻,不随秒针变化
  // 错误摘要:英文原文落库,按当前语言渲染译文;复制仍取原文(见 ErrorDetail)
  const errorSummary = device.error
    ? renderEventText(lang, device.error.event_type, device.error.args, device.error.summary)
    : ''
  const [hidden, setHidden] = useState(true)
  const [expanded, setExpanded] = useState(false)

  // §2.1 色条口径:establishing(建立中)按已停止色条
  const tone: StatusLabel = device.establishing ? 'stopped' : device.state

  // ADR-0042 详情可用性:只在确有可看信息时解除禁用。
  // 建立中/已停止一律禁用(Q4.4,建立中同已停止,即使 tasks 非空);
  // 重试中/异常终止有错误详情;使用中/空闲中仅在还有任务占用时可展开。
  const isErrorState = device.state === 'retrying' || device.state === 'failed'
  const detailDisabled = device.establishing || device.state === 'stopped'
    || (!isErrorState && device.tasks.length === 0)
  const canExpand = !detailDisabled

  // 本地展开意图会随 SSE 快照过期:失去可展开条件即归零,
  // 避免设备恢复后旧 expanded 让详情「复活」,也保证按钮文案与内容区同源。
  useEffect(() => {
    if (!canExpand && expanded) setExpanded(false)
  }, [canExpand, expanded])
  const effectiveExpanded = expanded && canExpand
  const errorExpanded = effectiveExpanded && isErrorState
  const occupancyExpanded = effectiveExpanded && !errorExpanded

  // 最后成功探活:健康态不显示;重试/异常态替换时间槽位,冻结后显示绝对时刻供核对
  const probeText = device.last_heartbeat
    ? `${t('devices.lastSuccessfulProbe')} ${formatClock(device.last_heartbeat)}`
    : t('devices.noSuccessfulProbe')

  // 摘要行(§2.1):使用中/空闲中=任务·通道·连接·时长;建立中=连接建立中…;
  // 重试/异常=错误摘要(截断)·最后成功探活;已停止=未发起连接
  let summary: ReactNode
  if (device.establishing) {
    summary = t('devices.connecting')
  } else if (device.state === 'in-use' || device.state === 'idle') {
    const connSec = device.connected_for
      ? Math.max(0, Math.floor((now - Date.parse(device.connected_for)) / 1000))
      : -1
    const base = [
      `${device.tasks.length}${t('devices.tasks')}`,
      `${device.channels.used}/${device.channels.total}${t('devices.channels')}`,
      `${t('devices.connections')} ${device.connections.used}/${device.connections.total}`,
    ].join(' · ')
    const tip = connSec >= 0
      ? t('common.duration.full', {
          raw: formatDurationRaw(connSec),
          readable: formatDurationReadable(connSec, t),
        })
      : ''
    summary = (
      <>
        {base} · {t('devices.connectedFor')}{' '}
        <span className="card-duration" {...(tip ? { title: tip } : {})}>{formatDuration(connSec, t)}</span>
      </>
    )
  } else if (device.state === 'retrying' || device.state === 'failed') {
    summary = [truncate(errorSummary, 60), probeText].filter(Boolean).join(' · ')
  } else {
    summary = t('devices.noConnection')
  }

  // 操作链接(§2.1/D6):stopped→启动;failed→重新连接;in-use/idle/retrying→停止连接;
  // 重试中不显示重新连接;详情禁用口径见上方 ADR-0042

  const act = async (fn: (id: string) => Promise<unknown>) => {
    try {
      await fn(device.id)
      onRefresh()
    } catch (err) {
      alert((err as Error).message)
    }
  }

  const actions = (
    <div className="card-actions">
      <button
        className="link-btn"
        disabled={detailDisabled}
        onClick={() => setExpanded(!effectiveExpanded)}
      >
        {effectiveExpanded ? t('common.action.collapse') : t('common.action.detail')}
      </button>
      {device.state === 'stopped' ? (
        <button className="link-btn" onClick={() => act(startDevice)}>{t('common.action.start')}</button>
      ) : device.state === 'failed' ? (
        <button className="link-btn" onClick={() => act(startDevice)}>{t('common.action.reconnect')}</button>
      ) : (
        <button className="link-btn" onClick={() => act(stopDevice)}>{t('common.action.stop')}</button>
      )}
    </div>
  )

  return (
    <div className="card">
      <ColorBar tone={tone} />
      <div className="card-body">
        <div className="card-row1">
          <div className="card-name-wrap">
            <EditableAlias device={device} onCommitted={onRefresh} />
          </div>
          <div className="card-addr-wrap">
            <MaskedAddress addr={device.addr} hidden={hidden} />
            <EyeToggle hidden={hidden} onToggle={() => setHidden(!hidden)} />
          </div>
          <span className={'card-status' + (tone === 'failed' ? ' em' : '')}>
            {t('common.status.' + tone)}
          </span>
        </div>
        {occupancyExpanded && <OccupancyDetail tasks={device.tasks} />}
        {errorExpanded && (
          <ErrorDetail
            code={device.error?.code}
            summary={device.error?.summary}
            raw={device.error?.raw}
            display={errorSummary}
            probeText={probeText}
          />
        )}
        <div className="card-row2">
          {!errorExpanded && <div className="card-summary">{summary}</div>}
          {errorExpanded && <div className="card-summary" />}
          {actions}
        </div>
      </div>
    </div>
  )
}

// 任务占用:每任务一条浅灰行块 + 右端复制 session id;无标题;摘要行保留
// 复制只取 session id(通道身份键);agent/task 仅供查看,需上下文时手动选中
function OccupancyDetail({ tasks }: { tasks: TaskView[] }) {
  const t = useT()
  return (
    <>
      {tasks.map((task, i) => {
        const sessionId = task.session_id.trim()
        const label = [task.agent_name, task.task_name, task.session_id]
          .filter((s) => s !== '')
          .join(' · ') || t('common.unknownTask')
        return (
          <div key={i} className="task-row">
            <span className="task-label">{label}</span>
            <CopyButton
              text={sessionId}
              disabled={!sessionId}
              tip={t('common.copySession')}
            />
          </div>
        )
      })}
    </>
  )
}

// 错误详情:浅灰原文框替代摘要行,无标题/错误码;copy 在框内右上;末行附最后成功探活
function ErrorDetail({ code, summary, raw, display, probeText }: {
  code?: string; summary?: string; raw?: string; display?: string; probeText?: string
}) {
  const rawLine = raw && raw !== summary ? raw : ''
  // 显示译文,复制始终为英文原文(summary + raw)
  const copyText = [summary, rawLine].filter((s) => s).join('\n') || code || ''
  const displayText = [display, rawLine].filter((s) => s).join('\n') || code || ''
  return (
    <div className="error-box">
      {displayText}
      {probeText && <div className="error-probe">{probeText}</div>}
      <CopyButton text={copyText} />
    </div>
  )
}

// 备注编辑(Q4.3):pen-line 触发行内编辑,仅备注名可改;回车/失焦提交、Esc 取消
// 原地编辑:编辑态输入框替换名称显示(不在名称旁另起一个框);draft 初值取当前显示名。
function EditableAlias({ device, onCommitted }: { device: Device; onCommitted: () => void }) {
  const t = useT()
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const initialDraft = useRef('')

  const commit = async () => {
    setEditing(false)
    // 与进入编辑时的初值比较:无备注设备初值是显示名,避免原样失焦把 IP 误写成备注。
    if (draft !== initialDraft.current) {
      try {
        await putAlias(device.id, draft)
        onCommitted()
      } catch (err) {
        alert((err as Error).message)
      }
    }
  }

  const startEdit = () => {
    initialDraft.current = device.alias || device.name
    setDraft(initialDraft.current)
    setEditing(true)
  }

  if (!editing) {
    return (
      <>
        <span className="card-name">{device.alias || device.name}</span>
        <button className="icon-btn" aria-label={t('common.edit')} onClick={startEdit}>
          <PenLine size={14} />
        </button>
      </>
    )
  }
  return (
    <input
      className="alias-input"
      autoFocus
      value={draft}
      onChange={(e) => setDraft(e.target.value)}
      onKeyDown={(e) => {
        if (e.key === 'Enter') void commit()
        if (e.key === 'Escape') setEditing(false)
      }}
      onBlur={() => void commit()}
    />
  )
}

// F 版过滤(§10.3):名称/备注(alias)/地址/原始与译文错误摘要 包含(不分大小写) AND 状态等值;
// 状态按 d.state 直接比较,establishing 不改状态。
function filterDevices(devices: Device[], query: string, status: StatusLabel | 'all', lang: Lang): Device[] {
  const q = query.toLowerCase()
  return devices.filter((d) => {
    if (status !== 'all' && d.state !== status) return false
    if (!q) return true
    const err = d.error
    const translated = err ? renderEventText(lang, err.event_type, err.args, err.summary) : ''
    const hay = `${d.name} ${d.alias} ${d.addr} ${err?.summary ?? ''} ${translated}`.toLowerCase()
    return hay.includes(q)
  })
}

export function DeviceListPage() {
  const t = useT()
  const mode = useLayoutMode()
  const { devices, counts, degraded, sessionLimit, refresh } = useStream()
  const [query, setQuery] = useState('')
  const [status, setStatus] = useState<StatusLabel | 'all'>('all')
  const [searchOpen, setSearchOpen] = useState(false)

  const lang = useContext(LangContext)
  const shown = useMemo(() => filterDevices(devices, query, status, lang), [devices, query, status, lang])

  const pcToolbar = (
    <div className="toolbar page-head">
      <StatusTabs counts={counts} active={status} onChange={setStatus} />
      <span className="toolbar-spacer" />
      {searchOpen ? (
        <SearchInput
          value={query}
          placeholder={t('devices.searchPlaceholder')}
          onChange={setQuery}
          autoFocus
          // 失焦即收起:有筛选词时保留结果(query 不清),空框则回到折叠的放大镜按钮。
          onBlur={() => setSearchOpen(false)}
          onClear={() => {
            setQuery('')
            setSearchOpen(false)
          }}
        />
      ) : (
        <button className="icon-btn" aria-label={t('devices.searchPlaceholder')} onClick={() => setSearchOpen(true)}>
          <Icon name="search" />
        </button>
      )}
    </div>
  )

  return (
    <div>
      {sessionLimit && <SessionLimitBanner />}
      {!sessionLimit && degraded !== 'none' && <StreamBanner degraded={degraded} />}
      {mode === 'pc' ? pcToolbar : (
        <FilterBar
          query={query}
          onQuery={setQuery}
          status={status}
          onStatus={setStatus}
          counts={counts}
          total={devices.length}
          shown={shown.length}
        />
      )}
      {shown.map((d) => <DeviceCard key={d.id} device={d} onRefresh={refresh} />)}
      {shown.length === 0 && (
        <EmptyState text={t('devices.empty')} hint={t('devices.searchPlaceholder')} />
      )}
      {/* SSE 之外叠加固定 30s 定时刷新兜底;仅与默认心跳同频,
          heartbeat_interval 改为非 30s 时不再同频(AutoRefresh 无 interval 入参)。 */}
      <AutoRefresh onRefresh={refresh} />
    </div>
  )
}

function AutoRefresh({ onRefresh }: { onRefresh: () => void }) {
  useEffect(() => {
    const id = setInterval(onRefresh, 30_000)
    return () => clearInterval(id)
  }, [onRefresh])
  return null
}

export function StreamBanner({ degraded }: { degraded: 'retry' | 'dead' }) {
  const t = useT()
  return (
    <div className={'stream-banner ' + degraded}>
      {degraded === 'retry' ? t('common.status.retrying') : t('common.status.failed')}
    </div>
  )
}

// ADR-0025:会话上限横幅覆盖降级提示,明确告诉用户是会话数而非网络问题。
export function SessionLimitBanner() {
  const t = useT()
  return <div className="stream-banner dead">{t('common.sessionLimit')}</div>
}
