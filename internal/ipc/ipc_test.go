package ipc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// D15 的 HTTP 薄封装:验证 token 透传、JSON 解包与统一错误结构。
func TestClientGetPostAndAPIError(t *testing.T) {
	var gotToken, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		switch r.URL.Path {
		case "/api/health":
			w.WriteHeader(http.StatusOK)
		case "/api/ok":
			_ = json.NewEncoder(w).Encode(map[string]string{"hello": "world"})
		case "/api/err":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "E_FORBIDDEN", "message": "no"})
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", time.Second)
	if !c.Healthy() {
		t.Fatal("Healthy 应为 true")
	}
	var out struct {
		Hello string `json:"hello"`
	}
	if err := c.Get("/api/ok", &out); err != nil || out.Hello != "world" {
		t.Fatalf("Get: %v, out=%+v", err, out)
	}
	if err := c.Post("/api/ok", map[string]string{"a": "b"}, nil); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if gotToken != "Bearer tok" || gotContentType != "application/json" {
		t.Fatalf("header: token=%q ct=%q", gotToken, gotContentType)
	}
	err := c.Get("/api/err", nil)
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Code != "E_FORBIDDEN" || apiErr.Status != http.StatusForbidden {
		t.Fatalf("APIError 解包失败: %T %v", err, err)
	}
}
