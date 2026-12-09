#!/usr/bin/env sh
# 仅注册 systemd(ADR-0028):生成 unit + daemon-reload + enable,不启动服务。
# 默认 --user(用户级 ~/.config/systemd/user,无需 root);--system 需 root。
# 注册后再用 `start.sh` 或 `sshlive start` 启动;停止用 `sshlive shutdown`。

set -eu
cd "$(dirname "$0")"

SCOPE="--user"
case "${1:-}" in
  --user) SCOPE="--user" ;;
  --system) SCOPE="--system" ;;
  "") ;;
  *) echo "用法: $0 [--user|--system]" >&2; exit 2 ;;
esac

if [ ! -f sshlive.service ]; then
  echo "[sshlive] 缺少 sshlive.service 模板" >&2
  exit 1
fi

ROOT=$(pwd)
BIN="$ROOT/bin/sshlive"
if [ ! -x "$BIN" ]; then
  mkdir -p bin
  go build -o "$BIN" ./cmd/sshlive
fi

if [ "$SCOPE" = "--user" ]; then
  UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
  WANTED="default.target"
else
  if [ "$(id -u)" -ne 0 ]; then
    echo "[sshlive] --system 需要 root,请用 sudo 运行" >&2
    exit 1
  fi
  UNIT_DIR="/etc/systemd/system"
  WANTED="multi-user.target"
fi

mkdir -p "$UNIT_DIR"
sed -e "s|__SSHLIVE_DIR__|$ROOT|g" \
    -e "s|__SSHLIVE_BIN__|$BIN|g" \
    -e "s|__SSHLIVE_WANTED__|$WANTED|g" \
    sshlive.service > "$UNIT_DIR/sshlive.service"

systemctl $SCOPE daemon-reload
systemctl $SCOPE enable sshlive.service
echo "[sshlive] 已注册($SCOPE)并 enable,但未启动。" \
     "启动请用 start.sh / sshlive start;停止请用 sshlive shutdown。"
