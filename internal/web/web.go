// Package web 内嵌前端构建产物(§13.1 单二进制;WebUI 由 Manager 内置 HTTP Server 提供)。
//
// 构建顺序:先在本目录执行 npm build 产出 frontend/dist,再 go build
// (ADR-0020;dist 缺失时本包无法编译,属预期提醒)。
package web

import (
	"embed"
	"io/fs"
)

//go:embed frontend/dist
var distFS embed.FS

// Dist 返回以 dist 为根的只读文件系统(api.Server 挂载到 GET /)。
func Dist() fs.FS {
	sub, err := fs.Sub(distFS, "frontend/dist")
	if err != nil {
		// 嵌入路径固定,运行期不可达;显式失败优于吞错
		panic(err)
	}
	return sub
}
