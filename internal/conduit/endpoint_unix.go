//go:build !windows

package conduit

import (
	"net"
	"os"
	"path/filepath"
)

// DefaultEndpointAddr 返回 per-user 的固定 UDS 路径(用户主目录下,0600)。
func DefaultEndpointAddr(dataDir string) string {
	return filepath.Join(dataDir, "conduit.sock")
}

func listenEndpoint(addr string) (net.Listener, error) {
	// 陈旧 socket 文件清理:仅当确为 socket 才删除(避免误删普通文件)。
	if st, err := os.Lstat(addr); err == nil {
		if st.Mode()&os.ModeSocket != 0 {
			_ = os.Remove(addr)
		}
	}
	ln, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	// per-user 隔离:0600,仅当前用户可连。
	if err := os.Chmod(addr, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}
