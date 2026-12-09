package api

import (
	"net"
	"strconv"
	"testing"

	"sshlive/internal/config"
	"sshlive/internal/events"
	"sshlive/internal/logging"
)

func TestStartFallsBackToNextCandidate(t *testing.T) {
	// 占用第一个候选端口,确保 Start 顺延到第二个。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	occupied := ln.Addr().String()
	defer ln.Close()
	host, portStr, err := net.SplitHostPort(occupied)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	if port >= 65535 {
		t.Skipf("临时端口过高: %d", port)
	}

	dir := t.TempDir()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	bus := events.New()
	cfg := config.Default()
	srv := New(Deps{
		Version: "test", Dir: dir, Config: config.NewManager(cfg, dir), Store: store, Bus: bus,
		ListenCandidates: []string{occupied, net.JoinHostPort(host, strconv.Itoa(port+1))},
		InstanceID:       "id-test",
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start 未顺延: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown() })
	if got := srv.ListenAddr(); got == occupied {
		t.Fatalf("仍在被占端口: %s", got)
	}
}

func TestStartFailsWhenAllCandidatesOccupied(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	occupied := ln.Addr().String()

	dir := t.TempDir()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := New(Deps{
		Version: "test", Dir: dir, Config: config.NewManager(config.Default(), ""), Store: store, Bus: events.New(),
		ListenCandidates: []string{occupied, occupied}, InstanceID: "id-test",
	})
	if err := srv.Start(); err == nil {
		srv.Shutdown()
		t.Fatal("候选端口全被占应返回错误")
	}
	if srv.ListenAddr() != "" {
		t.Fatalf("启动失败不应有监听地址: %s", srv.ListenAddr())
	}
}
