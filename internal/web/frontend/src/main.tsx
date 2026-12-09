// App 壳(§10.2):哈希路由(5 页 + setup,未知回落 devices)
// +布局模式+侧栏收起(组件 state)
// +语言(首启系统探测一次并持久化,Q7.2)+主题恢复+唯一 SSE 源。
// ADR-0027:启动前查 auth/status;UNINITIALIZED→设置页,401→登录页。
// ADR-0071 UI-02:delegated(前置验证器已接管认证)时跳过 SetupPage,避免反代首访 403 死路。

import { useCallback, useEffect, useRef, useState } from 'react'
import { createRoot } from 'react-dom/client'
import {
  NavShell, useLayoutMode, useTicker, type PageKey,
} from './components'
import { LangContext, detectLang, normalizeLang, useT, type Lang } from './i18n'
import { ServerOff, ShieldAlert, UsersRound } from 'lucide-react'
import { StreamContext, useStreamSource } from './stream'
import { restoreTheme } from './theme'
import { ToastStack } from './toast'
import {
  getMeta, getSettings, putSettings, getAuthStatus, shutdownApi, ApiError, setUnauthorizedHandler,
  type Meta, type Settings, type AuthStatus,
} from './api'
import { DeviceListPage } from './pages/DevicesPage'
import { LogListPage } from './pages/LogsPage'
import { ThemeListPage } from './pages/ThemesPage'
import { SettingsPage } from './pages/SettingsPage'
import { ExitDialog } from './pages/ExitPage'
import { SetupPage, LoginModal } from './pages/AuthPages'
import './styles.css'

const validPages: PageKey[] = ['devices', 'logs', 'themes', 'settings', 'setup']

// 哈希路由:非 validPages 回落 devices(ADR-0070 后不再保留 reset 兼容值)。
function useHashRoute(): [PageKey, (k: PageKey) => void] {
  const parse = (): PageKey => {
    const h = location.hash.replace(/^#\/?/, '')
    return (validPages.includes(h as PageKey) ? h : 'devices') as PageKey
  }
  const [page, setPage] = useState<PageKey>(parse)
  useEffect(() => {
    const onHash = () => setPage(parse())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])
  const navigate = (k: PageKey) => {
    location.hash = '#/' + k
    setPage(k)
  }
  return [page, navigate]
}

// 侧栏收起(Q9.2/UI-05):纯组件 state,默认展开;刷新即恢复展开,不再写 sessionStorage。
function useSidebarCollapsed(): [boolean, () => void] {
  const [collapsed, setCollapsed] = useState(false)
  const toggle = () => setCollapsed((c) => !c)
  return [collapsed, toggle]
}

// App 是状态宿主(lang/meta/stream);i18n 的 Provider 由它渲染,
// 因此 App 自身不读 context(取词逻辑在内层 Shell,见 useT 注)。
function App() {
  const [lang, setLang] = useState<Lang>('en-us')
  const [meta, setMeta] = useState<Meta | null>(null)
  const [auth, setAuth] = useState<AuthStatus | null>(null)
  const [needLogin, setNeedLogin] = useState(false)
  const [exiting, setExiting] = useState(false) // 本地确定退出:立即进终态,不等 SSE
  const [backendUnavailable, setBackendUnavailable] = useState(false) // 启动引导时后端不可达:刷新后仍停在全屏终态
  const bootGen = useRef(0) // ADR-0072 AUTHUI-01:重入代次,丢弃过期引导的回包
  const loginSucceeded = useRef(false) // ADR-0060:非回环每文档仅强制一次,本次文档登录成功后不再重复

  // 启动引导(ADR-0027/0060/0072 AUTHUI-01):单一可重入函数。
  // 先查 auth/status——UNINITIALIZED 时只显示设置页;READY 且非回环时每次文档加载强制登录,
  // 但仍拉 settings/meta 恢复语言/主题;401 时显示登录页。登录/Setup 成功后重跑本函数,
  // 补回首次因 401 早退而跳过的 settings/meta/theme 恢复。
  const runBoot = useCallback(async () => {
    const gen = ++bootGen.current
    let st: AuthStatus
    try {
      st = await getAuthStatus()
    } catch (err) {
      if (gen !== bootGen.current) return
      // 网络不可达(非 HTTP 错误) = 后端已停 → 直接进全屏终态,绝不能落到带侧栏的设备列表。
      if (!(err instanceof ApiError)) {
        setBackendUnavailable(true)
        return
      }
      setAuth({ state: 'disabled', loopback: true })
      return
    }
    if (gen !== bootGen.current) return
    setAuth(st)
    if (st.state === 'UNINITIALIZED') {
      // UI-02:前置验证器已接管认证时,auth/status 可能仍报 UNINITIALIZED;
      // 此时 /api/setup 为 403,停在 SetupPage 是死路。直接以 READY 进 Shell。
      if (!st.delegated) return // 等 SetupPage 完成回调
      // delegated 仍需继续拉 settings/meta 恢复语言、主题与心跳周期,不能在这里 return。
      setAuth({ state: 'READY', loopback: st.loopback, delegated: true })
    }
    // ADR-0060:非回环每次文档加载强制登录;cookie 只用于 SSE/API 传输,不作为已登录依据。
    // 本次文档内已登录成功则不再强制,否则重入会再次弹登录框。
    const forceLogin = st.state === 'READY' && !st.loopback && !st.delegated && !loginSucceeded.current

    try {
      const cfg: Settings = await getSettings()
      if (gen !== bootGen.current) return
      const stored = String(cfg.language ?? '').toLowerCase()
      if (stored) {
        setLang(normalizeLang(stored))
      } else {
        const detected = detectLang()
        setLang(detected)
        void putSettings({ language: detected }).catch(() => undefined)
      }
      const compat = Number(cfg['theme-compatibility'] ?? 0)
      await restoreTheme(String(cfg.theme ?? 'default-light'), Number.isNaN(compat) ? 0 : compat)
    } catch (err) {
      if (gen !== bootGen.current) return
      // delegated 下也置位:渲染层会改用上游认证错误卡,而不是内置登录 Modal。
      if (err instanceof ApiError && err.code === 'E_UNAUTHORIZED') {
        setNeedLogin(true)
        return // 401 早退;登录成功后由 runBoot 重入补齐后续步骤
      }
      if (!(err instanceof ApiError)) { setBackendUnavailable(true); return }
    }
    try {
      const m = await getMeta()
      if (gen !== bootGen.current) return
      setMeta(m)
      // 刷新后 meta 拿不到,终态卡片从这个缓存里取平台,保证 Windows 仍显示 start.bat。
      if (m.platform) localStorage.setItem('sshlive-platform', m.platform)
    } catch (err) {
      if (gen !== bootGen.current) return
      if (err instanceof ApiError && err.code === 'E_UNAUTHORIZED') setNeedLogin(true)
      else if (!(err instanceof ApiError)) setBackendUnavailable(true)
    }
    if (forceLogin) setNeedLogin(true)
  }, [])

  useEffect(() => { void runBoot() }, [runBoot])

  // UI-11:<html lang> 随语言切换更新,便于读屏器选对发音与字形。
  useEffect(() => {
    document.documentElement.lang = lang
  }, [lang])

  // ADR-0056:运行中 401 全局拦截→登录 Modal(排除鉴权自身接口)。
  useEffect(() => {
    setUnauthorizedHandler(() => setNeedLogin(true))
    return () => setUnauthorizedHandler(null)
  }, [])

  // 唯一 SSE 源:心跳周期取 meta(缺省 30s);设备页之外的刷新依赖同一快照
  const stream = useStreamSource(meta ? meta.heartbeat_interval : 30)

  // 确定退出:立即进入统一终态,后台发关停请求;
  // SSE 的 backend-stopping 到达后仍是同一张卡片,不再有两套终态竞态。
  const confirmExit = () => {
    setExiting(true)
    void shutdownApi().catch(() => undefined)
  }

  const langCtx = (
    <LangContext.Provider value={lang}>
      {/* 统一终态:本地确定退出或后端广播关停 → 同一张全屏卡片,Shell(含侧栏)整体卸载 */}
      {exiting || stream.backendStopping || backendUnavailable ? (
        <BackendStoppingCard platform={meta?.platform ?? localStorage.getItem('sshlive-platform') ?? undefined} />
      ) : stream.sessionLimit ? (
        <SessionLimitCard onRetry={() => location.reload()} />
      ) : auth?.state === 'UNINITIALIZED' && !auth.delegated
        ? <SetupPage onDone={() => { setAuth({ state: 'READY', loopback: false }); void runBoot() }} />
        // delegated 由前置验证器认证,本端没有可输的密码;401 走专用卡片整页重试,不回落内置 Modal。
        : needLogin && auth?.delegated
          ? <DelegatedAuthErrorCard onRetry={() => location.reload()} />
          : needLogin
            ? <LoginModal onDone={() => { setNeedLogin(false); loginSucceeded.current = true; void runBoot() }} />
            : <StreamContext.Provider value={stream}>
                <Shell lang={lang} onLangChange={setLang}
                  authEnabled={auth?.state === 'READY' && !auth?.delegated}
                  onExitConfirm={confirmExit} />
                <ToastStack />
              </StreamContext.Provider>}
    </LangContext.Provider>
  )
  return langCtx
}

// 全屏终态卡片:本地确定退出或后端广播关停共用,不依赖任何接口请求。
// platform 取自 /api/meta(runtime.GOOS),所以脚本名跟宿主系统而非浏览器 UA。
function BackendStoppingCard({ platform }: { platform?: string }) {
  const t = useT()
  const script = platform === 'windows' ? 'start.bat'
    : platform === 'darwin' || platform === 'linux' ? './start.sh'
    : 'start.bat / start.sh'
  return (
    <div className="auth-card backend-stopping-card">
      <h1><ServerOff size={22} /> {t('backendStopping.title')}</h1>
      <p className="auth-hint">{t('backendStopping.closeTab')}</p>
      <p className="auth-hint">{t('backendStopping.restartHint', { script })}</p>
    </div>
  )
}

// ADR-0051:会话上限全屏卡;超限标签拿不到 SSE,清除靠主动重试。
function SessionLimitCard({ onRetry }: { onRetry: () => void }) {
  const t = useT()
  return (
    <div className="auth-card backend-stopping-card">
      <h1><UsersRound size={22} /> {t('sessionLimit.title')}</h1>
      <p className="auth-hint">{t('sessionLimit.body')}</p>
      <div className="exit-actions" style={{ justifyContent: 'center' }}>
        <button type="button" className="link-btn" onClick={onRetry}>{t('sessionLimit.retry')}</button>
      </div>
    </div>
  )
}

// delegated 模式 401:前置验证器未注入/已失效 token,本端无本地密码可输,
// 故不回落到内置登录 Modal,只给全屏错误卡并整页重试(让反代重新走认证)。
function DelegatedAuthErrorCard({ onRetry }: { onRetry: () => void }) {
  const t = useT()
  return (
    <div className="auth-card backend-stopping-card">
      <h1><ShieldAlert size={22} /> {t('auth.delegatedError.title')}</h1>
      <p className="auth-hint">{t('auth.delegatedError.body')}</p>
      <div className="exit-actions" style={{ justifyContent: 'center' }}>
        <button type="button" className="link-btn" onClick={onRetry}>{t('auth.delegatedError.retry')}</button>
      </div>
    </div>
  )
}

// Shell 在 i18n/流两层 Provider 内:布局、路由与页面装配
function Shell({ lang, onLangChange, authEnabled, onExitConfirm }: {
  lang: Lang; onLangChange: (l: Lang) => void; authEnabled: boolean; onExitConfirm: () => void
}) {
  const mode = useLayoutMode()
  const [collapsed, toggleCollapsed] = useSidebarCollapsed()
  const [page, navigate] = useHashRoute()
  const [exitOpen, setExitOpen] = useState(false)
  useTicker(1000) // 相对时间/时长每秒走针

  // 弹窗打开期间前进/后退会改写 hash:关掉弹窗,避免浮层挂在新页面上。
  useEffect(() => {
    const close = () => setExitOpen(false)
    window.addEventListener('hashchange', close)
    return () => window.removeEventListener('hashchange', close)
  }, [])

  const render = () => {
    switch (page) {
      case 'devices': return <DeviceListPage />
      case 'logs': return <LogListPage />
      case 'themes': return <ThemeListPage />
      case 'settings': return (
        <SettingsPage lang={lang} onLangChange={onLangChange} authEnabled={authEnabled} />
      )
      default: return <DeviceListPage />
    }
  }

  return (
    <div className="app">
      <div className="shell">
        <NavShell
          page={page}
          mode={mode}
          collapsed={collapsed}
          onNavigate={navigate}
          onToggle={toggleCollapsed}
          onExit={() => setExitOpen(true)}
        />
        <main className="main">
          <div className="page">{render()}</div>
        </main>
      </div>
      {exitOpen && (
        <ExitDialog onCancel={() => setExitOpen(false)} onConfirm={onExitConfirm} />
      )}
    </div>
  )
}

createRoot(document.getElementById('root')!).render(<App />)
