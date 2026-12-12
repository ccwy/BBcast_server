# Android 客户端改造说明 (端口迁移)

本次把电视 App 从「内嵌 Ktor 服务端、浏览器直连电视」改为「纯客户端 Agent，主动出站连接 Go 中心服务端」。
设备能力模块（无障碍 / ADB / 安装 / 截屏等）全部保留，只把原来的 HTTP 路由改成消息处理。

> 本环境无 Android SDK，仅交付源码，不在此编译。以下为改动清单与配置方式。

## 1. 依赖变化（`app/build.gradle.kts`）

移除（原嵌入式服务端）：

```kotlin
implementation("io.ktor:ktor-server-cio:3.6.1")
implementation("io.ktor:ktor-server-websockets:3.6.1")
```

新增（设备侧 WebSocket 客户端 + 制品下载）：

```kotlin
implementation("com.squareup.okhttp3:okhttp:4.12.0")
```

`kotlinx-coroutines-android`、`dev.mobile:dadb`、`com.google.zxing:core` 保留。

## 2. 删除 / 废弃

| 文件 | 处理 |
|---|---|
| `ServerService.kt` | 删除（原 `embeddedServer` 全部路由逻辑迁到 `CommandRouter` + 服务端） |
| `Peers.kt` | 删除（NSD 局域网发现不再需要；同租户其他设备由中心服务端在推给浏览器的 `TvState.peers` 里填写） |
| `Clients.kt` | 改为空实现（设备不再托管网页连接），保留 `count/names()/online()/broadcast()/disconnect()` 以兼容旧调用点 |

`TvState.peers` 改成本地字段 `List<TvState.Peer>`，`read()` 返回 `emptyList()`；服务端下发状态时会覆盖为同租户其他设备。

## 3. 新增文件职责

| 文件 | 职责 |
|---|---|
| `AgentService.kt` | 前台服务，持有到服务端的 WebSocket；指数退避重连（1s→30s）、心跳（15s）、网络回调重连；保留无障碍被关时用 ADB 自动恢复。`BootReceiver` 改为拉起它 |
| `AgentClient.kt` | TLS（固定内置 CA）+ 设备 Ed25519 密钥 + `challenge`/`hello` 握手 + 帧编解码；`sendState/sendResult/sendHeartbeat`。同文件内含 `AgentKey`（设备密钥）与 `ServerConfig`（地址/deviceId 持久化） |
| `CommandRouter.kt` | 把 `cmd.op` 映射到现有模块：`key→Keys.dispatch`、`text/text_clear→BbAccessibilityService.setFocusedText`、`screenshot→BbAccessibilityService.screenshot`、`diag→Checks.export`、`show_prompt→BbAccessibilityService.prompt`、`push_*→Pushes`。对应原 `ServerService.routes()` 各接口 |
| `StatePublisher.kt` | 每 2 秒比较 `TvState`，变化即上报 `{t:"state"}`（与旧实现一致） |
| `ArtifactPuller.kt` | 收到 `{t:"artifact"}` 后带 `X-BB-Device`/`X-BB-Sig` 拉取 `/dl/{id}`，流式校验 sha256，通过后交 `Pushes.acceptDownloaded` 安装 |
| `EnrollActivity.kt` | 输入服务端地址 + 一次性入网码 → 生成设备 Ed25519 密钥 → `POST /api/enroll` → 保存 deviceId → 启动 `AgentService` |

## 4. 受影响的既有文件

- `BootReceiver.kt`：改为 `startForegroundService(Intent(ctx, AgentService::class.java))`。
- `MainActivity.kt`：`ServerService` → `AgentService`（启动/停止/`startError` 显示）。
- `Setup.kt` / `TvState.kt` / `Checks.kt`：`ServerService.*` → `AgentService.*`；`Checks.export` 去掉 `Peers.list()`。
- `Pushes.kt`：删除 `io.ktor.utils.io` 依赖，`receive(id, token, ByteReadChannel)` 改为 `receiveFile(id, token, File)`，新增 `acceptDownloaded(name, from, File)` 供 `ArtifactPuller` 调用。
- `AndroidManifest.xml`：`ServerService` 服务改为 `AgentService`（`foregroundServiceType="specialUse"`）；新增 `EnrollActivity`。

## 5. 配置方式

1. **服务端地址 / 设备 ID**：通过 `EnrollActivity` 入网时写入 `SharedPreferences("agent")`：
   - `baseUrl`（如 `https://bbcast.example.com`，指向服务端/反代地址）
   - `deviceId`
   也可用 adb 预置：`adb shell am start -n com.bbcast.tv/.EnrollActivity`。
2. **服务端证书**：服务端不再自签/自建证书，只使用你放进 `data/server.crt`（或 `.cer`）+ `data/server.key` 的那一对（启动时校验配对）。
   把这张 `server.crt` 下载到 `android-client/app/src/main/assets/server_pubkey.crt`（CI 按 `SERVER_PUBKEY` 的下载 URL 自动做这一步），
   客户端 `Tls.verifyServerNonce` 用它的公钥验证服务端握手签名；TLS 传输层走系统信任（通常由反代提供域名证书）。
3. **设备密钥**：首次入网时 `AgentKey.loadOrCreate` 生成 Ed25519 密钥对；优先 Android Keystore，不支持时回退应用私有目录（`files/device-ed25519.*`）。公钥以裸 32 字节 base64 提交给 `/api/enroll`。
4. **无障碍 / 安装权限 / 定位**：与旧版一致，沿用 `GuideActivity`、`CheckActivity`、`Setup` 的引导。

## 6. 编译（需 Android SDK）

```bash
cd android-client
./gradlew assembleDebug
# 需设置 ANDROID_HOME / ANDROID_SDK_ROOT，安装 compileSdk=36；无线 ADB 配对使用预编译 libadb.so，不需要本机 NDK/cmake
```

无线 ADB 配对（Android 12+）：
- `app/src/main/jniLibs/<abi>/libadb.so` 来自 Shizuku `adb_pairing.cpp` + BoringSSL（Apache-2.0），提供 SPAKE2+。
- `moe.shizuku.manager.adb.PairingContext` 的包名/类名不能改，native 符号表按此查找。
- `WirelessAdb.kt` 负责 mDNS（`_adb-tls-pairing._tcp` / `_adb-tls-connect._tcp`）、TLS exporter、配对和 `STLS` 升级；经典 5555 仍走 Dadb。
- 许可证随 APK 打在 `assets/licenses/libadb/`。Android 11 及以下不支持该无线配对路径，继续用 USB `adb tcpip 5555`、无障碍或屏幕采集。

本环境无 Android SDK 时未执行编译。

## 7. 协议对应关系（PROTOCOL.md）

| 设备/客户端行为 | 方向 | 协议 |
|---|---|---|
| 生成密钥并 `POST /api/enroll` | App→Server | §3.1 |
| 建立 `GET /agent` 并 `hello`（对 challenge.nonce 签名） | App→Server | §3.2 |
| 心跳 `{t:"hb"}` / 响应 `{t:"ping"}` | 双向 | §3.2 |
| 状态 `{t:"state",data}` | App→Server | §3.2、§5 |
| 命令 `{t:"cmd",reqId,op,args}` → 结果 `{t:"res",reqId,ok,data}` | Server→App | §3.2、§4 |
| 制品 `{t:"artifact",...}` → `GET /dl/{id}`（X-BB-Device + X-BB-Sig） | Server→App | §3.2、§3.3、§6 |
| `show_prompt` 让电视确认后返回 `{allowed}` | Server→App | §4 |

## 8. Phase1 未做（与 IMPLEMENTATION_SPEC §11 一致）

- 命令级 Ed25519 签名（设备对每条 cmd 验签）——留接口，Phase1 以 TLS + CA 固定为准。
- mTLS、每租户独立签名密钥、APK 签名证书验签（`apkmeta` 留 TODO）。
- Android 真机/模拟器编译与实机联调（本环境无 SDK）。
