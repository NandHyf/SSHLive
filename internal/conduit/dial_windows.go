//go:build windows

package conduit

import (
	"context"
	"net"

	"github.com/Microsoft/go-winio"
)

// endpointNetwork 是旧网络选择接缝的残留,当前无调用方(Windows 侧固定走 winio 命名管道)。
func endpointNetwork() string { return "pipe" }

// Dial 在 Windows 上用 winio 连命名管道(net.Dialer 不支持 pipe 网络)。
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}
