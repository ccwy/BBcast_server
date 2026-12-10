package com.bbcast.tv

import android.content.Context
import android.content.Intent
import android.media.projection.MediaProjection
import org.json.JSONObject
import org.webrtc.CandidatePairChangeEvent
import org.webrtc.DataChannel
import org.webrtc.DefaultVideoDecoderFactory
import org.webrtc.DefaultVideoEncoderFactory
import org.webrtc.EglBase
import org.webrtc.IceCandidate
import org.webrtc.MediaConstraints
import org.webrtc.MediaStream
import org.webrtc.PeerConnection
import org.webrtc.PeerConnectionFactory
import org.webrtc.RtpReceiver
import org.webrtc.RtpTransceiver
import org.webrtc.ScreenCapturerAndroid
import org.webrtc.SdpObserver
import org.webrtc.SessionDescription
import org.webrtc.SurfaceTextureHelper
import org.webrtc.VideoCapturer
import org.webrtc.VideoSource
import org.webrtc.VideoTrack

/**
 * WebRTC 视频（P2P/UDP）。设备为 offerer：屏幕采集用 ScreenCapturerAndroid 产出视频轨，
 * 浏览器为 answerer；SDP/ICE 通过现有 AgentClient 的 WS 信令（t="rtc"）交换。
 * MVP：仅【视频】走 WebRTC；音频仍走现有低延迟 WS 链路（更稳，且内置声音本就不进 WebRTC）。
 */
object WebRtcClient {
    @Volatile private var started = false

    /** 屏幕共享授权已被 ScreenCaptureService 占用，WebRTC 无法再启动同一 MediaProjection：
     *  首次失败后标记为不可用，后续 hello 直接忽略，避免诊断日志反复刷“已启动”异常。 */
    @Volatile private var unavailable = false

    private var eglBase: EglBase? = null
    private var factory: PeerConnectionFactory? = null
    private var pc: PeerConnection? = null
    private var capturer: VideoCapturer? = null
    private var surfaceHelper: SurfaceTextureHelper? = null
    private var videoSource: VideoSource? = null
    private var videoTrack: VideoTrack? = null

    private fun initFactory(ctx: Context) {
        if (factory != null) return
        PeerConnectionFactory.initialize(
            PeerConnectionFactory.InitializationOptions.builder(ctx.applicationContext).createInitializationOptions()
        )
        val egl = EglBase.create()
        eglBase = egl
        factory = PeerConnectionFactory.builder()
            .setVideoEncoderFactory(DefaultVideoEncoderFactory(egl.eglBaseContext, true, true))
            .setVideoDecoderFactory(DefaultVideoDecoderFactory(egl.eglBaseContext))
            .createPeerConnectionFactory()
    }

    /** 用屏幕采集授权 data 启动 WebRTC：建采集器+视频轨+PeerConnection，并发 offer。 */
    @Synchronized
    fun startCapture(ctx: Context, data: Intent): Boolean {
        if (started) return true
        // 屏幕采集服务已经消费了这份 MediaProjection 授权；Android 14 同一授权不能二次使用，
        // 再次 getMediaProjection 可能抛异常甚至把已授权的采集停掉。统一走 WS 中继。
        if (ScreenCaptureService.running) {
            Diag.log("WebRTC 跳过：屏幕采集中继已占用 MediaProjection")
            return false
        }
        try {
            initFactory(ctx)
            val f = factory ?: return false
            val dm = ctx.resources.displayMetrics
            var w = dm.widthPixels
            var h = dm.heightPixels
            val maxSide = 1920
            if (maxOf(w, h) > maxSide) {
                val r = maxSide.toFloat() / maxOf(w, h)
                w = ((w * r).toInt() / 2) * 2
                h = ((h * r).toInt() / 2) * 2
            }
            val fps = ScreenStreamer.fps.coerceIn(5, 60)

            val helper = SurfaceTextureHelper.create("bbcast-rtc", eglBase!!.eglBaseContext)
            surfaceHelper = helper
            val cap = ScreenCapturerAndroid(data, object : MediaProjection.Callback() {
                override fun onStop() { Diag.log("WebRTC 采集被系统停止"); stop() }
            })
            capturer = cap
            val vs = f.createVideoSource(cap.isScreencast)
            videoSource = vs
            cap.initialize(helper, ctx.applicationContext, vs.capturerObserver)
            cap.startCapture(w, h, fps)
            val vt = f.createVideoTrack("screen", vs)
            videoTrack = vt

            val iceServers = listOf(
                PeerConnection.IceServer.builder("stun:stun.l.google.com:19302").createIceServer()
            )
            val cfg = PeerConnection.RTCConfiguration(iceServers).apply {
                sdpSemantics = PeerConnection.SdpSemantics.UNIFIED_PLAN
            }
            val conn = f.createPeerConnection(cfg, newObserver()) ?: return false
            pc = conn
            conn.addTrack(vt, listOf("bbcast"))
            conn.createOffer(object : SimpleSdpObserver() {
                override fun onCreateSuccess(sdp: SessionDescription) {
                    conn.setLocalDescription(SimpleSdpObserver(), sdp)
                    sendRtc(JSONObject().put("kind", "offer").put("sdp", sdp.description))
                }
            }, MediaConstraints())
            started = true
            Diag.log("WebRTC 开始 ${w}x${h}@${fps}fps（offerer）")
            return true
        } catch (e: Exception) {
            Diag.log("WebRTC 启动异常: $e")
            return false
        }
    }

    /** 已有采集器时，为后来连接的浏览器重新生成一份 offer（复用同一视频轨）。 */
    @Synchronized
    private fun reoffer() {
        try {
            val f = factory ?: return
            try { pc?.close() } catch (_: Exception) {}
            val cfg = PeerConnection.RTCConfiguration(listOf(
                PeerConnection.IceServer.builder("stun:stun.l.google.com:19302").createIceServer()
            )).apply { sdpSemantics = PeerConnection.SdpSemantics.UNIFIED_PLAN }
            val conn = f.createPeerConnection(cfg, newObserver()) ?: return
            pc = conn
            videoTrack?.let { conn.addTrack(it, listOf("bbcast")) }
            conn.createOffer(object : SimpleSdpObserver() {
                override fun onCreateSuccess(sdp: SessionDescription) {
                    conn.setLocalDescription(SimpleSdpObserver(), sdp)
                    sendRtc(JSONObject().put("kind", "offer").put("sdp", sdp.description))
                }
            }, MediaConstraints())
            Diag.log("WebRTC re-offer（新浏览器接入）")
        } catch (e: Exception) { Diag.log("reoffer 失败: $e") }
    }

    fun onSignal(ctx: Context, data: JSONObject) {
        when (data.optString("kind")) {
            "hello" -> {
                // 只有前端真正开启“实时画面”（screen_start）时才尝试 RTC；
                // 否则浏览器每次连上 WS 发来的 hello 都会去重复启动已被占用的 MediaProjection。
                // 任何一条走不通都明确回 unavailable + 原因，别让浏览器干等到超时还以为“UDP 被墙”。
                if (!ScreenStreamer.streaming) {
                    // screen_start 与 hello 可能几乎同时到达，这里只是还没开始推流，不算失败：
                    // 保持静默，浏览器会在 700ms 后补发一次 hello。
                    return
                }
                if (unavailable) {
                    sendUnavailable("屏幕共享授权已被 WS 中继占用，本次会话无法再启动 RTC")
                    return
                }
                val d = ScreenCaptureService.lastResultData()
                if (d != null && ScreenCaptureService.running) {
                    if (!started) {
                        if (!startCapture(ctx, d)) {
                            unavailable = true
                            Diag.log("WebRTC 不可用（屏幕共享授权已被采集服务占用），继续使用 WS 中继")
                            sendUnavailable("屏幕共享授权已被 WS 中继占用，同一份授权不能二次使用")
                        }
                    } else {
                        reoffer()
                    }
                } else {
                    Diag.log("收到 RTC hello，但屏幕共享未授权或无 resultData，保持 WS 视频")
                    sendUnavailable("设备端没有可用的屏幕共享授权，先用「看屏/实时画面」在电视上授权")
                }
            }
            "answer" -> {
                val sdp = data.optString("sdp")
                if (sdp.isNotEmpty()) pc?.setRemoteDescription(SimpleSdpObserver(), SessionDescription(SessionDescription.Type.ANSWER, sdp))
            }
            "ice" -> {
                val c = data.optJSONObject("candidate")
                if (c != null) {
                    try { pc?.addIceCandidate(IceCandidate(c.optString("sdpMid"), c.optInt("sdpMLineIndex"), c.optString("candidate"))) } catch (_: Exception) {}
                }
            }
            "bye" -> stop()
        }
    }

    /** 明确告诉浏览器「RTC 这次起不来」+ 原因，浏览器据此立即回退 WS 中继并显示真实原因。 */
    private fun sendUnavailable(reason: String) {
        Diag.log("WebRTC 不可用：$reason")
        sendRtc(JSONObject().put("kind", "unavailable").put("reason", reason))
    }

    private fun sendRtc(obj: JSONObject) {
        try { AgentService.currentClient?.sendRtc(obj) } catch (e: Exception) { Diag.log("sendRtc 失败: $e") }
    }

    private fun newObserver(): PeerConnection.Observer = object : PeerConnection.Observer {
        override fun onIceCandidate(candidate: IceCandidate) {
            sendRtc(
                JSONObject().put("kind", "ice").put(
                    "candidate",
                    JSONObject().put("candidate", candidate.sdp).put("sdpMid", candidate.sdpMid).put("sdpMLineIndex", candidate.sdpMLineIndex)
                )
            )
        }
        override fun onIceCandidatesRemoved(candidates: Array<out IceCandidate>?) {}
        override fun onSignalingChange(state: PeerConnection.SignalingState?) {}
        override fun onIceConnectionChange(state: PeerConnection.IceConnectionState?) { Diag.log("WebRTC ICE: $state") }
        override fun onStandardizedIceConnectionChange(state: PeerConnection.IceConnectionState?) {}
        override fun onConnectionChange(state: PeerConnection.PeerConnectionState?) { Diag.log("WebRTC 连接: $state") }
        override fun onIceConnectionReceivingChange(receiving: Boolean) {}
        override fun onIceGatheringChange(state: PeerConnection.IceGatheringState?) {}
        override fun onSelectedCandidatePairChanged(event: CandidatePairChangeEvent?) {}
        override fun onAddStream(stream: MediaStream?) {}
        override fun onRemoveStream(stream: MediaStream?) {}
        override fun onDataChannel(dc: DataChannel?) {}
        override fun onRenegotiationNeeded() {}
        override fun onAddTrack(receiver: RtpReceiver?, streams: Array<out MediaStream>?) {}
        override fun onTrack(transceiver: RtpTransceiver?) {}
    }

    @Synchronized
    fun stop() {
        started = false
        unavailable = false
        try { pc?.close() } catch (_: Exception) {}
        pc = null
        try { capturer?.stopCapture() } catch (_: Exception) {}
        try { capturer?.dispose() } catch (_: Exception) {}
        capturer = null
        try { videoSource?.dispose() } catch (_: Exception) {}
        videoSource = null
        try { videoTrack?.dispose() } catch (_: Exception) {}
        videoTrack = null
        try { surfaceHelper?.dispose() } catch (_: Exception) {}
        surfaceHelper = null
        Diag.log("WebRTC 停止")
    }

    open class SimpleSdpObserver : SdpObserver {
        override fun onCreateSuccess(sdp: SessionDescription) {}
        override fun onSetSuccess() {}
        override fun onCreateFailure(error: String) {}
        override fun onSetFailure(error: String) {}
    }
}
