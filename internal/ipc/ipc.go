// Package ipc 是 CLI↔Manager 的 HTTP 薄封装(D15 定案):只把 127.0.0.1 上的
// internal/api HTTP 面包成带 token 的请求/响应客户端;Manager 侧即 api.Server,
// 没有独立协议。
//
// 理想设计:Transport 可替换(原设想可平滑切换 Named Pipe/Unix Socket)。
// 实际实现:仅 HTTP 薄封装,未落地 Transport 抽象或切换机制。
package ipc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Client 是 CLI/工具侧的 Manager 客户端。
type Client struct {
	Base  string // 形如 http://127.0.0.1:8534
	Token string // 非回环监听时的 Bearer;回环为空(D1)
	http  *http.Client
}

// NewClient 创建客户端;timeout<=0 取默认 5s(CLI 短生命周期请求)。
func NewClient(base, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{Base: base, Token: token, http: &http.Client{Timeout: timeout}}
}

// Healthy 探测 Manager 是否存活(GET /api/health,免鉴权)。
func (c *Client) Healthy() bool {
	resp, err := c.http.Get(c.Base + "/api/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// Get 发起 GET 并把响应 JSON 解入 out(out 为 nil 时忽略响应体)。
func (c *Client) Get(path string, out any) error { return c.do(http.MethodGet, path, nil, out) }

// Post 发起 POST(body 序列化为 JSON;body 为 nil 时空请求体)。
func (c *Client) Post(path string, body, out any) error {
	return c.do(http.MethodPost, path, body, out)
}

// Put 发起 PUT。
func (c *Client) Put(path string, body, out any) error {
	return c.do(http.MethodPut, path, body, out)
}

// APIError 是 /api 错误结构(§4.0:{"code","message"})。
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"-"`
}

func (e *APIError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func (c *Client) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("序列化请求体: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.Base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("请求 %s%s: %w", method, path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("读取响应: %w", err)
	}
	if resp.StatusCode >= 400 {
		var apiErr APIError
		if json.Unmarshal(data, &apiErr) == nil && apiErr.Code != "" {
			apiErr.Status = resp.StatusCode
			return &apiErr
		}
		return fmt.Errorf("%s%s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("解析响应: %w", err)
		}
	}
	return nil
}
