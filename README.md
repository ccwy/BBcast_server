# BBcast_server

**BB Cast 的中心化服务端**（Go 实现）。它把原本「电视 App 内嵌 HTTP 服务、浏览器直连电视」的局域网工具，改造成「**一个中心服务端 + 多台电视以纯客户端 Agent 主动出站接入 + 浏览器/手机登录服务端远程控制**」的集中式架构。

一句话：**你在浏览器里登录这个服务端，就能远程控制已入网的电视（遥控、打字、截屏、推送安装 APK），服务端负责多租户、设备管理、鉴权、命令中继与制品分发。**

---

## 目录
1. [它解决什么问题 / 作用](#1-它解决什么问题--作用)
2. [整体架构](#2-整体架构)
3. [核心功能](#3-核心功能)
4. [目录结构](#4-目录结构)
5. [快速开始](#5-快速开始)
6. [配置项](#6-配置项)
7. [完整使用流程](#7-完整使用流程)
8. [HTTP / WebSocket API 参考](#8-http--websocket-api-参考)
9. [设备 Agent 接入协议（/agent）](#9-设备-agent-接入协议agent)
10. [数据存储](#10-数据存储)
11. [安全模型](#11-安全模型)
12. [打包与发布（Docker + GitHub Releases）](#12-打包与发布docker--github-releases)
13. [常见问题与排障](#13-常见问题与排障)
14. [当前局限与后续路线](#14-当前局限与后续路线)

---

## 1. 它解决什么问题 / 作用

原来的 BB Cast 是一个「电视上开个局域网网页，手机/电脑浏览器打开就能控制电视」的工具——服务端和浏览器都在同一个局域网里，没有账号、跨网络用不了、也无法集中管理多台电视。

**BBcast_server 是它的中心化版本**，把「服务端」独立出来集中部署（一台带公网的服务器 / Docker 容器），带来这些能力：

- **跨网络远程控制**：电视主动出站连接服务端（能穿透家庭路由器的 NAT），你在任何地方登录服务端就能控制家里/门店的电视。
- **多租户**：一个服务端可服务多个「租户」，各自的用户、设备、数据互相隔离。
- **统一鉴权**：用户用账号密码登录（Bearer Token），设备用 Ed25519 密钥入网，服务端与电视之间 TLS + 证书固定。
- **集中分发**：APK 等制品上传到服务端仓库，再由电视 Agent 拉取安装；服务端本身也便于统一升级。
- **浏览器即控制端**：`webassets/` 里是现成的前端（登录页 + 遥控 / 输入 / 推送 / 截屏页面），开箱即用，无需另装控制端 App。

> 电视端（Android）是一个**纯原生 Agent**：保留无障碍、输入法、本机 ADB、安装、截屏等设备能力，只把「内嵌服务端」换成「主动出站连接本服务端的 WebSocket 客户端」。控制端就是浏览器。

---

## 2. 整体架构

```
   浏览器 / 手机（控制器）            中心服务端 (本仓库, Go)                 电视 App（原生 Agent）
  ┌──────────────────┐   HTTPS/WSS   ┌──────────────────────────┐   WSS(设备主动出站)  ┌────────────────────┐
  │ webassets 前端    │ ───────────▶  │  · 登录 / 会话 / 多租户    │ ◀────────────────── │ AgentService        │
  │ 登录 → 遥控/输入  │  /api/*  /ws  │  · 设备注册 / 入网码       │   /agent  WS         │ AgentClient(WS)     │
  │ /推送/截屏        │ ◀───────────  │  · 命令中继 / 状态缓存     │   /dl/{id} 拉制品    │ CommandRouter       │
  └──────────────────┘               │  · 制品仓库 (sha256)      │ ──────────────────▶ │ StatePublisher      │
                                     │  · 自签 CA / TLS          │                     │ ArtifactPuller      │
                                     │  存储：JSON 文件 + sync    │                     │ 设备能力模块(保留)   │
                                     └──────────────────────────┘                     └────────────────────┘
```

**三条数据流：**
- 浏览器 → 服务端：`/api/*`（JSON，Bearer Token 鉴权）与 `/ws`（实时状态推送 / 鼠标帧）。
- 服务端 → 电视：把 `/api/*` 请求转成 `cmd` 帧经设备 WebSocket 下发，再等设备回 `res`。
- 电视 → 服务端：心跳 `hb`、状态 `state`、命令结果 `res`；需要装 APK 时按 `artifact` 帧主动到 `/dl/{id}` 拉取。

---

## 3. 核心功能

| 功能 | 说明 |
|---|---|
| 用户登录 | 账号密码（PBKDF2-HMAC-SHA256）登录，签发 Bearer Token（会话 24h）。 |
| 多租户 | 所有数据/接口按租户隔离；跨租户访问返回 403。 |
| 设备入网 | 管理员用一次性入网码 + 设备 Ed25519 公钥登记设备；设备私钥永不离开电视。 |
| 设备在线/心跳 | 设备 `/agent` WebSocket：挑战-验签握手 + 每 15s 心跳，30s 无心跳判离线。 |
| 遥控 | 方向键 / OK / 返回 / 主页 / 音量 / 静音 / 待机等（`/api/key`，白名单按键）。 |
| 远程输入 | `/api/text`、`/api/text/clear`，把文字注入电视输入框。 |
| 截屏 | `/api/screenshot` 返回实时 JPEG。 |
| 诊断导出 | `/api/diag` 下载电视端诊断 JSON 附件。 |
| 推送安装 APK | 上传 APK → 电视弹「接收」确认 → 服务端存制品 → 电视拉取校验(sha256) → 安装。 |
| 制品仓库 | 内容寻址（sha256）存储；设备凭 Ed25519 签名下载（`/dl/{id}`）。 |
| 自签 CA | 首次启动生成 CA + 服务器证书，打印 CA 指纹供客户端固定。 |
| 托管前端 | 直接服务 `webassets/` 里的登录页与遥控页面。 |

---

## 4. 目录结构

```
BBcast_server/
├── cmd/bbcast-server/main.go          # 入口：解析 flag、初始化存储/CA/管理员、起 HTTP/HTTPS
├── internal/
│   ├── config/                        # 命令行 flag
│   ├── pki/                           # 自签 CA + 服务器证书（ca.crt/server.crt…）
│   ├── auth/                          # PBKDF2 密码、会话 Token、入网码
│   ├── store/                         # JSON 文件持久化 + 数据模型
│   ├── hub/                           # 设备连接注册表 + 浏览器 hub + 请求/响应关联
│   ├── agent/                         # 设备 WebSocket 会话（握手/心跳/中继）
│   ├── artifact/                      # 内容寻址制品仓库（sha256）
│   ├── apkmeta/                       # 读 APK 元数据（Phase1 占位）
│   ├── httpserver/                     # 路由 + 各 /api 处理器
│   └── webui/                         # 托管 webassets 静态文件
├── webassets/                         # 浏览器控制端静态页（index/login/app.js/i18n…）
├── Dockerfile                         # 多阶段、纯静态、非 root、支持 amd64/arm64
├── .dockerignore / .gitignore
├── .github/workflows/release.yml      # 打 tag 自动编译 + 打 Docker + 发布到 Releases
└── README.md
```

---

## 5. 快速开始

### 5.1 从源码编译运行
需要 Go 1.22+。

```sh
# 拉依赖（国内可用镜像）
export GOPROXY=https://goproxy.cn,direct

# 编译
go build -o bbcast-server ./cmd/bbcast-server

# 运行（首次启动务必看控制台输出）
./bbcast-server \
  -data ./data \
  -addr 0.0.0.0:8443 \
  -admin-user admin \
  -admin-pass '改成你的强密码'
```

启动后：
- 控制台会打印 **`CA SHA-256 指纹: XX:XX:...`**（客户端固定 CA 用，务必记录/核对）。
- 若 `-admin-pass` 留空且库中无账号，首次访问会自动跳转 **`/setup` 首次使用向导**设置管理员账号密码。
- 浏览器打开 `https://<ip>:8443/`（自签证书需先信任 CA）→ 进入登录页。**网页控制台与设备 Agent 复用同一个 `-addr` 端口。**

### 5.2 用 Docker 运行

```sh
# 构建（本机架构）
docker build -t bbcast-server .

# 运行（把 /data 挂卷持久化 CA/数据/制品）
docker run -d --name bbcast \
  -p 8443:8443 \
  -v bbcast-data:/data \
  -e TZ=Asia/Shanghai \
  bbcast-server \
  -data /data -webassets /app/webassets \
  -addr 0.0.0.0:8443 \
  -admin-user admin -admin-pass '改成你的强密码'
```

多架构构建：
```sh
docker buildx build --platform linux/amd64,linux/arm64 -t your/bbcast-server:latest --push .
```

容器只用**单个端口 `:8443`**（TLS）同时提供网页控制台与设备 Agent。若要放在反向代理/沙箱预览后面用明文回源，改为 `-addr 0.0.0.0:<port> -tls=false`。

> 部署建议：生产用可信证书或反代终止 TLS；`-data` 一定用持久卷；管理员密码用强口令。

---

## 6. 配置项

命令行 flag（`config.Parse()`）：

| flag | 默认值 | 说明 |
|---|---|---|
| `-data` | `./data` | 数据目录：CA/证书、JSON 存储、制品都在这里 |
| `-addr` | `:8443` | **统一监听地址**：网页控制台与设备 Agent 复用同一端口。默认 `:8443` 为**双栈**（同时监听 IPv4/IPv6）；仅 IPv4 用 `0.0.0.0:8443`，仅 IPv6 用 `[::]:8443` |
| `-tls` | `true` | 在 `-addr` 端口启用 TLS（自签 CA）；`false` 为明文，适合反代/沙箱预览 |
| `-admin-user` | `admin` | 首次启动创建的管理员用户名 |
| `-admin-pass` | 空 | 管理员密码；空则首次随机生成并打印一次 |
| `-webassets` | `webassets` | 前端静态资源目录 |

> 说明：若数据目录里已有用户，则不再用 `-admin-user/-admin-pass` 覆盖，直接用库里的账号。
>
> **IPv6**：默认 `-addr :8443` 为双栈监听（IPv4 / IPv6 同时可用）；服务器证书会把本机网卡的所有 IPv4/IPv6 地址（含全局 IPv6）写入 SAN，客户端可用 `https://[2001:db8::1]:8443` 这类字面量直连。强制单栈：仅 IPv4 `-addr 0.0.0.0:8443`，仅 IPv6 `-addr [::]:8443`。浏览器与设备端均按 URL 规范处理 IPv6。

---

## 7. 完整使用流程

1. **登录控制台**：浏览器打开服务端地址 → `/login` → 输入账号密码 → 拿到 Token（前端存 localStorage，后续请求带 `X-BB-Token`）。
2. **生成入网码**（owner 角色）：在控制台点击「添加设备/生成入网码」，或调用：
   ```sh
   curl -s -XPOST https://<host>:8443/api/enroll-codes -H "X-BB-Token: <token>" -d '{}'
   # → {"code":"AB3K7M9Q","expiresAt":"..."}   一次性、10 分钟有效
   ```
3. **电视端入网**：在电视 App 的「接入电视」页输入服务端地址与入网码 → 设备本地生成 Ed25519 密钥 → 调用 `POST /api/enroll` 得到 `deviceId` 并保存 → 自动启动 Agent 连接服务端。
4. **选择并控制设备**：`GET /api/devices` 列出本租户设备；`POST /api/select-device {id}` 选中；随后 `/api/key`、`/api/text`、`/api/screenshot`、`/api/diag` 等即对该设备生效；`/ws` 会实时推送该设备状态到网页。
5. **推送安装 APK**：
   - `POST /api/push {files:[{name,size}]}` → 电视弹「接收推送」确认 → 返回 `{ids}`。
   - `POST /api/push/{id}`（body 为 APK 二进制）→ 服务端存制品（sha256）→ 给电视下发 `artifact` 帧。
   - 电视到 `/dl/{id}` 拉取（带设备签名）、校验 sha256、弹安装确认、安装完成。
   - `POST /api/push/{id}/install|open|cancel`、`POST /api/pushes/clear` 做后续操作。

> 若会话没显式 `select-device`，服务端会自动挑「本租户内第一台在线设备」，否则第一台设备。

---

## 8. HTTP / WebSocket API 参考

鉴权：除公开接口外，均需 `X-BB-Token: <token>`（或 `?t=<token>`）。响应统一 JSON，错误形如 `{"reason":"..."}`。

### 公开接口（无需登录）
| 方法 路径 | 说明 |
|---|---|
| `GET /` | 控制台首页（index.html） |
| `GET /login` | 登录页 |
| `GET /web/{file}` | 前端静态文件（白名单校验） |
| `POST /api/login` | body `{username,password}` → `{token,tenantId,role}` |
| `POST /api/enroll` | 设备入网：body `{code,pubKey,name,model,sdk}` → `{deviceId}`（pubKey 为 ed25519 裸公钥 base64，32 字节） |
| `GET /agent` | 设备 Agent 的 WebSocket（见第 9 节） |
| `GET /dl/{artifactId}` | 制品下载，需头 `X-BB-Device` + `X-BB-Sig`（对 artifactId 的 ed25519 签名） |

### 需要登录（Bearer）
| 方法 路径 | 说明 / 返回 |
|---|---|
| `GET /api/me` | `{username,tenantId,role}` |
| `GET /api/whoami` | `{name}` |
| `POST /api/logout` | 注销当前 Token |
| `GET /api/devices` | `{devices:[{id,name,model,online,lastSeen}]}`（本租户） |
| `POST /api/select-device` | body `{id}`，设定当前会话要控制的设备 |
| `GET /api/state` | 当前设备缓存状态（离线返回 `{offline:true}`） |
| `POST /api/key?key=UP` | 遥控按键（白名单：UP/DOWN/LEFT/RIGHT/OK/BACK/HOME/MENU/POWER/VOL_UP/VOL_DOWN/MUTE/SETTINGS/DEL/ENTER）→ `{ok,result}` |
| `POST /api/text?composing=0\|1` | body 为纯文本，注入电视输入框 → `{ok,result}` |
| `POST /api/text/clear` | 清空电视输入框 |
| `POST /api/remote/retry` | 增强模式重连电视 |
| `POST /api/remote/standard` | 切回标准遥控模式 |
| `GET /api/screenshot` | 返回 `image/jpeg` 截屏 |
| `GET /api/diag` | 下载 `bbcast-diag.json` 诊断附件 |
| `POST /api/push` | body `{files:[{name,size}]}` → 电视确认接收 → `{ids:[...]}` |
| `POST /api/push/{id}` | body=APK 字节，存制品并通知设备 |
| `POST /api/push/{id}/install` | 触发安装（中继 `push_install`） |
| `POST /api/push/{id}/open` | 打开已安装应用（中继 `push_open`） |
| `POST /api/push/{id}/cancel` | 取消推送 |
| `POST /api/pushes/clear` | 清空推送记录（中继 `pushes_clear`） |
| `POST /api/enroll-codes` | **owner 专属**，生成一次性入网码 → `{code,expiresAt}` |
| `WS /ws` | 浏览器实时通道：服务端推送 `{type:"state",...}`；浏览器发 `{type:"mouse",op,...}` 鼠标帧 |

> `/api/pair`、`/api/pair/request` 在中心化模式下返回 **403**（改用 `/api/login`）。

---

## 9. 设备 Agent 接入协议（/agent）

设备主动拨号到 `wss://<host>:8443/agent`。**双向认证**：

1. **服务端 → 设备** 先发挑战：
   ```json
   {"t":"challenge","nonce":"<base64 32字节>"}
   ```
2. **设备 → 服务端** 回 hello（对 nonce 的 ed25519 签名）：
   ```json
   {"t":"hello","deviceId":"<id>","sig":"<base64(ed25519(nonce))>","nonce":"<base64 客户端随机>"}
   ```
   服务端用该设备登记的公钥验签；通过则回 `{"t":"welcome"}`，设备进入在线状态。
3. **运行期帧**：
   | 方向 | 帧 | 说明 |
   |---|---|---|
   | 设备→服务端 | `{"t":"hb","ts":...}` | 心跳（每 15s）；30s 无心跳判离线 |
   | 设备→服务端 | `{"t":"state","data":{...TvState}}` | 状态上报（服务器缓存并广播给浏览器） |
   | 设备→服务端 | `{"t":"res","reqId":"...","ok":true,"data":{...}}` | 命令结果 |
   | 服务端→设备 | `{"t":"ping","ts":...}` | 服务端心跳 |
   | 服务端→设备 | `{"t":"cmd","reqId":"...","op":"<op>","args":{...}}` | 下发命令 |
   | 服务端→设备 | `{"t":"artifact","artifactId":"...","url":"/dl/<id>","sha256":"...","size":...,"name":"x.apk"}` | 通知有新制品可拉 |

   命令 `op` 取值：`key / text / text_clear / remote_retry / remote_standard / screenshot`（回 `{jpegBase64}`）/ `diag`（回 `{json}`）/ `show_prompt`（回 `{allowed}`）/ `push_install / push_open / push_cancel / pushes_clear`。

> 握手读超时 15s；单帧读上限 16MB（APK 走 `/dl` 下载而非 WS）。

---

## 10. 数据存储

全部持久化在 `-data` 目录，用 JSON 文件（`sync.RWMutex` 保护，写时先写 `.tmp` 再 rename 保证原子性），**无需数据库**：

| 文件 | 内容 |
|---|---|
| `users.json` | 用户（id / tenantId / username / pwdHash / salt / role） |
| `devices.json` | 设备（id / tenantId / name / model / sdk / pubKey / online / lastSeen / revoked） |
| `enrollcodes.json` | 入网码（codeHash / tenantId / expiresAt / used） |
| `artifacts.json` | 制品（id / tenantId / sha256 / size / name / pkg / verName） |
| `pushes.json` | 推送记录（status：PENDING/CONFIRMING/QUEUED/UPLOADED/INSTALLED/FAILED/CANCELED） |
| `serverkeys.json` | 预留（后续命令签名密钥） |
| `audit.jsonl` | 审计日志（登录、入网、上线/下线等） |
| `ca.crt` / `ca.key` / `server.crt` / `server.key` | TLS（自签 CA + 服务器证书） |
| `artifacts/` | 制品实体文件（按 sha256 命名） |

> **拿 CA 给客户端固定公钥**：`data/ca.crt` 即服务器 CA 证书。Android 端打包时把 `base64 -w0 data/ca.crt` 作为机密 `SERVER_PUBKEY` 注入即可（配合 `SERVER_DOMAIN` 注入域名）。

---

## 11. 安全模型

- **传输**：TLS ≥ 1.2 + 自签 CA；客户端固定 CA 指纹（首次启动日志打印），防中间人。
- **用户认证**：密码 PBKDF2-HMAC-SHA256（12 万次迭代 + 16 字节随机盐）；会话 Token 为 32 字节随机数，24h 过期。
- **设备认证**：设备在**本地**生成 Ed25519 密钥对，**私钥永不出设备**，服务端只登记公钥；连录用「挑战-验签」，下载制品用「对 artifactId 签名」。
- **入网门槛**：一次性入网码（8 字符、sha256 存储、10 分钟、单用、owner 才能签发），防止陌生设备注册。
- **多租户隔离**：所有 `/api/*` 的租户作用域取自会话，**不信任请求里的 tenantId**；访问他人设备 → 403。
- **审计**：登录、入网、设备上下线等写入 `audit.jsonl`。

> ⚠️ 注意：会话保存在**内存**，进程重启后所有 Token 失效（需重新登录）。这是当前实现的简化，后续可持久化到存储。

---

## 12. 打包与发布（Docker + GitHub Releases）

### Docker 镜像
`Dockerfile` 为多阶段构建：`golang:1.22` 静态编译 → `alpine:3.20` 运行，**非 root**（用户 `bbcast`），`/data` 挂卷持久化，`EXPOSE 8443 8080`。

### 自动发布到 GitHub Releases
打 tag 即触发 `.github/workflows/release.yml`：

```sh
git tag v1.0.0
git push origin v1.0.0
```

工作流做三件事，并把**每一个文件**都作为资产发布到 **GitHub Releases**：

1. **`binaries`**：交叉编译 x86（`amd64`/`386`）+ arm（`arm64`/`arm`）× linux/darwin/windows 共 **8 个二进制**，各附 `.sha256`。
2. **`docker`**：用 `buildx` + `qemu` 构建 `linux/amd64`、`linux/arm64` 镜像，`docker save | gzip` 成 `bbcast-server-<ver>-linux-<arch>.docker.tar.gz`（+ `.sha256`）。
3. **`release`**：汇总全部产物，用 `softprops/action-gh-release` 发布（`files: release/*`）。

Release 资产示例：
```
bbcast-server-linux-amd64        bbcast-server-linux-amd64.sha256
bbcast-server-linux-386          bbcast-server-linux-arm64
bbcast-server-darwin-amd64       bbcast-server-windows-amd64.exe   …（共 8 个二进制）
bbcast-server-v1.0.0-linux-amd64.docker.tar.gz
bbcast-server-v1.0.0-linux-arm64.docker.tar.gz   （+ 各自 .sha256）
```
导入 Docker 镜像：`docker load < bbcast-server-v1.0.0-linux-amd64.docker.tar.gz`。

也可在 Actions 页 `workflow_dispatch` 手动指定版本号触发。

---

## 13. 常见问题与排障

- **打不开 / 报证书错误**：服务端默认自签证书。要么先信任 `data/ca.crt`，要么用反代换成可信证书；Android 端则通过注入 `SERVER_PUBKEY`（CA）固定。
- **登录又掉线**：会话在内存，服务重启即失效，重新登录即可。
- **生成入网码 403**：入网码只有 `owner` 角色能生成。
- **设备入网失败**：检查入网码是否过期/已用；`pubKey` 必须是 32 字节 Ed25519 裸公钥的 base64。
- **设备一直离线**：设备 `/agent` 没连上（域名/端口不通、TLS CA 不匹配、或设备未完成入网拿到 deviceId）。看服务端日志的 `device.online` 审计。
- **推 APK 403「设备已拒绝或超时」**：电视端 65 秒内没人点「接收」，或被拒。重试并让电视上有人确认。
- **端口被占用**：改 `-http`/`-https`。`-http` 和 `-https` 不能同时为空。
- **控制台拿不到管理员密码**：`-admin-pass` 留空时密码只在首次启动打印一次；已丢失就删 `users.json` 重新初始化（注意会清空用户）。

---

## 14. 当前局限与后续路线

**Phase 1 已实现**：登录/多租户、设备入网、WS 中继、遥控/输入/截屏/诊断、APK 推送（sha256 校验 + 电视端确认）、自签 CA、Docker、CI 发版。

**已知局限（Phase 2+）**：
- 存储为 JSON 文件（单机、非高并发）——规模化可换 SQLite/Postgres。
- 会话在内存，重启失效——可持久化。
- APK 元数据解析（`apkmeta`）暂为占位：服务端不解析包名/版本，也**不在服务端校验 APK 签名**，依赖电视端安装确认把关。后续需在服务端做 APK 签名证书指纹校验。
- 命令级 Ed25519 签名、每租户独立签名密钥（`serverkeys.json` 已预留）尚未启用，当前信任依赖 TLS + CA 固定。
- 尚未做失败重试/离线消息队列、UI 美化、完整的多租户管理后台。
