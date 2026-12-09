//go:build windows

package conduit

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
)

// DefaultEndpointAddr 返回 per-user 的命名管道路径。
// Windows 命名管道没有文件系统权限,依赖管道 DACL;语义等价 Linux 0600。
func DefaultEndpointAddr(dataDir string) string {
	// 数据目录短标识区分用户实例(同一用户多配置档案各一条管道);
	// 追加随机后缀避免固定名被本机残留/预占进程卡住启动(ADR-0072 PIPE-01)。
	// 实际名字由 /api/meta.conduit_endpoint(conduitEP.Addr())暴露,客户端无需猜算法。
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		// crypto/rand 失败极罕见:退化为仅哈希名,仍能启动,只是失去防预占能力。
		return fmt.Sprintf(`\\.\pipe\sshlive-conduit-%x`, stableHash(dataDir))
	}
	return fmt.Sprintf(`\\.\pipe\sshlive-conduit-%x-%s`, stableHash(dataDir), hex.EncodeToString(suffix[:]))
}

func listenEndpoint(addr string) (net.Listener, error) {
	cfg := &winio.PipeConfig{
		// SDDL:仅当前用户与 SYSTEM/管理员可完全控制;其它用户拒绝。
		// D:P(A;;GA;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)
		// OW = Owner Rights(创建者=当前用户);拒绝显式 ACE 未列出的主体。
		SecurityDescriptor: "D:P(A;;GA;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)",
	}
	ln, err := winio.ListenPipe(addr, cfg)
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// stableHash 返回数据的稳定非负哈希(仅用于管道名,非安全用途)。
func stableHash(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}
