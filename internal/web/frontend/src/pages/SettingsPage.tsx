// 设置页(§10.6/Q7.1):语言 + 存储占用(日志定时清除,ADR-0031/0032/0033/0074/0075) + ADR-0027 密码区。
// ADR-0056:密码操作走单一入口 + 统一 Modal。
// ADR-0075:自动体积裁剪受 log-size-trim-notice-shown 后端门禁约束;未置位时后端只告警不裁剪。

import { Database, Globe, KeyRound } from 'lucide-react'
import { Dropdown } from '../components'
import { Modal } from '../components/Modal'
import { PasswordModal } from './AuthPages'
import { langOptions, useT, type Lang } from '../i18n'
import {
  clearLogs, getLogStats, getSettings, putSettings, trimLogs, ApiError,
  type LogStats,
} from '../api'
import { useEffect, useState } from 'react'

export function SettingsPage({ lang, onLangChange, authEnabled }: {
  lang: Lang
  onLangChange: (l: Lang) => void
  authEnabled: boolean
}) {
  const t = useT()
  const [pwdOpen, setPwdOpen] = useState(false)

  const [stats, setStats] = useState<LogStats | null>(null)
  const [retentionDays, setRetentionDays] = useState(90)
  // UI-04:输入框保留原始字符串,-1 的中间态(先敲 "-")不被 Number() 吞掉。
  const [daysInput, setDaysInput] = useState('90')
  // ADR-0074:体积上限(MiB)与保留比例(%),同样保留字符串中间态。
  const [sizeLimit, setSizeLimit] = useState(100)
  const [sizeInput, setSizeInput] = useState('100')
  const [keepRatio, setKeepRatio] = useState(80)
  const [ratioInput, setRatioInput] = useState('80')
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [clearing, setClearing] = useState(false)
  const [trimOpen, setTrimOpen] = useState(false)
  // trimStartup=true 表示升级后一次性兜底弹窗:确认/取消都要写 notice 标记;
  // 该标记同时是后端 logclean.Check 的裁剪解锁开关,未置位时后端只发 log_size_trim_pending。
  const [trimStartup, setTrimStartup] = useState(false)
  const [trimInfo, setTrimInfo] = useState({ current: 0, limit: 100, target: 80 })
  const [triming, setTriming] = useState(false)
  const [storageNotice, setStorageNotice] = useState('')

  // 初次进入拉取偏好与统计;默认值与后端 Config 一致:天数 -1=永不清除,
  // 体积上限 -1=禁用体积规则,比例 0-99(0=清空)。
  useEffect(() => {
    let alive = true
    const load = async () => {
      try {
        const [cfg, st] = await Promise.all([getSettings(), getLogStats()])
        if (!alive) return
        const days = cfg['log-retention-days'] ?? 90
        setRetentionDays(days)
        setDaysInput(String(days))
        const limit = cfg['log-size-limit-mib'] ?? 100
        const ratio = cfg['log-size-keep-ratio'] ?? 80
        setSizeLimit(limit)
        setSizeInput(String(limit))
        setKeepRatio(ratio)
        setRatioInput(String(ratio))
        setStats(st)
        // ADR-0074 ③/0075:升级后首次发现占用超当前生效上限(默认 100 MiB)且 notice 未置位,
        // 按当前上限/比例弹一次确认窗;此时后端 logclean.Check 只告警不裁剪。
        if (!cfg['log-size-trim-notice-shown'] && limit >= 1 &&
            st.physical_bytes > limit * 1024 * 1024) {
          setTrimInfo({ current: toMiB(st.physical_bytes), limit, target: limit * ratio / 100 })
          setTrimStartup(true)
          setTrimOpen(true)
        }
      } catch (err) {
        if (alive) setStorageNotice(noticeOf(err))
      }
    }
    void load()
    return () => { alive = false }
  }, [])

  const changeLanguage = async (raw: string) => {
    const nextLang = raw as Lang
    onLangChange(nextLang) // i18n 即时生效(Q7.2)
    try {
      await putSettings({ language: nextLang })
    } catch (err) {
      alert(noticeOf(err))
    }
  }

  const saveDays = async () => {
    const raw = daysInput.trim()
    const n = Number(raw)
    // 允许 -1(永不清除)与 1..3650;空串/半截负号等中间态失焦时回退到上次生效值,不落库。
    if (raw === '' || !Number.isInteger(n) || (n !== -1 && (n < 1 || n > 3650))) {
      setDaysInput(String(retentionDays))
      return
    }
    if (n === retentionDays) return
    try {
      await putSettings({ 'log-retention-days': n })
      setRetentionDays(n)
      setDaysInput(String(n))
    } catch (err) {
      setStorageNotice(noticeOf(err))
      setDaysInput(String(retentionDays))
    }
  }

  const saveSize = async () => {
    const raw = sizeInput.trim()
    const n = Number(raw)
    // ADR-0074:-1 禁用,1-102400 MiB 有效;空串/半截负号回退到上次生效值。
    if (raw === '' || !Number.isInteger(n) || (n !== -1 && (n < 1 || n > 102400))) {
      setSizeInput(String(sizeLimit))
      return
    }
    if (n === sizeLimit) return
    try {
      // ADR-0075:显式改体积配置与后端 handleLogTrim 成功置位共用同一标记,
      // 置位即解除 logclean.Check 的自动裁剪门禁。
      await putSettings({ 'log-size-limit-mib': n, 'log-size-trim-notice-shown': true })
      setSizeLimit(n)
      setSizeInput(String(n))
      // ADR-0074 ①②/0075:-1 改为正数、或调低上限导致当前占用超限 → 弹窗确认是否立即削减。
      if (n >= 1 && stats && stats.physical_bytes > n * 1024 * 1024) {
        setTrimInfo({ current: toMiB(stats.physical_bytes), limit: n, target: n * keepRatio / 100 })
        setTrimStartup(false)
        setTrimOpen(true)
      }
    } catch (err) {
      setStorageNotice(noticeOf(err))
      setSizeInput(String(sizeLimit))
    }
  }

  const saveRatio = async () => {
    const raw = ratioInput.trim()
    const n = Number(raw)
    // ADR-0074:保留比例 0-99,0=清空。ADR-0075:改比例同样置位确认标记;
    // 是否弹窗仍由 saveSize 的超限分支决定,改比例本身不单独触发确认弹窗。
    if (raw === '' || !Number.isInteger(n) || n < 0 || n > 99) {
      setRatioInput(String(keepRatio))
      return
    }
    if (n === keepRatio) return
    try {
      await putSettings({ 'log-size-keep-ratio': n, 'log-size-trim-notice-shown': true })
      setKeepRatio(n)
      setRatioInput(String(n))
    } catch (err) {
      setStorageNotice(noticeOf(err))
      setRatioInput(String(keepRatio))
    }
  }

  const doClear = async () => {
    setClearing(true)
    setStorageNotice('')
    try {
      await clearLogs()
      setConfirmOpen(false)
      // 成功提示由后端 notify→SSE app_notify 统一出口(ADR-0051)给出,本地不再 pushToast;
      // 但「日志」容量框与「上次清理」行读的是本地 stats,必须重新拉取,否则要重进页面才更新。
      setStats(await getLogStats())
    } catch (err) {
      setStorageNotice(noticeOf(err))
    } finally {
      setClearing(false)
    }
  }

  const confirmTrim = async () => {
    setTriming(true)
    setStorageNotice('')
    try {
      if (trimStartup) {
        // ADR-0075:升级兜底窗由前端补写标记;配置变更路径的标记已由
        // saveSize/saveRatio 写入,trim 成功后后端 handleLogTrim 也会幂等置位。
        await putSettings({ 'log-size-trim-notice-shown': true })
      }
      await trimLogs()
      setTrimOpen(false)
      setStats(await getLogStats())
    } catch (err) {
      setStorageNotice(noticeOf(err)) // 失败时弹窗保持打开,可重试
    } finally {
      setTriming(false)
    }
  }

  const cancelTrim = async () => {
    if (trimStartup) {
      try {
        await putSettings({ 'log-size-trim-notice-shown': true })
      } catch (err) {
        setStorageNotice(noticeOf(err))
      }
    }
    // 理想设计: 取消只表示不立即削减,下一轮 ticker 按新配置自动裁剪;
    // 实际实现: 升级兜底窗不写标记成功时仅显示 storageNotice 并关闭弹窗,
    // 后端门禁仍未解锁,继续只告警不裁剪;配置变更路径的标记由 saveSize/saveRatio 写入。
    setTrimOpen(false)
  }

  const lastLabel = stats?.last_cleanup_at
    ? `${formatTs(stats.last_cleanup_at)} · ${t('settings.storage.deleted').replace('{n}', String(stats.last_deleted))}`
    : t('settings.storage.never')

  return (
    <div>
      <div className="page-head no-line" aria-hidden="true" />
      <div className="setting-row setting-primary">
        <span className="setting-label">
          <Globe size={22} />
          {t('common.language')}
        </span>
        <Dropdown value={lang} options={langOptions} onChange={changeLanguage} />
      </div>

      <div className="setting-section">
        <div className="setting-section-title">
          <Database size={22} />
          {t('settings.storage.title')}
        </div>
        <div className="setting-subrows">
          <div className="setting-row">
            <span className="setting-label">{t('settings.storage.logs')}</span>
            <input
              className="setting-size"
              disabled
              value={stats ? formatSize(stats.physical_bytes) : '—'}
              aria-label={t('settings.storage.logs')}
            />
            <button className="btn-clear" onClick={() => setConfirmOpen(true)}>
              {t('settings.storage.clear')}
            </button>
          </div>
          <div className="setting-row">
            <span className="setting-label">{t('settings.storage.auto')}</span>
            <div className="setting-controls">
              <input
                type="text"
                inputMode="numeric"
                className="setting-days"
                aria-label={t('settings.storage.days')}
                value={daysInput}
                onChange={e => setDaysInput(e.target.value)}
                onBlur={() => void saveDays()}
                onKeyDown={e => { if (e.key === 'Enter') e.currentTarget.blur() }}
              />
              <span className="setting-unit">{t('common.duration.day')}</span>
            </div>
          </div>
          <div className="setting-row setting-hint-row">
            <span className="setting-hint">{t('settings.storage.hint')}</span>
          </div>
          <div className="setting-row">
            <span className="setting-label">{t('settings.storage.size')}</span>
            <div className="setting-controls">
              <input
                type="text"
                inputMode="numeric"
                className="setting-days"
                aria-label={t('settings.storage.size')}
                value={sizeInput}
                onChange={e => setSizeInput(e.target.value)}
                onBlur={() => void saveSize()}
                onKeyDown={e => { if (e.key === 'Enter') e.currentTarget.blur() }}
              />
              <span className="setting-unit">{t('common.size.mib')}</span>
            </div>
          </div>
          <div className="setting-row setting-hint-row">
            <span className="setting-hint">{t('settings.storage.sizeHint')}</span>
          </div>
          <div className="setting-row">
            <span className="setting-label">{t('settings.storage.ratio')}</span>
            <div className="setting-controls">
              <input
                type="text"
                inputMode="numeric"
                className="setting-days"
                aria-label={t('settings.storage.ratio')}
                value={ratioInput}
                onChange={e => setRatioInput(e.target.value)}
                onBlur={() => void saveRatio()}
                onKeyDown={e => { if (e.key === 'Enter') e.currentTarget.blur() }}
              />
              <span className="setting-unit">{t('common.size.percent')}</span>
            </div>
          </div>
          <div className="setting-row setting-hint-row">
            <span className="setting-hint">
              {t('settings.storage.ratioHint').replace('{n}', String(keepRatio))}
            </span>
          </div>
          <div className="setting-row setting-meta setting-meta-separated">
            <span className="setting-label">{t('settings.storage.lastCleanup')}</span>
            <span>{lastLabel}</span>
          </div>
          {storageNotice && <div className="setting-row setting-meta">{storageNotice}</div>}
        </div>
      </div>

      {authEnabled && (
        <div className="setting-row setting-auth">
          <span className="setting-label"><KeyRound size={22} />{t('auth.password')}</span>
          <div className="setting-auth-fields">
            <button type="button" className="setting-auth-entry" onClick={() => setPwdOpen(true)}>
              {t('auth.changeStart')}
            </button>
          </div>
        </div>
      )}

      {confirmOpen && (
        <Modal
          title={t('settings.storage.clearTitle')}
          variant="danger"
          onClose={() => setConfirmOpen(false)}
          actions={
            <>
              <button className="exit-cancel" onClick={() => setConfirmOpen(false)}>{t('exit.cancel')}</button>
              <button className="exit-confirm" disabled={clearing} onClick={() => void doClear()}>
                {clearing ? t('settings.storage.clearing') : t('settings.storage.confirmClear')}
              </button>
            </>
          }
        >
          <div className="confirm-body">{t('settings.storage.clearBody')}</div>
        </Modal>
      )}

      {trimOpen && (
        <Modal
          title={t('settings.storage.trimTitle')}
          variant="danger"
          onClose={() => void cancelTrim()}
          actions={
            <>
              <button className="exit-cancel" onClick={() => void cancelTrim()}>{t('exit.cancel')}</button>
              <button className="exit-confirm" disabled={triming} onClick={() => void confirmTrim()}>
                {triming ? t('settings.storage.triming') : t('settings.storage.confirmTrim')}
              </button>
            </>
          }
        >
          <div className="confirm-body">
            {t('settings.storage.trimBody')
              .replace('{current}', formatMiB(trimInfo.current))
              .replace('{limit}', formatMiB(trimInfo.limit))
              .replace('{target}', formatMiB(trimInfo.target))}
          </div>
        </Modal>
      )}

      {pwdOpen && <PasswordModal onClose={() => setPwdOpen(false)} />}
    </div>
  )
}

// 字节 → 人类可读容量(1024 进制,ADR-0074 入参为物理占用)。
function formatSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(0)} KiB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`
}

// MiB 数值保留 1 位小数,供削减确认弹窗插值。
function formatMiB(mib: number): string {
  return mib.toFixed(1)
}

function toMiB(bytes: number): number {
  return Math.round(bytes / (1024 * 1024) * 10) / 10
}

function noticeOf(err: unknown): string {
  return err instanceof ApiError ? err.message : String(err)
}

// ts(unix 毫秒)→ 本地「YYYY-MM-DD HH:MM」;与日志页 formatTs 同口径
function formatTs(ms: number): string {
  const d = new Date(ms)
  if (Number.isNaN(d.getTime())) return '—'
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${d.getHours()}:${pad(d.getMinutes())}`
}
