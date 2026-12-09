package conduit

import "time"

// lease 是 (device_key,session_id) 缓冲键上的租约(ADR-0071 ③/CQ-01)。
// 不变量:refs == running + (buffered ? 1 : 0)。
//   - 每条在途命令各持 1 个 running 占用;
//   - 缓冲窗口整体只持 1 个 buffered 占用(同 key 共享同一条通道,不随命令数增加);
//   - 新命令在缓冲窗口内到达时接管 buffered 占用(ref 数不变,running +1);
//   - 已存在 buffered 占用时又有命令完成,只释放其 running 占用(ref -1)。
//
// 通道归还只有一条出口(Manager.releaseChannelLocked):refs 归零才真正归还。
// 到期只在 running==0 时归还,避免先完成的命令缓冲过期把仍在跑的命令通道回收。
type lease struct {
	channelID int64
	refs      int // 总占用数:running + (buffered?1:0),见上
	running   int // 在途命令数
	buffered  bool
	deadline  time.Time
	timer     *time.Timer
}

// dropRunningHold 撤销一条在途命令的占用(命令失败/写帧失败走这里)。
// refs 归零表示再无占用者,由调用方归还通道。
func (l *lease) dropRunningHold() {
	if l.running > 0 {
		l.running--
	}
	l.refs--
}

// dropBufferedHold 到期时撤销缓冲占用;返回是否所有占用都已撤销。
// running>0 时不归还:在途命令仍持有同一条共享通道(CQ-01)。
func (l *lease) dropBufferedHold() bool {
	if l.buffered {
		l.buffered = false
		l.refs--
	}
	return l.refs <= 0
}
