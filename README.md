# BB Cast

浏览器远程控制 Android 设备（设备/盒子/手机）：一个中心服务端 + 设备端 Agent 主动出站接入，浏览器登录即可远程查看与控制多台设备。

## 支持版本

客户端最低 Android 6（API 23），targetSdk 35。

| Android | 功能差异 |
|---|---|
| 6–7 | 基础功能；无安装应用权限项；ADB 静默安装需 7+ |
| 8–9 | 安装应用权限；后台直拉安装确认 |
| 10–11 | 虚拟屏、内录、悬浮窗权限；后台定位单独项（始终允许进权限页选） |
| 12 | 无线调试、自身升级免确认 |
| 13 | 侧载受限设置解锁提示 |
| 14 | 全屏通知权限、采集强制整个屏幕 |
| 15 | 敏感通知读取（验证码原文需 ADB 授权） |

浏览器控制台（登录与各功能页）最低 iOS / iPadOS 14、macOS Safari 14（iOS 14.0–14.4 为 Safari 14.0，flex gap 间距、AAC 解码、录音波形解码均已做回退：录音播放自解码 peaks，不依赖 14.5+ 的 `blob.arrayBuffer()`/无前缀 AudioContext，解码失败走原生 `<audio>` 播放）。实时画面按浏览器能力分流解码，顺序为 WebCodecs → MSE → 原生 HLS：有 WebCodecs（需 HTTPS 安全上下文）走原通道；无 WebCodecs 时先 MSE fMP4 回退（浏览器内封装、延迟高于 WebCodecs），MSE 不可用再走服务端 HLS 封装（fMP4 分片内存中转、不转码，延迟约 3~5 秒，画面与 WS 音频不同步，音频仍走 WS）。Safari/iOS 低于 16.4 例外：即使有 MSE（iPad/macOS）也统一走 HLS。非安全上下文无 WebCodecs，按 MSE → HLS 顺序回退（如 iPad/macOS Safari 16.4+ 非安全上下文先 MSE，iPhone 无经典 MSE 则 HLS）：

| 浏览器 | 实时画面最低版本 |
|---|---|
| iPhone Safari | 14（14–16.3 走 HLS，16.4+ 安全上下文走 WebCodecs、非安全上下文走 HLS；iPhone 无经典 MSE，ManagedMediaSource 17.1+ 更高，MSE 降不了 iPhone） |
| iPadOS Safari | 14（14–16.3 走 HLS，16.4+ 安全上下文走 WebCodecs、非安全上下文先 MSE） |
| macOS Safari | 14（14–16.3 走 HLS，16.4+ 安全上下文走 WebCodecs、非安全上下文先 MSE） |
| Chrome / Edge | 80 MSE 回退（控制台 JS 语法下限，MSE 本身更早；需 H.264 MSE 支持），94+ 安全上下文走 WebCodecs |
| Firefox（桌面） | 74 MSE 回退（控制台 JS 语法下限；需 H.264 MSE 支持），130+ 安全上下文走 WebCodecs |
| Firefox Android | MSE 回退（无 WebCodecs，H.264 MSE 取决于设备 codec） |

iOS 上的其他浏览器均为 WebKit 内核，同样按 iOS 版本分流（低于 16.4 走 HLS）。HLS/MSE 延迟均高于 WebCodecs，仅在低版本/无 WebCodecs 时启用；高于门槛的浏览器全部功能可用，16.4 以下控制台各功能页照常可用，实时画面只能用 HLS（触控/三键/音频照常，音画延迟差约 3~5 秒）；低于 14 页面 JS 可能无法启动。

## 功能简介

- 实时画面 / 看屏 / 虚拟屏，穿透触控、遥控三键、远程输入、音量，帧率旁显示实时码率（RTC/WS 两通道）；设备状态显示客户端连接 IP（公网显示公网、局域网显示局域网，经反代/Docker 自动识别转发头）；WebRTC 路径按候选地址范围判定局域网/公网 P2P/TURN 中继，三方不同公网 IP 显示公网 P2P
- 声音回传：系统内录（Shell/屏幕共享）、麦克风、实时通话
- 定位与轨迹、相机拍照/录像、相册预览
- 短信、通话记录、通讯录、文件管理（上传/下载走服务端中转，分两段显示实时速度/进度/剩余时间；上传/下载均可取消，取消后清理临时文件；复制/移动/粘贴批量操作由设备端执行）、应用管理
- 推送安装 APK（本地多文件上传 / 服务端多任务下载到 data/software 后多选下发）、客户端远程升级
- 通知：向设备发送弹窗/通知栏消息，可单选/多选设备、不选择发送全部设备，离线设备存数据库待发、上线后推送（服务端重启不失效，删设备级联删除），读取设备通知栏（全内存不落盘）
- 证书管理：生成/上传/更换证书并下发换证，证书记录与状态
- 服务器地址管理：控制客户端地址输入框显隐、远程修改客户端连接地址
- 多租户、设备入网码、诊断日志（诊断页顶部显示服务器地址）
- 设备录音上传服务端确认落盘（大小+SHA-256 核对）后才清理本地文件，失败保留待传并自动重试、再次停止继续重试；客户端缓存启动/定期清理孤儿临时文件，无活动 5 分钟释放编码器/WebRTC/帧缓存等内存缓存
- 深色/浅色主题：网页控制台与客户端均可 🌞/🌛 三态切换（跟随设备 → 浅色 → 深色），默认跟随设备系统深浅色自动切换

服务端只做中转与基本信息存储：预览/上传/下载/短信等中转数据走内存，不落持久化目录。

### 安全要点

- **服务器地址只用 HTTPS**：客户端手动输入/服务端下发的地址只允许 `https://`（未写协议时自动补 `https://`，显式写 `http://` 或其他协议会被拒绝），且必须是可认证的域名（IP 直连过不了第一层 TLS 系统信任校验）。服务端启用 TLS 时，公网明文 HTTP 请求一律 308 跳转 HTTPS；私网/回环来源视为反向代理回源或局域网直连，放行明文。
- **登录限流**：用户名与来源 IP 双维度，任一维度 15 分钟内登录失败 8 次即锁定该维度 15 分钟（换 IP 爆破同一账号会被用户名维度锁住，单 IP 扫号会被 IP 维度锁住），到期自动解除，重启服务端也可解除。
- **入网（enroll）限流与上限**：同一来源 IP 10 分钟内最多 30 次入网尝试，超限锁定 10 分钟（已知设备复用、证书不符等合法重试不占名额）；单租户未吊销设备上限 500 台，超限须先删除不用的设备。
- **上传不设总大小上限**：浏览器文件上传、推送安装/客户端升级 APK、设备媒体/相册/文件上传均不限总大小；中转先走内存，超过内存阈值的大文件流式写临时文件（内存有界），设备下载完成后清理。单请求分片大小仍有限制（浏览器单片 64MB、设备单片 8MB、推送单片 8MB），分片超限明确报错，不静默截断。

## 部署

### Docker（推荐）

1. 准备证书：把配对的证书+私钥放进 `./data/certs/`（文件名/后缀任意，cer/crt/pem/key 等均可，按内容识别 PEM/DER）。缺失或不配对拒绝启动。控制台「证书」页可生成自签证书（名称与年限可自定义，CN 用输入名称且同名拒绝，IP SAN 固定 127.0.0.1，不写服务端域名）并更换：生成后不生效，点击更换才热加载并经 WSS 下发在线设备，离线已入网设备上线自动换证，未入网旧客户端需用新证书重新打包。证书记录列表显示状态（未使用/使用中/已使用），可打包下载证书+私钥、更换为该记录证书或删除记录。设备换证状态卡片可控制每台客户端「证书导入」显示/隐藏；打包未内置证书的客户端首次启动显示证书导入框本地导入证书文件（PEM/DER 按内容识别），导入后自动隐藏，服务端可再次开启。客户端应用层只用公钥验签、不看 CN/SAN；但浏览器/客户端直连服务端自签 TLS 且走系统信任时，127.0.0.1 SAN 只匹配回环地址，公网域名/IP 直连会主机名不匹配（反代公共证书不受影响）。
2. 加载镜像或源码构建：

```bash
docker load < bbcast-server-latest-linux-amd64.docker.tar.gz   # 或 arm64
# 或源码构建：docker build -t bbcast-server:latest .
```

3. 启动：

```bash
# 单文件启动（23676 与 TURN 端口都在 docker-compose.yml 发布，群晖 Container Manager 项目只选这一个文件）：
docker compose up -d
```

4. 反向代理把你的域名（HTTPS/WSS）转发到 `http://<服务器IP>:23676`。连接分两层校验：第一层 TLS 系统信任校验证书域名有效性（域名证书过期/无效即无法连接，IP 直连过不了校验，必须用可认证域名，含直连场景）；第二层应用层用内置/导入的服务端证书公钥验签。首次打开网页创建管理员账号。设备端安装客户端 APK 后打开即自动入网（安装包内置服务器地址与入网公钥，无需填写，见下「自用打包客户端」）。

IPv6 / host 网络用 `docker-compose.ipv6.yml`。

### 群晖 Synology DSM 7

Release 提供 `.spk` 套件包，DSM 7.0+ 可用：

1. 下载对应架构：x86-64 群晖用 `bbcast-server_dsm7_x86-64_<版本>.spk`，ARM 群晖用 `bbcast-server_dsm7_arm64_<版本>.spk`。
2. DSM **套件中心 → 手动安装**，选择 spk 文件。
3. 安装向导填写：证书目录（留空用套件 var/certs）、TURN 公网 IP/域名、日志等级、诊断日志条数、客户端 APK 下载地址、TURN 端口与 relay 范围等，默认值可直接下一步。
4. 安装完成后套件自动启动，访问 `https://<NAS-IP>:23676`，首次打开创建管理员账号。证书需提前把配对的 `server.crt` + `server.key` 放到向导填写的证书目录（或 var/certs）。
5. 数据保存在套件 var 目录，卸载时可选择保留或删除数据；升级时向导会带出上次配置。

IPv6 公网地址可直接填域名（AAAA 记录），TURN 支持 IPv6 中继；路由器/DSM 防火墙需放行 23676、TURN 端口（默认 49200 UDP+TCP）和 relay 端口范围（默认 49160–49199 UDP）。

### 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `TZ` | `Asia/Shanghai` | 时区 |
| `LOG_LEVEL` | `info` | 日志等级：`debug`/`info`/`warn`/`error` |
| `GODEBUG` | `madvdontneed=1`（镜像/compose/SPK 内置） | Go 闲置堆归还方式：默认 MADV_FREE 的页回收前仍计入 RSS、像常驻不回落，`madvdontneed=1` 让归还真正降 RSS；自设 GODEBUG 时保留这一项 |
| `GOMEMLIMIT` | 不设 | 可选 Go 软内存上限（如 `384MiB`）；制品/预览内存已有硬上限，设太低大文件中转会 GC 抖动，容器限内存时按限额约 80% 设 |
| `DIAG_LOG_LINES` | `200` | 诊断日志保留条数（服务端与客户端一致） |
| `TRUSTED_PROXIES` | 空 | 可信反向代理 IP/CIDR（逗号分隔）；留空自动信任回环/私网来源（如 Docker 网关）的 `X-Forwarded-For`/`X-Real-IP` 显示真实客户端连接 IP，填了只信任配置命中的来源，填 `none` 只用连接地址 |
| `CLIENT_APK_URL` | `https://cdn.gh-proxy.com/https://github.com/ccwy/BBcast_server/releases/latest` | 设备管理页「客户端下载」的默认下载地址，可留空在网页填。GitHub 加速地址（拼在 GitHub 链接前）：1 https://github.tbap.top/　2 https://cdn.gh-proxy.com/（默认）　3 https://gh-proxy.com/，用哪个自行替换前缀即可。 |
| `RTC_ENABLED` | `true` | WebRTC 全局开关；`false` 时信令/ICE/TURN 全不启用，实时画面走 WS 中继（改后重启生效，客户端经握手自动感知）；容器内不监听 TURN，compose 端口映射保留但无监听 |
| `TURN_ENABLED` | `true` | 是否启用内置 TURN 中转（WebRTC 跨网打洞；仅 `RTC_ENABLED=true` 时生效） |
| `TURN_PUBLIC_IP` | 空 | 服务器公网 IP 或 DDNS 域名；跨网打洞必填，不填只用 STUN |
| `TURN_PORT` | `49200` | TURN 端口（UDP+TCP 都要放行） |
| `TURN_MIN_PORT` / `TURN_MAX_PORT` | `49160` / `49199` | TURN relay 端口范围，需与 compose 端口映射一致 |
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
| `bbcast-server_dsm7_x86-64_X.Y.Z.spk` | 群晖 DSM7 套件包（x86-64），套件中心手动安装 |
| `bbcast-server_dsm7_arm64_X.Y.Z.spk` | 群晖 DSM7 套件包（ARM64），套件中心手动安装 |

使用：服务端导入镜像后按上文启动（单 `docker-compose.yml`，含 TURN 端口）；设备安装 APK 后打开即自动入网，授予需要的权限即可。客户端升级可在网页「设备管理」里推送新版 APK。

## 自用打包客户端（重要）

Release 里的客户端 APK 内置的是发布者的服务器地址与入网公钥，**自用必须用自己的域名和证书重新打包**，否则设备会连到别人的服务器。打包走 GitHub Actions 工作流（`.github/workflows/build.yml`），步骤：

1. Fork 本仓库到自己的 GitHub 账号。
2. 准备自己的服务端证书：把配对的 `server.crt` + `server.key` 放到服务端 `./data/certs/`（见上「部署」），并把 `server.crt`（公钥证书）放到一个工作流能下载到的 HTTPS 地址（例如自己的服务器静态目录、对象存储直链）。
3. 在 Fork 仓库 **Settings → Secrets and variables → Actions → Repository secrets**（点 New repository secret）添加两个密钥。注意不要加到同页的 Variables（变量，明文可见），也不要加到 Environment secrets（环境密钥，本工作流不读）：
   - `SERVER_DOMAIN`：你的服务器完整地址带端口号，如 `https://bbcast.example.com:8443`（反向代理对外地址，端口按你的代理配置填；443 是 https 默认端口可省略）。打包时注入客户端，设备打开后连这个地址。
   - `SERVER_PUBKEY`：上一步证书 `server.crt` 的下载地址，如 `https://example.com/server.crt`。打包时工作流下载它并内置为入网公钥，设备用它校验服务端身份。**必须是与服务端 `server.key` 配对的那张证书**，控制台换证后已入网设备自动换证，未入网的新装客户端需用新证书重新打包。
4. 触发打包：仓库 **Actions → build → Run workflow**，填版本号（如 `v1.0.0`），`server_domain` / `server_pubkey` 留空即用上面两个仓库 Secrets（也可以临时填覆盖）。或推送 `v*` tag 自动触发。
5. 打包完成在仓库 **Releases** 下载 `BBcast-vX.Y.Z-full.apk`（或 wsonly 精简版）与服务端镜像。设备安装 APK 打开即自动入网，无需填写任何地址。未内置服务端地址（SERVER_DOMAIN 为空）打包的客户端，打开后显示「服务器地址」标签与手动输入框，确认后临时隐藏并连接；控制台「服务器地址」页可控制该输入框显示/隐藏（服务端再次开启可重新显示）、修改客户端连接地址（下发后客户端保存重连），修改记录在该页列表。

注意：`SERVER_PUBKEY` 留空（且仓库 Secret 也为空）则打包不内置证书，客户端首次启动显示证书选择框，由用户本地导入服务端证书文件后才能验签入网；填了证书下载地址则须能公网访问（工作流在 GitHub 服务器上下载）。手动触发时输入留空会回退仓库 Secret，要打无证书包需 Secret 本身为空。

## 地图 Key 获取（定位管理）

定位管理默认用 OpenStreetMap（免 Key）。切换高德/百度需自备 Key，在定位页「设置」里填：

- **高德**：[高德开放平台控制台](https://console.amap.com/dev/key/app) → 应用管理 → 创建应用 → 添加 Key，服务平台选「Web端(JS API)」，域名白名单填你的控制台域名，把 Key 填入；2021-12-02 后申请的 Key 还必须把同一 Key 的「安全密钥」填入设置，否则地图加载不出来（旧 Key 可不填）。iOS/Safari 14 及以下自动使用 JSAPI 1.4.15，现代浏览器使用 2.0。
- **百度**：[百度地图开放平台控制台](https://lbsyun.baidu.com/apiconsole/key) → 应用管理 → 创建应用，应用类型选「浏览器端」，Referer 白名单填你的控制台域名，把 AK 填入。

## 项目来源与参考

- [bb-cast](https://github.com/imbbbbb/bb-cast)：本项目原始来源。原项目是设备 App 内嵌 HTTP 服务、浏览器在局域网内直连设备的远程控制工具；在此基础上改造为「中心服务端 + 设备 Agent 主动出站接入 + 浏览器登录控制」的集中式架构，设备端能力（无障碍、屏幕采集、相机、定位、安装等）沿用并扩展自原项目。
- [DD-Remote](https://github.com/ybblab/DD-Remote)：虚拟屏远程（独立虚拟屏幕运行应用、锁屏不亮屏、shell 引擎创建虚拟屏并注入输入）的实现思路参考。
- [scrcpy](https://github.com/Genymobile/scrcpy)：系统内录（AudioPolicy / REMOTE_SUBMIX / AudioPlaybackCapture 方案）与屏幕采集的音频实现思路参考。
- 实时画面传输使用 WebRTC，失败时回退 WebSocket；多浏览器同开同一设备共享一路采集，后打开的直接播放并可控制（服务端缓存最近关键帧+编码配置，新浏览器进入立即补发首帧，RTC 切 WS 时服务端周期重申 WS 路由+催帧、前端无帧持续催帧、静止画面设备重建编码器强制 IDR，首帧不丢），任一浏览器停止采集真停、全部同步停，切页/切设备不发停止靠每浏览器独立观看者租约自动续约、冻结/被清理无法续约到期只清本人不影响他人、全部到期才停采集（多人观看时服务端强制 WS 分发，回到单人恢复 RTC；全部浏览器离开实时画面采集结束、切回须手动重新开启）；相机预览/拍照/录像同租户共享同步（任一关预览全关，拍照中其他浏览器按钮禁用、录像中其他浏览器拍照/朝向禁用但任一端可停录像，完成/停止释放同步），服务端/设备录音状态同租户共享同步（任一端停止，另一端同步上传中/已保存/失败消息，2GB 自动停同样停麦克风并同步终态），定位开停与轨迹记录同租户共享同步（任一浏览器开/关定位、开/停轨迹，其他定位页按钮跟随，最新指令为准），客户端下载闲置页面自动跟随进度、任一端可取消，文件/相册传输共享只看进度、取消绑发起浏览器、完成/失败/取消消息两端同步，安装上传被另一端取消/删除立即停传；麦克风监听单向共享，后打开的页面直接同步接收，任一浏览器结束全部结束；实时对讲多方共享，后打开的页面直接加入同一场对讲，浏览器与设备互通，任一参与者结束全场结束；标签页冻结回前台立即探活重连、强制刷新页面状态并续租观看者，Cookie 过期退出跳登录页，不等心跳超时。

## 目录

- `android-client/` 设备端 Android Agent
- `webassets/` 浏览器控制台前端
- `internal/` 服务端 Go 代码
- `docker-compose.yml`（单文件，含 TURN 端口）/ `docker-compose.ipv6.yml` 部署配置
- `synology/` 群晖 DSM7 SPK 打包文件
