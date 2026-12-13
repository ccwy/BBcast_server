# 群晖 SPK 套件（DSM 7.0+）

参考 ccwy/openlist-dsm7 的打包结构。

构建服务端二进制后打包：

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/bbcast-server ./cmd/...
synology/build-spk.sh 1.0.0 x64 /tmp/bbcast-server
# arm64: GOARCH=arm64, arch 传 arm64
```

产物 `synology/bbcast-server_dsm7_x86-64_1.0.0.spk`，DSM 套件中心手动安装。
数据在套件 var 目录，证书放 `var/certs/server.crt` + `server.key`，访问 https://<NAS-IP>:23676。
