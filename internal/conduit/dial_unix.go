//go:build !windows

package conduit

import (
	"context"
	"net"
)

// Dial 连接 agent 侧端点(addr 取自 /api/meta.conduit_endpoint 或 DefaultEndpointAddr)。
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}
