// 全应用色彩调度的唯一决策表(§9):各页面保留自己的语义名(设备 state / 日志 category /
// 主题 compatibility),颜色只在本文件映射成 canonical tone,再由 ColorBar + CSS .tone-*
// 落到 token。禁止页面写 inline 背景色或自建 level→颜色映射(日志页旧 bug 的根因)。

import type { DeviceState, ThemeMeta } from './api'

export const STATUS_TONES = ['in-use', 'idle', 'retrying', 'failed', 'stopped'] as const
export type StatusTone = (typeof STATUS_TONES)[number]

// app=应用事件(中性灰);ok/error/warn/caution=主题兼容与通用语义色;theme=应用主题色(toast info);none=兼容但未应用(留槽不着色)
// ADR-0071 UI-12:主题「部分兼容」统一走 warn(与 toast warning 同色板),caution 保留给其它语义。
export type Tone = StatusTone | 'app' | 'ok' | 'error' | 'warn' | 'caution' | 'theme' | 'none'
export type TextTone = 'ok' | 'error' | 'warn' | 'caution'

// 设备页:状态名本身即 tone(establishing 按已停止显示属于设备语义,在页面层判定)。
export const toneOfState = (state: DeviceState): StatusTone => state

// 日志页:色条由 category 决定。level 仅表示日志级别,info 同时覆盖
// idle / stopped / app 等类,不能用来上色(旧按 level 上色的缺陷)。
const LOG_TONES: Record<string, Tone> = {
  idle: 'idle',
  retrying: 'retrying',
  failed: 'failed',
  stopped: 'stopped',
  app: 'app',
}
export const toneOfCategory = (category: string): Tone => LOG_TONES[category] ?? 'app'

// toast 级别 → canonical tone(唯一决策表):warning 与主题兼容 partial 共用 warn
// (含 ADR-0075 的 log_size_trim_pending),info 走应用主题色;
// 容器背景/文字不在这里,由主题 token(--panel/--text)随主题切换。
// 注:caution 当前仅保留 token/文本色,toast 与主题兼容均不使用;后端 caution 在 stream 层归一为 warning。
const TOAST_TONES: Record<string, Tone> = {
  warning: 'warn',
  error: 'error',
  success: 'ok',
  info: 'theme',
}
export const toneOfLevel = (level: string): Tone => TOAST_TONES[level] ?? 'app'

// 主题页:致命红 / 应用中绿 / 部分兼容橙(warn,与 toast warning 一致) / 完全兼容未应用无色条。
export const toneOfCompatibility = (meta: ThemeMeta): Tone => {
  if (meta.compatibility.level === 'fatal') return 'error'
  if (meta.active) return 'ok'
  if (meta.compatibility.level === 'partial') return 'warn'
  return 'none'
}

// 兼容提示文字色:同一组 token,只是从背景 tone 换成文本 tone(*-text 满足 AA)。
export const textToneOfCompatibility = (meta: ThemeMeta): TextTone | null => {
  if (meta.compatibility.level === 'fatal') return 'error'
  if (meta.compatibility.level === 'partial') return 'warn'
  return null
}
