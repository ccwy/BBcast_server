package com.bbcast.tv.rtc

import android.content.Context
import android.util.Log
import com.bbcast.tv.AgentClient
import org.json.JSONObject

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
    private var onControl: ((JSONObject) -> Unit)? = null
    private var onNeedKeyFrame: (() -> Unit)? = null
    private var lastCodec: String? = null
    private var lastSps: String? = null

    @Volatile var ready: Boolean = false
        private set

    @Volatile var videoRoute: Boolean = false
        private set

    fun attach(
        ctx: Context,
        c: AgentClient,
        controlHandler: (JSONObject) -> Unit,
        keyFrameHandler: () -> Unit,
    ) {
        synchronized(lock) {
            client = c
            onControl = controlHandler
            onNeedKeyFrame = keyFrameHandler
            if (transport == null) transport = RtcTransport(ctx.applicationContext)
        }
    }

    fun detach() {
        close()
        synchronized(lock) {
            client = null
            onControl = null
            onNeedKeyFrame = null
        }
    }

    fun onSignal(data: JSONObject) {
        when (data.optString("type")) {
            "offer" -> start(data)
            "restart" -> restart(data)
            "ice" -> {
                val id = data.optInt("rtcId", -1)
                synchronized(lock) {
                    if (id == currentId) link?.addIce(data)
                }
            }
            "cancel" -> close()
        }
    }

    private fun start(data: JSONObject) {
        val id = data.optInt("rtcId", -1)
        val sdp = data.optString("sdp")
        val token = data.optString("rtcToken")
        if (id < 0 || sdp.isEmpty() || token.isEmpty()) {
            Log.w(TAG, "invalid rtc offer id=$id sdp=${sdp.length} token=${token.length}")
            return
        }
        val old: RtcLink?
        val newLink: RtcLink
        synchronized(lock) {
            old = link
            link = null
            currentId = id
            expectedToken = token
            ready = false
            videoRoute = false
            val t = transport ?: return
            newLink = t.newLink(
                signal = { msg -> sendSignal(id, msg) },
                authenticate = { candidate -> candidate == expectedToken },
                onControl = { text ->
                    val obj = runCatching { JSONObject(text) }.getOrNull()
                    if (obj != null) onControl?.invoke(obj)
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
                        sendSignal(id, JSONObject().put("type", "rtc_state").put("ready", up))
                        // 无论切到 RTC 还是退回 WS，都强制一个 IDR，避免解码器参考链断开后花屏。
                        sendConfigNow()
                        onNeedKeyFrame?.invoke()
                    }
                },
            )
            link = newLink
        }
        old?.close()
        newLink.handleOffer(sdp)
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
        if (current == null) start(data) else current.handleOffer(sdp)
    }

    private fun sendSignal(id: Int, msg: JSONObject) {
        val c = synchronized(lock) { client } ?: return
        msg.put("rtcId", id)
        c.sendRtc(msg)
    }

    /** 浏览器确认 RTC 可用后切视频到 DataChannel；失败时切回 WS。 */
    fun setVideoRoute(useRtc: Boolean) {
        val ok = useRtc && ready && link != null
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

    fun close() {
        val old: RtcLink?
        val wasActive: Boolean
        synchronized(lock) {
            old = link
            wasActive = ready || videoRoute
            link = null
            currentId = -1
            expectedToken = ""
            ready = false
            videoRoute = false
        }
        old?.close()
        if (wasActive) onNeedKeyFrame?.invoke()
    }
}