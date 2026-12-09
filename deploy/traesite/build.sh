#!/bin/sh
# 托管环境构建脚本：把沙箱预先编译好的 linux/amd64 静态二进制与静态资源装配进 dist。
# Go 服务端在本地交叉编译（CGO 关闭、纯静态），远端只做装配，避免构建机缺少 Go 工具链。
set -e

mkdir -p dist
cp bbcast-server.prebuilt dist/bbcast-server
chmod +x dist/bbcast-server

rm -rf dist/webassets
cp -r webassets dist/webassets

# 可选：随包携带固定 CA（证书 + 私钥），部署后复制到数据目录，
# 使设备入网用的 CA 指纹在重新部署/实例重建后保持不变。仓库不包含该目录。
if [ -d seed-ca ]; then
  rm -rf dist/seed-ca
  cp -r seed-ca dist/seed-ca
  chmod 600 dist/seed-ca/ca.key 2>/dev/null || true
fi

cp server.js dist/server.js
cp run.sh dist/run.sh
chmod +x dist/run.sh

printf '%s\n' '{"name":"bbcast-runtime","private":true,"version":"1.0.0"}' > dist/package.json
