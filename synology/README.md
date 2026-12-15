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

卸载：向导选「删除所有套件配置数据」会清空套件 var/home/etc（数据库、媒体、证书、日志、中转临时文件都在 var 内）；选「仅卸载」保留 var 供重装。向导里把证书目录改到套件外（如共享文件夹）时，该目录不随卸载自动删除，需手动清理（含私钥）。
