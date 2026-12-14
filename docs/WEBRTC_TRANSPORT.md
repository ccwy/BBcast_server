# WebRTC 传输（第二套传输方式）

本文记录 BBcast 如何把 DD-Remote 的 WebRTC 传输接进现有架构。目标不是替换 WS 中继，而是增加一条跨网直连路径：

- 能打洞：浏览器和设备之间走 WebRTC DataChannel（DTLS/SCTP over UDP），P2P 成功时视频/音频不经过服务端；
- 打不通：自动使用服务端内置 TURN（UDP 优先，TCP 兜底）中继，保证对称 NAT、运营商级 NAT 也能连；
- ICE 断开：先做 ICE restart，仍失败则按 1s/2s/3s 退避重建连接，最后才回退 WS；
- 实时画面左侧提供「传输策略」：自动（WebRTC 优先，失败回退 WS）、强制 WebRTC（失败不回退，适合排查）、仅 WS 中继（不协商 WebRTC）；
- 不使用 Tailscale，也不依赖第三方 TURN 服务；TURN 由 BBcast 服务端自己提供。

## 1. 接入点分析

BBcast 现有链路：

```
浏览器 --TLS WSS--> Go 服务端 --WSS--> Android Agent
                         |
                         +-- 二进制 H.264 帧透传
```

DD-Remote 的链路：

```
浏览器 --TLS WS(信令)--> 手机
浏览器 <== WebRTC DataChannel(媒体) ==> 手机
```

两者可以拼在一起：**Go 服务端继续做浏览器与设备之间唯一可信的 TLS WebSocket 连接，并额外承担 WebRTC 信令转发**；服务端不解析 SDP，也不参与媒体转发。

```
浏览器 --TLS WSS(信令 rtc_*)--> Go 服务端 --WSS(rtc)--> Android
浏览器 <======== WebRTC DataChannel(video/audio/ctl) ========> Android
             （P2P 打不通时经服务端内置 TURN 转发）
```

这样不需要新建信令服务，也天然复用了现有的登录、设备选择和租户隔离。

## 2. 协议

### 浏览器 -> 设备

通过现有 `/ws` 发送：

```json
{"type":"rtc_offer","rtcId":1,"rtcToken":"...","sdp":"...","iceServers":[{"urls":["stun:..."],"username":"...","credential":"..."}]}
{"type":"rtc_ice","rtcId":1,"candidate":"...","sdpMid":"0","sdpMLineIndex":0}
{"type":"rtc_restart","rtcId":1,"sdp":"..."}
{"type":"rtc_cancel","rtcId":1}
```

Go 服务端转成 `{"t":"rtc","data":{...}}` 下发给当前设备，并把类型去掉 `rtc_` 前缀：
`rtc_offer -> offer`、`rtc_restart -> restart`、`rtc_ice -> ice`、`rtc_cancel -> cancel`。设备端 `RtcSession` 只认这些短类型。

### 设备 -> 浏览器

设备通过 Agent WebSocket 发送：

```json
{"t":"rtc","data":{"type":"answer","rtcId":1,"sdp":"..."}}
{"t":"rtc","data":{"type":"ice","rtcId":1,...}}
{"t":"rtc","data":{"type":"state","rtcId":1,"ready":true}}
{"t":"rtc","data":{"type":"error","rtcId":1,"reason":"..."}}
```

Go 服务端把 `data.type` 提升为 `rtc_answer` / `rtc_ice` / `rtc_state` / `rtc_error` 并广播给该设备的浏览器；浏览器按 `rtcId` 过滤，避免多标签页串线。设备端可能发 `answer` 或 `rtc_answer`，服务端会先去掉已有前缀再补一次，避免出现 `rtc_rtc_answer`。

### DataChannel

与 DD-Remote 一致：

- `ctl`：有序可靠；第一条消息 `{"type":"auth","token":"..."}`，设备校验通过回 `auth_ok`；
- `video`：无序，`maxPacketLifeTime: 220`；
- `audio`：无序，`maxPacketLifeTime: 80`；8 字节头 `sampleRate u32 LE | sequence u32 LE` + PCM16LE 单声道，RTC 未就绪时自动回退 WSS 二进制 PCM 帧（`[3][flags][sampleRate u32 LE][PCM16LE]`），不再 Base64；
- `file`：有序可靠，文件管理上传/下载专用（文件连接只建 `ctl`+`file`，不抢视频路由）。控制 JSON 与二进制分片同通道保序，分片按协商 maxMessageSize 定大小（16KB~256KB，上限小的浏览器自动降档），背压只靠发送缓冲 bufferedAmount（SCTP 自带接收窗口流控，应用 ack 只作进度/看门狗不阻塞发送，旧 ack 窗口双重流控实测比中转慢数倍）；上传落同目录临时文件、校验大小后原子改名，下载流式发送、浏览器优先 OPFS 落盘。RTC 建链/传输失败自动回退原服务端中转，文件页徽标显示实际通道（RTC LAN/P2P/TURN 或服务端中转）；设备端明确错误（无权限/文件不存在）不回退、直接报错。预览仍走服务端临时文件流式播放。

视频帧按 15,000 字节切片，每片 22 字节头：

```
0x03 | flags(bit0=关键帧) | frameId u32 | index u16 | count u16 | streamId u32 | ptsUs i64
```

大端。浏览器按 `frameId/index/count` 重组；编号出现缺口且不是关键帧时，通过 `ctl` 请求关键帧。

## 3. 代码位置

Android：

- `android-client/app/src/main/java/com/bbcast/tv/rtc/RtcTransport.kt`：PeerConnectionFactory 与 STUN 列表
- `.../rtc/RtcLink.kt`：answer 方、DataChannel、分片发送、鉴权
- `.../rtc/VideoChunker.kt`：22 字节头分片
- `.../rtc/RtcSession.kt`：一个设备一个当前连接、从 offer 读取 ICE 配置、信令分发、音视频路由
- `AgentClient.kt` / `AgentService.kt`：`rtc` 帧收发、ctl 命令复用 `CommandRouter`
- `ScreenStreamer.kt`：RTC 就绪后 emit 只走 DataChannel，否则走 WS

服务端：

- `internal/httpserver/rtc_config.go`：`GET /api/rtc/config` 下发 STUN + TURN 临时凭据
- `internal/turnserver/`：内嵌 pion/turn，UDP/TCP 3478，TURN REST 临时凭据
- `internal/httpserver/ws.go`：浏览器 `rtc_*` -> 设备 `t:"rtc"`
- `internal/agent/session.go`：设备 `t:"rtc"` -> 浏览器 `rtc_*`

网页：

- `webassets/js/features/rtc.js`：offer、动态 ICE、ICE restart/重试、DataChannel、分片重组、路径识别
- `webassets/js/pages/live.js`：实时画面启动时并行协商，成功切换，失败回退
- `webassets/js/features/screen.js`：RTC 帧复用同一个 WebCodecs 解码器

## 4. ICE 配置与完整打洞

浏览器开始实时画面时请求 `GET /api/rtc/config`，服务端返回：

```json
{
  "turn": true,
  "iceServers": [
    {"urls": ["stun:stun.chat.bilibili.com:3478", "..."]},
    {"urls": ["turn:203.0.113.10:3478?transport=udp", "turn:203.0.113.10:3478?transport=tcp"],
     "username": "1760000000:...", "credential": "..."}
  ]
}
```

浏览器把同一份 `iceServers` 放进 `rtc_offer`，Android `RtcSession` 从 offer 读取并构造 `PeerConnection.IceServer`。
因此两端看到的是同一组 STUN/TURN，不再各自硬编码。

TURN 关键配置（服务端）：

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `TURN_ENABLED` | `true` | 开关内嵌 TURN |
| `TURN_PORT` | `3478` | UDP/TCP 共用端口，需要在防火墙/路由器放行 |
| `TURN_PUBLIC_IP` | 空 | **必填才会启用**；填服务器公网 IPv4、IPv6 或域名。域名同时有 A/AAAA 时会同时启动双栈，`turn:` URL 保留域名 |
| `TURN_SECRET` | 随机 | TURN REST 共享密钥；多实例部署时固定同一个值 |
| `TURN_CRED_TTL` | `1h` | 临时凭据有效期 |
| `TURN_MIN_PORT` / `TURN_MAX_PORT` | `49160` / `49200` | TURN relay 端口范围，必须与 Docker/路由器映射一致 |

TURN 使用 `turn.GenerateLongTermCredentials` 生成 `timestamp:user` 形式的临时用户名和 HMAC 密码；
服务端用 `turn.LongTermTURNRESTAuthHandler` 校验，长期密钥不会下发到浏览器。

Docker/防火墙需要同时放行 `3478/udp`、`3478/tcp`，以及 relay 端口范围 `49160-49200/udp`、`49160-49200/tcp`。IPv4 和 IPv6 都要放行；IPv6 地址在 `turn:` URL 里写成 `turn:[2001:db8::10]:3478`。

Docker 默认 bridge 只发布 IPv4。IPv6 推荐 `network_mode: host`（见 `docker-compose.ipv6.yml`）；如果坚持 bridge，需要在 daemon 开启 `ipv6`/`ip6tables`、网络启用 `enable_ipv6`，并把同样的端口以 `[::]` 形式发布，否则域名有 AAAA 也连不上。
如果服务器在路由器/群晖后面，把路由器 WAN IPv4/IPv6 或 DDNS 域名填到 `TURN_PUBLIC_IP`，并做同样三组端口映射；否则 TURN 返回的 relay 地址不可达。填域名时服务端每 1 分钟重新解析一次，IP 变化后新 allocation 使用新地址；已经建立的 relay 连接会断开，客户端通过 ICE restart/重连恢复。
relay 端口范围固定而不是随机，就是为了让这层端口映射可配置；桥接网络下随机 relay 端口会直接丢包。

`TURN_PUBLIC_IP` 的域名会按 A/AAAA 解析：有 A 就启动 IPv4 监听，有 AAAA 就启动 IPv6 监听；两种记录都有时同时启动。运行中每 1 分钟按协议族重新解析，DDNS 变化后新 allocation 使用新地址，旧 relay 连接需要客户端重连。IPv6 字面量可直接填 `2001:db8::10` 或 `[2001:db8::10]`。

### 4.1 启动自检

服务端启动时固定输出：

```text
[RTC] 启动检查：信令=WSS（网页与设备 /agent 复用 :23676）；TURN_ENABLED=true TURN_PUBLIC_IP="..." TURN_PORT=3478 relay=49160-49200
[RTC] TURN 监听已建立：udp/tcp :3478，公网 relay ...，relay 端口 49160-49200
[RTC] TURN 自检通过：IPv4 relay=...
[RTC] TURN 自检通过：临时凭据认证、UDP relay 分配均正常；公网端口映射/防火墙仍需从外网验证
```

自检使用 `/api/rtc/config` 下发给浏览器的同一套 TURN REST 临时凭据，从本机 loopback 向 TURN 发起一次 `Allocate`，因此能验证监听、凭据和 relay 端口分配。它不能验证云安全组、路由器端口映射或运营商封锁，这部分必须从外网做 UDP/TCP 探测。

运行中登录后可访问 `GET /api/rtc/health`，返回 `status`（`ok` / `stun_only` / `degraded` / `unknown`）、监听协议族、relay 地址、最近的错误和检查时间。

## 5. 路由与重试策略

1. 开始实时画面先走 WS 中继，保证首帧最快出现；
2. 策略为“自动/强制 WebRTC”时，同时请求 ICE 配置并创建 `RTCPeerConnection`，通过现有 WSS 交换 offer/answer/ICE；
3. `ctl` 鉴权通过、`video` 打开、ICE `connected/completed` 后，浏览器发 `video_route: rtc`；
4. 设备收到后 `ScreenStreamer.emit()` 只发 DataChannel，音频采集也切到 `audio` DataChannel；
5. ICE `disconnected`：浏览器先保留 PeerConnection，1.2s 后发 `rtc_restart` 做 ICE restart；
6. ICE restart 6s 未恢复、ICE `failed`、DataChannel 关闭或设备 `rtc_state.ready=false`：
   - 自动模式：立即发 `video_route: ws`，设备切回 WS 并请求关键帧；浏览器销毁旧连接，按 1s/2s/3s 退避重新 offer，最多 3 次；全部失败后保持 WS 中继，页面不会黑屏。
   - 强制 WebRTC：徽标变红并显示失败原因，**不偷偷回退 WS**，避免误判实际传输路径；用户可切回自动或仅 WS。
   - 仅 WS：不创建 PeerConnection，设备始终走 WS。
7. 连接成功后用 `getStats` 读取 `transport.selectedCandidatePairId` 指向的 candidate pair，徽标显示实际路径：
   - `WebRTC 局域网直连`（host/host 且双方地址均为私网/链路本地/ULA/mDNS；公网 IPv6/IPv4 直接配在网卡上时也是 host，不能只看类型）
   - `WebRTC 公网 P2P`（srflx/prflx，或 host/host 但任一地址为公网地址）
   - `WebRTC 中继（TURN）`（relay）
   - 地址范围无法确认时只显示 `WebRTC 直连`，不误报局域网
8. 左侧诊断日志会记录浏览器侧 `[连接]`、`[传输]`、`[采集]`、`[WebRTC]` 事件，以及设备侧 `[WebRTC]`、`[采集]`、`[连接]` 日志，便于区分“信令没通”“ICE 没通”“设备没起采集”。

## 6. 安全

- 信令只走已登录的浏览器 WSS 和已签名的设备 WSS，服务端只转发到当前设备；
- DataChannel 仍要求 `ctl` 首包携带浏览器生成的随机 `rtcToken`，设备在 offer 中拿到同一 token 后才接受控制；
- 不使用 Tailscale，不把设备暴露到公网端口；WebRTC 只做 outbound ICE。
- TURN 只接受服务端签发的短时凭据；`TURN_SECRET` 不下发，凭据默认 1 小时过期。
- 设备只接受 `stun:` / `turn:` / `turns:` 的 ICE URL，避免 offer 注入任意地址。

## 7. 已知限制

- 一个设备同时只保留一个浏览器的 RTC 连接（与 DD-Remote 的单 controller 模型一致）；第二个观看者会顶掉前一个。
- 控制命令通过 `ctl` 时复用 `CommandRouter`，返回值不回传浏览器；页面仍以设备 `state` 帧为准。
- 当前环境没有 Android 10+ 真机/模拟器，真实跨网 NAT、运营商网络切换只能靠部署后验证；本地已用真实 TURN 客户端完成 `Allocate` 测试，CI 验证编译、协议与前端打包。
- TURN 走服务端中转，会占用服务器带宽；P2P 成功时不会经过 TURN。
## 8. 开流闪退与 RTC 无 answer 的修复（客户端 1.4.6 / 服务端 1.4.8）

现象：服务端 1.4.7 修好信令 `type` 后，浏览器终于把 offer 送到设备；但点“开启实时画面”会看到设备立刻离线，客户端进程重启，RTC 永远等不到 answer。

根因不是 TURN，也不是 ICE，而是**开流时序**：

1. 网页先 `sendScreen('start')`（fire-and-forget），紧接着 `rtc.start()` 发 offer；
2. 设备端 `ScreenStreamer.start()` 里有 `RtcSession.close()`，会和 `RtcSession.start()` 的 PeerConnection 创建/`setRemoteDescription` 并发；
3. 结果要么刚建好的链路被 close 掉（浏览器一直等 answer），要么 native WebRTC 在 close/dispose 与回调并发时直接杀进程（Java 崩溃处理器抓不到）。

修复：

- 删除 `ScreenStreamer.start()` 里的 `RtcSession.close()`；旧链路由新的 offer 在 `RtcSession` 内安全替换，或由 `stop()` / `rtc_cancel` 关闭；
- `RtcSession` 的创建、应用 offer、close 全部串行到带 Looper 的 `bbcast-rtc-signal` 线程；
- `RtcSession` / `RtcLink` 对 native 调用和回调统一 `catch Throwable`，失败只回 `rtc_error`，不再把 Agent 进程带崩；
- 网页 `startLive()` / `startVirtual()` / WS 重连都改成**先等 `screen_start` / `screen_virtual_start` 成功回执，再发 offer**；
- `Diag.log` 逐条写入 `files/diag.log`，native 崩溃后重启仍能看到崩溃前最后一步；新增设备命令 `diag_dump`（崩溃文件 + 落盘日志）和 `diag_logcat`（本机 logcat）。

验证顺序：

```bash
# 1) 设备装 1.4.6，网页强刷
# 2) 强制 WebRTC 开流，浏览器诊断日志应出现
[WebRTC] offer 已发送，等待设备 answer
[WebRTC] 收到设备 answer
[WebRTC] DataChannel 就绪，视频切到 RTC

# 3) 若仍失败，取设备端最后日志
curl -k -H "X-BB-Token: <token>" -H "Content-Type: application/json" \
  -d '{"op":"diag_dump"}' https://<host>:<port>/api/device/op
curl -k -H "X-BB-Token: <token>" -H "Content-Type: application/json" \
  -d '{"op":"diag_logcat"}' https://<host>:<port>/api/device/op
```

## 9. 看屏模式在“强制 WebRTC”下黑屏（服务端 1.4.9）

现象：传输策略选“强制 WebRTC”时，点“无障碍/ADB 截屏看屏”，页面一直停在“正在截屏…（约 1 帧/秒）”，但设备端 `screen_shot_start` 已成功、`[看屏] 已开启` 也正常；把策略切到“自动”或“仅 WS 中继”后画面立刻出现。

根因不在 RTC 连接，也不在设备截屏：看屏模式为了低开销固定走 WS 二进制 JPEG，但前端 `onMessage` 在 `transportMode === 'rtc'` 时把所有 WS 二进制帧直接 `return` 丢弃了。页面因此收不到任何一帧，表现为黑屏；切到 WS 策略只是绕过了这个丢弃分支。

修复：

- `onMessage` 只在**非看屏模式**丢弃 WS 视频帧：`if (!state.shotMode && (transportMode === 'rtc' || transportMode === 'p2p')) return;`
- 看屏模式切换传输策略时不再重启 PeerConnection；
- 新增“仅 P2P（禁用 TURN）”策略，只保留 STUN，用于验证打洞是否能成功，失败不会回退 WS。

验证：自动策略下看屏模式收到 5 帧、`1 fps`、画面正常；强制 RTC 下旧版本黑屏、新版本同样能出图。
