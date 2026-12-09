#!/usr/bin/env sh
# sshlive 手动启动快捷开关(ADR-0028):构建(如需)→ 后台拉起 Manager → 回显地址。
# 有显示器时带 WebUI;无显示器(headless)时降级为无头启动,不开浏览器。
# 停止统一用 `sshlive shutdown`,本脚本不注册系统服务。

set -eu
cd "$(dirname "$0")"

BIN="bin/sshlive"

# 无对应二进制时构建一次(前端已内嵌,构建无需 node)。
if [ ! -x "$BIN" ]; then
  echo "[sshlive] 构建二进制..."
  mkdir -p bin
  go build -o "$BIN" ./cmd/sshlive
fi

# 实际绑定地址来自配置 webui-port(~/.sshlive/sshlive.json);与 CLI listenBase 同一优先级。
CFG="${HOME}/.sshlive/sshlive.json"
PORT=$(grep -o '"webui-port"[[:space:]]*:[[:space:]]*[0-9]*' "$CFG" 2>/dev/null | grep -o '[0-9]*$' || true)
[ -n "$PORT" ] || PORT=8534

# macOS 的 Terminal 通常不设置 DISPLAY/WAYLAND_DISPLAY,但 GUI 可用,故按有显示器处理。
HAS_GUI=
if [ "$(uname -s)" = "Darwin" ]; then
  HAS_GUI=1
fi

if [ -z "$HAS_GUI" ] && [ -z "${DISPLAY:-}" ] && [ -z "${WAYLAND_DISPLAY:-}" ]; then
  echo "[sshlive] 无显示器,后台无头启动(http://127.0.0.1:$PORT)..."
  nohup "$BIN" start >/dev/null 2>&1 &
else
  echo "[sshlive] 后台启动并打开 WebUI(http://127.0.0.1:$PORT)..."
  nohup "$BIN" start -w >/dev/null 2>&1 &
fi

echo "[sshlive] 已在后台运行。关闭终端不影响服务;停止请用: $BIN shutdown"
