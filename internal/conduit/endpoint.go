package conduit

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// shutdownWaitLimit 是 Close 等待在途连接退出的上限(CQ-02)。结果帧的
// net.Conn.Write 不吃 ctx,慢读 agent 可无限阻塞;强迫关闭连接后仍留一个
// 硬上限,保证关停流程不会挂死。
const shutdownWaitLimit = 3 * time.Second

// Endpoint 是 Manager 拥有的 agent 侧本地端点(per-user UDS / 命名管道)。
// 只负责 accept 与生命周期,不解析协议;每条连接交给 Manager.HandleConn。
// 持有根 ctx:Close 先 cancel 再关 listener 再 wg.Wait,取消全部在途命令(CQ-02)。
type Endpoint struct {
	listener  net.Listener
	manager   *Manager
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closed    chan struct{}
	closeOnce sync.Once

	connMu sync.Mutex            // 保护 conns:Close 需在途连接集合以强制写失败
	conns  map[net.Conn]struct{} // 当前在途连接
}

// Listen 在给定地址创建端点并绑定 Manager。
func Listen(addr string, m *Manager) (*Endpoint, error) {
	ln, err := listenEndpoint(addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	ep := &Endpoint{listener: ln, manager: m, ctx: ctx, cancel: cancel,
		closed: make(chan struct{}), conns: map[net.Conn]struct{}{}}
	ep.wg.Add(1)
	go ep.acceptLoop()
	return ep, nil
}

// Addr 返回端点地址(agent 据此连接)。
func (e *Endpoint) Addr() string { return e.listener.Addr().String() }

func (e *Endpoint) acceptLoop() {
	defer e.wg.Done()
	for {
		conn, err := e.listener.Accept()
		if err != nil {
			select {
			case <-e.closed:
				return
			default:
				return // listener 异常关闭,停止 accept
			}
		}
		e.connMu.Lock()
		select {
		case <-e.closed:
			// Close 已经扫过连接集合,这条迟到的 accept 必须自己关掉,
			// 否则它的 Write 会挂在慢读 agent 上且无人能再逼停。
			e.connMu.Unlock()
			_ = conn.Close()
			return
		default:
			e.conns[conn] = struct{}{}
		}
		e.connMu.Unlock()
		e.wg.Add(1)
		go e.handleConn(conn)
	}
}

// handleConn 服务一条 agent 连接,退出时从在途集合注销(Close 依赖该集合逼停写)。
func (e *Endpoint) handleConn(c net.Conn) {
	defer e.wg.Done()
	defer func() {
		_ = c.Close()
		e.connMu.Lock()
		delete(e.conns, c)
		e.connMu.Unlock()
	}()
	// 子 ctx 继承根 ctx:Close 时 cancel 会传播到这里,取消在途内层 ssh。
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	_ = e.manager.HandleConn(ctx, c, c)
}

// Close 取消根 ctx(取消全部在途内层 ssh)→ 关 listener → 强制在途连接写失败 →
// 等待 accept 循环与在途连接退出(上限 3s,避免慢读 agent 挂死关停流程)。
// 退出码帧仍由 HandleConn 按既有契约写出;仅关停路径会强关连接。幂等。
func (e *Endpoint) Close() error {
	var err error
	e.closeOnce.Do(func() {
		e.cancel()
		close(e.closed)
		err = e.listener.Close()

		// CQ-02:WriteFrame 的 net.Conn.Write 不接受 ctx。把写截止设为过去时刻
		// 并直接关闭连接,让阻塞中的 exit/error 帧写立刻失败,HandleConn 得以返回。
		now := time.Now()
		e.connMu.Lock()
		for c := range e.conns {
			_ = c.SetWriteDeadline(now)
			_ = c.Close()
		}
		e.connMu.Unlock()

		done := make(chan struct{})
		go func() { e.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(shutdownWaitLimit):
		}
	})
	return err
}

var errUnsupported = errors.New("conduit: 当前平台不支持该端点地址")
