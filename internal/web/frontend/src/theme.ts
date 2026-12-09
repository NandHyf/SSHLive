// 主题(§8):内置主题 vars 编译在前端(后端 builtinThemes 不带 vars);
// 用户主题的 vars 由 GET /api/themes 返回;应用走 POST /api/themes/{name}/apply = 写 CSS 变量。
// 色板唯一来源:这里与 styles.css 的 :root 是同一份 token(后者供首屏);
// 色板严格遵循 req §9:主题色只用 #00ACEE/#0071C5,不引入规范外色值;
// --bar-* 除 idle 外均为语义色别名,用户主题只改基础色即可整组联动。

import { applyThemeApi, getThemes, type ThemeMeta } from './api'

export const builtinVars: Record<string, Record<string, string>> = {
  'default-light': {
    bg: '#F3F3F3',
    text: '#121212',
    theme: '#00ACEE',
    'theme-deep': '#0071C5',
    divider: '#ECECEC',
    'icon-soft': '#CDCDCD',
    ok: '#7bed9f',
    error: '#eb3b5a',
    warn: '#fd9644',
    caution: '#fed330',
    muted: '#ADADAD',
    'status-text': '#767171',
    'note-text': '#A5B1C2',
    'on-accent': '#FFFFFF',
    overlay: 'rgba(18, 18, 18, 0.55)',
    shadow: 'rgba(18, 18, 18, 0.10)',
    border: 'var(--divider)',
    panel: 'var(--bg)',
    'bar-idle': '#008F9A',
    'bar-in-use': 'var(--ok)',
    'bar-retrying': 'var(--warn)',
    'bar-failed': 'var(--error)',
    'bar-stopped': 'var(--muted)',
  },
  'default-dark': {
    bg: '#121212',
    text: '#EDEDED',
    theme: '#00ACEE',
    'theme-deep': '#0071C5',
    divider: '#444444',
    'icon-soft': '#A5B1C2',
    ok: '#7bed9f',
    error: '#eb3b5a',
    warn: '#fd9644',
    caution: '#fed330',
    muted: '#ADADAD',
    'status-text': '#767171',
    'note-text': '#A5B1C2',
    'on-accent': '#FFFFFF',
    overlay: 'rgba(18, 18, 18, 0.55)',
    shadow: 'rgba(0, 0, 0, 0.55)',
    border: 'var(--divider)',
    panel: 'var(--bg)',
    'bar-idle': '#008F9A',
    'bar-in-use': 'var(--ok)',
    'bar-retrying': 'var(--warn)',
    'bar-failed': 'var(--error)',
    'bar-stopped': 'var(--muted)',
  },
}

// applyVars 把主题 vars 写到 :root(缺项保持当前值,便于局部覆盖型主题)
export function applyVars(vars: Record<string, string>) {
  const root = document.documentElement.style
  for (const [k, v] of Object.entries(vars)) {
    root.setProperty('--' + k, v)
  }
}

// restoreTheme 启动时按配置恢复主题;致命回落 default-light(§8 启动兜底)。
// 理想设计: 致命主题切默认浅色 + 写日志 + 弹窗提示(§8 / req §4.7);
// 实际实现: 只切色并调用空预留 onFatalThemeFallback(),不写日志也不弹窗。
export async function restoreTheme(themeName: string, compatCount: number) {
  // 致命(compatCount=-1)→ 切默认浅色后进入;本版仅预留弹窗空行为
  if (compatCount < 0) {
    onFatalThemeFallback()
    applyVars(builtinVars['default-light'])
    return
  }
  if (builtinVars[themeName]) {
    applyVars(builtinVars[themeName])
    return
  }
  // 用户主题:从主题列表找到 vars 应用;找不到(文件被删)回落默认浅色
  try {
    const metas = await getThemes()
    const hit = metas.find((m: ThemeMeta) => m.name === themeName)
    if (hit?.vars) {
      applyVars(hit.vars)
    } else {
      onFatalThemeFallback()
      applyVars(builtinVars['default-light'])
    }
  } catch {
    // 实际实现:用户主题列表读取失败(如文件被删)静默回落默认浅色,
    // 不调用 onFatalThemeFallback,也不写日志/弹窗。
    applyVars(builtinVars['default-light'])
  }
}

// 理想设计: Q6.3 应用流程——致命仅弹窗不切换(后端 E_THEME_FATAL);其余立即生效并已持久化。
// 实际实现: 致命走 onFatalThemeFallback() 空预留(日志/弹窗未落),只拦截不切换;其余调后端后写 CSS 变量。
export async function applyTheme(meta: ThemeMeta): Promise<{ ok: boolean; blocked?: boolean }> {
  try {
    await applyThemeApi(meta.name)
  } catch (err) {
    if ((err as { code?: string }).code === 'E_THEME_FATAL') {
      onFatalThemeFallback()
      return { ok: false, blocked: true }
    }
    throw err
  }
  applyVars(meta.vars ?? builtinVars[meta.name] ?? builtinVars['default-light'])
  return { ok: true }
}

// 理想设计: §8 致命主题兜底写日志 + 弹窗提示;
// 实际实现: 空函数,调用方(applyTheme/restoreTheme)只完成切色或拦截。
export function onFatalThemeFallback() {
  // 预留:写日志 + 弹窗
}
