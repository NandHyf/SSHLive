//go:build windows

package conduit

import (
	"encoding/hex"
	"strings"
	"testing"
)

// ADR-0072 PIPE-01:固定管道名可被本机残留/预占进程卡住启动;随机后缀保证每次启动不同。
func TestDefaultEndpointAddrRandomSuffix(t *testing.T) {
	const prefix = `\\.\pipe\sshlive-conduit-`
	a := DefaultEndpointAddr(`C:\data\sshlive`)
	b := DefaultEndpointAddr(`C:\data\sshlive`)
	if !strings.HasPrefix(a, prefix) || !strings.HasPrefix(b, prefix) {
		t.Fatalf("管道名前缀不符: %q / %q", a, b)
	}
	if a == b {
		t.Fatalf("两次调用不得产生相同管道名: %q", a)
	}
	// 末段为随机 8 位 hex(4 字节),紧跟哈希名后的 '-'。
	rest := strings.TrimPrefix(a, prefix)
	i := strings.LastIndex(rest, "-")
	if i < 0 || len(rest)-i-1 != 8 {
		t.Fatalf("管道名缺少 8 位随机后缀: %q", a)
	}
	if _, err := hex.DecodeString(rest[i+1:]); err != nil {
		t.Fatalf("随机后缀非 hex: %q", a)
	}
}
