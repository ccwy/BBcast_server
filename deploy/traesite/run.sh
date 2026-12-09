#!/bin/sh
# 托管环境启动脚本：先拉起 Go 后端（明文仅回环），再拉起 Node 回源代理对外提供端口。
set -e

DATA="${TMPDIR:-/tmp}/bbcast-data"
mkdir -p "$DATA"

# 以随包 seed-ca 固定 CA：每次启动都覆盖数据目录，避免部署/实例重建后
# 数据目录里的旧 CA 与新客户端内置公钥不一致。旧的服务端证书一并删除，由新 CA 重新签发。
if [ -f ./seed-ca/ca.crt ] && [ -f ./seed-ca/ca.key ]; then
  cp -f ./seed-ca/ca.crt "$DATA/ca.crt"
  cp -f ./seed-ca/ca.key "$DATA/ca.key"
  chmod 600 "$DATA/ca.key"
  rm -f "$DATA/server.crt" "$DATA/server.key"
fi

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
