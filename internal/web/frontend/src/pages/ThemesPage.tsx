// 主题页(§10.5):纯文字行列表;左侧窄竖条(应用中绿/致命红/部分兼容橙(warn)/兼容无条);整行点击应用。
// 色条与提示文字色都经 tone.ts 映射,不自建上色逻辑。

import { useContext, useEffect, useState } from 'react'
import { LangContext, useT } from '../i18n'
import { applyTheme } from '../theme'
import { getThemes, type ThemeMeta } from '../api'
import { ColorBar } from '../components'
import { textToneOfCompatibility, toneOfCompatibility } from '../tone'
import { pushToast } from '../toast'

function ThemeItem({ theme, blocked, onApply }: { theme: ThemeMeta; blocked: boolean; onApply: (m: ThemeMeta) => void }) {
  const t = useT()
  const lang = useContext(LangContext)
  const textTone = textToneOfCompatibility(theme)
  const textToneClass = textTone ? ' text-tone-' + textTone : ''
  const display = theme.display[lang] ?? theme.display['zh-hans'] ?? theme.display['en-us'] ?? theme.name
  return (
    <button
      type="button"
      className="theme-item"
      onClick={() => { if (!theme.active) onApply(theme) }}
    >
      <ColorBar tone={toneOfCompatibility(theme)} variant="thin" />
      <span className="theme-name">{display}({theme.name})</span>
      {theme.compatibility.level === 'partial' && (
        <span className={'theme-sub' + textToneClass} style={{ marginLeft: 12, marginTop: 0 }}>
          {t('themes.partial', { n: theme.compatibility.count })}
        </span>
      )}
      {theme.compatibility.level === 'fatal' && (
        <span className={'theme-sub' + textToneClass} style={{ marginLeft: 12, marginTop: 0 }}>{t('themes.fatal')}</span>
      )}
      {blocked && theme.compatibility.level === 'fatal' && (
        <span className={'theme-sub' + textToneClass} style={{ marginLeft: 12, marginTop: 0 }}>{t('themes.fatalBlocked')}</span>
      )}
    </button>
  )
}

export function ThemeListPage() {
  const t = useT()
  const [metas, setMetas] = useState<ThemeMeta[]>([])
  const [blockedName, setBlockedName] = useState('')

  const refresh = () => {
    getThemes()
      .then((list) => {
        setMetas(list)
        // ADR-0051:部分兼容仅在"每个标签首次加载"时弹一次(sessionStorage 按标签隔离)。
        if (list.some((m) => m.compatibility.level === 'partial') &&
            !sessionStorage.getItem('sshlive.theme.partial.notified')) {
          sessionStorage.setItem('sshlive.theme.partial.notified', '1')
          pushToast(t('themes.partialNotice'), 'warning', 'theme-partial')
        }
      })
      .catch(() => setMetas([]))
  }
  useEffect(refresh, [])

  const onApply = async (meta: ThemeMeta) => {
    try {
      const res = await applyTheme(meta)
      if (!res.ok) {
        setBlockedName(meta.name)
        // UI-12:致命不兼容被拦时用 error 级 toast,与行的 error 色条/文字同语义。
        pushToast(t('themes.fatalBlocked'), 'error', 'theme_fatal')
        return
      }
      setBlockedName('')
    } catch (err) {
      alert((err as Error).message)
    }
    refresh()
  }

  return (
    <div>
      <div className="page-head" aria-hidden="true" />
      {metas.map((m) => (
        <ThemeItem key={m.name} theme={m} blocked={m.name === blockedName} onApply={onApply} />
      ))}
      {metas.length === 0 && <div className="theme-sub">{t('themes.builtin')}: default-light / default-dark</div>}
    </div>
  )
}
