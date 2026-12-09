#!/bin/sh
# 托管环境构建脚本：把沙箱预先编译好的 linux/amd64 静态二进制与静态资源装配进 dist。
# Go 服务端在本地交叉编译（CGO 关闭、纯静态），远端只做装配，避免构建机缺少 Go 工具链。
set -e

mkdir -p dist
cp bbcast-server.prebuilt dist/bbcast-server
chmod +x dist/bbcast-server

rm -rf dist/webassets
cp -r webassets dist/webassets

cp server.js dist/server.js
cp run.sh dist/run.sh
chmod +x dist/run.sh

printf '%s\n' '{"name":"bbcast-runtime","private":true,"version":"1.0.0"}' > dist/package.json
