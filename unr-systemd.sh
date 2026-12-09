#!/usr/bin/env sh
# 仅注销 systemd(ADR-0028):disable + 删 unit + daemon-reload,不停止正在运行的服务。
# 默认 --user;--system 需 root。服务若仍在运行,需先 `sshlive shutdown`。

set -eu
SCOPE="--user"
case "${1:-}" in
  --user) SCOPE="--user" ;;
  --system) SCOPE="--system" ;;
  "") ;;
  *) echo "用法: $0 [--user|--system]" >&2; exit 2 ;;
esac

if [ "$SCOPE" = "--user" ]; then
  UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
else
  if [ "$(id -u)" -ne 0 ]; then
    echo "[sshlive] --system 需要 root,请用 sudo 运行" >&2
    exit 1
  fi
  UNIT_DIR="/etc/systemd/system"
fi

UNIT_FILE="$UNIT_DIR/sshlive.service"
if [ -f "$UNIT_FILE" ]; then
  systemctl $SCOPE disable sshlive.service || true
  rm -f "$UNIT_FILE"
  systemctl $SCOPE daemon-reload
fi

echo "[sshlive] 已注销($SCOPE)。若服务仍在运行,请用 sshlive shutdown 停止。"
