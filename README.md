# BB Cast

浏览器远程控制 Android 设备（电视/盒子/手机）：一个中心服务端 + 设备端 Agent 主动出站接入，浏览器登录即可远程查看与控制多台设备。

## 功能简介

- 实时画面 / 看屏 / 虚拟屏，穿透触控、遥控三键、远程输入、音量
- 声音回传：系统内录（Shell/屏幕共享）、麦克风、实时通话
- 定位与轨迹、相机拍照/录像、相册预览
- 短信、通话记录、通讯录、文件管理、应用管理
- 推送安装 APK、客户端远程升级
- 多租户、设备入网码、诊断日志

服务端只做中转与基本信息存储：预览/上传/下载/短信等中转数据走内存，不落持久化目录。

## 部署

### Docker（推荐）

1. 准备证书：把配对的 `server.crt`（或 `server.cer`）+ `server.key` 放进 `./data/certs/`。服务端只读取不生成，缺失或不配对拒绝启动。
2. 加载镜像或源码构建：

```bash
docker load < bbcast-server-latest-linux-amd64.docker.tar.gz   # 或 arm64
# 或源码构建：docker build -t bbcast-server:latest .
```

3. 启动：

```bash
docker compose up -d
```

4. 反向代理把你的域名（HTTPS/WSS）转发到 `http://<服务器IP>:23676`。首次打开网页创建管理员账号，生成入网码，设备端填入即可入网。

IPv6 / host 网络用 `docker-compose.ipv6.yml`。

### 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `TZ` | `Asia/Shanghai` | 时区 |
| `LOG_LEVEL` | `info` | 日志等级：`debug`/`info`/`warn`/`error` |
| `DIAG_LOG_LINES` | `500` | 诊断日志保留条数（服务端与客户端一致） |
| `CLIENT_APK_URL` | GitHub Releases latest | 设备管理页客户端升级的默认下载地址，可留空在网页填 |
| `TURN_ENABLED` | `true` | 是否启用内置 TURN 中转（WebRTC 跨网打洞） |
| `TURN_PUBLIC_IP` | 空 | 服务器公网 IP 或 DDNS 域名；跨网打洞必填，不填只用 STUN |
| `TURN_PORT` | `3478` | TURN 端口（UDP+TCP 都要放行） |
| `TURN_MIN_PORT` / `TURN_MAX_PORT` | `49160` / `49200` | TURN relay 端口范围，需与 compose 端口映射一致 |
| `TURN_SECRET` | compose 内置 | TURN 密钥，生产建议改掉 |

数据目录 `./data` 持久化：证书、数据库、录音/相机文件、安装包。

## 发布文件说明

每个 Release 包含：

| 文件 | 用途 |
|---|---|
| `BBcast-vX.Y.Z-full.apk` | 设备客户端完整版（含 WebRTC），一般设备装这个 |
| `BBcast-vX.Y.Z-wsonly.apk` | 设备客户端精简版（仅 WebSocket 传输，体积小），网络简单/低配设备用 |
| `bbcast-server-latest-linux-amd64.docker.tar.gz` | 服务端镜像（x86 服务器/群晖），`docker load` 导入 |
| `bbcast-server-latest-linux-arm64.docker.tar.gz` | 服务端镜像（ARM 服务器/群晖），`docker load` 导入 |

使用：服务端导入镜像后 `docker compose up -d`；设备安装 APK 后打开，填服务端地址与入网码，授予需要的权限即可。客户端升级可在网页「设备管理」里推送新版 APK。

## 项目来源与参考

- 本项目原始来源是 **bb-cast** 项目（电视 App 内嵌 HTTP 服务、浏览器在局域网内直连电视的远程控制工具），在此基础上改造为「中心服务端 + 设备 Agent 主动出站接入 + 浏览器登录控制」的集中式架构，设备端能力（无障碍、屏幕采集、相机、定位、安装等）沿用并扩展自原项目。
- 系统内录（AudioPolicy / REMOTE_SUBMIX 方案）参考 [scrcpy](https://github.com/Genymobile/scrcpy) 的音频采集实现思路。
- 实时画面传输使用 WebRTC，失败时回退 WebSocket。

## 目录

- `android-client/` 设备端 Android Agent
- `webassets/` 浏览器控制台前端
- `internal/` 服务端 Go 代码
- `docker-compose.yml` / `docker-compose.ipv6.yml` 部署配置
