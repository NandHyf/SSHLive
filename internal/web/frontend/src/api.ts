// API 客户端(§4.0):错误统一 {code,message};来源与鉴权统一由后端 RequestBoundary 校验(ADR-0071)。

declare global {
  interface Window { __SSHLIVE_BASE__?: string }
}

// ADR-0066:子路径部署由后端在 index.html 注入基址(如 "/alice");空串=当前行为。
const API_BASE = typeof window !== 'undefined' && window.__SSHLIVE_BASE__ ? window.__SSHLIVE_BASE__ : ''
export function apiUrl(path: string): string { return API_BASE + '/api' + path }

export type HttpMethod = 'GET' | 'POST' | 'PUT'

export class ApiError extends Error {
  code: string
  lockedUntil?: string // ADR-0063:锁定期响应的固定解锁时间戳(RFC3339)
  constructor(code: string, message: string, lockedUntil?: string) {
    super(message)
    this.code = code
    this.lockedUntil = lockedUntil
  }
}

// ADR-0056:运行中 401 全局引导。由 App 注册;鉴权自身接口排除,避免循环。
let unauthorizedHandler: (() => void) | null = null
export function setUnauthorizedHandler(fn: (() => void) | null): void {
  unauthorizedHandler = fn
}

export async function apiRequest<T>(method: HttpMethod, path: string, body?: unknown): Promise<T> {
  const opts: RequestInit = { method, headers: {} }
  if (body !== undefined) {
    opts.headers = { 'Content-Type': 'application/json' }
    opts.body = JSON.stringify(body)
  }
  const resp = await fetch(apiUrl(path), opts)
  // 错误结构可能是 4xx/5xx 的 {code,message},也可能是业务软错误的 200+{error:{code,message}}
  // (非幂等专属:E_THEME_FATAL/E_DEGRADED/E_LIMIT_REACHED 等均走此形态)。
  const text = await resp.text()
  let data: unknown = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      throw new ApiError('E_INTERNAL', '响应不是合法 JSON')
    }
  }
  const soft = (data as { error?: { code?: string; message?: string } } | null)?.error
  if (soft?.code) {
    throw new ApiError(soft.code, soft.message ?? '')
  }
  if (!resp.ok) {
    const hard = data as { code?: string; message?: string; locked_until?: string } | null
    if (resp.status === 401 && hard?.code === 'E_UNAUTHORIZED'
      && path !== '/auth/status' && path !== '/login' && path !== '/setup') {
      unauthorizedHandler?.()
    }
    throw new ApiError(hard?.code ?? 'E_HTTP_' + resp.status, hard?.message ?? resp.statusText, hard?.locked_until)
  }
  return data as T
}

// ---- 后端数据形状(与 internal/state、internal/api 的 json 标签一一对应) ----

export type DeviceState = 'in-use' | 'idle' | 'retrying' | 'failed' | 'stopped'

export interface TaskView {
  agent_name: string
  task_name: string
  session_id: string
  since: string
}

export interface UsedTotal {
  used: number
  total: string
}

export interface ErrorView {
  code: string
  summary: string // 英文原文
  raw: string
  event_type?: string
  args?: Record<string, string | number>
}

export interface Device {
  id: string
  name: string
  addr: string
  state: DeviceState
  establishing: boolean
  tasks: TaskView[]
  channels: UsedTotal
  connections: UsedTotal
  last_heartbeat: string
  connected_for: string
  alias: string
  error?: ErrorView
}

export type Counts = Record<DeviceState, number>

export interface LogRecord {
  id: number
  ts: number // unix 毫秒(后端 int64)
  source: 'backend' | 'frontend'
  category: string
  level: string
  event_type: string
  addr: string
  code: string
  summary: string // 英文原文
  raw: string
  ref?: string
  args?: Record<string, string | number>
}

// ADR-0072 LOGUI-01:后端 omitempty 会让 SSE 增量缺 raw/code 等字符串字段。
// 统一补默认空串再进列表/搜索,避免 undefined.toLowerCase() 崩溃;不改变搜索语义。
export function normalizeLogRecord(rec: LogRecord): LogRecord {
  return {
    ...rec,
    source: rec.source ?? 'backend',
    category: rec.category ?? '',
    level: rec.level ?? '',
    event_type: rec.event_type ?? '',
    addr: rec.addr ?? '',
    code: rec.code ?? '',
    summary: rec.summary ?? '',
    raw: rec.raw ?? '',
  }
}

export interface ThemeMeta {
  name: string
  display: Record<string, string>
  active: boolean
  compatibility: { level: 'ok' | 'partial' | 'fatal'; count: number }
  vars?: Record<string, string>
}

export interface Meta {
  version: string // 产品发布版本(0.8.0)
  api_version: number // ADR-0076:HTTP 契约代际,与产品版本分离
  platform: string
  data_dir: string
  heartbeat_interval: number
  api_count: number
  lifecycle: string
}

export interface Settings {
  language: string
  theme: string
  'log-retention-days'?: number // ADR-0034:-1=永不清除,有效 1-3650
  'log-size-limit-mib'?: number // ADR-0074:-1=禁用体积规则,有效 1-102400 MiB
  'log-size-keep-ratio'?: number // ADR-0074:保留比例 0-99,0=清空
  // ADR-0074/0075:内部确认标记,不进 UI;前端确认/取消/显式改配置置位,
  // 后端 POST /api/logs/trim 成功也置位,与 logclean.Check 共用同一事实源。
  'log-size-trim-notice-shown'?: boolean
  [key: string]: unknown
}

// 设置页「存储占用」的后端统计(ADR-0032/0033/0071/0072/0074)。
export interface LogStats {
  count: number
  total: number // 与 count 同值,后端恒定返回(ADR-0071 UI-03)
  db_bytes: number // 逻辑口径(page_count*page_size),清理记账用
  physical_bytes: number // ADR-0074:logs.db+wal+shm 物理占用,展示与体积阈值口径
  oldest_ts: number
  newest_ts: number
  last_cleanup_at: number
  last_deleted: number
  dropped: number // ADR-0072 ③:审计丢弃计数,前端当前不消费
  requeued: number // ADR-0072 ③:审计重入队计数,前端当前不消费
}

// ADR-0073:日志页聚合入口——列表与全库分类计数一次返回。
// counts 只受 q 过滤、不受 category 影响,故 tab 徽标不随选中项跳变。
export interface LogView {
  items: LogRecord[]
  counts: Record<string, number>
  total: number
  hasMore: boolean
}

export interface LogClearResult {
  deleted: number
  freed_bytes: number
  db_bytes: number
}

export interface ExitSummary {
  active_conns: number
  running_channels: number
}

// ---- 页面用到的具体请求 ----

export const getDevices = () =>
  apiRequest<{ devices: Device[]; counts: Counts }>('GET', '/devices')

export const startDevice = (id: string) =>
  apiRequest<Device>('POST', `/devices/${encodeURIComponent(id)}/start`)

export const stopDevice = (id: string) =>
  apiRequest<Device>('POST', `/devices/${encodeURIComponent(id)}/stop`)

// Q4.3:空 alias=清除备注;后端按 ip:port 写 hosts-alias,IP/端口不可编辑。
export const putAlias = (id: string, alias: string) =>
  apiRequest<Device>('PUT', `/devices/${encodeURIComponent(id)}/alias`, { alias })

// 历史/备用端点:ADR-0071 UI-03 游标分页(服务端按 id 倒序);当前日志页统一走
// getLogsView(ADR-0073),此导出仅保留给旧调用方。
export const getLogs = (category: string, q: string, limit?: number, before?: number) => {
  const params = new URLSearchParams({ category })
  if (q) params.set('q', q)
  if (limit !== undefined && limit > 0) params.set('limit', String(limit))
  if (before !== undefined && before > 0) params.set('before', String(before))
  return apiRequest<LogRecord[]>('GET', `/logs?${params}`)
}

// ADR-0073:日志页聚合入口,一次拿列表 + 全库分类计数 + 总数 + hasMore。
export const getLogsView = (category: string, q: string, limit?: number, before?: number) => {
  const params = new URLSearchParams({ category })
  if (q) params.set('q', q)
  if (limit !== undefined && limit > 0) params.set('limit', String(limit))
  if (before !== undefined && before > 0) params.set('before', String(before))
  return apiRequest<LogView>('GET', `/logs/view?${params}`)
}

export const getThemes = () => apiRequest<ThemeMeta[]>('GET', '/themes')

export const applyThemeApi = (name: string) =>
  apiRequest<{ ok: boolean }>('POST', `/themes/${encodeURIComponent(name)}/apply`)

export const getSettings = () => apiRequest<Settings>('GET', '/settings')

export const putSettings = (patch: {
  language?: string
  'log-retention-days'?: number
  'log-size-limit-mib'?: number
  'log-size-keep-ratio'?: number
  'log-size-trim-notice-shown'?: boolean
}) => apiRequest<Settings>('PUT', '/settings', patch)

// ADR-0074:返回物理/逻辑占用与清理状态,设置页存储区使用。
export const getLogStats = () => apiRequest<LogStats>('GET', '/logs/stats')

// 手动清空全部日志;成功提示由后端 notify.Success 统一给出(ADR-0051)。
export const clearLogs = () => apiRequest<LogClearResult>('POST', '/logs/clear', {})

// ADR-0074/0075:按当前配置立即削减体积超限日志;后端成功后幂等置 notice 并发 success 通知。
export const trimLogs = () => apiRequest<LogClearResult>('POST', '/logs/trim', {})

export const shutdownApi = () => apiRequest<{ ok: boolean }>('POST', '/shutdown')

export const getExitSummary = () => apiRequest<ExitSummary>('GET', '/exit-summary')

export const getMeta = () => apiRequest<Meta>('GET', '/meta')

// ---- ADR-0027 非回环密码状态机 ----

export interface AuthStatus {
  state: 'disabled' | 'UNINITIALIZED' | 'READY'
  loopback: boolean
  delegated?: boolean // ADR-0064:内置登录已关闭,用户认证交前置验证器
  auth_required?: boolean
}

// auth/status 免鉴权;用裸 fetch 而非 apiRequest(避免 401 时触发跳转)。
export async function getAuthStatus(): Promise<AuthStatus> {
  const resp = await fetch(apiUrl('/auth/status'))
  if (!resp.ok) throw new ApiError('E_HTTP_' + resp.status, resp.statusText)
  return (await resp.json()) as AuthStatus
}

export const setupPassword = (password: string, confirm: string) =>
  apiRequest<{ ok: boolean }>('POST', '/setup', { password, confirm })

export const loginPassword = (password: string) =>
  apiRequest<{ ok: boolean }>('POST', '/login', { password })

export const changePassword = (old: string, next: string, confirm: string) =>
  apiRequest<{ ok: boolean }>('POST', '/passwd', { old, new: next, confirm })

// §2.3 前端兜底日志写入(ADR-0019):source 由后端强制 frontend
// summary 为英文原文;eventType/args 供 i18n 渲染译文(与词表 key 对应)
export const postFrontendLog = (
  summary: string, level: string, eventType = 'frontend_stale',
  args?: Record<string, string | number>,
) =>
  apiRequest<{ ok: boolean; id: number }>('POST', '/logs',
    { summary, level, category: 'app', event_type: eventType, args })
