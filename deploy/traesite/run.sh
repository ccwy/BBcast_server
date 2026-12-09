#!/bin/sh
# 托管环境启动脚本：先拉起 Go 后端（明文仅回环），再拉起 Node 回源代理对外提供端口。
set -e

DATA="${TMPDIR:-/tmp}/bbcast-data"
mkdir -p "$DATA"

./bbcast-server -data "$DATA" -webassets ./webassets -addr 127.0.0.1:19701 -tls=false &
BACKEND_PID=$!

export BBCAST_CA_FILE="$DATA/ca.crt"
export BBCAST_BACKEND_PORT=19701
node ./server.js &
NODE_PID=$!

cleanup() {
  kill "$NODE_PID" "$BACKEND_PID" 2>/dev/null || true
}
trap cleanup INT TERM

# 任一进程退出即整体退出，避免平台把“半死不活”的实例当作健康
while kill -0 "$BACKEND_PID" 2>/dev/null && kill -0 "$NODE_PID" 2>/dev/null; do
  sleep 3
done
echo "[bbcast] process exited, shutting down" >&2
cleanup
wait || true
