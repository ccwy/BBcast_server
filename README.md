# BBcast_server

**BB Cast 中心化服务端（Go 实现）。** 把原来「电视 App 内嵌 HTTP 服务、浏览器在局域网内直连电视」的局部工具，改造成
「**一个中心服务端 + 多台电视/设备以纯客户端 Agent 主动出站接入 + 浏览器登录后端远程控制**」的集中式远程管理系统。

一句话：**在浏览器里登录这个服务端，就能远程查看并控制已入网的设备——实时画面 / 看屏、穿透触控、遥控按键、远程打字、音量、声音回传、定位、拍照/相册、短信、通话记录、通讯录、文件管理、应用管理、推送安装 APK。** 服务端负责多租户、设备管理、鉴权、命令中继、媒体汇聚与制品分发。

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
 │ 定位/相机/相册     │ ◀─────────── │ 状态缓存 · WebRTC 信令中继     │   /dl/{id} 拉制品     │ CommandRouter       │
 │ 短信/通话/通讯录   │              │ 媒体库 · 制品仓库(sha256)      │   /api/media/device  │ ScreenCaptureService│
 │ 文件/应用/推送安装 │              │ 自签 CA/TLS · JSON 持久化      │ ───────────────────▶ │ ScreenShotMode      │
 └───────────────────┘              └──────────────────────────────┘   媒体直传(签名)      │ BbAccessibility/IME │
                                                                                           └────────────────────┘
```

**数据流：**
- **浏览器 → 服务端**：`/api/*`（JSON，`X-BB-Token`/Cookie 鉴权）与 `/ws`（实时控制与画面推送）。
- **服务端 → 设备**：把 `/api/*` 或 `/ws` 的请求转成 `cmd` 帧经设备 WebSocket 下发，再等设备回 `res`。
- **设备 → 服务端**：心跳 `hb`、状态 `state`、命令结果 `res`；实时画面/音频/相机/定位/媒体帧；APK 就绪时按 `artifact` 帧到 `/dl/{id}` 拉取。
- **媒体直传**：设备把相机照片/录像、相册原图、文件预览等按 Ed25519 签名直传 `/api/media/device`（分片），汇总到服务端媒体库，浏览器再统一播放。

**核心组件（`internal/`）：**

| 组件 | 职责 |
|---|---|
| `config` | 命令行 flag |
| `pki` | 自签 CA + 服务器证书（支持 IPv6 SAN、环境变量注入固定 CA） |
| `auth` | PBKDF2 密码、会话 Token、一次性入网码 |
| `store` | JSON 文件持久化 + 数据模型（用户/设备/入网码/制品/推送/定位） |
| `hub` | 设备连接注册表 + 浏览器 hub + 请求/响应关联 + 视频重同步状态机 |
| `agent` | 设备 WebSocket 会话（挑战验签握手 / 心跳 / 帧中继） |
| `artifact` | 内容寻址制品仓库（sha256） |
| `media` | 媒体库（相机/相册/文件媒体，索引 JSON） |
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
| 实时画面 | 优先尝试 WebRTC(P2P)，不可用自动回退 **WS 中继 + WebCodecs H.264** 解码；帧率档 15/24/30/45/60 | `ScreenCaptureService`(MediaProjection+MediaCodec) + 前端 `screen.js`/`rtc.js` |
| 看屏模式 | Android 11+ 用**无障碍截屏**轮询出图（约 1fps，免屏幕共享授权），JPEG 经 `<img>` 渲染 | `ScreenShotMode.kt` |
| 穿透触控 | 在画面上点按/滑动/长按/滚轮控制设备（坐标按 `object-fit:contain` 内容区归一化映射） | 前端 `touch.js` + `BbAccessibilityService` 手势 |
| 遥控/输入 | 安卓导航键（返回/主页/最近任务/方向/OK/音量/电源…）；远程打字（无障碍 `ACTION_SET_TEXT`，退格/回车也走无障碍，不依赖电视输入法） | `/ws type:key`、`/api/text`、`BbAccessibilityService` |
| 声音 | 回传设备声音（**内置声音 AudioPlaybackCapture** 或**麦克风**），浏览器 WebAudio 播放；设备媒体音量可调 | `AudioCapture.kt`、`/api/audio/*`、`volume_set` |
| 定位 | 周期采集 GPS/网络定位，定位管理页地图展示（OSM/高德/百度） | `LocationCapture.kt`、`/api/locations` |
| 相机 | 预览 / 拍照 / 录像（Camera1 兼容实现），画面上传媒体库 | `CameraStream.kt`、`/api/camera/*` |
| 相册 | 列出设备相册、缩略图、按需拉取原图/原视频到媒体库播放、删除 | `DeviceOps`、`/api/gallery/*` |
| 短信 | 列表 / 发送 / 删除 | `/api/sms*` |
| 通话记录 | 列表 / 删除 | `/api/calls*` |
| 通讯录 | 列表 / 新增 / 删除 | `/api/contacts*` |
| 文件管理 | 浏览 / 下载(读) / 上传(分片) / 预览(拉取到媒体库) / 重命名 / 删除 / 引导授权所有文件访问 | `DeviceOps`、`/api/files*` |
| 应用列表 | 列出已安装应用 / 打开 / 卸载（静默优先，失败回退系统确认） | `DeviceOps`、`/api/apps*` |
| 设备状态 | 型号/系统/架构/分辨率/网络/CPU/内存/存储/电量/运行时长/App 自身占用/开机自启开关 | `DevStatus.kt`、`TvState` |
| 推送安装 | 上传 APK → 设备确认接收 → 服务端存制品(sha256) → 设备拉取校验 → 安装（可静默） | `Pushes.kt`、`/api/push/*`、`/dl/{id}` |
| 制品仓库 | 内容寻址(sha256)；设备凭 Ed25519 签名下载 | `artifact`、`handleDownload` |
| 安全 | 用户 PBKDF2 + Bearer 会话；设备 Ed25519 入网、TLS 固定 CA；多租户隔离；审计 | `auth`、`pki`、`store.audit` |

---

## 3. 目录结构

```
BBcast_server/
├── cmd/bbcast-server/main.go            # 入口：解析 flag、初始化存储/PKI/管理员、起 HTTP(S)
├── internal/
│   ├── config/       # 命令行 flag
│   ├── pki/          # 自签 CA + 服务器证书（ca.crt/server.crt…），支持 env 注入固定 CA
│   ├── auth/         # PBKDF2 密码、会话 Token、入网码
│   ├── store/        # JSON 持久化 + 数据模型（users/devices/enrollcodes/artifacts/pushes/locations/audit）
│   ├── hub/          # 设备连接注册表 + 浏览器 hub + 请求关联 + 视频重同步状态机
│   ├── agent/        # 设备 WebSocket 会话（握手/心跳/帧中继）
│   ├── artifact/     # 内容寻址制品仓库（sha256）
│   ├── media/        # 媒体库（相机/相册/文件，索引 index.json）
│   ├── apkmeta/      # APK 元数据解析（Phase1 占位）
│   ├── httpserver/   # 路由 router.go / api.go / api_media.go / ws.go
│   └── webui/        # 托管 webassets（静态 + 页面模板渲染 + i18n 服务端内联）
├── webassets/        # 浏览器控制台前端
│   ├── login.html / setup.html / partials/nav.html
│   ├── pages/        # 每个模块一页：live/location/install/devices/camera/gallery/sms/calls/contacts/files/apps
│   ├── js/core/      # auth / devices / dom / i18n / remote
│   ├── js/components/# nav / media（通用图片/视频查看器）
│   ├── js/features/  # ws / screen / rtc / touch / keys / input / audio / volume / map / push / diag
│   ├── js/pages/     # 每页装配
│   ├── i18n/         # zh.json / en.json / zh-auth.json / en-auth.json
│   ├── css/ lib/     # app.css / auth.css / bootstrap / leaflet
├── android-client/   # 原生 Android Agent（Kotlin + C++ 拼音引擎）
│   ├── app/src/main/java/com/bbcast/tv/   # 见第 12 节
│   ├── app/src/main/cpp/                  # AOSP 拼音引擎（native）
│   ├── app/build.gradle.kts / build-apk.sh / inject/（server_domain.txt / ca_pub.b64）
│   └── PORTING_NOTES.md
├── deploy/traesite/  # 托管环境外壳：Node 回源代理 + build.sh/run.sh/exec-config.json
├── Dockerfile        # 多阶段、纯静态、非 root、amd64/arm64
├── .github/workflows/build-apk.yml   # 注入隧道域名+CA公钥，构建 APK（push 分支触发 / 手动）
├── .github/workflows/release.yml     # 打 tag：服务端二进制 + Docker 镜像 + APK，发布到 Releases
├── go.mod / go.sum
└── README.md
```

> 运行时数据目录（默认 `-data ./data`）会在启动后生成 `ca.crt`/`server.crt`/`*.json`/`artifacts/`/`media/` 等，属于运行产物，不纳入源码。

---

## 4. 快速开始

需要 **Go 1.22+**。

### 4.1 从源码编译运行
```sh
export GOPROXY=https://goproxy.cn,direct      # 国内可换镜像

go build -o bbcast-server ./cmd/bbcast-server

./bbcast-server \
  -data ./data \
  -addr 0.0.0.0:8443 \
  -admin-user admin \
  -admin-pass '改成你的强密码'
```
启动后：
- 控制台打印 **`CA SHA-256 指纹: XX:XX:...`**（客户端固定 CA / 设备入网核对用）。
- 若 `-admin-pass` 留空且库中无账号，首次访问自动跳转 **`/setup`** 创建管理员。
- 浏览器打开 `https://<ip>:8443/`（自签证书需先信任 CA）→ 登录。
- **网页控制台与设备 Agent 复用同一个 `-addr` 端口**（同端口即 HTTPS/WSS，也可 `-tls=false` 明文回源）。

### 4.2 Docker
```sh
docker build -t bbcast-server .
docker run -d --name bbcast -p 8443:8443 -v bbcast-data:/data -e TZ=Asia/Shanghai \
  bbcast-server -data /data -webassets /app/webassets -addr :8443 -admin-user admin -admin-pass '强密码'
# 多架构：docker buildx build --platform linux/amd64,linux/arm64 -t your/bbcast-server:latest --push .
```

### 4.3 托管环境（traesite）
`deploy/traesite/` 是给「单端口 Node 进程」的托管平台用的外壳：`run.sh` 先在回环 `127.0.0.1:19701` 以 `-tls=false` 拉起 Go 后端，再用 `server.js`（Node）把外部 `:8000` 的 HTTP 与 WebSocket 原样转发给后端，并额外提供 `GET /ca.crt` 供设备取 CA。适合把服务端放到需要明文回源的反代/沙箱预览后面。

---

## 5. 配置项

命令行 flag（`internal/config/config.go`）：

| flag | 默认 | 说明 |
|---|---|---|
| `-data` | `./data` | 数据目录：CA/证书、JSON 存储、制品、媒体都在这里 |
| `-addr` | `:8443` | **统一监听地址**（控制台 + 设备 Agent 同端口）。默认双栈（IPv4/IPv6）；仅 IPv4 `0.0.0.0:8443`，仅 IPv6 `[::]:8443` |
| `-tls` | `true` | 该端口启用 TLS（自签 CA）；`false` 明文，适合反代/沙箱预览 |
| `-admin-user` | `admin` | 首次启动创建的管理员用户名 |
| `-admin-pass` | 空 | 管理员密码；空则首次随机生成并打印一次 |
| `-webassets` | `webassets` | 前端静态资源目录 |
| `-log-level` | `info`（可被 `LOG_LEVEL` 覆盖） | 日志等级：`debug` 输出全部（含每个请求的访问日志、设备操作、握手细节）；`info` 只输出启动/握手/推送/错误；`warn` / `error` 更少 |

环境变量：
- `LOG_LEVEL`：日志等级，默认 `info`。默认不打印每个请求的访问日志，避免 docker logs 被刷满、占内存拖慢服务；排查问题时用 `-e LOG_LEVEL=debug` 临时打开。
- `BBCAST_CA_CERT_B64` / `BBCAST_CA_KEY_B64`：注入固定 CA 证书与私钥（PEM 的 Base64，需同时设置）。用于重部署/实例重建后保持 CA 指纹不变，设备无需重新入网。
- `BBCAST_RESET_USERS=1`：应急一次性清空本地账号（同一数据目录只清一次），用于密码遗失且无法登录时回到 `/setup`。

> 数据目录里已有用户时，不会用 `-admin-user/-admin-pass` 覆盖，直接用库里的账号。

---

## 6. 使用流程

1. **初始化 / 登录**：首次访问 `/setup` 创建 owner 管理员；之后 `/login` 登录，前端拿到 Token（`X-BB-Token`）并下发 HttpOnly 会话 Cookie（页面导航用）。
2. **设备入网**：设备端有两种方式——
   - **直接入网**（推荐，打包时注入域名+CA公钥）：设备生成 Ed25519 密钥，`POST /api/enroll {pubKey,name,model,sdk}`，服务端按公钥登记/复用设备，返回 `deviceId`。**同一公钥视为同一设备**。
   - **一次性入网码**（owner 生成）：`POST /api/enroll-codes → {code}`（8 字符、10 分钟、单用），设备端填入服务端地址 + 入网码完成入网。
3. **选择设备**：`GET /api/devices` 列出本租户设备；`POST /api/select-device {id}` 选中（不选时服务端自动挑本租户第一台在线设备）。
4. **实时画面 / 看屏**：进入首页「实时画面」。`实时画面`走屏幕采集（设备需手动授权一次屏幕共享）；`看屏模式`（Android 11+）走无障碍截屏，免授权、约 1fps。
5. **控制与功能页**：画面上点按/滑动/长按即穿透触控；右侧导航键、输入、音量、声音来源；顶部导航进入 定位管理 / 安装软件 / 设备管理 / 相机 / 相册 / 短信 / 通话记录 / 通讯录 / 文件管理 / 应用列表。
6. **推送安装 APK**：见第 7 节 `/api/push/*` 流程。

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
| `POST /api/media/device` | 设备媒体单请求直传（头 `X-BB-Device`+`X-BB-Sig`，对 body 的 sha256 签名） |
| `POST /api/media/device/chunk` | 设备媒体**分片**直传（8MB/片，按片签名；`upload`=?&append=1&finish=1`） |
| `GET /agent` | 设备 Agent 的 WebSocket（见第 8 节） |
| `GET /dl/{artifactId}` | 制品下载，需头 `X-BB-Device` + `X-BB-Sig`（对 artifactId 的 Ed25519 签名） |
| `WS /ws` | 浏览器实时通道（需登录；见 7.3） |

### 7.2 需登录接口
| 方法 路径 | 说明 |
|---|---|
| `GET /api/me` · `GET /api/whoami` · `POST /api/logout` | 当前用户信息 / 注销 |
| `GET /api/server-info` | `{fingerprint,tenantId}`（设备接入展示 CA 指纹） |
| `GET /api/devices` | 本租户设备 `{devices:[{id,name,model,sdk,online,lastSeen}],fingerprint}` |
| `POST /api/select-device` | `{id}` 设定当前会话控制的设备 |
| `GET /api/state` | 当前设备缓存状态（离线返回 `{offline:true}`） |
| `POST /api/device/rename` | `{id,name}` 重命名 |
| `POST /api/device/delete` | `{id}` 删除（在线则断连） |
| `POST /api/text` | body 为纯文本 → 中继 `text_set` 写入设备当前焦点输入框 |
| `GET /api/locations` | 本租户各设备最新定位 `{locations:[...]}` |
| `POST /api/location/start` · `POST /api/location/stop` | 控制设备定位采集启停 |
| `POST /api/audio/start` · `POST /api/audio/stop` | `{source:"mic"|"internal"}` 控制设备声音采集；回传 `{started,reason}` |
| `POST /api/device/op` | 通用中继：`{op,args}` → 下发设备执行并回 `{ok,data,reason}`（20s 超时；承载拍照等杂项） |
| **相机** `POST /api/camera/photo` · `POST /api/camera/preview {on,fps}` · `POST /api/camera/record {action:start|stop}` | 拍照 / 预览 / 录像（预览首次可能等用户授权，60s 超时） |
| **相册** `GET /api/gallery?limit` · `GET /api/gallery/thumb?id&video` · `POST /api/gallery/fetch {id,video}`（拉到媒体库）· `POST /api/gallery/delete {id,video}` | 相册列表 / 缩略图 / 取原图 / 删除 |
| **短信** `GET /api/sms?limit` · `POST /api/sms/send {number,body}` · `POST /api/sms/delete {id}` | 短信 |
| **通话** `GET /api/calls?limit` · `POST /api/calls/delete {id}` | 通话记录 |
| **通讯录** `GET /api/contacts?limit` · `POST /api/contacts/add {name,number}` · `POST /api/contacts/delete {name,number}` | 通讯录 |
| **文件** `GET /api/files?path&limit` · `GET /api/files/download?path`（读文件内容）· `POST /api/files/upload {path,name,base64,append,finish}`（分片写设备）· `POST /api/files/fetch {path}`（拉到媒体库预览）· `POST /api/files/rename {path,name}` · `POST /api/files/delete {path}` · `POST /api/files/permission`（设备打开授权页） | 文件管理 |
| **应用** `GET /api/apps?limit` · `POST /api/apps/open {package}` · `POST /api/apps/uninstall {package}` | 应用管理 |
| **媒体库** `GET /api/media?source` · `GET /api/media/file/{id}`（内联图片/视频）· `POST /api/media/delete {id}` | 服务端媒体库 |
| **推送** `POST /api/push {files:[{name,size}],silent}` → `{ids}` · `POST /api/push/{id}`（raw body 上传 APK）· `POST /api/push/{id}/chunk?append=1&finish=1`（2MB 分片）· `POST /api/push/{id}/install|open|cancel|retry|delete` · `GET /api/pushes` · `POST /api/pushes/clear` | APK 推送安装 |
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
| `{type:"rtc", data:{kind:"hello"|"offer"|"answer"|"ice"|"bye", sdp?, candidate?}}` | `rtc`（原样转发给设备） |

**服务端 → 浏览器**（`type`）：`state`（状态，含合并的服务端推送记录/peers）、`screen_frame`（JPEG/旧 base64 视频帧）、`screen_config`（H.264 编码配置 codec+SPS/PPS）、`screen_resync`（丢帧重同步提示）、`audio`（PCM16）、`camera_frame`（相机 JPEG）、`location`、`rtc`（信令）；以及**二进制媒体帧**（H.264 Annex-B：`[0]=kind(1=视频)`，`[1]=flags(bit0=关键帧)`，其后为裸数据）。

---

## 8. 设备 Agent 协议（/agent）

设备主动拨号到 `wss://<host>:<port>/agent`，**双向认证 + 挑战验签**：

1. 服务端先发挑战：`{"t":"challenge","nonce":"<base64 32B>"}`
2. 设备回 hello（对 nonce 的 Ed25519 签名）：`{"t":"hello","deviceId":"<id>","sig":"<base64(ed25519(nonce))>","nonce":"<客户端随机>"}`。服务端用登记的该设备公钥验签，通过回 `{"t":"welcome"}`。
3. **运行期帧：**

   | 方向 | 帧 | 说明 |
   |---|---|---|
   | 设备→服务端 | `{"t":"hb","ts":...}` | 心跳（每 15s；30s 无心跳判离线） |
   | 设备→服务端 | `{"t":"state","data":{...TvState}}` | 状态上报（缓存 + 广播给浏览器） |
   | 设备→服务端 | `{"t":"res","reqId":"...","ok":true,"data":{...}}` | 命令结果 |
   | 设备→服务端 | `{"t":"screen_frame","data":{jpegBase64}}` | 看屏 JPEG 帧 |
   | 设备→服务端 | `{"t":"screen_config","data":{codec,sps}}` | H.264 编码配置 |
   | 设备→服务端 | **二进制消息** | 实时画面 H.264 裸帧（`[0]=1`，`[1]` bit0=关键帧） |
   | 设备→服务端 | `{"t":"audio","data":{...}}` / `{"t":"camera_frame","data":{...}}` / `{"t":"location","data":{lat,lng,accuracy,provider}}` | 音频/相机/定位帧 |
   | 设备→服务端 | `{"t":"rtc","data":{...}}` | WebRTC 信令（answer/ice） |
   | 设备→服务端 | `{"t":"push_status","data":{pushId,status,reason}}` | 安装状态回报 |
   | 服务端→设备 | `{"t":"ping","ts":...}` | 服务端心跳 |
   | 服务端→设备 | `{"t":"cmd","reqId":"...","op":"<op>","args":{...}}` | 下发命令 |
   | 服务端→设备 | `{"t":"artifact","artifactId":"...","pushId":"...","url":"/dl/<id>","sha256":"...","size":...,"name":"x.apk","silent":false}` | 有新制品可拉 |
   | 服务端→设备 | `{"t":"rtc","data":{...}}` | WebRTC 信令（offer/ice 等，来自浏览器） |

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

全部持久化在 `-data` 目录（JSON 文件，`sync.RWMutex` 保护，写时先写 `.tmp` 再 rename 保证原子性；无需数据库）：

| 文件/目录 | 内容 |
|---|---|
| `users.json` | 用户（id/tenantId/username/pwdHash/salt/role） |
| `devices.json` | 设备（id/tenantId/name/model/sdk/pubKey/online/lastSeen/revoked） |
| `enrollcodes.json` | 入网码（codeHash/tenantId/expiresAt/used） |
| `artifacts.json` | 制品（id/tenantId/sha256/size/name/pkg/verName…） |
| `pushes.json` | 推送记录（status 见 7.2） |
| `locations` | 设备最近定位（内存态 + 供页面读取） |
| `serverkeys.json` | 预留（命令签名密钥，Phase2） |
| `audit.jsonl` | 审计日志（登录、入网、上下线、重命名、删除等） |
| `bbcast.db` 的 `pushes` 表 | 安装记录（按设备保存，删设备时一起删除；媒体文件/APK 本体仍在文件目录里） |
| `ca.crt`/`ca.key`/`server.crt`/`server.key` | TLS 自签 CA + 服务器证书 |
| `artifacts/` | 制品实体文件（按 sha256 命名） |
| `media/` + `media/index.json` | 媒体库实体文件 + 索引 |

> **取 CA 给客户端固定公钥**：`data/ca.crt` 即服务器 CA。Android 打包时把 `base64 -w0 data/ca.crt` 作为 `SERVER_PUBKEY`（CA）注入、`SERVER_DOMAIN` 注入域名即可。

---

## 10. 安全模型

- **传输**：TLS ≥ 1.2 + 自签 CA；客户端固定 CA（首次启动打印指纹），防中间人。
- **用户认证**：密码 PBKDF2-HMAC-SHA256（12 万次迭代 + 16 字节随机盐 + 32 字节派生）；会话 Token 为 32 字节随机（hex），24h 过期，**保存在内存**。
- **设备认证**：设备本地生成 Ed25519 密钥对，**私钥永不出设备**，服务端只登记公钥；连录用「挑战-验签」，下载制品/上传媒体用「对内容/ID 签名」。
- **入网门槛**：可选一次性入网码（8 字符、sha256 存储、10 分钟、单用、owner 签发）；直接入网则「同一公钥视为同一设备」。
- **多租户隔离**：`/api/*` 的租户作用域取自会话，访问他人设备/制品 → 403。
- **审计**：登录、入网、上下线、设备增删改等写入 `audit.jsonl`。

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
  - `rtc`：WebRTC 协商（`RTCPeerConnection` + STUN），失败自动回退 WS。
  - `touch`：**触控穿透**——事件绑在 `stage` 容器，坐标按「当前可见媒体元素 + `object-fit:contain` 内容区」归一化映射（看屏用 `<img>`、实时画面用 `<canvas>`/`<video>` 都适用）。
  - `keys` / `input` / `audio` / `volume` / `map`（Leaflet OSM/高德/百度）/ `push`（分片上传 APK）/ `diag`（权限闸门、状态应用、诊断日志）。
- **画面链路选择**：`实时画面` = 设备持续截屏 + 硬件 H.264 → WS 中继 → 浏览器 WebCodecs（优先尝试 RTC P2P，失败/占用自动回退 WS）；`看屏模式` = 无障碍截屏 JPEG → `<img>`，两者互斥。

---

## 12. Android 客户端（android-client）

设备端是**纯客户端 Agent**（不再内嵌服务端），保留全部本机能力，只把「内嵌 HTTP」换成「主动出站连服务端的 WebSocket」。主要模块（`app/src/main/java/com/bbcast/tv/`）：

| 模块 | 职责 |
|---|---|
| `App` | Application 初始化（Diag/Auth/Pushes/Remote） |
| `MainActivity` / `SettingsActivity` / `CheckActivity` / `GuideActivity` / `EnrollActivity` | 主界面 / 设置 / 自检 / 首次引导 / 入网 |
| `AgentService` | **前台服务**：持有到服务端的出站 WS；指数退避重连（1s→30s）、15s 心跳、网络回调重连、自动入网/连续失败重入网；驱动 `StatePublisher`/`Pushes` 回报；**保活**（见下） |
| `AgentClient` | OkHttp WebSocket + **TLS（固定注入 CA + 系统 CA 复合信任）** + Ed25519 挑战握手 + 帧编解码；`sendState/sendResult/sendHeartbeat/sendScreenFrame(JPEG)/sendScreenFrameVideo(H264)/sendScreenConfig/sendRtc/sendPushStatus` |
| `CommandRouter` | 把 `cmd.op` 映射到各能力模块（见第 8.4 节清单） |
| `BbAccessibilityService` | 无障碍手势（点/长按/滑/滚）、`setFocusedText`、`takeScreenshot`(API30+)、确认弹窗、悬浮标/光标、ADB 自恢复无障碍 |
| `Keys` / `Ircc` / `Mouse` / `Remote`/`RemotePane` | 按键分发（含索尼 IRCC 通道）/鼠标/遥控方式选择 |
| `ScreenCaptureService` | **实时画面**：MediaProjection + MediaCodec 硬件 H.264 编码前台服务（按需采集、帧率热配、关键帧请求） |
| `ScreenStreamer` / `WebRtcClient` | 画面状态控制；WebRTC（P2P，`ScreenCapturerAndroid`）信令——因 MediaProjection 常被采集服务占用，默认走 WS 中继 |
| `ScreenShotMode` | **看屏模式**：Android 11+ 无障碍 `takeScreenshot` 轮询出 JPEG（约 1fps） |
| `AudioCapture` | 采集设备声音（麦克风 / 内置声音 AudioPlaybackCapture），~23ms 分块 |
| `CameraStream` | 相机预览/拍照/录像（Camera1 兼容，全版本可用） |
| `LocationCapture` | 周期采集定位上报 |
| `DeviceOps` | 短信/通话/通讯录/文件/相册/应用等设备操作 |
| `Pushes` / `ArtifactPuller` / `MediaUploader` | APK 下载(校验 sha256)/安装(可静默)/状态回报；媒体签名直传服务端 |
| `StatePublisher` / `TvState` / `DevStatus` / `Checks` | 状态监视与上报 / 设备状态采集 / 自检 |
| `Update` | 应用自更新（`UPDATE_URL` 指向 latest.json / Releases） |
| `Tls` / `Auth` / `Perms` / `Privacy` / `Net` / `Diag` / `Lang` / `Ui` | TLS 复合信任 / 设备授权 / 权限 / 隐私 / 网络工具 / 诊断 / 文案 / UI |
| `Notify` / `KeepAlive` / `BootReceiver` | 通知兼容封装 / 跨版本保活 / 开机自启广播 |

**实时画面链路**：`MediaProjection → VirtualDisplay → MediaCodec(硬编 H.264) → ScreenStreamer.emit → AgentClient（二进制帧）→ 服务端 FanoutBinaryFrame → 浏览器 WebCodecs`。

**保活策略（面向 Android 6 ~ 17）**：
- 前台服务 + 常驻通知；`START_STICKY` + `onTaskRemoved` 自拉起；
- 指数退避重连 + 心跳 + 网络恢复（`registerDefaultNetworkCallback`，低版本回退 `registerNetworkCallback`）重连；
- 开机/覆盖安装自启（`BootReceiver`，低版本 `startService` 回退）；
- **电池优化白名单引导**（`REQUEST_IGNORE_BATTERY_OPTIMIZATIONS`）+ `setAndAllowWhileIdle` **周期看门狗 Alarm**（默认 15 分钟，被杀后拉回）；
- 版本兼容：通知渠道/Builder（API26+）、前台服务类型（按版本）等均做版本判断，避免低版本崩溃。

**系统兼容**：`minSdk = 23`（Android 6）、`targetSdk = 35`、`compileSdk = 36`；`NotificationChannel`/`adaptive-icon`(改为 layer-list)/`registerDefaultNetworkCallback` 等新 API 均已做版本兜底。看屏模式依赖无障碍截屏，**需 Android 11(API30)+**；更低版本用「实时画面」。

**构建（依赖 & 注入）**：Gradle Kotlin DSL，AGP 9.5.1 / Kotlin 2.4.21，NDK 28.2 + CMake（拼音引擎），依赖 okhttp、webrtc-sdk、dadb、zxing、bouncycastle；按 ABI 分包 `armeabi-v7a/arm64-v8a/x86/x86_64` + `universal`。设备连接的服务端地址与 CA 公钥通过 Gradle 属性在打包时注入 `BuildConfig`：
```sh
./gradlew assembleDebug \
  -Pbbcast.serverDomain="https://<隧道或服务端地址>" \
  -Pbbcast.serverPubKey="<base64(data/ca.crt)>"
# 或：SERVER_DOMAIN=... SERVER_PUBKEY=... ./build-apk.sh
```
`BuildConfig.UPDATE_URL` 为自更新地址（默认项目官网同源直链，失败回退 GitHub Releases）。

---

## 13. 打包与发布

### 13.1 服务端 + 发布（`.github/workflows/release.yml`）
打 tag（`v*`）或手动 `workflow_dispatch`（指定版本号）触发，一次产出并把**每个文件**作为资产发布到 **GitHub Releases**：
1. **`binaries`**：交叉编译 x86(`amd64`/`386`) + arm(`arm64`/`arm`) × linux/darwin/windows 共 8 个二进制，各附 `.sha256`。
2. **`docker`**：`buildx`+`qemu` 构建 `linux/amd64`、`linux/arm64`，`docker save | gzip` 成 `bbcast-server-<ver>-linux-<arch>.docker.tar.gz`（+ `.sha256`）。
3. **`android`**：`assembleDebug` 出 arm/x86/universal APK（域名/公钥由 Secrets 注入）。
4. **`release`**：`softprops/action-gh-release` 汇总发布。

导入镜像：`docker load < bbcast-server-v1.0.0-linux-amd64.docker.tar.gz`。

### 13.2 APK 构建（`.github/workflows/build-apk.yml`）
- **触发**：push 到若干 `feat/*`、`perf/*` 分支（含 `feat/media-enhance` 等），或 `workflow_dispatch`（可用 `server_domain` / `server_pubkey` 输入覆盖默认）。
- **注入**：把 `SERVER_DOMAIN`（隧道/服务端地址）与 `SERVER_PUBKEY`（`base64(data/ca.crt)`）作为 `-Pbbcast.serverDomain` / `-Pbbcast.serverPubKey` 传入 `assembleDebug`，构建后把 `app/build/outputs/apk/**/*.apk` 收进 `out/` 并上传 artifact `android-apk`。
- 产物按 ABI：`app-armeabi-v7a/arm64-v8a/x86/x86_64-debug.apk` + `app-universal-debug.apk`。

### 13.3 其它
- Docker 镜像见第 4.2 节；托管外壳见第 4.3 节。

---

## 14. 常见问题与排障

- **打不开 / 证书错误**：默认自签证书。信任 `data/ca.crt`，或用反代换可信证书；Android 端靠注入 `SERVER_PUBKEY`（CA）固定。
- **登录后掉线**：会话在内存，服务重启即失效，重新登录即可。
- **实时画面黑屏/无画面**：需在设备端「开启屏幕共享」授权一次；浏览器需支持 WebCodecs(H.264)（最新 Chrome/Edge）。`看屏模式`黑屏多为设备侧无障碍截屏受限（`FLAG_SECURE`/模拟器），且需 Android 11+ 无障碍已开。
- **触控/按键不可用**：设备未开启无障碍服务（看屏模式下同样依赖无障碍做手势）。页面会提示「设备未开启无障碍」。
- **设备一直离线**：`/agent` 没连上——域名/端口不通、TLS CA 不匹配、或未完成入网拿到 deviceId。看服务端 `device.online` 审计与设备日志。
- **入网码 403**：只有 `owner` 能生成入网码。
- **推送 APK 失败/卡「排队中」**：设备离线或 10 分钟内无响应会标记失败；确认设备在线后「重新推送」。大 APK 走分片上传（`/chunk`）。
- **文件写入设备失败**：Android 11+ 写共享目录需在设备授予「所有文件访问权限」（`/api/files/permission` 引导）。
- **端口被占用**：改 `-addr` 端口。

---

## 15. 当前局限与后续路线

- **存储**：JSON 文件（单机、非高并发）——规模化可换 SQLite/Postgres；`locations` 为内存态。
- **会话**：内存保存，重启失效——可持久化。
- **APK 元数据/验签**：`apkmeta` 暂为占位（不解析包名/版本、服务端不校验 APK 签名证书），安装把关依赖设备端确认。
- **命令级签名**：命令级 Ed25519 签名、每租户独立签名密钥（`serverkeys.json` 已预留）尚未启用，当前信任依赖 TLS + CA 固定。
- **实时画面**：WebRTC 因 MediaProjection 被采集服务占用通常回退 WS 中继；可进一步拆分采集管线实现纯 P2P。
- **保活**：跨版本机制已实现，但不同 ROM（厂商后台管控）存活率仍需真机验证。
- 未见失败重试/离线消息队列、多租户管理后台等。

---

## 16. License

源码文件头标注 **`SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0`**（个人/非商业使用；商业使用请联系作者授权）。使用前请遵守该许可证条款。
