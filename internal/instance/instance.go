// Package instance 实现每用户运行时实例文件(ADR-0055):Manager READY 后原子写
// ~/.sshlive/runtime.json,CLI 按本用户目录里的该文件找到"自己的"实例。
// 文件 0600,按 OS 用户天然隔离;不引入 IPC 或新依赖。
package instance

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// FileName 是数据目录下的运行时实例文件名。
const FileName = "runtime.json"

// Info 是实例文件的载荷。InstanceID 仅用于比对"是否本实例",不是秘密。
type Info struct {
	InstanceID string `json:"instance_id"`
	Listen     string `json:"listen"`     // 实际监听地址 host:port(候选端口顺延后的结果)
	DataDir    string `json:"data_dir"`   // 数据目录,用于二次核对
	StartedAt  int64  `json:"started_at"` // Unix 秒
}

// Path 返回数据目录下的实例文件路径。
func Path(dir string) string { return filepath.Join(dir, FileName) }

// NewID 生成随机实例标识(16 字节 hex)。
func NewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成实例 id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// Write 原子写实例文件(tmp+rename,0600)。调用方保证目录已存在。
func Write(dir string, info Info) error {
	path := Path(dir)
	tmp := path + ".tmp"
	b, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("序列化实例文件: %w", err)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("创建实例临时文件: %w", err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写入实例文件: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭实例文件: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("提交实例文件: %w", err)
	}
	_ = os.Chmod(path, 0600)
	return nil
}

// Read 读取实例文件;文件不存在返回 error(os.IsNotExist 可判)。
func Read(dir string) (Info, error) {
	b, err := os.ReadFile(Path(dir))
	if err != nil {
		return Info{}, err
	}
	var info Info
	if err := json.Unmarshal(b, &info); err != nil {
		return Info{}, fmt.Errorf("解析实例文件: %w", err)
	}
	return info, nil
}

// Remove 删除实例文件(幂等;不存在视为成功)。
func Remove(dir string) error {
	err := os.Remove(Path(dir))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
