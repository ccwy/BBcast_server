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
 * 不引入 Tailscale。ICE 配置由服务端 /api/rtc/config 下发：STUN 负责直连打洞，
 * TURN 负责对称 NAT/运营商网络下的中继兜底。浏览器把同一份配置放进 offer，
 * 设备从 offer 读取，因此两端不会各自维护一套硬编码服务器。
 * 全部失败时由 [com.bbcast.tv.ScreenStreamer] 回退 WS，不会出现“完全没画面”。
 */
class RtcTransport(private val context: Context) {
    private val teardown = Executors.newSingleThreadExecutor { task ->
        Thread(task, "bbcast-rtc-close").apply { isDaemon = true }
    }

    private var factory: PeerConnectionFactory? = null

    @Synchronized
    private fun factory(): PeerConnectionFactory {
        factory?.let { return it }
        PeerConnectionFactory.initialize(
            PeerConnectionFactory.InitializationOptions.builder(context.applicationContext)
                .createInitializationOptions(),
        )
        return PeerConnectionFactory.builder().createPeerConnectionFactory().also { factory = it }
    }

    /** 空闲释放 WebRTC 工厂（native 线程/缓冲），下次建链按需重建。 */
    @Synchronized
    fun releaseFactory() {
        val f = factory ?: return
        factory = null
        runCatching { f.dispose() }
    }

    fun newLink(
        iceServers: List<IceServer>,
        signal: (JSONObject) -> Unit,
        authenticate: (String) -> Boolean,
        onControl: (String) -> Unit,
        onReadyChanged: (Boolean) -> Unit,
    ): RtcLink {
        // ICE 为空只用 host 候选，不回退硬编码公共 STUN（见 RtcSession.parseIceServers）
        return RtcLink(factory(), iceServers, signal, authenticate, onControl, onReadyChanged, teardown)
    }

    /** 一个 ICE 服务器；TURN 才需要 username/credential。 */
    data class IceServer(
        val urls: List<String>,
        val username: String? = null,
        val credential: String? = null,
    )

}