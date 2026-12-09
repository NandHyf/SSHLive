//go:build !windows && !linux && !darwin

package tray

// 其余平台无托盘实现,降级无头运行;接口与文案层保持可用,便于后续按平台文件接入。
func Start(d Deps) (*Tray, error) {
	return nil, ErrUnsupported
}
