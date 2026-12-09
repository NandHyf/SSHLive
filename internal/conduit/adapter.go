package conduit

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"sshlive/internal/channels"
	"sshlive/internal/connections"
)

// PoolAdapter 把 *connections.Pool 适配成 conduit.ChannelProvider。
// 薄适配,不复制池状态;Ensure/Release 的幂等与事件语义仍由池负责。
type PoolAdapter struct{ Pool *connections.Pool }

func (a PoolAdapter) Ensure(dev Dev, task Task) (LeasedChannel, error) {
	ch, err := a.Pool.Ensure(connections.Dev{Host: dev.Host, SSHPort: dev.SSHPort},
		channels.Task{AgentName: task.AgentName, TaskName: task.TaskName, SessionID: task.SessionID})
	if err != nil {
		return LeasedChannel{}, err
	}
	return LeasedChannel{ID: ch.ID, LocalPort: ch.LocalPort}, nil
}

// WaitReady 薄适配到 Pool.WaitChannelReady(ADR-0052):只观察后台 probe 的状态翻转。
func (a PoolAdapter) WaitReady(ctx context.Context, channelID int64, timeout time.Duration) error {
	return a.Pool.WaitChannelReady(ctx, channelID, timeout)
}

func (a PoolAdapter) Release(channelID int64) bool { return a.Pool.Release(channelID) }

// ResolveUserViaSSHG 用本机 OpenSSH 的 `ssh -G <host>` 只读解析 User(D10:只读 config)。
// 返回空串表示未解析到,交回 ssh config 自行决定。
func ResolveUserViaSSHG(sshBin, host string) (string, error) {
	cmd := exec.Command(sshBin, "-G", host)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "user ") {
			u := strings.TrimSpace(strings.TrimPrefix(line, "user "))
			if u == "" {
				return "", fmt.Errorf("ssh -G 返回空 user")
			}
			return u, nil
		}
	}
	return "", fmt.Errorf("ssh -G 未返回 user")
}
