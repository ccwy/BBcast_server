# 虚拟屏（Virtual Display）移植说明

本文记录 BBcast 从 [DD-Remote](https://github.com/ybblab/DD-Remote)（Apache-2.0）移植虚拟屏时抄了什么、没抄什么，以及为什么。

## 1. DD-Remote 的做法

DD-Remote 的虚拟屏不是普通 `MediaProjection` 镜像，而是以 Android shell（uid 2000）身份运行一个独立引擎：

```text
app_process /system/bin --nice-name=ddremote_engine \
  com.ybblab.ddremote.engine.EngineMain ...
```

引擎内部：

1. 用 `DisplayManager.createVirtualDisplay()` 创建独立公共显示（`PUBLIC | OWN_CONTENT_ONLY | SUPPORTS_TOUCH | DESTROY_CONTENT_ON_REMOVAL`，Android 13+ 追加 `TRUSTED | OWN_DISPLAY_GROUP | ALWAYS_UNLOCKED`，Android 14+ 追加 `OWN_FOCUS`）。
2. 用 `am start --display <id>` 把应用启动到虚拟屏。
3. 用隐藏 API `PowerManager.newWakeLock(..., displayId)` / `wakeUp(..., displayId)` 保持虚拟屏点亮。
4. `H264Encoder` 直接把 `VirtualDisplay` 的输入 Surface 硬编成 H.264（Baseline、CBR、低延迟、无 B 帧、关键帧带 SPS/PPS）。
5. 通过 WebRTC data channel 发送视频，TLS WebSocket 只做信令/回退，另有 Tailscale 跨网。

关键参考文件：

- `engine/VirtualDisplayController.java`
- `engine/EngineMain.java`
- `engine/EngineBridge.kt`
- `engine/H264Encoder.java`
- `engine/H264SpsPatcher.java`
- `engine/ShellContext.java`
- `engine/PlatformCompat.java`
- `VirtualHomeActivity.kt`
- `EngineLaunch.kt`

## 2. BBcast 抄了什么

- `VirtualEngine` / `H264Encoder` / `H264SpsPatcher` / `ShellContext` / `PlatformCompat` 的显示创建、shell 身份、编码和保活思路。
- `VirtualHomeActivity`：虚拟 display 没有系统 Launcher，自己画一个应用网格。
- `Keys` / `Mouse`：虚拟屏下所有输入都走 `input -d <displayId>`，应用启动走 `am start --display`。
- `app_process` 启动方式、`--nice-name`、token 握手、H.264 Annex-B 帧和关键帧携带 SPS/PPS。

BBcast 的实现位置：

```text
android-client/app/src/main/java/com/bbcast/tv/virtual/   # shell 引擎
android-client/app/src/main/java/com/bbcast/tv/VirtualScreen.kt
android-client/app/src/main/java/com/bbcast/tv/VirtualHomeActivity.kt
android-client/app/src/main/java/com/bbcast/tv/VirtualScreenUi.kt
webassets/pages/live.html
webassets/js/pages/live.js
```

## 3. 传输方式的演进

DD-Remote 用 WebRTC data channel（UDP）传视频，需要：

- `libwebrtc` 原生库和 JNI；
- SDP/ICE 信令、STUN/TURN；
- 额外的 NAT/跨网方案（DD 用 Tailscale）。

虚拟屏首版为了控制改造面，只复用了 DD 的**编码参数、Annex-B 帧格式和 shell 虚拟屏引擎**，视频继续走现有 WS 中继；WebRTC 没有混进虚拟屏改造。

后续已经按用户要求单独新建 `feat/webrtc-transport` 分支，把 DD 的 WebRTC DataChannel 传输作为**第二套传输**接入：信令复用 BBcast 现有 TLS WebSocket，媒体走 DataChannel，失败自动回退 WS，不使用 Tailscale。虚拟屏的帧同样经过 `ScreenStreamer.emit()`，因此无需为虚拟屏再写一套发送逻辑。详见 `docs/WEBRTC_TRANSPORT.md`。

## 4. 使用条件

- Android 10（API 29）及以上；
- 客户端已授权 ADB 调试（虚拟屏引擎必须以 shell 身份启动）；
- 网页实时画面页点“打开虚拟屏”；虚拟屏与“开启实时画面”“看屏模式”互斥。

普通应用只能镜像默认屏幕；要创建可承载其他应用的独立公共显示，必须 shell/root，这也是本功能依赖 ADB 的原因。

## 5. 关闭后再次开启失败的修复（2026-12）

旧实现把引擎端口写死为 47831，关闭时只发 `QUIT` 就立即 `kill`，下一次启动又立刻启动新引擎。实际会出现三类问题：

1. 握手失败时新建的 `Socket` 没有关闭，引擎只接受一个客户端，后续重试连接一直被这条半开连接占住；
2. `QUIT` 后引擎还没执行完 `VirtualDisplay.release()` / `MediaCodec` 释放，就被 SIGKILL，编码器资源可能残留；
3. 旧引擎进程/端口还没消失，新引擎又绑定同一个 47831，直接启动失败。

修复方式（与上游 DD-Remote 的“单实例 + 优雅退出”思路一致）：

- 每次启动用 `freePort()` 取一个本地空闲端口，通过启动参数传给 `VirtualEngine`，引擎只绑定 `127.0.0.1`；
- 握手失败时显式关闭探测 socket，避免占住引擎唯一的 `accept()`；
- `stop()` 发 `QUIT` 后等待读线程退出（最多 800ms），让引擎先释放 `VirtualDisplay`/`MediaCodec`；
- `startCommand` 先等旧进程自行退出（最多 4 秒），仍未退出才 `kill`，再等进程消失后启动新引擎；
- 启动失败时清理进程，下一次点击仍可重新申请端口，不依赖固定端口被释放。

没有让引擎常驻：虚拟屏关闭后进程退出，避免后台持续编码耗电；需要时再启动，启动成本约 1 秒。
