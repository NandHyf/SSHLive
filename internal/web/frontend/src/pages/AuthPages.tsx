// 非回环密码状态机页面(ADR-0027 / ADR-0056 / ADR-0063 / ADR-0075):
// 首次设置全屏 + 登录/改密统一 Modal;锁定用固定解锁时间戳,E_LOGIN_BUSY 走内联错误。
// 状态 form/loading/success/error 原地切换;校验错误留字段,请求级失败才红条+标题失败。
// UI-11:loading 期间三段密码输入禁用,避免键盘继续输入或回车重复提交。

import { useEffect, useRef, useState, type FormEvent } from 'react'
import { LoaderCircle, LockKeyhole } from 'lucide-react'
import { useT } from '../i18n'
import { Modal, type ModalStatus, type ModalVariant } from '../components/Modal'
import { setupPassword, loginPassword, changePassword, ApiError } from '../api'

function msg(err: unknown): string {
  return err instanceof ApiError ? err.message : String(err)
}

// 请求级失败分类:E_INTERNAL/5xx 归服务端错误,其余归网络错误;
// 其余接口的 401 由全局拦截,登录接口自身 401 在本 Modal 内联处理。
function isServerError(err: unknown): boolean {
  return err instanceof ApiError && (err.code === 'E_INTERNAL' || err.code.startsWith('E_HTTP_5'))
}

// ADR-0063:固定解锁时间戳只格式化一次,不做每秒递减的倒计时。
function formatUnlockTime(v: string): string {
  const d = new Date(v)
  if (Number.isNaN(d.getTime())) return v
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

// 首次设置:两次输入一致 → POST /api/setup(后端再校验一次)。
export function SetupPage({ onDone }: { onDone: () => void }) {
  const t = useT()
  const [p1, setP1] = useState('')
  const [p2, setP2] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setError('')
    if (p1 === '' || p1 !== p2) { setError(t('auth.mismatch')); return }
    setBusy(true)
    try {
      await setupPassword(p1, p2)
      onDone()
    } catch (err) {
      setError(msg(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="auth-card">
      <h1><LockKeyhole size={22} /> {t('auth.setupTitle')}</h1>
      <p className="auth-hint">{t('auth.setupHint')}</p>
      <form onSubmit={submit}>
        <label>{t('auth.password')}<input type="password" value={p1} onChange={e => setP1(e.target.value)} /></label>
        <label>{t('auth.confirm')}<input type="password" value={p2} onChange={e => setP2(e.target.value)} /></label>
        {error && <p className="auth-error">{error}</p>}
        <button type="submit" disabled={busy}>{t('auth.setup')}</button>
      </form>
    </div>
  )
}

type ChangeErrors = { old?: string; next?: string; confirm?: string; general?: string }

// 修改密码:设置页入口触发,form/loading/success/error 原地切换。
export function PasswordModal({ onClose }: { onClose: () => void }) {
  const t = useT()
  const [old, setOld] = useState('')
  const [next, setNext] = useState('')
  const [confirm, setConfirm] = useState('')
  const [status, setStatus] = useState<ModalStatus>('form')
  const [errors, setErrors] = useState<ChangeErrors>({})
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose

  useEffect(() => {
    if (status !== 'success') return
    const id = window.setTimeout(() => onCloseRef.current(), 3000)
    return () => window.clearTimeout(id)
  }, [status])

  const submit = async (e?: FormEvent) => {
    e?.preventDefault()
    const nextErrors: ChangeErrors = {}
    if (old === '') nextErrors.old = t('auth.errOldRequired')
    if (next === '') nextErrors.next = t('auth.errNewRequired')
    else if (next === old) nextErrors.next = t('auth.errSameAsOld')
    if (confirm !== next) nextErrors.confirm = t('auth.mismatch')
    setErrors(nextErrors)
    if (Object.keys(nextErrors).length) return

    setStatus('loading')
    try {
      await changePassword(old, next, confirm)
      setOld(''); setNext(''); setConfirm('')
      setStatus('success')
    } catch (err) {
      if (err instanceof ApiError && err.code === 'E_BAD_PASSWORD') {
        setErrors({ old: t('auth.errBadOld') })
        setStatus('form')
      } else if (err instanceof ApiError && err.code === 'E_PASSWORD_MISMATCH') {
        setErrors({ confirm: t('auth.mismatch') })
        setStatus('form')
      } else {
        setErrors({ general: isServerError(err) ? t('auth.errServer') : t('auth.errNetwork') })
        setStatus('error')
      }
    }
  }

  const backToForm = () => { setErrors({}); setStatus('form') }
  const variant: ModalVariant = status === 'error' ? 'danger' : status === 'success' ? 'success' : 'warn'
  const statusText = status === 'loading' ? t('auth.changing')
    : status === 'success' ? t('auth.changed')
    : status === 'error' ? t('auth.changeFailed') : undefined

  return (
    <Modal
      title={t('auth.passwordModalTitle')}
      status={status}
      statusText={statusText}
      variant={variant}
      dismissible={status !== 'loading'}
      onClose={onClose}
      actions={status === 'error' ? (
        <>
          <button type="button" className="exit-cancel" onClick={backToForm}>{t('auth.returnToForm')}</button>
          <button type="button" className="modal-confirm" onClick={() => void submit()}>{t('sessionLimit.retry')}</button>
        </>
      ) : status === 'loading' ? undefined : (
        <>
          <button type="button" className="exit-cancel" onClick={onClose}>{t('exit.cancel')}</button>
          <button type="button" className="modal-confirm" onClick={() => void submit()}>{t('auth.change')}</button>
        </>
      )}
    >
      {status === 'error' && errors.general && <p className="modal-msg error">{errors.general}</p>}
      <div className="modal-fields">
        <div className="modal-field">
          <label>{t('auth.fieldOld')}</label>
          <input type="password" disabled={status === 'loading'} value={old} onChange={e => { setOld(e.target.value); setErrors(p => ({ ...p, old: undefined })) }} />
          {errors.old && <span className="modal-field-err">{errors.old}</span>}
        </div>
        <div className="modal-field">
          <label>{t('auth.fieldNew')}</label>
          <input type="password" disabled={status === 'loading'} value={next} onChange={e => { setNext(e.target.value); setErrors(p => ({ ...p, next: undefined })) }} />
          {errors.next && <span className="modal-field-err">{errors.next}</span>}
        </div>
        <div className="modal-field">
          <label>{t('auth.fieldConfirm')}</label>
          <input type="password" disabled={status === 'loading'} value={confirm} onChange={e => { setConfirm(e.target.value); setErrors(p => ({ ...p, confirm: undefined })) }} />
          {errors.confirm && <span className="modal-field-err">{errors.confirm}</span>}
        </div>
      </div>
      {status === 'loading' && <span role="status" className="sr-only">{t('auth.processing')}</span>}
    </Modal>
  )
}

// 登录:强制 Modal(无 X/取消),失败原地重试;运行中 401 由 App 打开本 Modal。
export function LoginModal({ onDone }: { onDone: () => void }) {
  const t = useT()
  const [pw, setPw] = useState('')
  const [status, setStatus] = useState<ModalStatus>('form')
  const [fieldErr, setFieldErr] = useState('')
  const [general, setGeneral] = useState('')
  const [lockedUntil, setLockedUntil] = useState('')

  // ADR-0063:到点一次性解除禁用(不是每秒递减的倒计时);显示始终是同一个固定时间戳。
  useEffect(() => {
    if (!lockedUntil) return
    const ms = new Date(lockedUntil).getTime() - Date.now()
    if (!Number.isFinite(ms) || ms <= 0) {
      setLockedUntil('')
      setGeneral('')
      return
    }
    const id = window.setTimeout(() => {
      setLockedUntil('')
      setGeneral('')
    }, ms)
    return () => window.clearTimeout(id)
  }, [lockedUntil])

  const submit = async (e?: FormEvent) => {
    e?.preventDefault()
    setFieldErr(''); setGeneral('')
    if (pw === '') { setFieldErr(t('auth.errPasswordRequired')); return }
    setStatus('loading')
    try {
      await loginPassword(pw)
      onDone()
    } catch (err) {
      if (err instanceof ApiError && err.code === 'E_BAD_PASSWORD') {
        setFieldErr(t('auth.errBadPassword'))
        setStatus('form')
      } else if (err instanceof ApiError && err.code === 'E_LOGIN_BUSY') {
        // ADR-0075:CheckLogin 容量 1 派生闸门→429 E_LOGIN_BUSY;
        // 与密码错同走 fieldErr,不切 error 态、不弹网络错误。
        setFieldErr(t('auth.errBusy'))
        setStatus('form')
      } else if (err instanceof ApiError && err.code === 'E_LOCKED' && err.lockedUntil) {
        setLockedUntil(err.lockedUntil)
        setGeneral(t('auth.locked', { time: formatUnlockTime(err.lockedUntil) }))
        setStatus('form')
      } else if (err instanceof ApiError && err.code === 'E_UNAUTHORIZED') {
        setGeneral(t('auth.errSessionExpired'))
        setStatus('error')
      } else {
        setGeneral(isServerError(err) ? t('auth.errServer') : t('auth.errNetwork'))
        setStatus('error')
      }
    }
  }

  const variant: ModalVariant = status === 'error' ? 'danger' : 'idle'
  const statusText = status === 'loading' ? t('auth.loggingIn')
    : status === 'error' ? t('auth.loginFailed') : undefined

  return (
    <Modal
      title={t('auth.loginModalTitle')}
      status={status}
      statusText={statusText}
      variant={variant}
      dismissible={false}
    >
      {general && <p className="modal-msg error">{general}</p>}
      <div className="modal-field">
        <label>{t('auth.passwordLabel')}</label>
        <div className="modal-login-row">
          <input
            type="password"
            value={pw}
            disabled={status === 'loading' || lockedUntil !== ''}
            onChange={e => { setPw(e.target.value); setFieldErr('') }}
          />
          <button type="button" disabled={status === 'loading' || lockedUntil !== ''} onClick={() => void submit()}>
            {t('auth.login')}
          </button>
        </div>
        {fieldErr && <span className="modal-field-err">{fieldErr}</span>}
      </div>
      {status === 'loading' && (
        <div role="status" className="modal-loading">
          <LoaderCircle size={20} className="modal-spin" />
          <span className="sr-only">{t('auth.processing')}</span>
        </div>
      )}
    </Modal>
  )
}
