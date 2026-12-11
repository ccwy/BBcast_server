package com.bbcast.tv.rtc

import android.content.Context
import org.json.JSONObject
import org.webrtc.PeerConnectionFactory
import java.util.concurrent.Executors

/**
 * 持有 WebRTC 运行时。
 *
 * BBcast 是“浏览器看设备”的模型：设备永远做 answer 方，浏览器做 offer 方。
 * 信令走现有的 TLS WebSocket 中继（Go 服务端只做鉴权后的消息转发，不解析 SDP），
 * 媒体走 WebRTC DataChannel（DTLS/SCTP over UDP），失败时回退现有 WS 中继。
 *
 * 不引入 Tailscale；跨网只使用公共 STUN 做 NAT 打洞。打洞失败或对端在对称 NAT 后时，
 * 由 [com.bbcast.tv.ScreenStreamer] 自动回退 WS，不会出现“完全没画面”。
 */
class RtcTransport(private val context: Context) {
    private val teardown = Executors.newSingleThreadExecutor { task ->
        Thread(task, "bbcast-rtc-close").apply { isDaemon = true }
    }

    private val factory: PeerConnectionFactory by lazy {
        PeerConnectionFactory.initialize(
            PeerConnectionFactory.InitializationOptions.builder(context.applicationContext)
                .createInitializationOptions(),
        )
        PeerConnectionFactory.builder().createPeerConnectionFactory()
    }

    fun newLink(
        signal: (JSONObject) -> Unit,
        authenticate: (String) -> Boolean,
        onControl: (String) -> Unit,
        onReadyChanged: (Boolean) -> Unit,
    ): RtcLink = RtcLink(factory, STUN_SERVERS, signal, authenticate, onControl, onReadyChanged, teardown)

    companion object {
        /**
         * 与 DD-Remote 相同的公共 STUN 列表。只做 NAT 打洞，不经过任何第三方中继；
         * 打不通时继续走 BBcast 自己的 WS 中继。
         */
        val STUN_SERVERS = listOf(
            "stun:stun.chat.bilibili.com:3478",
            "stun:stun.cloudflare.com:3478",
            "stun:stun.l.google.com:19302",
        )
    }
}