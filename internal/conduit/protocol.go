// Package conduit 实现 ADR-0040 角色 ②:conduit 拥有 agent 侧本地端点,
// 自己 spawn 内层 ssh 客户端经已有 -L 隧道执行命令,用 exec.Cmd.Wait() 的退出码
// 驱动通道生命周期(结束码 → 缓冲期 → 等重连 → 超时释放)。
//
// 本文件定义端点上的线协议:长度前缀的 JSON 帧,base64 承载二进制 stdout/stderr。
// 稳定层只认「设备 + 任务三元组 + 命令」,不暴露 channel id / local_port / 槽位模型。
package conduit

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"sshlive/internal/valid"
)

const maxFrame = 16 << 20 // 单帧上限 16 MiB,防恶意/异常超大分配

// Op 是请求操作类型。
type Op string

const (
	OpApply Op = "apply"
)

// Request 是 agent 发来的申请(ADR-0040 角色 ②)。
// 仅 Apply 一种操作;命令以 argv 数组传递,本地不经 shell,
// 远端由 ssh 拼接成字符串后交给 shell(引用由 executor 完成)。
type Request struct {
	Op        Op       `json:"op"`
	Host      string   `json:"host"`
	Port      int      `json:"port"`
	AgentName string   `json:"agent_name,omitempty"`
	TaskName  string   `json:"task_name,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Argv      []string `json:"argv"`
}

// Response 是回给 agent 的流式帧。
// Data 对 stdout/stderr 为 base64 原文;exit 用 Code;error 用 Message。
type Response struct {
	Type    string `json:"type"` // stdout / stderr / exit / error
	Data    string `json:"data,omitempty"`
	Code    int    `json:"code,omitempty"`
	CodeErr string `json:"err,omitempty"`
	Message string `json:"message,omitempty"`
}

var (
	ErrFrameTooLarge = errors.New("conduit: 帧超过上限")
	ErrBadOp         = errors.New("conduit: 未知操作")
	ErrBadRequest    = errors.New("conduit: 非法申请")
)

// WriteFrame 写一帧:4 字节大端长度 + JSON。
func WriteFrame(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(raw) > maxFrame {
		return ErrFrameTooLarge
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

// ReadFrame 读一帧;EOF 原样返回。
func ReadFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > maxFrame {
		return ErrFrameTooLarge
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(r, raw); err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// Validate 校验申请的必填字段。
func (q Request) Validate() error {
	if q.Op != OpApply {
		return fmt.Errorf("%w: %q", ErrBadOp, q.Op)
	}
	if !valid.Host(q.Host) || q.Port < 1 || q.Port > 65535 {
		return fmt.Errorf("%w: host/port 非法", ErrBadRequest)
	}
	if len(q.Argv) == 0 {
		return fmt.Errorf("%w: argv 为空", ErrBadRequest)
	}
	return nil
}

// StreamWriter 把字节流按 base64 帧写出,带 64 KiB 聚合缓冲。
type StreamWriter struct {
	w   io.Writer
	typ string
	buf []byte
}

func NewStreamWriter(w io.Writer, typ string) *StreamWriter {
	return &StreamWriter{w: w, typ: typ, buf: make([]byte, 0, 64<<10)}
}

func (s *StreamWriter) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	if len(s.buf) >= 64<<10 {
		if err := s.flush(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *StreamWriter) flush() error {
	if len(s.buf) == 0 {
		return nil
	}
	err := WriteFrame(s.w, Response{Type: s.typ, Data: base64.StdEncoding.EncodeToString(s.buf)})
	s.buf = s.buf[:0]
	return err
}

// Close 冲刷剩余字节。
func (s *StreamWriter) Close() error { return s.flush() }

// DecodeData 解析 stdout/stderr 帧的 base64 数据。
func DecodeData(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

// NewReader 返回带缓冲的帧读取器。
func NewReader(r io.Reader) *bufio.Reader { return bufio.NewReader(r) }
