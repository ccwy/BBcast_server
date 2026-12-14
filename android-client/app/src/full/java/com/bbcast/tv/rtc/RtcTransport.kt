package com.bbcast.tv.rtc

import android.content.Context
import android.os.Build
import com.bbcast.tv.Diag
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
 * 不引入 Tailscale。ICE 配置由服务端 /api/rtc/config 下发：STUN 负责直连打洞，
 * TURN 负责对称 NAT/运营商网络下的中继兜底。浏览器把同一份配置放进 offer，
 * 设备从 offer 读取，因此两端不会各自维护一套硬编码服务器。
 * 全部失败时由 [com.bbcast.tv.ScreenStreamer] 回退 WS，不会出现“完全没画面”。
 */
class RtcTransport(private val context: Context) {
    private val teardown = Executors.newSingleThreadExecutor { task ->
        Thread(task, "bbcast-rtc-close").apply { isDaemon = true }
    }

    private val factory: PeerConnectionFactory by lazy {
        Diag.log("[WebRTC] 加载原生库 abi=${Build.SUPPORTED_ABIS.firstOrNull() ?: "?"}")
        PeerConnectionFactory.initialize(
            PeerConnectionFactory.InitializationOptions.builder(context.applicationContext)
                .createInitializationOptions(),
        )
        Diag.log("[WebRTC] PeerConnectionFactory.initialize 完成")
        PeerConnectionFactory.builder().createPeerConnectionFactory().also {
            Diag.log("[WebRTC] PeerConnectionFactory 创建完成")
        }
    }

    fun newLink(
        iceServers: List<IceServer>,
        signal: (JSONObject) -> Unit,
        authenticate: (String) -> Boolean,
        onControl: (String) -> Unit,
        onFileMessage: (text: String?, bytes: ByteArray?) -> Unit,
        onReadyChanged: (Boolean) -> Unit,
    ): RtcLink {
        Diag.log("[WebRTC] 创建 PeerConnection，ICE=${iceServers.size}")
        return RtcLink(factory, iceServers.ifEmpty { DEFAULT_ICE_SERVERS }, signal, authenticate, onControl, onFileMessage, onReadyChanged, teardown)
    }

    /** 一个 ICE 服务器；TURN 才需要 username/credential。 */
    data class IceServer(
        val urls: List<String>,
        val username: String? = null,
        val credential: String? = null,
    )

    companion object {
        /** 与 DD-Remote 相同的公共 STUN 列表；服务端不可达时的兜底。 */
        val STUN_URLS = listOf(
            "stun:stun.chat.bilibili.com:3478",
            "stun:stun.cloudflare.com:3478",
            "stun:stun.l.google.com:19302",
        )
        val DEFAULT_ICE_SERVERS = listOf(IceServer(STUN_URLS))
    }
}