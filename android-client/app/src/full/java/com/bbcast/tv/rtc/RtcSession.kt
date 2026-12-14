package com.bbcast.tv.rtc

import android.content.Context
import android.os.Handler
import android.os.HandlerThread
import android.util.Log
import com.bbcast.tv.AgentClient
import com.bbcast.tv.Diag
import org.json.JSONObject
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.concurrent.atomic.AtomicInteger

/**
 * 设备侧的 WebRTC 会话管理：一个设备同一时间只保留一个浏览器的 PeerConnection。
 *
 * 信令从现有 Agent WebSocket 的 `rtc` 帧进来：
 * `{t:"rtc", data:{type:"offer"|"ice"|"restart"|"cancel", rtcId, sdp, ...}}`
 * 设备回的 answer/ice/state/error 通过 `AgentClient.sendRtc()` 原路返回，Go 服务端只做转发，
 * 浏览器按 `rtcId` 过滤，因此不会和别的标签页串线。
 */
object RtcSession {
    private const val TAG = "BBcastRtc"
    private const val VIDEO_STREAM_ID = 1

    private val lock = Any()
    private var transport: RtcTransport? = null
    private var client: AgentClient? = null
    private var link: RtcLink? = null
    private var currentId = -1
    private var expectedToken = ""
    private var fileMode = false
    private var onControl: ((JSONObject) -> Unit)? = null
    private var onFileMessage: ((text: String?, bytes: ByteArray?) -> Unit)? = null
    private var onFileReset: (() -> Unit)? = null
    private var onNeedKeyFrame: (() -> Unit)? = null
    private var lastCodec: String? = null
    private var lastSps: String? = null
    private val audioSeq = AtomicInteger()

    /**
     * 所有 PeerConnection 的创建、应用 offer、关闭都放到同一条带 Looper 的线程上串行执行。
     * WebSocket 回调线程没有 Looper，native WebRTC 在这里初始化更稳；也避免 close 和 start 并发。
     */
    private val signalThread = HandlerThread("bbcast-rtc-signal").apply { start() }
    private val signalHandler = Handler(signalThread.looper)

    @Volatile var ready: Boolean = false
        private set

    @Volatile var videoRoute: Boolean = false
        private set

    fun attach(
        ctx: Context,
        c: AgentClient,
        controlHandler: (JSONObject) -> Unit,
        fileHandler: (text: String?, bytes: ByteArray?) -> Unit,
        fileResetHandler: () -> Unit,
        keyFrameHandler: () -> Unit,
    ) {
        synchronized(lock) {
            client = c
            onControl = controlHandler
            onFileMessage = fileHandler
            onFileReset = fileResetHandler
            onNeedKeyFrame = keyFrameHandler
            if (transport == null) transport = RtcTransport(ctx.applicationContext)
        }
    }

    fun detach() {
        close()
        synchronized(lock) {
            client = null
            onControl = null
            onFileMessage = null
            onFileReset = null
            onNeedKeyFrame = null
        }
    }

    fun onSignal(data: JSONObject) {
        val copy = runCatching { JSONObject(data.toString()) }.getOrNull() ?: return
        signalHandler.post { handleSignal(copy) }
    }

    private fun handleSignal(data: JSONObject) {
        try {
            when (data.optString("type")) {
                "offer" -> start(data)
                "restart" -> restart(data)
                "ice" -> {
                    val id = data.optInt("rtcId", -1)
                    val current = synchronized(lock) {
                        if (id == currentId) link else null
                    }
                    current?.addIce(data)
                }
                "cancel" -> closeInternal()
                else -> Diag.log("[WebRTC] 忽略未知信令 type=${data.optString("type")}")
            }
        } catch (t: Throwable) {
            fail(data.optInt("rtcId", -1), "信令处理", t)
        }
    }

    private fun start(data: JSONObject) {
        val id = data.optInt("rtcId", -1)
        val sdp = data.optString("sdp")
        val token = data.optString("rtcToken")
        if (id < 0 || sdp.isEmpty() || token.isEmpty()) {
            Log.w(TAG, "invalid rtc offer id=$id sdp=${sdp.length} token=${token.length}")
            Diag.log("[WebRTC] 忽略无效 offer id=$id sdp=${sdp.length} token=${token.length}")
            return
        }
        Diag.log("[WebRTC] 收到 offer id=$id sdp=${sdp.length} token=${token.length}")

        var old: RtcLink? = null
        var created: RtcLink? = null
        try {
            synchronized(lock) {
                old = link
                link = null
                currentId = id
                expectedToken = token
                fileMode = data.optString("mode") == "file"
                ready = false
                videoRoute = false
                val t = transport ?: throw IllegalStateException("RTC 传输未初始化")
                Diag.log("[WebRTC] 初始化 PeerConnectionFactory id=$id")
                created = t.newLink(
                    iceServers = parseIceServers(data),
                    signal = { msg -> sendSignal(id, msg) },
                    authenticate = { candidate -> candidate == expectedToken },
                    onControl = { text ->
                        val obj = runCatching { JSONObject(text) }.getOrNull()
                        if (obj != null) onControl?.invoke(obj)
                    },
                    onFileMessage = { text, bytes ->
                        // 只转发当前链路的文件消息，旧链路迟到分片不能写进新传输。
                        val current = synchronized(lock) { currentId == id }
                        if (current) onFileMessage?.invoke(text, bytes)
                    },
                    onReadyChanged = { up ->
                        val current = synchronized(lock) {
                            if (currentId != id) {
                                false
                            } else {
                                ready = up
                                if (!up) videoRoute = false
                                true
                            }
                        }
                        if (current) {
                            if (!up) onFileReset?.invoke()
                            Diag.log("[WebRTC] 链路${if (up) "就绪" else "断开"} id=$id")
                            sendSignal(id, JSONObject().put("type", "rtc_state").put("ready", up))
                            if (!fileMode) {
                                // 无论切到 RTC 还是退回 WS，都强制一个 IDR，避免解码器参考链断开后花屏。
                                sendConfigNow()
                                onNeedKeyFrame?.invoke()
                            }
                        }
                    },
                )
                link = created
                Diag.log("[WebRTC] PeerConnection 创建成功 id=$id")
            }
        } catch (t: Throwable) {
            runCatching { created?.close() }
            synchronized(lock) {
                if (link === created) link = null
                if (currentId == id) {
                    currentId = -1
                    ready = false
                    videoRoute = false
                }
            }
            fail(id, "初始化", t)
            return
        }

        if (old != null) onFileReset?.invoke()
        runCatching { old?.close() }.onFailure {
            Diag.log("[WebRTC] 关闭旧链路失败：${it.javaClass.simpleName} ${it.message ?: ""}")
        }
        try {
            created?.handleOffer(sdp)
            Diag.log("[WebRTC] offer 已交给 PeerConnection id=$id")
        } catch (t: Throwable) {
            fail(id, "应用 offer", t)
        }
    }

    private fun restart(data: JSONObject) {
        val id = data.optInt("rtcId", -1)
        val sdp = data.optString("sdp")
        if (id < 0 || sdp.isEmpty()) return
        val current: RtcLink?
        synchronized(lock) {
            if (id != currentId) return
            current = link
        }
        try {
            if (current == null) start(data) else current.handleOffer(sdp)
        } catch (t: Throwable) {
            fail(id, "应用 restart", t)
        }
    }

    /** 任何 RTC 异常都只让这条 RTC 链接失败，不能把 Agent 进程带崩；浏览器会收到 rtc_error。 */
    private fun fail(id: Int, phase: String, t: Throwable) {
        val short = "${t.javaClass.simpleName}: ${t.message ?: ""}"
        Diag.log("[WebRTC] $phase 失败：$short")
        Log.e(TAG, phase, t)
        runCatching {
            Diag.log("[WebRTC] 失败堆栈：\n" + Log.getStackTraceString(t).take(4000))
        }
        val dead: RtcLink?
        synchronized(lock) {
            dead = if (id < 0 || id == currentId) link else null
            if (id < 0 || id == currentId) {
                link = null
                currentId = -1
                ready = false
                videoRoute = false
            }
        }
        if (dead != null) onFileReset?.invoke()
        runCatching { dead?.close() }
        if (id >= 0) {
            runCatching {
                sendSignal(id, JSONObject().put("type", "rtc_error").put("reason", "设备 RTC $phase 失败：$short"))
            }
        }
        onNeedKeyFrame?.invoke()
    }

    /**
     * 从 offer 读取服务端下发的 ICE 配置。浏览器和服务端已经校验过来源，
     * 这里只接受 stun:/turn:/turns:，避免把任意 URL 塞进 WebRTC 栈。
     */
    private fun parseIceServers(data: JSONObject): List<RtcTransport.IceServer> {
        val arr = data.optJSONArray("iceServers") ?: return RtcTransport.DEFAULT_ICE_SERVERS
        val out = ArrayList<RtcTransport.IceServer>()
        for (i in 0 until arr.length()) {
            val item = arr.optJSONObject(i) ?: continue
            val urls = ArrayList<String>()
            when (val raw = item.opt("urls")) {
                is String -> urls.add(raw)
                is org.json.JSONArray -> for (j in 0 until raw.length()) {
                    raw.optString(j).takeIf { it.isNotEmpty() }?.let(urls::add)
                }
            }
            val safe = urls.filter {
                it.startsWith("stun:") || it.startsWith("turn:") || it.startsWith("turns:")
            }
            if (safe.isEmpty()) continue
            val user = item.optString("username").takeIf { it.isNotEmpty() }
            val pass = item.optString("credential").takeIf { it.isNotEmpty() }
            out.add(RtcTransport.IceServer(safe, user, pass))
        }
        return out.ifEmpty { RtcTransport.DEFAULT_ICE_SERVERS }
    }

    private fun sendSignal(id: Int, msg: JSONObject) {
        val c = synchronized(lock) { client } ?: return
        msg.put("rtcId", id)
        c.sendRtc(msg)
    }

    /** 浏览器确认 RTC 可用后切视频到 DataChannel；失败时切回 WS。 */
    fun setVideoRoute(useRtc: Boolean) {
        val ok = useRtc && ready && link != null
        if (ok != videoRoute) Diag.log("[WebRTC] 视频路由 -> ${if (ok) "RTC/DataChannel" else "WS 中继"}")
        videoRoute = ok
        // 路由切换的两端都从关键帧重新起播。
        onNeedKeyFrame?.invoke()
    }

    fun videoActive(): Boolean = videoRoute && ready && link != null

    /**
     * 发送一帧。返回 true 表示已经被 RTC 路径消费（即使因缓冲丢帧也不应再走 WS，
     * 否则两条路径的帧会交叉，解码器会花屏）。
     */
    fun sendVideo(frame: ByteArray, key: Boolean): Boolean {
        if (!videoActive()) return false
        val l = synchronized(lock) { link } ?: return false
        return when (l.sendVideo(VIDEO_STREAM_ID, System.nanoTime() / 1000, key, frame)) {
            RtcLink.Offer.QUEUED, RtcLink.Offer.DROPPED -> true
            RtcLink.Offer.RESYNC -> {
                onNeedKeyFrame?.invoke()
                true
            }
        }
    }

    /**
     * 音频走 RTC 的 audio DataChannel。包格式：
     * [0..3] sampleRate LE，[4..7] sequence LE，[8] flags(bit0=AAC)，[9..] 载荷。
     * 返回 false 表示 RTC 还没就绪，调用方继续走 WS 二进制音频。
     */
    fun sendAudio(pcm: ByteArray, length: Int, sampleRate: Int, flags: Int = 0): Boolean {
        val l = synchronized(lock) { link } ?: return false
        if (!ready || length <= 0) return false
        val packet = ByteBuffer.allocate(9 + length)
            .order(ByteOrder.LITTLE_ENDIAN)
            .putInt(sampleRate)
            .putInt(audioSeq.incrementAndGet())
            .put(flags.toByte())
            .put(pcm, 0, length)
            .array()
        return l.sendAudio(packet)
    }

    /** 编码配置也走 ctl 发一份，浏览器在 RTC 路径上不依赖 WS 的 screen_config。 */
    fun sendConfig(codec: String, spsPpsBase64: String) {
        synchronized(lock) {
            lastCodec = codec
            lastSps = spsPpsBase64
        }
        if (ready) sendConfigNow()
    }

    private fun sendConfigNow() {
        val code: String?
        val sps: String?
        synchronized(lock) {
            code = lastCodec
            sps = lastSps
        }
        if (code != null && sps != null) {
            val data = JSONObject().put("codec", code).put("spsPps", sps)
            sendControl(JSONObject().put("type", "screen_config").put("data", data))
        }
    }

    fun sendControl(msg: JSONObject) {
        synchronized(lock) { link }?.sendControl(msg.toString())
    }

    fun sendFileText(text: String): Boolean {
        if (!ready) return false
        return synchronized(lock) { link }?.sendFileText(text) ?: false
    }

    fun sendFileBytes(bytes: ByteArray, length: Int = bytes.size): Boolean {
        if (!ready) return false
        return synchronized(lock) { link }?.sendFileBytes(bytes, length) ?: false
    }

    fun fileBufferedAmount(): Long = synchronized(lock) { link }?.fileBufferedAmount() ?: 0

    fun close() {
        if (signalThread.isAlive) {
            signalHandler.post { closeInternal() }
        } else {
            closeInternal()
        }
    }

    private fun closeInternal() {
        val old: RtcLink?
        val wasActive: Boolean
        synchronized(lock) {
            old = link
            wasActive = ready || videoRoute
            link = null
            currentId = -1
            expectedToken = ""
            // fileMode 在下方日志判断后由下一次 offer 覆盖，不在此清零
            ready = false
            videoRoute = false
            audioSeq.set(0)
        }
        if (old != null) onFileReset?.invoke()
        runCatching { old?.close() }.onFailure {
            Diag.log("[WebRTC] 关闭链路失败：${it.javaClass.simpleName} ${it.message ?: ""}")
        }
        if (wasActive && !fileMode) {
            Diag.log("[WebRTC] 会话关闭，视频回退 WS")
            onNeedKeyFrame?.invoke()
        }
    }
}