# WebRTC 传输（第二套传输方式）

本文记录 BBcast 如何把 DD-Remote 的 WebRTC 传输接进现有架构。目标不是替换 WS 中继，而是增加一条跨网直连路径：

- 能打洞：浏览器和设备之间走 WebRTC DataChannel（DTLS/SCTP over UDP），视频不再经过服务端；
- 打不通 / ICE 断开：自动回退现有 WS 中继，页面不黑屏；
- 不使用 Tailscale，也不引入第三方中继服务；跨网只依赖公共 STUN。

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
浏览器 <======== WebRTC DataChannel(video/ctl) ========> Android
```

这样不需要新建信令服务，也天然复用了现有的登录、设备选择和租户隔离。

## 2. 协议

### 浏览器 -> 设备

通过现有 `/ws` 发送：

```json
{"type":"rtc_offer","rtcId":1,"rtcToken":"...","sdp":"..."}
{"type":"rtc_ice","rtcId":1,"candidate":"...","sdpMid":"0","sdpMLineIndex":0}
{"type":"rtc_restart","rtcId":1,"sdp":"..."}
{"type":"rtc_cancel","rtcId":1}
```

Go 服务端转成 `{"t":"rtc","data":{...}}` 下发给当前设备。

### 设备 -> 浏览器

设备通过 Agent WebSocket 发送：

```json
{"t":"rtc","data":{"type":"answer","rtcId":1,"sdp":"..."}}
{"t":"rtc","data":{"type":"ice","rtcId":1,...}}
{"t":"rtc","data":{"type":"state","rtcId":1,"ready":true}}
{"t":"rtc","data":{"type":"error","rtcId":1,"reason":"..."}}
```

Go 服务端把 `data.type` 提升为 `rtc_answer` / `rtc_ice` / `rtc_state` / `rtc_error` 并广播给该设备的浏览器；浏览器按 `rtcId` 过滤，避免多标签页串线。

### DataChannel

与 DD-Remote 一致：

- `ctl`：有序可靠；第一条消息 `{"type":"auth","token":"..."}`，设备校验通过回 `auth_ok`；
- `video`：无序，`maxPacketLifeTime: 220`；
- `audio`：无序，`maxPacketLifeTime: 80`（当前保留，BBcast 音频仍走 WS）。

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
- `.../rtc/RtcSession.kt`：一个设备一个当前连接、信令分发、路由切换
- `AgentClient.kt` / `AgentService.kt`：`rtc` 帧收发、ctl 命令复用 `CommandRouter`
- `ScreenStreamer.kt`：RTC 就绪后 emit 只走 DataChannel，否则走 WS

服务端：

- `internal/httpserver/ws.go`：浏览器 `rtc_*` -> 设备 `t:"rtc"`
- `internal/agent/session.go`：设备 `t:"rtc"` -> 浏览器 `rtc_*`

网页：

- `webassets/js/features/rtc.js`：offer、ICE、DataChannel、分片重组
- `webassets/js/pages/live.js`：实时画面启动时并行协商，成功切换，失败回退
- `webassets/js/features/screen.js`：RTC 帧复用同一个 WebCodecs 解码器

## 4. 路由策略

1. 开始实时画面先走 WS 中继，保证首帧最快出现；
2. 同时创建 `RTCPeerConnection`，通过现有 WSS 交换 offer/answer/ICE；
3. `ctl` 鉴权通过、`video` 打开、ICE `connected/completed` 后，浏览器发 `video_route: rtc`；
4. 设备收到后 `ScreenStreamer.emit()` 只发 DataChannel，不再发 WS；
5. ICE `disconnected/failed`、DataChannel 关闭或设备 `rtc_state.ready=false` 时：
   - 浏览器发 `video_route: ws`；
   - 设备路由切回 WS，并请求关键帧；
   - 页面继续显示 WS 画面，传输徽标回到「WS 中继」。

## 5. 安全

- 信令只走已登录的浏览器 WSS 和已签名的设备 WSS，服务端只转发到当前设备；
- DataChannel 仍要求 `ctl` 首包携带浏览器生成的随机 `rtcToken`，设备在 offer 中拿到同一 token 后才接受控制；
- 不使用 Tailscale，不把设备暴露到公网端口；WebRTC 只做 outbound ICE。

## 6. 已知限制

- 只配置了公共 STUN，没有 TURN。双方都在对称 NAT / 部分运营商网络下时打洞会失败，此时自动回退 WS 中继；如果要求“任何网络都直连”，需要部署 coturn 并把 TURN 凭据下发到 `iceServers`。
- 当前只把视频切到 RTC；音频仍走 WS 的 PCM base64。DD-Remote 的 Opus/ADPCM 音频链路依赖虚拟屏引擎的音频输出，BBcast 暂未接入。
- 控制命令通过 `ctl` 时复用 `CommandRouter`，返回值不回传浏览器；页面仍以设备 `state` 帧为准。
- 没有在真实跨网 NAT 环境验收；本地构建、单元测试和 CI 只能验证编译与协议一致性。