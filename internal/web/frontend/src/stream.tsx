// SSE 实时推送(§4.6)+ 前端兜底(§2.3/Q1.4):
// 1 个心跳周期无推送 → degraded='retry'(橙);3 个周期 → 'dead'(红);
// 两种进入均写前端事件日志(source=frontend 由后端强制;关停终态接管时跳过);推送恢复即回滚。
// ADR-0072 STREAM-01/HIDDEN-01:关停判定只在连续 3 周期静默后成立,fetch 失败仅标客户端离线;
// 标签页回到前台重置静默起点,避免后台节流误判。
//
// 订阅模型(ADR-0022):模块级 hub 持有唯一 EventSource + listeners Set;
// 消费者经 useSyncExternalStore 订阅,ES 只创建一次,回调不依赖渲染时序。

import { createContext, useCallback, useContext, useSyncExternalStore } from 'react'
import { apiUrl, getDevices, postFrontendLog, type Counts, type Device, type LogRecord } from './api'
import { pushToast, type ToastLevel } from './toast'

export type Degraded = 'none' | 'retry' | 'dead'

interface StreamState {
  devices: Device[]
  counts: Counts
  degraded: Degraded
  sessionLimit: boolean // SSE 会话数已达上限(ADR-0025)
  backendStopping: boolean // 后端已广播关停(C4-b);压过降级横幅,后端重启后清除
  refresh: () => void
  onLogAppend: (fn: (rec: LogRecord) => void) => () => void
}

export const StreamContext = createContext<StreamState | null>(null)

const emptyCounts: Counts = { 'in-use': 0, idle: 0, retrying: 0, failed: 0, stopped: 0 }

export function useStream(): StreamState {
  const s = useContext(StreamContext)
  if (!s) throw new Error('useStream 必须在 StreamContext 内使用')
  return s
}

// ---- 模块级 hub:ES / 计时器 / 快照 与 React 树解耦 ----

type Snapshot = { devices: Device[]; counts: Counts; degraded: Degraded; sessionLimit: boolean; backendStopping: boolean }

let snap: Snapshot = { devices: [], counts: emptyCounts, degraded: 'none', sessionLimit: false, backendStopping: false }
const listeners = new Set<() => void>()
const logListeners = new Set<(rec: LogRecord) => void>()
let lastEventAt = Date.now()
let degraded: Degraded = 'none'
let periodSec = 30
let started = false

function notify() {
  for (const fn of listeners) fn()
}

function setSnap(next: Snapshot) {
  snap = next
  notify()
}

function markEvent() {
  lastEventAt = Date.now()
  // 收到任意推送即证明流恢复:清除降级与会话上限提示。
  // backendStopping 是粘性终态,只由 devices-snapshot(后端重启后的首条全量快照)清除。
  if (degraded !== 'none' || snap.sessionLimit) {
    degraded = 'none'
    setSnap({ ...snap, degraded, sessionLimit: false })
  }
}

// EventSource 拿不到非 200 的响应体(含 429):单独 fetch 探测确认是否会话上限。
// 探测连接立刻 abort,不会占用名额。
let probingLimit = false
function probeSessionLimit() {
  if (probingLimit) return
  probingLimit = true
  const ctrl = new AbortController()
  void fetch(apiUrl('/stream'), { signal: ctrl.signal })
    .then(async (resp) => {
      if (resp.status === 429) {
        try {
          const data = (await resp.json()) as { code?: string }
          if (data.code === 'E_SESSION_LIMIT') {
            setSnap({ ...snap, sessionLimit: true })
          }
        } catch { /* 忽略解析失败 */ }
      }
    })
    .catch(() => { /* 网络错误不判定为上限 */ })
    .finally(() => { ctrl.abort(); probingLimit = false })
}

// fromSnapshot=true 仅用于 SSE 的 devices-snapshot 事件。关停期间后端不再推快照
// (serve 对关停中的连接直接发 backend-stopping),所以收到快照即证明后端已重启。
// 在途 getDevices/refresh 的回包不能清终态,否则连接回收触发的延迟回包会把卡片冲掉。
function applyDevices(devices: Device[], counts: Counts, fromSnapshot = false) {
  const cleared = fromSnapshot && snap.backendStopping
  setSnap({
    devices, counts, degraded, sessionLimit: snap.sessionLimit,
    backendStopping: cleared ? false : snap.backendStopping,
  })
}

function setBackendStopping() {
  if (!snap.backendStopping) setSnap({ ...snap, backendStopping: true })
}

// EventSource 只能拿到 429 一种非 200 响应:轮询 /api/meta 判断后端是否真的关停。
// ADR-0072 STREAM-01:只有 SSE 已连续 3 个心跳周期无事件(§2.3 的 dead 阈值)才允许判定;
// fetch 失败只标客户端离线(由静默计时器的降级横幅体现),不弹全屏终态卡。
// 只有 meta 明确回报 STOPPING/STOPPED 才置终态,覆盖会话上限标签与收不到广播的关停场景。
let probingGone = false
const goneSilenceMs = () => Math.max(1, periodSec) * 1000 * 3
function silentLongEnough(): boolean { return Date.now() - lastEventAt >= goneSilenceMs() }
function probeBackendGone() {
  if (probingGone || snap.backendStopping || !silentLongEnough()) return
  probingGone = true
  void fetch(apiUrl('/meta'))
    .then(async (resp) => {
      // 401/403 是鉴权或来源问题,后端仍在运行,不能误判为关停。
      if (!resp.ok) return
      const data = (await resp.json()) as { lifecycle?: string }
      if (data.lifecycle === 'STOPPING' || data.lifecycle === 'STOPPED') setBackendStopping()
    })
    .catch(() => { /* 网络不可达 = 客户端离线;静默由 degraded 横幅表达,不是后端关停证据 */ })
    .finally(() => { probingGone = false })
}

function startHub(period: number) {
  periodSec = Math.max(1, period)
  if (started) return
  started = true
  lastEventAt = Date.now()

  // ADR-0072 HIDDEN-01:后台标签页会被浏览器节流/暂停 SSE,回到前台时重置静默起点,
  // 避免把"页面隐藏期间的停顿"误判成后端断流;pageshow 覆盖 bfcache 恢复。
  const resetSilence = () => {
    if (document.visibilityState === 'visible') lastEventAt = Date.now()
  }
  document.addEventListener('visibilitychange', resetSilence)
  window.addEventListener('pageshow', resetSilence)

  const es = new EventSource(apiUrl('/stream'))
  es.addEventListener('devices-snapshot', (ev) => {
    markEvent()
    try {
      const d = JSON.parse((ev as MessageEvent).data) as { devices: Device[]; counts: Counts }
      applyDevices(d.devices ?? [], d.counts ?? emptyCounts, true)
    } catch {
      /* 快照解析失败忽略,等下一次 */
    }
  })
  es.addEventListener('log-append', (ev) => {
    markEvent()
    try {
      const rec = JSON.parse((ev as MessageEvent).data) as LogRecord
      for (const fn of logListeners) fn(rec)
    } catch {
      /* 忽略 */
    }
  })
	es.addEventListener('app_notify', (ev) => {
		markEvent()
		try {
			const d = JSON.parse((ev as MessageEvent).data) as {
				notices?: { code?: string; level?: string; summary?: string; args?: Record<string, string | number> }[]
			}
			for (const n of d.notices ?? []) {
				// ADR-0071 UI-12:防御性兼容——后端通知级别实际只有 error/warning/success/info,
				// 若收到 caution 则归一到 warning,与主题页 warn 色条同源,避免两套口径。
				const level = (n.level === 'caution' ? 'warning'
					: n.level === 'error' || n.level === 'warning' || n.level === 'success' || n.level === 'info'
						? n.level : 'info') as ToastLevel
				pushToast(n.summary ?? '', level, n.code ?? '', n.args ?? {})
			}
		} catch { /* 忽略解析失败 */ }
	})
	es.addEventListener('heartbeat', () => { markEvent() })
	es.addEventListener('backend-stopping', () => {
		// C4-b:后端广播关停 → 粘性终态,压过降级横幅;后端重启后由首条快照清除。
		setBackendStopping()
	})
	es.onerror = () => {
		probeSessionLimit() // 连接失败(含 429)时探测是否会话上限
		probeBackendGone()  // 仅静默已达 3 周期时才探测关停(见上)
	}

  setInterval(() => {
    const silentMs = Date.now() - lastEventAt
    const periodMs = Math.max(1, periodSec) * 1000
    const next: Degraded = silentMs >= periodMs * 3 ? 'dead' : silentMs >= periodMs ? 'retry' : 'none'
		if (!snap.backendStopping && (next === 'dead' || snap.sessionLimit)) probeBackendGone()
		if (next !== degraded) {
			degraded = next
			setSnap({ ...snap, degraded })
			if (snap.backendStopping) return // 关停终态已接管,无需再写降级日志
			if (next === 'retry') {
        void postFrontendLog(
          'SSE push interrupted for over one heartbeat; marked retrying locally',
          'warning', 'frontend_sse_retry')
      } else if (next === 'dead') {
        void postFrontendLog(
          'SSE push interrupted for over three heartbeats; marked failed locally',
          'error', 'frontend_sse_dead')
      }
    }
  }, 1000)

  getDevices()
    .then((d) => applyDevices(d.devices, d.counts))
    .catch(() => { /* 静态兜底失败留待推送/定时刷新 */ })
}

function subscribe(fn: () => void) {
  listeners.add(fn)
  return () => { listeners.delete(fn) }
}

function getSnapshot(): Snapshot {
  return snap
}

// useStreamSource 由 App 根调用:启动唯一 hub,经 useSyncExternalStore 投影到 React
export function useStreamSource(period: number): StreamState {
  startHub(period)
  const s = useSyncExternalStore(subscribe, getSnapshot, getSnapshot)

  const refresh = useCallback(() => {
    getDevices()
      .then((d) => applyDevices(d.devices, d.counts))
      .catch(() => { /* 静态兜底失败留待下一次推送/定时刷新 */ })
  }, [])

  const onLogAppend = useCallback((fn: (rec: LogRecord) => void) => {
    logListeners.add(fn)
    return () => { logListeners.delete(fn) }
  }, [])

  return { devices: s.devices, counts: s.counts, degraded: s.degraded, sessionLimit: s.sessionLimit, backendStopping: s.backendStopping, refresh, onLogAppend }
}
