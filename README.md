# BBcast_server

**BB Cast 中心化服务端（Go 实现）。** 把原来「电视 App 内嵌 HTTP 服务、浏览器在局域网内直连电视」的局部工具，改造成
「**一个中心服务端 + 多台电视/设备以纯客户端 Agent 主动出站接入 + 浏览器登录后端远程控制**」的集中式远程管理系统。

一句话：**在浏览器里登录这个服务端，就能远程查看并控制已入网的设备——实时画面 / 看屏、穿透触控、遥控按键、远程打字、音量、声音回传、定位、拍照/相册、短信、通话记录、通讯录、文件管理、应用管理、推送安装 APK（安装记录按设备落库）。** 服务端负责多租户、设备管理、鉴权、命令中继、媒体汇聚与制品分发。

> 控制端是**浏览器**（`webassets/` 里现成的前端，开箱即用，无需另装控制端 App）；
> 设备端是一个**原生 Android Agent**（`android-client/`），保留无障碍、屏幕采集、相机、定位、安装等本机能力，只把「内嵌服务端」换成「主动出站连接本服务端的 WebSocket 客户端」。

---

## 目录
1. [整体架构](#1-整体架构)
2. [功能清单](#2-功能清单)
3. [目录结构](#3-目录结构)
4. [快速开始](#4-快速开始)
5. [配置项](#5-配置项)
6. [使用流程](#6-使用流程)
7. [HTTP / WebSocket API](#7-http--websocket-api)
8. [设备 Agent 协议（/agent）](#8-设备-agent-协议agent)
9. [数据存储](#9-数据存储)
10. [安全模型](#10-安全模型)
11. [Web 控制台（webassets）](#11-web-控制台webassets)
12. [Android 客户端（android-client）](#12-android-客户端android-client)
13. [打包与发布](#13-打包与发布)
14. [常见问题与排障](#14-常见问题与排障)
15. [当前局限与后续路线](#15-当前局限与后续路线)
16. [License](#16-license)

---

## 1. 整体架构

```
  浏览器 / 手机（控制端）                中心服务端（本仓库，Go）                    Android Agent（设备）
 ┌───────────────────┐   HTTPS/WSS  ┌──────────────────────────────┐  WSS（设备主动出站） ┌────────────────────┐
 │ webassets 前端     │ ───────────▶ │ 静态托管 + 登录/会话/多租户    │ ◀─────────────────── │ AgentService        │
 │ 实时画面/看屏/触控 │  /api/*  /ws │ 设备注册/入网码 · 命令中继     │   /agent WS          │ AgentClient(WS+TLS) │
 │ 定位/相机/相册     │ ◀─────────── │ 状态缓存 · WS 媒体/信令中继     │   /dl/{id} 拉制品     │ CommandRouter       │
 │ 短信/通话/通讯录   │              │ 媒体库 · 制品仓库(sha256)      │   /api/media/device  │ ScreenCaptureService│
 │ 文件/应用/推送安装 │              │ 证书/私钥(data) · SQLite       │ ───────────────────▶ │ ScreenShotMode      │
 └───────────────────┘              └──────────────────────────────┘   媒体直传(签名)      │ BbAccessibility     │
                                                                                           └────────────────────┘
```

**数据流：**
- **浏览器 → 服务端**：`/api/*`（JSON，`X-BB-Token`/Cookie 鉴权）与 `/ws`（实时控制与画面推送）。
- **服务端 → 设备**：把 `/api/*` 或 `/ws` 的请求转成 `cmd` 帧经设备 WebSocket 下发，再等设备回 `res`。
- **设备 → 服务端**：心跳 `hb`、状态 `state`、命令结果 `res`；实时画面/音频/相机/定位/媒体帧；APK 就绪时按 `artifact` 帧到 `/dl/{id}` 拉取。
- **媒体直传（默认拒绝）**：只有服务端下发“会产生上传”的命令时，才附带内存任务租约 `_taskId/_lease`；设备凭租约 + Ed25519 签名分片上传，没有租约的上传一律拒绝。租约与任务进度只存在内存，服务端重启后旧 `taskId/uploadId/offset` 全部作废，客户端必须重新发起命令从 0 上传。

**核心组件（`internal/`）：**

| 组件 | 职责 |
|---|---|
| `config` | 命令行 flag（含 `-log-level`，默认取 `LOG_LEVEL`） |
| `pki` | **只加载** `data/certs/server.crt`（兼容 `.cer`）+ `data/certs/server.key`，校验二者是否配对；不生成、不覆盖任何密钥；缺失/不配对直接拒绝启动，并打印原因与证书指纹 |
| `auth` | PBKDF2 密码、会话 Token、一次性入网码 |
| `store` | SQLite（`bbcast.db`）持久化用户/设备/入网码/设置/安装记录/审计流水；内存态定位 |
| `logx` | 日志等级（`debug/info/warn/error`）：默认 info 不打印每个请求的访问日志 |
| `hub` | 设备连接注册表 + 浏览器 hub + 请求/响应关联 + 视频重同步状态机 |
| `agent` | 设备 WebSocket 会话（挑战验签握手 / 心跳 / 帧中继 / 下发 `cfg`） |
| `artifact` | 内容寻址制品仓库（sha256） |
| `media` | 媒体库（相机/相册/文件媒体；文件本体在 `media/`，索引在 SQLite 的 `media` 表） |
| `apkmeta` | 读 APK 元数据（当前为占位，Phase2 实现 AXML 解析） |
| `httpserver` | 路由 + `/api/*` 与 `/ws` 处理器 |
| `webui` | 托管 `webassets` 静态资源；页面按语言服务端渲染 + 模板 include/导航高亮 |

---

## 2. 功能清单

按控制台页面与设备能力组织（均在代码中实现）：

| 分类 | 功能 | 关键实现 |
|---|---|---|
| 身份 | 登录 / 退出 / 首次初始化向导；多租户隔离；中英双语 | `/api/login`、`/api/setup`、会话 Cookie |
| 设备 | 直接入网 / 一次性入网码；设备列表/选择/重命名/删除；在线心跳 | `handleEnroll`、`handleEnrollCodes`、`/agent` |
| 实时画面 | **WS 中继 + WebRTC DataChannel 双传输 + WebCodecs H.264** 解码；帧率档 15/24/30/45/60；传输策略可手动选自动/强制 WebRTC/仅 WS。能打洞时视频走 WebRTC 直连，自动模式失败回退 WS 中继 | `ScreenCaptureService`(MediaProjection+MediaCodec) + 前端 `screen.js` / `rtc.js` |
| 看屏模式 | Android 11+ 优先用**无障碍截屏**轮询出图（约 1fps，免屏幕共享授权）；Android 10 及以下或无障碍不可用且 ADB 可用时，自动改用 **ADB `screencap`**，JPEG 经 `<img>` 渲染 | `ScreenShotMode.kt`、`Adb.screenshot()` |
| 穿透触控 | 在画面上点按/滑动/长按/滚轮控制设备（坐标按 `object-fit:contain` 内容区归一化映射） | 前端 `touch.js` + `BbAccessibilityService` 手势 |
| 遥控/输入 | 安卓导航键（返回/主页/最近任务/方向/OK/音量/电源…）；远程打字（无障碍 `ACTION_SET_TEXT` 优先，失败且 ADB 已授权时用 `input text` 兜底；不依赖电视输入法） | `/ws type:key`、`/api/text`、`BbAccessibilityService` |
| 声音 | 回传设备声音（**内置声音 AudioPlaybackCapture** 或**麦克风**），浏览器 WebAudio 播放；虚拟屏视频引擎本身不含音频，但可独立开麦克风/内录；设备媒体音量可调 | `AudioCapture.kt`、`/api/audio/*`、`volume_set` |
| 定位 | 周期采集 GPS/网络定位，定位管理页地图展示（OSM/高德/百度）；设备上报 WGS-84，前端按地图源转 GCJ-02/BD-09；高德/百度 AK 保存在服务端 `settings` 表（换浏览器/换电脑仍生效） | `LocationCapture.kt`、`/api/locations`、`/api/settings` |
| 相机 | 预览 / 拍照 / 录像（Camera1 兼容实现），画面上传媒体库 | `CameraStream.kt`、`/api/camera/*` |
| 相册 | 列出设备相册、缩略图、按需拉取原图/原视频到媒体库播放、删除 | `DeviceOps`、`/api/gallery/*` |
| 短信 | 列表 / 发送 / 删除 | `/api/sms*` |
| 通话记录 | 列表 / 删除 | `/api/calls*` |
| 通讯录 | 列表 / 新增 / 删除 | `/api/contacts*` |
| 文件管理 | 浏览 / 下载(读) / 上传(分片) / 预览(拉取到媒体库) / 重命名 / 删除 / 引导授权所有文件访问 | `DeviceOps`、`/api/files*` |
| 应用列表 | 列出已安装应用 / 打开 / 卸载（静默优先，失败回退系统确认） | `DeviceOps`、`/api/apps*` |
| 录音 | 设备麦克风录音（停止后自动上传）；服务端持续保存设备麦克风；实时对话（浏览器麦克风 ↔ 设备扬声器/麦克风）；客户端麦克风监听（只播放设备麦克风）；列表波形播放/下载/重命名/删除 | `DeviceRecorder.kt`、`AudioPlayer.kt`、Wavesurfer.js、`/api/recordings/*`、`/api/audio/*`、`/ws type:talk` |
| 设备状态 | 型号/系统/架构/分辨率/网络/CPU/内存/存储/电量/运行时长/App 自身占用；**开机自启**与**设备端诊断入口**两个开关都可在此修改（落库到设备记录）；诊断入口默认隐藏，只有在这里显式打开才会下发到设备 | `DevStatus.kt`、`TvState`、`/api/device/diag`、`boot_autostart` |
| 推送安装 | 上传 APK → 设备确认接收 → 服务端存制品(sha256) → 设备拉取校验 → 安装（可静默）；**安装记录写库并按设备归属**，删设备时一并删除 | `Pushes.kt`、`/api/push/*`、`/dl/{id}`、`pushes` 表 |
| 客户端升级 | 设备管理页一键把服务端 `data/client-apk/` 里最新的客户端 APK 推给设备，复用推送安装链路（sha256 校验、静默优先、失败弹系统确认）；设备离线则排队，上线自动下发 | `/api/client-update`、`handleClientUpdate` |
| 制品仓库 | 内容寻址(sha256)；设备凭 Ed25519 签名下载 | `artifact`、`handleDownload` |
| 安全 | 用户 PBKDF2 + Bearer 会话；设备 Ed25519 入网 + 服务端私钥签名（客户端内置证书公钥验签）；多租户隔离；审计 | `auth`、`pki`、`store.audit` |

---

## 3. 目录结构

```
BBcast_server/
├── cmd/bbcast-server/main.go            # 入口：解析 flag、生效日志等级、校验 data 证书、初始化存储/管理员、起 HTTP(S)
├── internal/
│   ├── config/       # 命令行 flag（-data/-addr/-tls/-log-level…）
│   ├── pki/          # 只读 <cert-dir>/server.crt|.cer + server.key（默认 data/certs），校验配对，不生成不覆盖
│   ├── auth/         # PBKDF2 密码、会话 Token、入网码
│   ├── store/        # SQLite(bbcast.db)：users/devices/enroll_codes/settings/pushes/media/audit + 内存定位
│   ├── logx/         # 日志等级：debug/info/warn/error
│   ├── hub/          # 设备连接注册表 + 浏览器 hub + 请求关联 + 视频重同步状态机
│   ├── agent/        # 设备 WebSocket 会话（握手/心跳/帧中继/cfg 下发）
│   ├── artifact/     # 内容寻址制品仓库（sha256）
│   ├── media/        # 媒体库（相机/相册/文件；文件本体落盘，索引在 SQLite）
│   ├── apkmeta/      # APK 元数据解析（Phase1 占位）
│   ├── httpserver/   # 路由 router.go / api.go / api_media.go / ws.go
│   └── webui/        # 托管 webassets（静态 + 页面模板渲染 + i18n 服务端内联）
├── webassets/        # 浏览器控制台前端
│   ├── login.html / setup.html / partials/nav.html
│   ├── pages/        # 每个模块一页：live/location/install/devices/camera/gallery/sms/calls/contacts/files/apps
│   ├── js/core/      # auth / devices / dom / i18n / remote
│   ├── js/components/# nav / media（通用图片/视频查看器）
│   ├── js/features/  # ws / screen / touch / keys / input / audio / volume / map / push / diag
│   ├── js/pages/     # 每页装配
│   ├── i18n/         # zh.json / en.json / zh-auth.json / en-auth.json
│   ├── css/ lib/     # app.css / auth.css / bootstrap / leaflet
├── android-client/   # 原生 Android Agent（纯 Kotlin，无 C/C++）
│   ├── app/src/main/java/com/bbcast/tv/   # 见第 12 节
│   ├── app/build.gradle.kts / build-apk.sh / inject/（server_domain.txt / ca_pub.b64，本地兜底注入用）
│   └── PORTING_NOTES.md
├── deploy/traesite/  # 历史托管外壳（Node 回源代理）；当前证书改为强制读 data/，此脚本未同步，仅留档
├── Dockerfile        # 多阶段、纯静态、非 root、amd64/arm64
├── .github/workflows/build-apk.yml   # 下载证书 + 注入域名，构建 APK（push 白名单分支 / 手动）
├── .github/workflows/docker-image.yml # 构建 amd64/arm64 镜像并导出 docker save 包
├── .github/workflows/release.yml     # 打 tag：服务端二进制 + Docker 镜像 + APK，发布到 Releases
├── go.mod / go.sum
└── README.md
```

> 运行时数据目录（默认 `-data ./data`）下：**证书单独放在 `data/certs/`**（你预先放入 `server.crt`（或 `.cer`）+ `server.key`，两者配对），**客户端升级包放 `data/client-apk/`**；数据库、制品、媒体、审计等运行产物在 `data/` 根下。证书与数据库/媒体分开，不会混在一起。

---

## 4. 快速开始

需要 **Go 1.22+**。服务端**不自签、不生成证书**，启动前必须自己备好一对证书。

### 4.1 准备证书（必须）

把**证书和私钥**放进**证书目录**（默认 `data/certs/`，与数据库/媒体分开），文件名固定：

```
data/certs/server.crt     # 或 server.cer（两个名字都认，优先 .crt）
data/certs/server.key     # 与上面证书配对的私钥（PEM，RSA/ECDSA 均可）
```

启动时会校验「证书 ↔ 私钥是否配对」。**配对成功就正常启动**；文件缺失、解析失败或两者不配对，服务端会打印明确原因并**直接退出**（不会像老版本那样偷偷重建一套覆盖掉，导致所有已发布客户端的内置公钥失效）。

### 4.2 从源码编译运行
```sh
export GOPROXY=https://goproxy.cn,direct      # 国内可换镜像

go build -o bbcast-server ./cmd/bbcast-server

./bbcast-server \
  -data ./data \
  -addr :23676 \
  -admin-user admin \
  -admin-pass '改成你的强密码'
```
启动后：
- 控制台打印 `[证书] 已加载 …，证书与私钥配对校验通过`、`[证书] SHA-256 指纹: XX:XX:…`、证书有效期警告（未生效/已过期会提示）、`日志等级=info`、监听地址与数据目录；失败则打印 `[证书] 加载失败/校验失败: <原因>` 后退出。
- 若 `-admin-pass` 留空且库中无账号，首次访问自动跳转 **`/setup`** 创建管理员。
- 浏览器打开 `https://<ip>:23676/`（用你自己的证书；证书若是自签的，需要先在本机信任）→ 登录。
- **网页控制台与设备 Agent 复用同一个 `-addr` 端口**（同端口即 HTTPS/WSS，也可 `-tls=false` 明文回源）。

### 4.3 Docker
```sh
docker build -t bbcast-server .

# 证书先放进 ./data/certs（server.crt/.cer + server.key），再挂载进去
# TURN 必须同时放行 UDP/TCP 3478；TURN_PUBLIC_IP 填公网 IPv4、IPv6 或 DDNS 域名
# IPv6/双栈建议用 host 网络：见 4.3.1；默认 bridge 只发布 IPv4
docker run -d --name bbcast -p 23676:23676 -p 3478:3478/udp -p 3478:3478/tcp \
  -p 49160-49200:49160-49200/udp -p 49160-49200:49160-49200/tcp \
  -v "$PWD/data:/data" \
  -e TZ=Asia/Shanghai -e LOG_LEVEL=info \
  -e TURN_PUBLIC_IP=turn.example.com \
  bbcast-server -data /data -webassets /app/webassets -addr :23676 -tls=false \
  -admin-user admin -admin-pass '强密码'

# 多架构：docker buildx build --platform linux/amd64,linux/arm64 -t your/bbcast-server:latest --push .
```
镜像内以非 root（`bbcast`，UID 100）运行，`data` 里的私钥要可读：`chown -R 100:101 ./data && chmod 640 ./data/server.key`。镜像默认 `-tls=false` + `:23676` 明文，通常由前面的反向代理（你自己的域名证书）转发，`docker-compose.yml` 已按这个姿势写好。

### 4.3.1 IPv6 / 双栈部署

`TURN_PUBLIC_IP` 可以直接填 IPv6 字面量（`2001:db8::10`，也兼容 `[2001:db8::10]`），或填同时有 A/AAAA 的域名。服务端会按解析结果自动启动 IPv4/IPv6 的 UDP/TCP 监听，relay 地址使用对应协议族。

Docker 默认的 `bridge` 网络只发布 IPv4；TURN 涉及大量 relay 端口，IPv6 推荐直接用 **host 网络**，避免 Docker NAT 和端口映射：

```sh
docker run -d --name bbcast --network host \
  -v "$PWD/data:/data" \
  -e TZ=Asia/Shanghai -e LOG_LEVEL=info \
  -e TURN_PUBLIC_IP=2001:db8::10 \
  -e TURN_PORT=3478 -e TURN_MIN_PORT=49160 -e TURN_MAX_PORT=49200 \
  bbcast-server -data /data -webassets /app/webassets -addr :23676 -tls=false \
  -admin-user admin -admin-pass '强密码'
```

如果坚持 `bridge`，需要 Docker 开启 IPv6（`daemon.json` 里 `"ipv6": true, "ip6tables": true`，并给网络 `enable_ipv6: true`），同时把 `3478/udp`、`3478/tcp`、`49160-49200/udp`、`49160-49200/tcp` 以 `[::]` 形式再发布一遍；否则 IPv6 客户端能解析到域名却连不上。`docker-compose.ipv6.yml` 是 host 网络的现成模板。

防火墙要同时放行 IPv4 和 IPv6：

```sh
# IPv4
sudo iptables -A INPUT -p udp --dport 3478 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 3478 -j ACCEPT
sudo iptables -A INPUT -p udp --dport 49160:49200 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 49160:49200 -j ACCEPT

# IPv6
sudo ip6tables -A INPUT -p udp --dport 3478 -j ACCEPT
sudo ip6tables -A INPUT -p tcp --dport 3478 -j ACCEPT
sudo ip6tables -A INPUT -p udp --dport 49160:49200 -j ACCEPT
sudo ip6tables -A INPUT -p tcp --dport 49160:49200 -j ACCEPT
```

路由器/云安全组同样要放行 IPv6 的 `3478` 和 relay 范围；IPv6 通常不做 NAT，但要确认运营商/路由器没有丢弃入站。若服务器在 NAT66 后面，仍需把上述端口映射到内网 IPv6 地址。

### 4.4 历史托管外壳（traesite）
`deploy/traesite/` 是早期给「单端口 Node 进程」托管平台用的外壳。**它未跟随证书改造**（按 `data/ca.crt` 取文件、数据目录用临时路径），直接使用会因缺少 `data/certs/server.crt` 而启动失败，仅作留档参考；现在推荐 4.2/4.3 两种方式。

---

## 5. 配置项

命令行 flag（`internal/config/config.go`）：

| flag | 默认 | 说明 |
|---|---|---|
| `-data` | `./data` | 数据目录：`bbcast.db`（含用户/设备/设置/安装记录/媒体索引/审计）、制品、媒体文件都在这里（证书在 `certs/`、升级包在 `client-apk/`） |
| `-cert-dir` | `<data>/certs` | 证书目录：只放 `server.crt`（或 `.cer`）+ `server.key`；与运行数据分开 |
| `-client-apk-dir` | `<data>/client-apk` | 客户端升级包目录：设备管理页「升级客户端」会从这里取最新 APK 推给设备 |
| `-client-apk-url` | 项目 GitHub Releases latest | 预置客户端 APK 下载地址；也可用环境变量 `CLIENT_APK_URL`。支持普通直链、`releases/latest`、`releases/tag/latest` 和加速镜像直链 |
| `-addr` | `:23676` | **统一监听地址**（控制台 + 设备 Agent 同端口）。默认双栈（IPv4/IPv6）；仅 IPv4 `0.0.0.0:23676`，仅 IPv6 `[::]:23676` |
| `-tls` | `true` | 该端口启用 TLS（用 data 里的证书）；`false` 明文，适合反代/沙箱预览（Docker 镜像默认 false） |
| `-admin-user` | `admin` | 首次启动创建的管理员用户名 |
| `-admin-pass` | 空 | 管理员密码；空则首次随机生成并打印一次 |
| `-webassets` | `webassets` | 前端静态资源目录 |
| `-log-level` | `info`（默认值取 `LOG_LEVEL`，flag 优先） | 日志等级：`debug` 输出全部（含每个请求的访问日志、设备操作、握手细节、配置入库）；`info` 只输出启动/证书/握手/推送/错误；`warn` / `error` 更少 |
| `-turn` | `true`（`TURN_ENABLED`） | 启用内嵌 TURN 中转 |
| `-turn-port` | `3478`（`TURN_PORT`） | TURN UDP/TCP 端口，需要在防火墙和 Docker 放行 |
| `-turn-public-ip` | 空（`TURN_PUBLIC_IP`） | **填了才启用 TURN**；可填公网 IPv4、IPv6 或域名。域名同时有 A/AAAA 时会同时启动 IPv4/IPv6 监听；下发的 `turn:` URL 保留域名，DNS 变化后客户端可重新解析 |
| `-turn-secret` | 随机（`TURN_SECRET`） | TURN REST 共享密钥；多实例部署固定同一个值 |
| `-turn-cred-ttl` | `1h`（`TURN_CRED_TTL`） | TURN 临时凭据有效期 |
| `-turn-min-port` | `49160`（`TURN_MIN_PORT`） | TURN relay 起始端口，Docker/路由器需按范围映射 |
| `-turn-max-port` | `49200`（`TURN_MAX_PORT`） | TURN relay 结束端口 |

环境变量：
- `LOG_LEVEL`：日志等级，默认 `info`。默认不打印每个请求的访问日志，避免 docker logs 被刷满、占内存拖慢服务；排查问题时用 `-e LOG_LEVEL=debug` 临时打开。
- `BBCAST_RESET_USERS=1`：应急一次性清空本地账号（同一数据目录只清一次），用于密码遗失且无法登录时回到 `/setup`。
- `TURN_PUBLIC_IP` / `TURN_PORT` / `TURN_ENABLED` / `TURN_SECRET` / `TURN_CRED_TTL` / `TURN_MIN_PORT` / `TURN_MAX_PORT`：内嵌 TURN 配置，等价于对应命令行 flag。公网地址不填时只下发 STUN，对称 NAT 会回退 WS；填域名时启动和运行中都会解析 A/AAAA，IP 变化后新连接走新地址，旧连接需要重连。

**RTC 启动自检**：服务端每次启动都会在 `docker logs` 打印 `[RTC] 启动检查`，随后给出三种结果之一：`TURN 已关闭`、`TURN 未启动：TURN_PUBLIC_IP 为空`、`TURN 监听已建立`。TURN 真正启动后还会用下发给前端的同一套临时凭据，在本机申请一次 relay，并打印 `[RTC] TURN 自检通过：IPv4 relay=...` 或 `[RTC] TURN 自检失败：...`。这能验证监听、凭据认证和 relay 端口分配；**公网端口映射/防火墙无法在容器内自证**，仍需从外网探测。运行中可登录后访问 `GET /api/rtc/health` 查看同一份结果。

> 证书**只能**放在 `data` 目录里、以文件形式提供，不再支持通过环境变量注入 CA/证书；服务端也不会自动生成。换证书后必须重新打包客户端（内置公钥要一起换）。

> 数据目录里已有用户时，不会用 `-admin-user/-admin-pass` 覆盖，直接用库里的账号。

---

## 6. 使用流程

1. **初始化 / 登录**：首次访问 `/setup` 创建 owner 管理员；之后 `/login` 登录，前端拿到 Token（`X-BB-Token`）并下发 HttpOnly 会话 Cookie（页面导航用）。
2. **设备入网**：设备端有两种方式——
   - **直接入网**（推荐，打包时注入域名 + 服务端证书）：设备生成 Ed25519 密钥，`POST /api/enroll {pubKey,name,model,sdk}`，服务端按公钥登记/复用设备，返回 `deviceId`。**同一公钥视为同一设备**。
   - **一次性入网码**（owner 生成）：`POST /api/enroll-codes → {code}`（8 字符、10 分钟、单用），设备端填入服务端地址 + 入网码完成入网。
3. **选择设备**：`GET /api/devices` 列出本租户设备；`POST /api/select-device {id}` 选中（不选时服务端自动挑本租户第一台在线设备）。
4. **实时画面 / 看屏**：进入首页「实时画面」。`实时画面`走屏幕采集（设备需手动授权一次屏幕共享）；`看屏模式`优先走无障碍截屏（Android 11+），低版本或无障碍不可用时自动走 ADB 截图，约 1fps。实时画面启动失败时也会自动回退到看屏模式。页面右侧「设备状态」里可直接改**开机自启**和**设备端诊断入口**两个开关。诊断入口默认隐藏：客户端首次安装不显示「诊断日志」按钮/窗口，**入网失败时自动显示**（方便直接导出日志排查），**入网成功后恢复隐藏**；只有在这里显式打开才会一直显示。日志本身始终记录并上报，隐藏的只是电视上的入口。
5. **控制与功能页**：画面上点按/滑动/长按即穿透触控；右侧导航键、输入、音量、声音来源；顶部导航进入 定位管理 / 安装软件 / 设备管理 / 相机 / 相册 / 短信 / 通话记录 / 通讯录 / 文件管理 / 应用列表。定位管理里填的高德/百度 AK 会存到服务端（`settings` 表），换浏览器或换电脑登录都还在。
6. **推送安装 APK**：见第 7 节 `/api/push/*` 流程；每次推送的安装记录都写到该设备的 `pushes` 记录里，刷新/重启服务都还在，删设备时一起清掉。
7. **升级客户端**：设备管理页的「客户端升级」卡片可以直接填下载地址并点“下载”。默认地址是 `https://gh-proxy.com/https://github.com/ccwy/BBcast_server/releases/latest`；也支持 APK 直链、`releases/tag/latest` 和 ghproxy 一类加速镜像直链。服务端会解析 GitHub Release 里的 `.apk` 资产（优先 universal/arm64），下载并保存到 `data/client-apk/`。下载完成后点设备行的**升级客户端**推送；有系统安装权限就静默装，没有就弹系统确认。也可以继续手动把 APK 放进 `data/client-apk/`。

---

## 7. HTTP / WebSocket API

鉴权：除公开接口外均需 `X-BB-Token: <token>`（接口）或会话 Cookie（页面导航）或 `?t=<token>`（WebSocket）。响应统一 JSON，错误形如 `{"reason":"..."}`。所有 `/api/*` 的租户作用域取自会话，**不信任请求里的 tenantId**。

### 7.1 公开接口（无需登录）
| 方法 路径 | 说明 |
|---|---|
| `GET /` `/location` `/install` `/devices` `/camera` `/gallery` `/sms` `/calls` `/contacts` `/files` `/apps` | 控制台页面（未登录 302 到 `/login`；未初始化 302 到 `/setup`） |
| `GET /login` / `GET /setup` | 登录页 / 初始化向导页 |
| `GET /web/{file}` | 前端静态资源（`/web/pages/*` 需登录） |
| `POST /api/login` | `{username,password}` → `{token,tenantId,role}`（并下发会话 Cookie） |
| `POST /api/setup` | `{username,password}`，仅库中无用户时可用，创建 owner |
| `POST /api/enroll` | 设备直接入网：`{pubKey,name,model,sdk}` → `{deviceId,reused?}`（pubKey 为 Ed25519 裸公钥 32 字节 base64） |
| `POST /api/media/device/lease` | 设备凭服务端下发的 `taskId` 换租约（`X-BB-Device` + `X-BB-Sig`，签名原文 `taskId+"\n"+action`；任务已随重启消失返回 410） |
| `POST /api/media/device` | 设备媒体单请求直传（必须带 `X-BB-Lease` + `X-BB-Action`；签名绑定设备/任务/offset/body 摘要） |
| `POST /api/media/device/chunk` | 设备媒体**分片**直传（必须带租约；`?upload=<id>&offset=<n>&append=1&finish=1`，签名绑定 upload/offset/append/finish/body 摘要；`finish=1` 时落库） |
| `GET /agent` | 设备 Agent 的 WebSocket（见第 8 节） |
| `GET /dl/{artifactId}` | 制品下载，需头 `X-BB-Device` + `X-BB-Sig`（对 artifactId 的 Ed25519 签名） |
| `WS /ws` | 浏览器实时通道（需登录；见 7.3） |

### 7.2 需登录接口
| 方法 路径 | 说明 |
|---|---|
| `GET /api/me` · `GET /api/whoami` · `POST /api/logout` | 当前用户信息 / 注销 |
| `GET /api/server-info` | `{fingerprint,tenantId}`（服务端证书 SHA-256 指纹，设备接入页展示、与客户端内置证书比对用） |
| `GET /api/devices` | 本租户设备 `{devices:[{id,name,model,sdk,online,lastSeen,diag,autoStart}],fingerprint}`（`diag`/`autoStart` 来自落库的设备配置，`autoStart` 为 `null` 表示设备从未上报） |
| `POST /api/select-device` | `{id}` 设定当前会话控制的设备 |
| `GET /api/state` | 当前设备缓存状态（离线返回 `{offline:true}`） |
| `GET /api/settings` · `POST /api/settings {items:{k:v}}` | 租户级持久化配置（键值入库）：定位管理的高德/百度 AK 等；键 ≤128、值 ≤4096 字符 |
| `POST /api/device/diag {id,on}` | 开关**设备端诊断入口**：`on=false` 时电视上隐藏诊断按钮/窗口，日志照常记录并上报 |
| `GET /api/client-update` | 返回 `{name?,downloadUrl}`：当前升级包文件名和预置下载地址 |
| `POST /api/client-update/download {url?}` | 同步下载 APK 到 `data/client-apk/`；`url` 为空时用 `CLIENT_APK_URL`。支持直链、GitHub `releases/latest`/`releases/tag/latest`、镜像直链。返回 `{ok,name,size}` |
| `POST /api/client-update/download/start {url?}` | 异步下载 APK，立即返回 `{ok,id}`；页面轮询进度 |
| `GET /api/client-update/download/status?id=` | 返回 `{status,read,total,size,speed,name,error}`；`speed` 单位字节/秒 |
| `POST /api/client-update {id?,silent?}` | 把 `data/client-apk/` 里最新的客户端 APK 推给指定设备（不传 `id` 用当前选中设备）；`silent` 默认 `true`，能静默就静默，失败设备回退系统安装确认；设备离线则排队，上线自动下发。返回 `{pushId,name,size,version,online}` |
| `POST /api/device/rename` | `{id,name}` 重命名 |
| `POST /api/device/delete` | `{id}` 删除并吊销设备（在线则断连，保留公钥墓碑，不能再次入网） |
| `POST /api/text` | body 为纯文本 → 中继 `text_set` 写入设备当前焦点输入框 |
| `GET /api/locations` | 本租户各设备最新定位 `{locations:[...]}` |
| `POST /api/location/start` · `POST /api/location/stop` | 控制设备定位采集启停 |
| `POST /api/audio/start` · `POST /api/audio/stop` | `{source:"mic"|"internal", forceWs?:true}` 控制设备声音采集；`forceWs` 让音频帧走 WS，供录音页客户端麦克风监听；回传 `{started,reason}` |
| `POST /api/device/op` | 通用中继：`{op,args}` → 下发设备执行并回 `{ok,data,reason}`（20s 超时；承载拍照等杂项） |
| **相机** `POST /api/camera/photo` · `POST /api/camera/preview {on,fps}` · `POST /api/camera/record {action:start|stop}` | 拍照 / 预览 / 录像（预览首次可能等用户授权，60s 超时） |
| **相册** `GET /api/gallery?limit` · `GET /api/gallery/thumb?id&video` · `POST /api/gallery/fetch {id,video}`（拉到媒体库）· `POST /api/gallery/delete {id,video}` | 相册列表 / 缩略图 / 取原图 / 删除 |
| **短信** `GET /api/sms?limit` · `POST /api/sms/send {number,body}` · `POST /api/sms/delete {id}` | 短信 |
| **通话** `GET /api/calls?limit` · `POST /api/calls/delete {id}` | 通话记录 |
| **通讯录** `GET /api/contacts?limit` · `POST /api/contacts/add {name,number}` · `POST /api/contacts/delete {name,number}` | 通讯录 |
| **文件** `GET /api/files?path&limit` · `GET /api/files/download?path`（读文件内容）· `POST /api/files/upload {path,name,base64,append,finish}`（分片写设备）· `POST /api/files/fetch {path}`（拉到媒体库预览）· `POST /api/files/rename {path,name}` · `POST /api/files/delete {path}` · `POST /api/files/permission`（设备打开授权页） | 文件管理 |
| **应用** `GET /api/apps?limit` · `POST /api/apps/open {package}` · `POST /api/apps/uninstall {package}` | 应用管理 |
| **录音** `GET /api/recordings` · `POST /api/recordings/start {mode:device|server,name?,source?}` · `POST /api/recordings/stop {mode}` · `POST /api/recordings/rename {id,name}` · `POST /api/recordings/delete {id}` | 录音页；设备麦克风录音停止后自动上传，服务端录音由 `internal/recording` 持续写 WAV；播放使用 Wavesurfer.js；磁盘名使用录音原始名 |
| **媒体库** `GET /api/media?source=camera|gallery|file` · `GET /api/media/file/{id}`（内联图片/视频）· `POST /api/media/delete {id}` | 服务端媒体库；列表直接返回 `{items:[...]}`（**不是** `{ok,data}` 包装），前端据此渲染「已保存的相机媒体」 |
| **推送** `POST /api/push {files:[{name,size}],silent}` → `{ids}` · `POST /api/push/{id}`（raw body 上传 APK）· `POST /api/push/{id}/chunk?append=1&finish=1`（2MB 分片）· `POST /api/push/{id}/install|open|cancel|retry|delete` · `GET /api/pushes`（返回当前选中设备的安装记录，来自 `pushes` 表）· `POST /api/pushes/clear` | APK 推送安装 |
| `POST /api/enroll-codes` | **owner** 生成一次性入网码 `{code,expiresAt}` |

> 推送状态：`PENDING → CONFIRMING → QUEUED → UPLOADED → (DOWNLOADING → DOWNLOADED → INSTALLING →) INSTALLED`，异常为 `FAILED`，取消为 `CANCELED`。

### 7.3 浏览器实时通道 `/ws`
服务端把浏览器发来的控制帧转成设备 `cmd`，并把设备实时帧推给浏览器。

**浏览器 → 服务端**（转成设备 `cmd.op`）：
| 发送 | 设备 op / 参数 |
|---|---|
| `{type:"screen", op:"start"|"stop"|"fps"|"keyframe", fps?}` | `screen_<op>`（`fps` 带上） |
| `{type:"touch", a:"tap"|"long"|"swipe"|"scroll", x,y,x2,y2,ms,dy}` | `touch`（x/y 为 0~1 归一化坐标） |
| `{type:"key", key:"BACK"|"HOME"|"RECENTS"|...}` | `key` |
| `{type:"audio", op:"start"|"stop", source:"mic"|"internal"}` | `audio_<op>` |
| `{type:"location", op:"start"|"stop"}` | `location_<op>` |
| **二进制音频帧** `[3][flags][sampleRate u32 LE][PCM16LE]` | 直接下发设备播放（浏览器麦克风 → 设备扬声器），不再 Base64 |
| `{type:"talk_stop"}` | `audio_play_stop`（兼容旧页面；新页面仍用这条 JSON 控制停止） |

**服务端 → 浏览器**：控制/状态仍走 JSON 文本——`state`（状态，含合并的服务端推送记录/peers）、`screen_config`（H.264 编码配置 codec+SPS/PPS）、`screen_resync`（丢帧重同步提示）、`location`。媒体统一走**二进制帧**：

| kind | 格式 | 用途 |
|---|---|---|
| 1 | `[1][flags bit0=关键帧][H.264 Annex-B]` | 实时视频 |
| 2 | `[2][flags][JPEG]` | 看屏截屏 |
| 3 | `[3][flags][sampleRate u32 LE][PCM16LE]` | 设备声音/对讲音频 |
| 4 | `[4][flags][JPEG]` | 相机预览 |

---

## 8. 设备 Agent 协议（/agent）

设备主动拨号到 `wss://<host>:<port>/agent`，**双向认证 + 挑战验签**：

1. 服务端先发挑战：`{"t":"challenge","nonce":"<base64 32B>"}`
2. 设备回 hello（对 nonce 的 Ed25519 签名）：`{"t":"hello","deviceId":"<id>","sig":"<base64(ed25519(nonce))>","nonce":"<客户端随机>"}`。服务端用登记的该设备公钥验签，通过后回 `{"t":"welcome","sign":"<base64(服务端私钥对 hello.nonce 的签名)>"}`——设备用**打包进 APK 的服务端证书公钥**验这个签名，验不过就主动断开（防止连到仿冒服务端）。紧接着服务端下发 `cfg` 同步配置。
3. **运行期帧：**

   | 方向 | 帧 | 说明 |
   |---|---|---|
   | 设备→服务端 | `{"t":"hb","ts":...}` | 心跳（每 15s；30s 无心跳判离线） |
   | 设备→服务端 | `{"t":"state","data":{...TvState}}` | 状态上报（缓存 + 广播给浏览器） |
   | 设备→服务端 | `{"t":"res","reqId":"...","ok":true,"data":{...}}` | 命令结果 |
   | 设备→服务端 | `{"t":"screen_config","data":{codec,sps}}` | H.264 编码配置 |
   | 设备→服务端 | **二进制消息** | 媒体统一二进制：`1` H.264 视频（`[1]` bit0=关键帧）；`2` 看屏 JPEG；`3` PCM16 音频（`[2..5]` 采样率 u32 LE，`[6..]` PCM）；`4` 相机 JPEG |
   | 设备→服务端 | `{"t":"location","data":{lat,lng,accuracy,provider}}` | 定位帧（控制/状态类仍走 JSON） |
   | 服务端→设备 | **二进制消息** `[3][flags][sampleRate u32 LE][PCM16LE]` | 浏览器实时对讲音频 |
   | 设备→服务端 | `{"t":"push_status","data":{pushId,status,reason}}` | 安装状态回报 |
   | 服务端→设备 | `{"t":"ping","ts":...}` | 服务端心跳 |
   | 服务端→设备 | `{"t":"cfg","data":{"diag":true}}` | 配置同步：`diag` 控制电视上诊断入口按钮/窗口的显隐。**只有服务端显式设置过**（`devices.diag_set=1`）才在握手后下发，否则保留客户端默认（首次安装隐藏）；网页改开关时即时下发 |
   | 服务端→设备 | `{"t":"cmd","reqId":"...","op":"<op>","args":{...}}` | 下发命令 |
   | 服务端→设备 | `{"t":"artifact","artifactId":"...","pushId":"...","url":"/dl/<id>","sha256":"...","size":...,"name":"x.apk","silent":false}` | 有新制品可拉 |

4. **命令 `op` 清单**（设备 `CommandRouter` 的实际映射）：
   - 画面/触控：`screen_start`、`screen_stop`、`screen_fps`、`screen_keyframe`、`screen_shot_start`、`screen_shot_stop`、`touch`、`key`、`text_set`、`show_prompt`
   - 声音/音量：`audio_start`、`audio_stop`、`volume_set`
   - 定位：`location_start`、`location_stop`
   - 相机：`camera_photo`、`camera_preview_start`、`camera_preview_stop`、`camera_record_start`、`camera_record_stop`
   - 短信/通话/通讯录：`sms_list`、`sms_send`、`sms_delete`、`calls_list`、`calls_delete`、`contacts_list`、`contacts_add`、`contacts_delete`
   - 文件/相册：`files_list`、`files_read`、`files_write`、`files_fetch`、`files_rename`、`files_delete`、`files_permission`、`gallery_list`、`gallery_thumb`、`gallery_fetch`、`gallery_delete`
   - 应用/推送/设置：`apps_list`、`app_open`、`app_uninstall`、`push_install`、`push_open`、`push_cancel`、`push_delete`、`pushes_clear`、`boot_autostart`

> 握手读超时 15s；单帧读上限 16MB（APK 走 `/dl` 下载而非 WS）。

---

## 9. 数据存储

全部持久化在 `-data` 目录：**结构化数据走 SQLite（`bbcast.db`）**，媒体/制品/证书/审计走文件。

| 位置 | 内容 |
|---|---|
| `certs/server.crt`（或 `server.cer`）+ `certs/server.key` | **你提供的**服务端证书与私钥（可用 `-cert-dir` 改目录）；启动时校验配对，缺失/不配对拒绝启动 |
| `bbcast.db` · `users` | 用户（id/tenant_id/username/pwd_hash/salt/role/created_at） |
| `bbcast.db` · `devices` | 设备（id/tenant_id/name/model/sdk/pub_key/online/last_seen/revoked/**diag_off**/**diag_set**/**auto_start**）；`diag_set=0` 表示服务端没设置过、握手不下发 cfg；`(tenant_id,pub_key)` 唯一 |
| `bbcast.db` · `enroll_codes` | 入网码（code_hash/tenant_id/expires_at/used） |
| `bbcast.db` · `settings` | 租户级配置（tenant_id/key/value/updated_at），如定位管理的高德/百度 AK |
| `bbcast.db` · `pushes` | 安装记录（id/tenant_id/**device_id**/artifact_id/name/status/note/silent/created_at + 按租户、按设备两个索引）；删设备时在同一事务里一起删除 |
| `artifacts/` | 制品实体文件（按 sha256 命名） |
| `media/` | 媒体库实体文件（相机照片/录像、相册原图、文件预览）；索引在 `bbcast.db` 的 `media` 表 |
| `media/recordings/` | 录音文件（设备麦克风录音自动上传、服务端录音）；磁盘名直接使用录音名（如 `设备录音-20261211-120000.wav`），重名自动加 `-2`；索引同样在 `media` 表 |
| `recordings-tmp/` | 服务端录音的临时 WAV，停止后转入 `media/recordings/`；异常退出可能残留，可安全清理 |
| `bbcast.db` 的 `audit` 表 | 审计流水（登录、入网、上下线、推送与安装、诊断开关、重命名、删除等），与其它数据同一个库，不再单独生成 jsonl |
| 内存态 | `locations`（各设备最近定位）、在线连接、会话 Token；进程重启即丢 |

 > **给客户端内置公钥**：把 `data/certs/server.crt` 上传到一个可公开下载的地址，仓库变量 `SERVER_PUBKEY` 填这个**下载 URL**（构建时会 `curl` 下来打包成 `assets/server_pubkey.crt`），`SERVER_DOMAIN` 填服务端地址。

---

## 10. 安全模型

- **传输**：TLS ≥ 1.2，用 `data/certs` 里的 `server.crt`+`server.key`。证书由你提供（通常放在反代后面用公共 CA 签发的域名证书），服务端**只校验二者配对**、绝不自动生成或覆盖。
- **服务端身份（应用层）**：握手时服务端用自身私钥对设备随机数签名，设备用**打包进 APK 的同一张证书的公钥**验签；证书/私钥一换，老客户端就会验签失败，必须重新打包下发。
- **用户认证**：密码 PBKDF2-HMAC-SHA256（12 万次迭代 + 16 字节随机盐 + 32 字节派生）；会话 Token 为 32 字节随机（hex），24h 过期，**保存在内存**。
- **设备认证**：设备本地生成 Ed25519 密钥对，**私钥永不出设备**，服务端只登记公钥；连录用「挑战-验签」，下载制品/上传媒体用「对内容/ID 签名」。
- **入网门槛**：可选一次性入网码（8 字符、sha256 存储、10 分钟、单用、owner 签发）；直接入网则「同一公钥视为同一设备」。
- **多租户隔离**：`/api/*` 的租户作用域取自会话，访问他人设备/制品 → 403。
- **审计**：登录、入网、上下线、设备增删改等写入 SQLite 的 `audit` 表（老版本的 `audit.jsonl` 会在启动时自动导入并删除）。

> ⚠️ 会话在**内存**中，进程重启后所有 Token 失效（需重新登录）。这是当前实现的简化（见第 15 节）。

---

## 11. Web 控制台（webassets）

纯静态、无构建步骤；**页面由服务端渲染首包**（`internal/webui`）：把 `pages/*.html` 里的 `<!-- @include partials/nav.html -->` 展开、按当前模块高亮导航（`%ACTIVE:xxx%`）、并把带 `data-i18n*` 的文案按 `bbcast-lang` Cookie / `Accept-Language` 直接内联成目标语言（避免英文模式先闪中文）。

- **页面**（`pages/`）：`live`（首页，实时画面）· `location`（定位管理）· `install`（安装软件）· `devices`（设备管理）· `camera` · `gallery` · `sms` · `calls` · `contacts` · `files` · `apps`；另有 `login.html` / `setup.html`。
- **核心模块**（`js/core/`）：`auth`（Token/Cookie/api 封装）、`devices`（设备列表/轮询/切换/状态栏）、`i18n`、`dom`、`remote`。
- **通用组件**（`js/components/`）：`nav`（导航装配）、`media`（图片/视频查看器）。
- **功能模块**（`js/features/`）：
  - `ws`：WebSocket 连接/重连；文本 JSON、二进制原样透传。
  - `screen`：H.264 交给 **WebCodecs `VideoDecoder`** 解码到 `<canvas>`；JPEG 帧走 `<img>`；关键帧请求、丢帧重同步。
  - `touch`：**触控穿透**——事件绑在 `stage` 容器，坐标按「当前可见媒体元素 + `object-fit:contain` 内容区」归一化映射（看屏用 `<img>`、实时画面用 `<canvas>`/`<video>` 都适用）。
  - `keys` / `input` / `audio` / `volume` / `map`（Leaflet OSM/高德/百度，AK 从 `/api/settings` 读、填完即存服务端）/ `push`（分片上传 APK）/ `diag`（权限闸门、状态应用、诊断日志、「设备状态」里的**诊断入口开关**——只控制电视端按钮/窗口显隐，日志始终上报）。
- **提示样式**：各页面统一用操作栏后的一行小字（`small text-danger`）作为消息位，不再单开 alert 横幅；相机页（拍照/录像/媒体列表/saved 媒体）与短信页保持一致。
- **画面链路选择**：`实时画面` = 设备持续截屏 + 硬件 H.264 → WS 中继 → 浏览器 WebCodecs；`看屏模式` = 无障碍截屏或 ADB `screencap` JPEG → `<img>`，两者互斥；实时画面不可用时会自动回退到看屏模式。

---

## 12. Android 客户端（android-client）

设备端是**纯客户端 Agent**（不再内嵌服务端），保留全部本机能力，只把「内嵌 HTTP」换成「主动出站连服务端的 WebSocket」。主要模块（`app/src/main/java/com/bbcast/tv/`）：

| 模块 | 职责 |
|---|---|
| `App` | Application 初始化（Diag/Auth/Pushes/Remote） |
| `MainActivity` / `SettingsActivity` / `CheckActivity` / `DiagActivity` / `GuideActivity` / `EnrollActivity` / `Setup` | 主界面 / 设置 / 自检 / 诊断日志（受服务端开关控制显隐）/ 首次引导 / 入网 / 引导状态 |
| `AgentService` | **前台服务**：持有到服务端的出站 WS；指数退避重连（1s→30s）、15s 心跳、网络回调重连、自动入网/连续失败重入网；处理 `cfg` 帧（诊断入口开关）；驱动 `StatePublisher`/`Pushes` 回报；**保活**（见下） |
| `AgentClient` | OkHttp WebSocket + **TLS 走系统信任**（连反代域名证书）+ 应用层 Ed25519/证书公钥验签 + 帧编解码；`sendState/sendResult/sendHeartbeat/sendScreenFrameJpeg(JPEG binary)/sendScreenFrameVideo(H264)/sendScreenConfig/sendPushStatus` |
| `CommandRouter` | 把 `cmd.op` 映射到各能力模块（见第 8 节命令清单） |
| `BbAccessibilityService` | 无障碍手势（点/长按/滑/滚）、`setFocusedText`、`takeScreenshot`(API30+)、确认弹窗、悬浮标/光标、ADB 自恢复无障碍 |
| `Keys` / `Ircc` / `Mouse` / `Remote`/`RemotePane` | 按键分发（含索尼 IRCC 通道）/鼠标/遥控方式选择 |
| `ScreenCaptureService` | **实时画面**：MediaProjection + MediaCodec 硬件 H.264 编码前台服务（按需采集、帧率热配、关键帧请求） |
| `ScreenStreamer` | 画面状态控制；RTC 就绪且浏览器确认后走 DataChannel，否则 WS 中继 |
| `ScreenShotMode` | **看屏模式**：Android 11+ 用无障碍 `takeScreenshot`；低版本/无障碍不可用时用 ADB `screencap` 的 shell v2 原始字节流，轮询出 JPEG（约 1fps） |
| `AudioCapture` | 采集设备声音（麦克风 / 内置声音 AudioPlaybackCapture），~23ms 分块 |
| `CameraStream` | 相机预览/拍照/录像（Camera1 兼容，全版本可用） |
| `LocationCapture` | 周期采集定位上报 |
| `DeviceOps` | 短信/通话/通讯录/文件/相册/应用等设备操作 |
| `Pushes` / `ArtifactPuller` / `MediaUploader` | APK 下载(校验 sha256)/安装(可静默)/状态回报；媒体签名直传服务端 |
| `StatePublisher` / `TvState` / `DevStatus` / `Checks` | 状态监视与上报 / 设备状态采集 / 自检 |
| `Tls` / `Auth` / `Perms` / `Privacy` / `Net` / `Diag` / `Lang` / `Ui` | 内置证书公钥验签 / 设备授权 / 权限 / 隐私 / 网络工具 / 诊断（日志最新在上、入口默认隐藏、入网失败显示）/ 文案 / UI |
| `Notify` / `KeepAlive` / `BootReceiver` | 通知兼容封装 / 跨版本保活 / 开机自启广播 |

**实时画面链路**：`MediaProjection → VirtualDisplay → MediaCodec(硬编 H.264) → ScreenStreamer.emit → AgentClient（二进制帧）→ 服务端 FanoutBinaryFrame → 浏览器 WebCodecs`。

**保活策略（面向 Android 6 ~ 17）**：
- 前台服务 + 常驻通知；`START_STICKY` + `onTaskRemoved` 自拉起；
- 指数退避重连 + 心跳 + 网络恢复（`registerDefaultNetworkCallback`，低版本回退 `registerNetworkCallback`）重连；
- 开机/覆盖安装自启（`BootReceiver`，低版本 `startService` 回退）；
- **电池优化白名单引导**（`REQUEST_IGNORE_BATTERY_OPTIMIZATIONS`）+ `setAndAllowWhileIdle` **周期看门狗 Alarm**（默认 15 分钟，被杀后拉回）；
- 版本兼容：通知渠道/Builder（API26+）、前台服务类型（按版本）等均做版本判断，避免低版本崩溃。

**系统兼容**：`minSdk = 23`（Android 6）、`targetSdk = 35`、`compileSdk = 36`；`NotificationChannel`/`adaptive-icon`(改为 layer-list)/`registerDefaultNetworkCallback` 等新 API 均已做版本兜底。看屏模式在 Android 11+ 用无障碍截屏；Android 10 及以下或无障碍不可用时，只要开发者选项的 USB 调试已开且 `127.0.0.1:5555` 可连接，就自动改用 ADB `screencap`（shell v2 直接读原始 PNG，不落临时文件、不做 base64/od 文本转码）。

**ADB 权限与控制**：客户端主页权限区、设置页/首次引导的 ADB 卡片会显示「ADB 调试：已授权 / 未授权 / USB 调试未开 / 5555 端口未监听 / 未检测」，并提供「授权 ADB」按钮触发一次本机连接；服务端实时画面右侧「客户端权限」里也有「授权 ADB」按钮，可通过 `adb_auth` 指令远程触发同一授权流程，电视上确认“允许 USB 调试”后缓存为已授权；实时画面右侧「客户端权限」也会显示同一状态。ADB 控制可用时，底部返回/主页/最近任务、音量键与触控穿透优先走 ADB；音量滑块的绝对值优先用 `media volume --stream 3 --set`，ROM 忽略命令时回退 `AudioManager`。ADB 触控不依赖无障碍，但无障碍不可用时不会显示圆点光标（触控仍然生效）。

**构建（依赖 & 注入）**：Gradle Kotlin DSL，AGP 9.5.1 / Kotlin 2.4.21，**无自研 C/C++ 代码、不需要 NDK/CMake**；依赖 okhttp、dadb、zxing、bouncycastle，以及 `stream-video-webrtc-android`（内含 `libjingle_peerconnection_so.so`，与 DD-Remote 同版本）。版本 `versionCode = 43`、`versionName = "1.4.6"`；1.4.6 修复开流时 `RtcSession.close()` 与 RTC 初始化并发导致的闪退/无 answer。

**单包构建**：重新引入 WebRTC 后 APK 含 arm64-v8a/armeabi-v7a/x86/x86_64 的 `libjingle_peerconnection_so.so`，继续只产出一个 universal APK；debug/release 都开启 R8 + 资源压缩。实测约 49MB，体积主要来自 WebRTC 原生库。

**证书与地址注入**：
```sh
# 把 server.crt 下载进 assets（构建脚本里做的就是这一步），再注入域名
mkdir -p app/src/main/assets
curl -fsSL "$SERVER_PUBKEY" -o app/src/main/assets/server_pubkey.crt
./gradlew assembleDebug -Pbbcast.serverDomain="https://<你的服务端/反代地址>"
# 或：SERVER_DOMAIN=... SERVER_PUBKEY=<证书URL> ./build-apk.sh
```
`SERVER_PUBKEY` 现在是**证书下载地址（URL）**，不是 CA 的 base64；未注入时也可在设备「接入电视」页手动填地址，但服务端身份验签仍依赖内置证书，所以正式包一定要带。客户端已**不再自己联网检查版本**（原来的 `UPDATE_URL/latest.json` 自更新通道已删除），升级统一由服务端推送。

---

## 13. 打包与发布

### 13.1 服务端 + 发布（`.github/workflows/release.yml`）
打 tag（`v*`）或手动 `workflow_dispatch`（指定版本号）触发，一次产出并把**每个文件**作为资产发布到 **GitHub Releases**：
1. **`binaries`**：交叉编译 x86(`amd64`/`386`) + arm(`arm64`/`arm`) × linux/darwin/windows 共 8 个二进制，各附 `.sha256`。
2. **`docker`**：`buildx`+`qemu` 构建 `linux/amd64`、`linux/arm64`，`docker save | gzip` 成 `bbcast-server-<ver>-linux-<arch>.docker.tar.gz`（+ `.sha256`）。
3. **`android`**：`assembleDebug` 出 1 个 universal APK（域名 + 证书由仓库变量/Secrets 注入）。
4. **`release`**：`softprops/action-gh-release` 汇总发布。

导入镜像：`docker load < bbcast-server-v1.0.0-linux-amd64.docker.tar.gz`。

### 13.2 APK 构建（`.github/workflows/build-apk.yml`）
- **触发**：push 到白名单分支（`feat/sqlite-storage`、`feat/single-cert` 等），或 `workflow_dispatch`（可用 `server_domain` / `server_pubkey` 输入覆盖默认）。新分支不在白名单里时用 `workflow_dispatch` 指定 ref 手动触发。
- **注入**：先按仓库变量 `SERVER_PUBKEY`（**证书下载 URL**）`curl` 证书到 `app/src/main/assets/server_pubkey.crt`，再把 `SERVER_DOMAIN` 作为 `-Pbbcast.serverDomain` 传给 `assembleDebug`；构建后把 `app/build/outputs/apk/**/*.apk` 收进 `out/` 并上传 artifact `android-apk`。
- 产物：`app-debug.apk`（单 universal 包；含 WebRTC 原生库，约 49MB）。

### 13.3 服务端镜像（`.github/workflows/docker-image.yml`）
- `buildx` 构建 `linux/amd64` + `linux/arm64`，统一打 `latest` 标签，导出 `docker save | gzip` 的 tar.gz 作为可分发包；同样支持 push 白名单分支与 `workflow_dispatch`。
- 运行方式见第 4.3 节：挂载 `data`（证书必须先在里面）、`-v <卷>:/data`、按需设 `LOG_LEVEL`。

---

## 14. 常见问题与排障

- **启动即退出 / 证书错误**：`data/certs` 里必须同时有 `server.crt`（或 `server.cer`）和配对的 `server.key`（旧布局放在 `data` 根下仍能兼容启动，但会提示迁移）；服务端只在启动时校验配对，失败会打印具体原因（缺哪个文件、解析失败、还是公私钥不匹配）后退出，没放证书就不会起来。容器里注意 UID 100 要能读私钥。
- **证书换了之后设备连不上**：客户端内置的是旧证书公钥，验签失败会主动断开。用新证书重新构建 APK 下发即可（指纹看启动日志里的 `证书 SHA-256 指纹` 与客户端诊断里的 `内置服务端公钥指纹` 是否一致）。
- **docker logs 只有几行 / 想看请求明细**：默认 `LOG_LEVEL=info`，故意不打印每个请求。排查时加 `-e LOG_LEVEL=debug` 重启，会输出访问日志和设备操作细节；平时别长期开 debug，日志量大既占内存也会拖慢服务。
- **判断服务端 RTC/TURN 是否正常**：`docker logs` 里搜 `[RTC]`。看到 `TURN 监听已建立` + `TURN 自检通过` 才说明 TURN 真正可用；只有 `TURN 未启动：TURN_PUBLIC_IP 为空` 表示只下发了 STUN，跨对称 NAT 会退回 WS。也可以登录后请求 `/api/rtc/health`，`status=ok` 为正常，`stun_only` 为未启用 TURN，`degraded` 会带失败原因。
- **电视上没有「诊断日志」入口**：现在是默认隐藏——首次安装不显示、入网成功后也隐藏，只有**入网失败时才会自动出现**；需要长期显示就到实时画面 →「设备状态」把**设备端诊断入口**打开（这开关只管按钮/窗口显隐，日志一直有上报，服务端照样能看）。
- **Android 12+ 无线调试的 6 位配对码从哪里来**：配对码由电视上的 Android 系统生成，普通 App 没有公开接口直接弹出系统配对框。1.4.4 起改为**服务端发起配对**：电视只负责打开并停留在“使用配对码配对设备”的系统页面，用户在**手机/电脑**的 BBcast 网页点“无线调试配对”，由服务端先让电视打开开发者选项，再把网页输入的 6 位码转发给设备后台完成 SPAKE2+。不要在电视上返回 App 输入配对码——一旦切换页面，Android 会立即让配对码失效。正确顺序是：电视先连 Wi-Fi → 开发者选项 › 无线调试（打开）→ 点“使用配对码配对设备” → 电视保持该系统页面 → 手机/电脑网页输入 6 位码。只有有线网络、没有 Wi-Fi 的电视，Android 不会提供无线调试，也就不会出现配对码；这种机器只能用 USB `adb tcpip 5555`、网络调试或无障碍/截屏方案。
- **开启实时画面客户端闪退 / 强制 RTC 一直等 answer**：1.4.6 起设备端把 RTC 创建/关闭串行到独立 Looper 线程，并移除了 `ScreenStreamer.start()` 里的 `RtcSession.close()`；网页也改为先等 `screen_start` 成功回执再发 offer。若仍闪退，装 1.4.6 后在网页控制台执行 `POST /api/device/op {"op":"diag_dump"}` 或 `{"op":"diag_logcat"}` 取设备端最后日志（`diag_dump` 还会返回跨进程的 `diag.log`）。
- **实时画面一直走 WS、没有 WebRTC**：先看实时画面「传输策略」是否被设为“仅 WS”；设为“自动”或“强制 WebRTC”后，再看「传输通道」徽标和左侧诊断日志里的 `[WebRTC]`/`[传输]` 事件。RTC 协商失败后会先 ICE restart/重试，自动模式仍失败才回退 WS。若跨对称 NAT/运营商网络仍走 WS，检查 `TURN_PUBLIC_IP` 是否填写、3478 与 relay 端口范围是否放行。
- **IPv6 TURN 连不上**：确认 `TURN_PUBLIC_IP` 是公网 IPv6 或含 AAAA 的域名、Docker 使用 host 网络或已启用 IPv6 并发布 `[::]` 端口、`ip6tables`/云安全组放行 `3478` 与 relay 范围；用 `ss -lntup | grep 3478` 和 `curl -6` 检查监听与连通性。
- **登录后掉线**：会话在内存，服务重启即失效，重新登录即可。
- **移动端重开浏览器，登录页不停闪烁跳转**：页面鉴权用的 `bbcast_sess` Cookie 现在是 24h 持久 Cookie；登录页还会用 localStorage 里的 token 调 `/api/me` 补发 Cookie。若 4 秒内又被弹回登录页，前端会停止自动跳转并清掉失效 token，避免 `/` 与 `/login` 无限循环。
- **切换页面后设备从 A 跳到 B**：设备选择以服务端会话为准，`/api/devices` 会返回 `currentDeviceId`；前端只在服务端没有选择时才自动挑一台，已选设备离线也保持锁定。localStorage 只做服务端会话丢失时的兜底。
- **实时画面黑屏/无画面**：需在设备端「开启屏幕共享」授权一次；浏览器需支持 WebCodecs(H.264)（最新 Chrome/Edge）。`看屏模式`黑屏先看设备诊断：Android 11+ 需无障碍已开；低版本需 ADB 调试已开且电视上点过“允许调试”。`FLAG_SECURE`/部分模拟器仍会返回黑帧。
- **触控/按键不可用**：设备未开启无障碍服务（看屏画面可用 ADB 截屏，但触控仍默认走无障碍；低版本可把「增强」切到 ADB 用 `input` 注入）。页面会提示「设备未开启无障碍」。
- **远程打字打不进去**：优先走无障碍 `ACTION_SET_TEXT`；无障碍不可用或写入失败时，若 ADB 已授权会自动用 `input text` 兜底。ADB 对中文/复杂字符不保证成功，仍建议先开无障碍；发送后输入框下方会显示实际使用的通道（无障碍/ADB）。
- **设备一直离线**：`/agent` 没连上——域名/端口不通、服务端证书与客户端内置证书不配套、或未完成入网拿到 deviceId。看服务端 `device.online` 审计与设备日志。
- **入网码 403**：只有 `owner` 能生成入网码。
- **推送 APK 失败/卡「排队中」**：设备离线或 10 分钟内无响应会标记失败；确认设备在线后「重新推送」。大 APK 走分片上传（`/chunk`）。安装记录已入库，刷新页面/重启服务都还在；换设备看的是那台设备自己的记录。
- **相机页看不到「已保存的相机媒体」**：媒体已经在服务端 `media/` 里，页面按 `GET /api/media?source=camera` 的 `items` 渲染；若仍为空，确认设备确实上传成功（客户端诊断里有「[相机] 已上传」日志）且服务端 `bbcast.db` 的 `media` 表里有对应条目（老版本的 `media/index.json` 启动时自动导入）。
- **清空安装记录**：`POST /api/pushes/clear` 只清已结束/过期的，进行中的不会被误删。
- **文件写入设备失败**：Android 11+ 写共享目录需在设备授予「所有文件访问权限」（`/api/files/permission` 引导）。
- **端口被占用**：改 `-addr` 端口（默认 `:23676`）。

---

## 15. 当前局限与后续路线

- **存储**：SQLite（单文件，适合单机/小规模）；`locations` 与在线连接为内存态，重启后由设备重新上报。
- **会话**：内存保存，重启失效——可持久化。
- **证书运维**：证书只能手工放进 `data`，没有自动签发/续期；换证书必须重新打包客户端（内置公钥同步更换）。
- **APK 元数据/验签**：`apkmeta` 暂为占位（不解析包名/版本、服务端不校验 APK 签名证书），安装把关依赖设备端确认。
- **命令级签名**：命令级 Ed25519 签名、每租户独立签名密钥尚未启用，当前信任依赖 TLS + 服务端证书验签。
- **TURN 公网地址**：`TURN_PUBLIC_IP` 支持 IPv4、IPv6 或域名。域名同时有 A/AAAA 时会同时启动 IPv4/IPv6 监听；运行中每 1 分钟按协议族检查 DNS，IP 变了以后新 allocation 用新地址，旧连接由 ICE restart/重连恢复。
- **实时画面传输**：WebRTC 作为第二套传输已接入，浏览器和设备通过现有 TLS WebSocket 交换信令；没有 Tailscale。服务端内置 TURN（pion/turn），浏览器通过 `/api/rtc/config` 获取 STUN + TURN 临时凭据并放进 offer，Android 从 offer 读取。视频和音频都走 DataChannel；实时画面左侧可手动选“自动 / 强制 WebRTC / 仅 WS”，强制 WebRTC 失败时不会偷偷回退。详见 `docs/WEBRTC_TRANSPORT.md`。
- **日志**：只有 `debug` 会输出每个请求的访问日志，默认 `info`；如需按天切割/外送，目前要交给 docker 日志驱动。
- **保活**：跨版本机制已实现，但不同 ROM（厂商后台管控）存活率仍需真机验证。
- 未见失败重试/离线消息队列、多租户管理后台等。

---

## 16. License

源码文件头标注 **`SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0`**（个人/非商业使用；商业使用请联系作者授权）。使用前请遵守该许可证条款。

网页录音波形播放使用 [Wavesurfer.js](https://wavesurfer.xyz/) v7.12.0，遵循 BSD-3-Clause 许可，许可文本见 `webassets/lib/wavesurfer.LICENSE`。
