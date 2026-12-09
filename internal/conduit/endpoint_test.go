package conduit

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// fakeListener 只为构造 Endpoint 用;不依赖平台 UDS/命名管道。
type fakeListener struct {
	closed chan struct{}
	once   sync.Once
}

func (l *fakeListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l *fakeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
func (l *fakeListener) Addr() net.Addr { return fakeAddr{} }

type fakeAddr struct{}

func (fakeAddr) Network() string { return "fake" }
func (fakeAddr) String() string  { return "fake" }

// blockingRunner 模拟在途内层 ssh:等根 ctx 取消才返回,借此把结果帧写留在阻塞态。
type blockingRunner struct {
	started chan struct{}
	once    sync.Once
}

func (r *blockingRunner) Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-ctx.Done()
	return -1, ctx.Err()
}

// CQ-02:慢读 agent 不读应答时,exit/error 帧的 net.Conn.Write 会阻塞;
// Close 必须强制在途连接写失败并给等待加上限,不能无限挂住关停流程。
func TestCloseUnblocksSlowAgentWrite(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 77, LocalPort: 2975}, releaseOK: true}
	runner := &blockingRunner{started: make(chan struct{})}
	ex := &Executor{Pool: p, SSHBin: "ssh", Runner: runner}
	m := NewManager(ex, time.Hour, nil, nil)
	t.Cleanup(m.Stop)

	ln := &fakeListener{closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	ep := &Endpoint{listener: ln, manager: m, ctx: ctx, cancel: cancel,
		closed: make(chan struct{}), conns: map[net.Conn]struct{}{}}
	defer cancel()

	client, server := net.Pipe()
	ep.conns[server] = struct{}{}
	ep.wg.Add(1)
	go ep.handleConn(server)

	// agent 发出申请后刻意不读,结果帧写入将阻塞在 net.Pipe 上。
	if err := WriteFrame(client, applyRequest("h", "s-slow")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("内层 ssh 未启动")
	}

	closed := make(chan error, 1)
	go func() { closed <- ep.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close 挂死:慢读 agent 的 Write 未被打断")
	}
	_ = client.Close()
}
