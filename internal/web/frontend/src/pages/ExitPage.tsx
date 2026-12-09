// 退出确认弹窗:警示+统计+取消/确定。
// ExitDialog 在 Shell 层以弹窗形态渲染;确定后由 App 切统一全屏终态卡片,不走路由。

import { useEffect, useState } from 'react'
import { useT } from '../i18n'
import { Modal } from '../components/Modal'
import { getExitSummary, type ExitSummary } from '../api'

// 数字样式(§9):前后保留空格并加粗;>0 用 --error,=0 用 --muted(见 .exit-num)
function ExitNum({ n }: { n: number }) {
  return (
    <span>
      {' '}
      <span className={'exit-num ' + (n > 0 ? 'nonzero' : 'zero')}>{n}</span>{' '}
    </span>
  )
}

// 统计正文:模板按 {conns}/{channels} 切开,数字位用 ExitNum 填充(保留空格+加粗+配色)。
// 不传 vars:保留占位符再切分填充,避免 HANDOFF 记过的插值错位。
function ExitBody({ tpl, conns, channels }: { tpl: string; conns: number; channels: number }) {
  const parts = tpl.split('{conns}').join('\u0000').split('{channels}').join('\u0000').split('\u0000')
  return (
    <p className="exit-body">
      {parts[0]}
      <ExitNum n={conns} />
      {parts[1]}
      <ExitNum n={channels} />
      {parts[2]}
    </p>
  )
}

export function ExitDialog({ onCancel, onConfirm }: {
  onCancel: () => void
  onConfirm: () => void
}) {
  const t = useT()
  const [summary, setSummary] = useState<ExitSummary | null>(null)

  // 打开时拉统计;后端已停/请求失败则回落到无统计文案。
  useEffect(() => {
    getExitSummary()
      .then(setSummary)
      .catch(() => setSummary(null))
  }, [])

  return (
    <Modal
      title={t('exit.title')}
      note={t('exit.warning')}
      variant="danger"
      onClose={onCancel}
      actions={
        <>
          <button className="exit-cancel" onClick={onCancel}>{t('exit.cancel')}</button>
          <button className="exit-confirm" onClick={onConfirm}>{t('exit.confirm')}</button>
        </>
      }
    >
      {summary ? (
        <ExitBody tpl={t('exit.body')} conns={summary.active_conns} channels={summary.running_channels} />
      ) : (
        <p className="exit-body">{t('exit.bodyNone')}</p>
      )}
    </Modal>
  )
}
