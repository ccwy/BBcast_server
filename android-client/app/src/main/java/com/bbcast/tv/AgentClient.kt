package com.bbcast.tv

import android.content.Context
import android.util.Base64
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString.Companion.toByteString
import org.json.JSONObject
import java.io.File
import java.security.SecureRandom
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import javax.net.ssl.SSLContext
import javax.net.ssl.TrustManagerFactory
import javax.net.ssl.X509TrustManager
import org.bouncycastle.crypto.generators.Ed25519KeyPairGenerator
import org.bouncycastle.crypto.params.Ed25519KeyGenerationParameters
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.crypto.params.Ed25519PublicKeyParameters
import org.bouncycastle.crypto.signers.Ed25519Signer

/**
 * 到中心服务端的 WebSocket 客户端。
 * TLS 固定内置 CA；设备用 Ed25519 私钥对 "BBCAST-HELLO-V1\0"+信任证书指纹+challenge.nonce
 * 签名完成 hello 握手（域隔离+绑定信任锚，裸 nonce 签名可被跨上下文冒用）。
 * 帧编解码与 reqId 关联在这里完成，命令业务交给 [Listener]。
 */
class AgentClient(
    private val ctx: Context,
    private val baseUrlProvider: () -> String,
    private val deviceIdProvider: () -> String,
    private val listener: Listener,
) {
    interface Listener {
        fun onOpen()
        fun onCommand(op: String, args: JSONObject, reqId: String)
        fun onMouse(op: String, dx: Int, dy: Int)
        fun onArtifact(artifactId: String, url: String, sha256: String, size: Long, name: String, pushId: String, silent: Boolean)
        /** 服务端下发的设备配置（诊断日志开关等），服务端为准 */
        fun onConfig(diag: Boolean?, diagLogLines: Int, addrInput: Boolean?, addrInputForce: Boolean, serverAddr: String?, certPick: Boolean?, certPickForce: Boolean, autoStart: Boolean?, deviceName: String?, watchdogs: org.json.JSONObject?, rtcEnabled: Boolean?, calcStart: Boolean?, calcForce: Boolean, calcPassword: String?)
        /** WebRTC 信令（offer/ice/restart/cancel），由 [com.bbcast.tv.rtc.RtcSession] 处理 */
        fun onRtc(data: JSONObject)
        /** 状态上报租约：前端打开页面/服务端调用时 on=true 密集上报，无需求 on=false 停。 */
        fun onStateWatch(on: Boolean, leaseSec: Int, scopes: Set<String>)
        /** 服务端下发的二进制对讲音频：flags bit0=1 为 AAC 裸帧，否则 PCM16LE。 */
        fun onAudioBinary(data: ByteArray, sampleRate: Int, flags: Int)
        fun onClosed(reason: Msg, failure: Boolean = true)
    }

    @Volatile
    private var ws: WebSocket? = null

    @Volatile
    private var connected = false

    /** onClosed 只通知一次：验签失败/换证时手动通知后 ws.close 还会再触发回调，重复通知会让失败计数翻倍。 */
    private val closedNotified = java.util.concurrent.atomic.AtomicBoolean(false)

    /** 验签前丢帧只记首条日志，防未认证服务端刷帧刷爆诊断日志。 */
    private val droppedLogged = java.util.concurrent.atomic.AtomicBoolean(false)

    private fun notifyClosed(reason: Msg, failure: Boolean = true) {
        connected = false
        stopWatchdog()
        if (closedNotified.compareAndSet(false, true)) listener.onClosed(reason, failure)
    }

    /**
     * 收帧看门狗：服务端每 15 秒发一帧应用层 ping，正常连接不会超过 45 秒无帧。
     * DDNS 换 IP 后旧 TCP 半开（无 RST）时发送不报错、也收不到帧，只能靠超时主动
     * 断开走重连（重连时系统 DNS 重新解析到新 IP），否则要等 TCP 超时拖几分钟。
     */
    private val lastFrameAt = java.util.concurrent.atomic.AtomicLong(0)
    @Volatile
    private var watchdog: java.util.concurrent.ScheduledFuture<*>? = null
    // 线程池懒创建、stop 时 shutdown：每重连新建一个 AgentClient，
    // 只 cancel future 不关池会让看门狗线程常驻累积（约漏 120 线程/小时）。
    private val watchdogLock = Any()
    private var watchdogExec: java.util.concurrent.ScheduledExecutorService? = null

    /** 看门狗开关变更后刷新收帧看门狗：关则停、开则（连接中）重新布防 */
    fun refreshFrameWatchdog() {
        if (Watchdogs.enabled(ctx, Watchdogs.FRAME)) {
            if (ws != null) startWatchdog()
        } else stopWatchdog()
    }

    private fun startWatchdog() {
        if (!Watchdogs.enabled(ctx, Watchdogs.FRAME)) return
        lastFrameAt.set(System.currentTimeMillis())
        synchronized(watchdogLock) {
            watchdog?.cancel(false)
            val exec = watchdogExec ?: java.util.concurrent.Executors.newSingleThreadScheduledExecutor { r ->
                Thread(r, "bbcast-ws-watchdog").apply { isDaemon = true }
            }.also { watchdogExec = it }
            watchdog = exec.scheduleWithFixedDelay({
                if (System.currentTimeMillis() - lastFrameAt.get() > FRAME_TIMEOUT_MS) {
                    Diag.log("[连接] 45 秒未收到服务端帧，主动断开重连")
                    val sock = ws
                    ws = null
                    notifyClosed(Msg(R.string.err_ws_timeout))
                    // cancel 立即拆连接（close 要等对方回帧，半开连接等不到）；
                    // 随后的 onFailure 回调被 closedNotified 去重，不重复通知。
                    try { sock?.cancel() } catch (_: Exception) {}
                }
            }, WATCHDOG_PERIOD_MS, WATCHDOG_PERIOD_MS, java.util.concurrent.TimeUnit.MILLISECONDS)
        }
    }

    private fun stopWatchdog() {
        synchronized(watchdogLock) {
            watchdog?.cancel(false)
            watchdog = null
            // 关池回收线程；之后再 startWatchdog（如开关重新拨开）会懒重建
            watchdogExec?.shutdown()
            watchdogExec = null
        }
    }

    private val privKey: Ed25519PrivateKeyParameters = AgentKey.loadOrCreate(ctx).first
    private val clientNonce: String = randomNonce()
    private val http: OkHttpClient = buildHttpClient(ctx)

    fun httpClient(): OkHttpClient = http

    fun connect() {
        val base = baseUrlProvider().trimEnd('/')
        require(base.isNotEmpty()) { "server base url not configured" }
        require(base.startsWith("https://")) { "server base url must be https" }
        val wsUrl = "wss://" + base.removePrefix("https://") + "/agent"
        val req = Request.Builder()
            .url(wsUrl)
            .header("X-BB-Device", deviceIdProvider())
            .build()
        startWatchdog()
        ws = http.newWebSocket(req, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                lastFrameAt.set(System.currentTimeMillis())
                Diag.log("Agent WebSocket 已连接 $wsUrl")
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                lastFrameAt.set(System.currentTimeMillis())
                try {
                    handle(text)
                } catch (e: Exception) {
                    Diag.log("处理服务端帧失败：$e")
                    // 握手期帧解析失败（challenge/welcome 损坏）不能只记日志：
                    // socket 还开着、connecting 守卫不重置，会永久卡在“正在连接”。
                    if (!connected) {
                        notifyClosed(Msg(R.string.err_handshake_frame, e.javaClass.simpleName))
                        try { webSocket.close(4002, "handshake failed") } catch (_: Exception) {}
                    }
                }
            }

            override fun onMessage(webSocket: WebSocket, bytes: okio.ByteString) {
                lastFrameAt.set(System.currentTimeMillis())
                try {
                    handleBinary(bytes.toByteArray())
                } catch (e: Exception) {
                    Diag.log("处理服务端二进制帧失败：$e")
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                val code = response?.code
                // 只取错误页/JSON 的关键信息；不要把 NGINX 整页 HTML 写进状态和日志。
                val body = runCatching { response?.peekBody(4096)?.string().orEmpty() }.getOrDefault("")
                val reason = if (code != null) HttpErr.messageMsg(code, body) else HttpErr.exceptionMsg(t)
                try { response?.close() } catch (_: Exception) {}
                notifyClosed(reason)
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                notifyClosed(if (reason.isBlank()) Msg(R.string.err_ws_closed, code) else Msg(R.string.err_ws_closed_reason, code, HttpErr.summarize(reason, 120)))
            }
        })
    }

    private fun handle(text: String) {
        val o = JSONObject(text)
        val type = o.optString("t")
        // welcome 验签通过前只处理 challenge/welcome：未认证连接下发的
        // cfg/cmd/artifact/rtc/mouse/cert_rotate/ping 等一律丢弃，不驱动任何本地动作。
        // 已连接后重复 challenge/welcome 同样丢弃，防重放握手帧驱动换证/重签。
        if (!connected && type != "challenge" && type != "welcome") {
            if (droppedLogged.compareAndSet(false, true)) {
                Diag.log("[连接] welcome 验签前收到 ${type.take(32)} 帧，已丢弃（后续同类帧不再逐条记）")
            }
            return
        }
        if (connected && (type == "challenge" || type == "welcome")) {
            Diag.log("[连接] 已连接后收到重复 $type 帧，已丢弃")
            return
        }
        when (type) {
            "challenge" -> {
                val nonce = Base64.decode(o.getString("nonce"), Base64.DEFAULT)
                if (nonce.size != 32) {
                    Diag.log("[连接] challenge nonce 长度不合法（${nonce.size} 字节，须32），拒绝签名")
                    notifyClosed(Msg(R.string.err_bad_nonce))
                    ws?.close(4002, "bad challenge"); ws = null
                    return
                }
                // 签名域隔离并绑定当前信任证书指纹（无证书时为空串，仍被签名覆盖、不可剥离）；
                // 服务端 session.go 用同一构造验签。
                val fp = Tls.currentCertFingerprint(ctx)
                val sig = sign("BBCAST-HELLO-V1\u0000".toByteArray(Charsets.US_ASCII) +
                    fp.toByteArray(Charsets.US_ASCII) + nonce)
                val hello = JSONObject()
                    .put("t", "hello")
                    .put("deviceId", deviceIdProvider())
                    .put("sig", Base64.encodeToString(sig, Base64.NO_WRAP))
                    .put("nonce", clientNonce)
                    .put("certFingerprint", fp)
                    .put("caps", RtcGate.caps(ctx))
                    // 包本身是否带 RTC（full），与 caps 分开报：服务端 RTC 关时 caps=ws，
                    // 重新打开后凭 rtcCapable 在同一次连接恢复 full，不必等客户端重连改 caps
                    .put("rtcCapable", BuildConfig.TRANSPORT == "full")
                if (ws?.send(hello.toString()) != true) {
                    notifyClosed(Msg(R.string.err_hello_failed))
                    ws?.close(4002, "hello send failed"); ws = null
                }
            }
            "welcome" -> {
                // 离线换证：welcome 携带过渡链，先逐环验签保存当前证书，再验 welcome 签名。
                // 无论证书是否变化都回 cert_rotated 确认，供服务端标记该设备已追上当前证书。
                o.optJSONArray("certChain")?.let { chain ->
                    Tls.installCertChain(ctx, chain)?.let { (fp, _) -> sendCertRotated(fp) }
                }
                val signB64 = o.optString("sign", "")
                val nonceBytes = Base64.decode(clientNonce, Base64.NO_WRAP)
                if (!Tls.verifyServerNonce(ctx, nonceBytes, signB64)) {
                    Diag.log("服务端身份校验失败：内置公钥无法验证服务端签名，拒绝连接（疑似中间人或证书已更换）")
                    notifyClosed(Msg(R.string.err_server_auth))
                    ws?.close(4003, "server auth failed")
                    ws = null
                    return
                }
                connected = true
                Diag.log("应用层身份校验通过（服务端私钥签名验证成功）")
                listener.onOpen()
            }
            "cert_rotate" -> {
                // 顶部统一门控已保证此处 connected（welcome 已验签）。
                run {
                    val data = o.optJSONObject("data") ?: JSONObject()
                    val result = Tls.installCertChain(ctx, data.optJSONArray("chain"))
                    if (result == null) {
                        Diag.log("[证书] cert_rotate 过渡链验签/保存失败，保留旧证书，不断开")
                    } else {
                        val (fp, changed) = result
                        sendCertRotated(fp)
                        if (changed) {
                            Diag.log("[证书] 换证完成，断开重连生效")
                            ws?.close(1000, "cert rotated")
                            ws = null
                            // 换证主动断开不是失败：不计失败次数、不触发诊断窗口
                            notifyClosed(Msg(R.string.err_cert_rotated), failure = false)
                        } else {
                            // 重放已生效的合法链只确认不断开，防反复断连 DoS
                            Diag.log("[证书] cert_rotate 证书未变化，仅确认不断开")
                        }
                    }
                }
            }
            "ping" -> sendHeartbeat()
            "cfg" -> {
                val data = o.optJSONObject("data") ?: JSONObject()
                // force 送达确认：应用后回 cfg_ack 带 cfgSeq，服务端凭此
                // 清除待确认 force；不回则超时重发（入队≠送达）。
                val cfgSeq = data.optLong("cfgSeq", 0)
                listener.onConfig(if (data.has("diag")) data.optBoolean("diag", true) else null, data.optInt("diagLogLines", 0), if(data.has("addrInput")) data.optBoolean("addrInput") else null, data.optBoolean("addrInputForce", false), if(data.has("serverAddr")) data.optString("serverAddr") else null, if(data.has("certPick")) data.optBoolean("certPick") else null, data.optBoolean("certPickForce", false), if(data.has("autoStart")) data.optBoolean("autoStart") else null, if(data.has("deviceName")) data.optString("deviceName") else null, data.optJSONObject("watchdogs"), if (data.has("rtcEnabled")) data.optBoolean("rtcEnabled") else null, if (data.has("calcStart")) data.optBoolean("calcStart") else null, data.optBoolean("calcForce", false), if (data.has("calcPassword")) data.optString("calcPassword") else null)
                if (cfgSeq > 0) ws?.send(JSONObject().put("t", "cfg_ack").put("data", JSONObject().put("seq", cfgSeq)).toString())
            }
            "state_watch" -> {
                val data = o.optJSONObject("data") ?: JSONObject()
                val arr = data.optJSONArray("scopes")
                val scopes = if (arr == null) setOf("live") else
                    (0 until arr.length()).mapNotNull { arr.optString(it).takeIf { v -> v.isNotEmpty() } }.toSet()
                listener.onStateWatch(data.optBoolean("on", false), data.optInt("leaseSec", 30), scopes)
            }
            "rtc" -> listener.onRtc(o.optJSONObject("data") ?: JSONObject())
            "cmd" -> listener.onCommand(
                o.optString("op"),
                o.optJSONObject("args") ?: JSONObject(),
                o.optString("reqId"),
            )
            "mouse" -> listener.onMouse(
                o.optString("op"),
                o.optInt("dx"),
                o.optInt("dy"),
            )
            "artifact" -> listener.onArtifact(
                o.getString("artifactId"),
                o.optString("url", "/dl/${o.getString("artifactId")}"),
                o.optString("sha256"),
                o.optLong("size"),
                o.optString("name"),
                o.optString("pushId", ""),
                o.optBoolean("silent", false),
            )
        }
    }

    /**
     * 服务端下行二进制帧（目前只有实时对讲音频）：
     * [0]=3 [1]=flags(bit0=AAC) [2..5]=sampleRate uint32 LE [6..]=载荷。
     * 其他类型直接丢弃，避免把未知二进制误当音频播放。
     */
    private fun handleBinary(data: ByteArray) {
        if (!connected) return // welcome 验签前二进制帧（对讲音频）同样丢弃
        if (data.size < 6 || data[0].toInt() != 3) return
        val sr = (data[2].toInt() and 0xff) or
            ((data[3].toInt() and 0xff) shl 8) or
            ((data[4].toInt() and 0xff) shl 16) or
            ((data[5].toInt() and 0xff) shl 24)
        if (sr < 8000 || sr > 48000) return
        val flags = data[1].toInt() and 0xff
        val payload = data.copyOfRange(6, data.size)
        if (payload.isEmpty()) return
        if (flags and 1 == 0 && payload.size % 2 != 0) return
        listener.onAudioBinary(payload, sr, flags)
    }

    /**
     * 通用二进制帧发送（帧头由调用方按协议自组，如录屏 kind=5）。
     * 返回是否真正入队：未连接/队列满/异常为 false，调用方不得记为已发送。
     */
    fun sendBinary(data: ByteArray): Boolean {
        if (!connected || data.isEmpty()) return false
        return try {
            ws?.send(data.toByteString()) == true
        } catch (e: Exception) {
            Diag.log("[连接] 二进制帧发送异常：${e.message}")
            false
        }
    }

    fun sendCertRotated(fingerprint: String) {
        ws?.send(JSONObject().put("t", "cert_rotated")
            .put("data", JSONObject().put("fingerprint", fingerprint)).toString())
    }

    fun sendHeartbeat() {
        ws?.send(JSONObject().put("t", "hb").put("ts", System.currentTimeMillis()).toString())
    }

    /** 返回是否真正入队发送：false 时调用方不得把本帧日志记为已上报。 */
    fun sendState(state: JSONObject): Boolean =
        ws?.send(JSONObject().put("t", "state").put("data", state).toString()) == true

    fun sendResult(reqId: String, ok: Boolean, data: JSONObject) {
        ws?.send(JSONObject().put("t", "res").put("reqId", reqId).put("ok", ok).put("data", data).toString())
    }

    /** WebRTC 信令：由 RtcSession 填入 type/rtcId/sdp/candidate 等字段。 */
    fun sendRtc(data: JSONObject) {
        ws?.send(JSONObject().put("t", "rtc").put("data", data).toString())
    }

    /** 返回是否真正入队发送：离线/队列满时 false，调用方不得记为已上报。 */
    fun sendPushStatus(pushId: String, status: String, reason: String? = null, method: String = ""): Boolean {
        if (!connected) return false
        val data = JSONObject().put("pushId", pushId).put("status", status)
        if (reason != null) data.put("reason", reason)
        if (method.isNotEmpty()) data.put("method", method)
        return ws?.send(JSONObject().put("t", "push_status").put("data", data).toString()) ?: false
    }

    /** 下载进度回报：服务端只更新内存并刷新网页速度/百分比，不落库。 */
    fun sendPushProgress(pushId: String, loaded: Long, speed: Long) {
        val data = JSONObject().put("pushId", pushId).put("status", "DOWNLOADING")
            .put("loaded", loaded).put("speed", speed)
        ws?.send(JSONObject().put("t", "push_status").put("data", data).toString())
    }

    /** 看屏方案：发送一帧 JPEG（二进制帧，省去 base64 + JSON 包装）。
     *  帧格式：[0]=kind(2=JPEG 截屏), [1]=flags(保留), [2..]=JPEG 裸字节。 */
    /** 弹窗被用户关闭时上报，服务端据此标记已发送记录 Closed（网页关闭按钮消失）。 */
    fun sendNotifyClosed(id: String) {
        ws?.send(JSONObject().put("t", "notify_closed").put("data", JSONObject().put("id", id)).toString())
    }

    fun sendScreenFrameJpeg(frame: ByteArray) {
        val out = ByteArray(frame.size + 2)
        out[0] = 2
        out[1] = 0
        System.arraycopy(frame, 0, out, 2, frame.size)
        ws?.send(out.toByteString())
    }

    /** 视频方案：发送一帧 H.264（二进制帧，省去 base64 + JSON 包装，约省 33% 体积与两端编解码 CPU）。
     *  帧格式：[0]=kind(1=视频), [1]=flags(bit0=关键帧), [2..]=Annex-B H.264 裸字节。 */
    fun sendScreenFrameVideo(frame: ByteArray, key: Boolean) {
        val out = ByteArray(frame.size + 2)
        out[0] = 1
        out[1] = if (key) 1 else 0
        System.arraycopy(frame, 0, out, 2, frame.size)
        try {
            ws?.send(out.toByteString())
        } catch (e: Exception) {
            Diag.log("[视频] WS 帧发送异常：${e.message}")
        }
    }

    /** 视频方案：编码配置（codec 字符串 + SPS/PPS 的 Base64） */
    fun sendScreenConfig(codec: String, spsPpsBase64: String) {
        val data = JSONObject().put("codec", codec).put("spsPps", spsPpsBase64)
        try {
            ws?.send(JSONObject().put("t", "screen_config").put("data", data).toString())
        } catch (e: Exception) {
            Diag.log("[视频] WS 配置发送异常：${e.message}")
        }
    }

    /** 音频：发送一帧音频二进制（单声道）。
     *  帧格式：[0]=kind(3=音频), [1]=flags(bit0=AAC 裸帧，否则 PCM16LE),
     *  [2..5]=sampleRate uint32 LE, [6..]=载荷。WSS/RTC 回退都走二进制，不再 Base64。 */
    fun sendAudio(pcm: ByteArray, sampleRate: Int, flags: Int = 0) {
        if (pcm.isEmpty()) return
        val out = ByteArray(pcm.size + 6)
        out[0] = 3
        out[1] = flags.toByte()
        out[2] = (sampleRate and 0xff).toByte()
        out[3] = ((sampleRate ushr 8) and 0xff).toByte()
        out[4] = ((sampleRate ushr 16) and 0xff).toByte()
        out[5] = ((sampleRate ushr 24) and 0xff).toByte()
        System.arraycopy(pcm, 0, out, 6, pcm.size)
        try {
            ws?.send(out.toByteString())
        } catch (e: Exception) {
            Diag.log("[音频] WS 帧发送异常：${e.message}")
        }
    }

    /** 定位上报：lat/lng/精度/来源 */
    fun sendLocation(lat: Double, lng: Double, accuracy: Double, provider: String) {
        val data = JSONObject().put("lat", lat).put("lng", lng).put("accuracy", accuracy).put("provider", provider)
        ws?.send(JSONObject().put("t", "location").put("data", data).toString())
    }

    /** 相机预览帧：二进制 JPEG。
     *  帧格式：[0]=kind(4=相机), [1]=flags, [2..]=JPEG 裸字节。 */
    fun sendCameraFrame(jpeg: ByteArray) {
        if (jpeg.isEmpty()) return
        val out = ByteArray(jpeg.size + 2)
        out[0] = 4
        out[1] = 0
        System.arraycopy(jpeg, 0, out, 2, jpeg.size)
        try {
            ws?.send(out.toByteString())
        } catch (e: Exception) {
            Diag.log("[相机] WS 帧发送异常：${e.message}")
        }
    }

    /** 设备媒体直传需要的服务端地址与设备 ID */
    fun serverBaseUrl(): String = baseUrlProvider().trimEnd('/')
    fun deviceId(): String = deviceIdProvider()

    fun sign(bytes: ByteArray): ByteArray {
        val signer = Ed25519Signer()
        signer.init(true, privKey)
        signer.update(bytes, 0, bytes.size)
        return signer.generateSignature()
    }

    /**
     * /dl/<id> 拉取鉴权（与服务端 api.go handleDownload 同一构造）：
     * X-BB-Ts=Unix 秒，X-BB-Sig=base64(ed25519.Sign("BBCAST-DL-V1\0"+制品ID+"\0"+ts))。
     * 签名覆盖时间戳，捕获的签名过期失效、不能无限重放。返回 ts to sigB64，
     * 所有 /dl/ 拉取处（ArtifactPuller、DeviceOps.filesWriteUrl）统一走这里。
     */
    fun dlAuth(artifactId: String): Pair<String, String> {
        val ts = (System.currentTimeMillis() / 1000).toString()
        val sig = sign("BBCAST-DL-V1\u0000".toByteArray(Charsets.US_ASCII) +
            artifactId.toByteArray(Charsets.UTF_8) + byteArrayOf(0) +
            ts.toByteArray(Charsets.US_ASCII))
        return ts to Base64.encodeToString(sig, Base64.NO_WRAP)
    }

    fun isConnected(): Boolean = connected

    /**
     * 租约过期但服务端任务还在内存时，用 taskId 换一张新租约。
     * 服务端重启/任务被撤销会返回 410，此时返回 null，调用方必须停止本轮上传并重新发起任务。
     */
    fun claimMediaLease(taskId: String, action: String): String? {
        val msg = "$taskId\n$action"
        val sig = sign(msg.toByteArray())
        val body = JSONObject().put("taskId", taskId).put("action", action)
        val req = Request.Builder()
            .url(serverBaseUrl() + "/api/media/device/lease")
            .header("X-BB-Device", deviceId())
            .header("X-BB-Sig", Base64.encodeToString(sig, Base64.NO_WRAP))
            .post(body.toString().toRequestBody("application/json".toMediaType()))
            .build()
        http.newCall(req).execute().use { resp ->
            val txt = resp.body?.string().orEmpty()
            if (resp.code == 410) return null
            if (!resp.isSuccessful) throw IllegalStateException("申请上传租约失败：${HttpErr.message(resp.code, txt)}")
            return JSONObject(txt).optString("lease", "").takeIf { it.isNotEmpty() }
        }
        return null
    }

    /**
     * 核对一份设备录音是否已在服务端落盘（名称+大小+SHA-256）。
     * 上传最后一片响应丢失时用它区分「已保存」与「没传完」：
     * 返回服务端条目 JSON（含 id/name/size/sha256），未找到返回 null，
     * 网络/服务端错误抛异常（调用方保留本地文件重试，不误删）。
     */
    fun recordingUploaded(name: String, size: Long, sha256: String): JSONObject? {
        val payload = "bbcast-rec-status-v1\n" + deviceId() + "\n" + name + "\n" + size + "\n" + sha256
        val sig = sign(payload.toByteArray(Charsets.UTF_8))
        val body = JSONObject().put("name", name).put("size", size).put("sha256", sha256)
        val req = Request.Builder()
            .url(serverBaseUrl() + "/api/media/device/recording-status")
            .header("X-BB-Device", deviceId())
            .header("X-BB-Sig", Base64.encodeToString(sig, Base64.NO_WRAP))
            .post(body.toString().toRequestBody("application/json".toMediaType()))
            .build()
        http.newCall(req).execute().use { resp ->
            val txt = resp.body?.string().orEmpty()
            if (!resp.isSuccessful) {
                throw IllegalStateException("核对录音上传状态失败：${HttpErr.message(resp.code, txt)}")
            }
            val json = JSONObject(txt)
            return if (json.optBoolean("found", false)) json else null
        }
    }

    fun close() {
        stopWatchdog()
        ws?.close(1000, "bye")
        ws = null
        connected = false
    }

    private fun buildHttpClient(ctx: Context): OkHttpClient = Tls.client(ctx)

    companion object {
        /** 收帧超时：服务端 ping 间隔 15 秒，容忍丢两帧，45 秒无任何帧判定半开。 */
        private const val FRAME_TIMEOUT_MS = 45_000L
        private const val WATCHDOG_PERIOD_MS = 5_000L

        private fun randomNonce(): String {
            val b = ByteArray(32) // 服务端要求恰好 32 字节（防签名预言机），16 字节会被拒绝签名导致验签必失败
            SecureRandom().nextBytes(b)
            return Base64.encodeToString(b, Base64.NO_WRAP)
        }
    }
}

/**
 * 设备长期 Ed25519 密钥。使用 Bouncy Castle 轻量级 API（不依赖 JCE，兼容 Android 6+）。
 * 私钥永不离开设备，服务端只登记公钥。
 */
object AgentKey {
    @Synchronized
    fun loadOrCreate(ctx: Context): Pair<Ed25519PrivateKeyParameters, Ed25519PublicKeyParameters> {
        val privFile = File(ctx.filesDir, "device-ed25519.priv")
        val pubFile = File(ctx.filesDir, "device-ed25519.pub")
        if (privFile.exists() && pubFile.exists()) {
            val priv = Ed25519PrivateKeyParameters(privFile.readBytes(), 0)
            val pub = Ed25519PublicKeyParameters(pubFile.readBytes(), 0)
            return Pair(priv, pub)
        }
        val gen = Ed25519KeyPairGenerator()
        gen.init(Ed25519KeyGenerationParameters(SecureRandom()))
        val pair = gen.generateKeyPair()
        val priv = pair.private as Ed25519PrivateKeyParameters
        val pub = pair.public as Ed25519PublicKeyParameters
        privFile.writeBytes(priv.encoded)
        pubFile.writeBytes(pub.encoded)
        return Pair(priv, pub)
    }

    /** 返回裸 32 字节 Ed25519 公钥的 base64，用于 POST /api/enroll */
    fun rawPublicBase64(ctx: Context): String {
        val (_, pub) = loadOrCreate(ctx)
        return Base64.encodeToString(pub.encoded, Base64.NO_WRAP)
    }
}
