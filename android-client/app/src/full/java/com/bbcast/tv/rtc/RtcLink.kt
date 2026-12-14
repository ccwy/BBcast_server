package com.bbcast.tv.rtc

import android.util.Log
import com.bbcast.tv.Diag
import org.json.JSONObject
import org.webrtc.DataChannel
import org.webrtc.IceCandidate
import org.webrtc.MediaConstraints
import org.webrtc.MediaStream
import org.webrtc.PeerConnection
import org.webrtc.PeerConnectionFactory
import org.webrtc.RtpReceiver
import org.webrtc.SdpObserver
import org.webrtc.SessionDescription
import java.nio.ByteBuffer
import java.util.concurrent.Executor
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

/**
 * 一个浏览器到设备的 WebRTC 连接。浏览器发 offer，并打开三个 DataChannel：
 * - `ctl`：有序可靠，承载鉴权、控制命令、ping/pong；
 * - `video`：无序、maxPacketLifeTime=220ms，承载 H.264 分片；
 * - `audio`：无序、maxPacketLifeTime=80ms，承载 8 字节头 + PCM16LE；RTC 未就绪时音频回退 WS；
 * - `file`：有序可靠，文件上传/下载的控制 JSON 与二进制分片同通道（finish 不越过数据）。
 *
 * 信令由现有 TLS WebSocket 中继转发，因此中继本身是可信的；即便如此，`ctl` 第一条消息仍要求
 * 浏览器再次携带本次会话随机生成的 token（[authenticate]），未鉴权前不执行任何控制命令。
 */
class RtcLink(
    private val factory: PeerConnectionFactory,
    iceServers: List<RtcTransport.IceServer>,
    private val signal: (JSONObject) -> Unit,
    private val authenticate: (String) -> Boolean,
    private val onControl: (String) -> Unit,
    private val onFileMessage: (text: String?, bytes: ByteArray?) -> Unit,
    private val onReadyChanged: (Boolean) -> Unit,
    private val teardown: Executor,
) {
    enum class Offer { QUEUED, DROPPED, RESYNC }

    @Volatile private var control: DataChannel? = null
    @Volatile private var video: DataChannel? = null
    @Volatile private var audio: DataChannel? = null
    @Volatile private var file: DataChannel? = null
    private val channelLock = Any()
    @Volatile private var authed = false
    private val closed = AtomicBoolean(false)
    @Volatile private var iceUp = false
    private val frameIds = AtomicInteger()
    @Volatile private var awaitingKey = true
    private val lastReady = AtomicBoolean(false)
    private val pendingIce = ArrayList<IceCandidate>()
    private var remoteSet = false // Guarded by pendingIce.

    private val peer: PeerConnection = factory.createPeerConnection(
        PeerConnection.RTCConfiguration(
            iceServers.flatMap { server ->
                server.urls.map { url ->
                    val builder = PeerConnection.IceServer.builder(url)
                    if (!server.username.isNullOrEmpty()) {
                        builder.setUsername(server.username)
                        builder.setPassword(server.credential.orEmpty())
                    }
                    builder.createIceServer()
                }
            },
        ).apply {
            sdpSemantics = PeerConnection.SdpSemantics.UNIFIED_PLAN
            continualGatheringPolicy = PeerConnection.ContinualGatheringPolicy.GATHER_CONTINUALLY
            // TCP 候选让 UDP 被封的网络也能经 TURN/TCP 建链；不改变优先走 UDP 的策略。
            tcpCandidatePolicy = PeerConnection.TcpCandidatePolicy.ENABLED
            bundlePolicy = PeerConnection.BundlePolicy.MAXBUNDLE
            rtcpMuxPolicy = PeerConnection.RtcpMuxPolicy.REQUIRE
        },
        object : PeerConnection.Observer {
            override fun onSignalingChange(state: PeerConnection.SignalingState) {}
            override fun onIceConnectionChange(state: PeerConnection.IceConnectionState) {
                try {
                    Log.d(TAG, "ice $state")
                    Diag.log("[WebRTC] ICE 状态 $state")
                    iceUp = state == PeerConnection.IceConnectionState.CONNECTED ||
                        state == PeerConnection.IceConnectionState.COMPLETED
                    refreshReady()
                    if (state == PeerConnection.IceConnectionState.FAILED) reportFailure("device ICE failed")
                } catch (t: Throwable) {
                    Log.e(TAG, "onIceConnectionChange failed", t)
                    reportFailure("device ICE callback failed: ${t.javaClass.simpleName}")
                }
            }

            override fun onIceConnectionReceivingChange(receiving: Boolean) {}
            override fun onIceGatheringChange(state: PeerConnection.IceGatheringState) {}
            override fun onIceCandidate(candidate: IceCandidate) {
                if (closed.get()) return
                try {
                    signal(
                        JSONObject().put("type", "rtc_ice")
                            .put("candidate", candidate.sdp)
                            .put("sdpMid", candidate.sdpMid)
                            .put("sdpMLineIndex", candidate.sdpMLineIndex),
                    )
                } catch (t: Throwable) {
                    Log.w(TAG, "send ICE failed", t)
                }
            }

            override fun onIceCandidatesRemoved(candidates: Array<out IceCandidate>) {}
            override fun onAddStream(stream: MediaStream) {}
            override fun onRemoveStream(stream: MediaStream) {}
            override fun onDataChannel(channel: DataChannel) {
                try { attach(channel) } catch (t: Throwable) {
                    Log.e(TAG, "attach data channel failed", t)
                    reportFailure("device data channel failed: ${t.javaClass.simpleName}")
                }
            }
            override fun onRenegotiationNeeded() {}
            override fun onAddTrack(receiver: RtpReceiver, streams: Array<out MediaStream>) {}
        },
    ) ?: throw IllegalStateException("peer connection unavailable")

    /** 读取就绪状态不应进入 WebRTC 信令线程。 */
    val ready: Boolean get() = !closed.get() && lastReady.get()

    private fun attach(channel: DataChannel) {
        if (closed.get()) {
            runCatching { channel.close() }
            runCatching { channel.dispose() }
            return
        }
        val accepted = synchronized(channelLock) {
            if (closed.get()) {
                false
            } else when (channel.label()) {
                "ctl" -> if (control == null) { control = channel; true } else false
                "video" -> if (video == null) { video = channel; true } else false
                "audio" -> if (audio == null) { audio = channel; true } else false
                "file" -> if (file == null) { file = channel; true } else false
                else -> false
            }
        }
        if (!accepted) {
            runCatching { channel.close() }
            runCatching { channel.dispose() }
            return
        }
        channel.registerObserver(object : DataChannel.Observer {
            override fun onBufferedAmountChange(previous: Long) {}
            override fun onStateChange() { refreshReady() }
            override fun onMessage(buffer: DataChannel.Buffer) {
                val size = buffer.data.remaining()
                if (channel.label() == "file") {
                    // 未鉴权前不接受文件消息；分片上限防单帧打满内存。
                    if (!authed || size <= 0 || size > MAX_FILE_CHUNK_BYTES) {
                        Log.w(TAG, "file channel message rejected: authed=$authed size=$size")
                        close()
                        return
                    }
                    val bytes = ByteArray(size).also { buffer.data.get(it) }
                    if (buffer.binary) onFileMessage(null, bytes)
                    else onFileMessage(String(bytes, Charsets.UTF_8), null)
                    return
                }
                if (channel.label() != "ctl" || buffer.binary) return
                if (size <= 0 || size > MAX_CONTROL_BYTES) {
                    Log.w(TAG, "data channel control message rejected: size=$size")
                    close()
                    return
                }
                val bytes = ByteArray(size).also { buffer.data.get(it) }
                handleControl(String(bytes, Charsets.UTF_8))
            }
        })
        refreshReady()
    }

    private fun handleControl(text: String) {
        if (closed.get()) return
        if (!authed) {
            val token = runCatching { JSONObject(text) }.getOrNull()
                ?.takeIf { it.optString("type") == "auth" }?.optString("token")
            if (token != null && authenticate(token)) {
                authed = true
                sendControl(JSONObject().put("type", "auth_ok").toString())
                refreshReady()
            } else {
                Log.w(TAG, "data channel auth rejected")
                close()
            }
            return
        }
        onControl(text)
    }

    private fun refreshReady() {
        val controlOpen = channelOpen(control)
        val videoOpen = channelOpen(video)
        val fileOpen = channelOpen(file)
        // 实时画面连接带 video，文件连接只带 file；任一数据通道打开即就绪。
        val now = !closed.get() && authed && iceUp && controlOpen && (videoOpen || fileOpen)
        if (lastReady.getAndSet(now) == now) return
        Log.i(TAG, "link ready=$now")
        Diag.log("[WebRTC] DataChannel 状态 ctl=$controlOpen video=$videoOpen file=$fileOpen ready=$now")
        awaitingKey = true
        runCatching { onReadyChanged(now) }.onFailure {
            Log.e(TAG, "onReadyChanged failed", it)
        }
    }

    /** DataChannel.state() 是 native 调用；关闭/释放并发时不能让它把进程带崩。 */
    private fun channelOpen(channel: DataChannel?): Boolean =
        channel != null && runCatching { channel.state() == DataChannel.State.OPEN }.getOrDefault(false)

    fun handleOffer(sdp: String) {
        if (closed.get()) return
        try {
            Diag.log("[WebRTC] 已设置远端描述 setRemoteDescription(offer)")
            peer.setRemoteDescription(object : SimpleSdp() {
                override fun onSetSuccess() {
                    try {
                        if (closed.get()) return
                        val queued = synchronized(pendingIce) {
                            remoteSet = true
                            pendingIce.toList().also { pendingIce.clear() }
                        }
                        queued.forEach(::applyIce)
                        peer.createAnswer(object : SimpleSdp() {
                            override fun onCreateSuccess(description: SessionDescription) {
                                try {
                                    if (closed.get()) return
                                    peer.setLocalDescription(object : SimpleSdp() {
                                        override fun onSetSuccess() {
                                            signal(JSONObject().put("type", "rtc_answer").put("sdp", description.description))
                                            Diag.log("[WebRTC] answer 已发送")
                                        }
                                    }, description)
                                } catch (t: Throwable) {
                                    reportFailure("device apply answer failed: ${t.javaClass.simpleName}")
                                }
                            }
                        }, MediaConstraints())
                    } catch (t: Throwable) {
                        reportFailure("device create answer failed: ${t.javaClass.simpleName}")
                    }
                }
            }, SessionDescription(SessionDescription.Type.OFFER, sdp))
        } catch (t: Throwable) {
            reportFailure("device set offer failed: ${t.javaClass.simpleName}")
        }
    }

    fun addIce(message: JSONObject) {
        val candidate = IceCandidate(
            message.optString("sdpMid"), message.optInt("sdpMLineIndex"), message.optString("candidate"),
        )
        synchronized(pendingIce) {
            if (!remoteSet) {
                if (pendingIce.size < MAX_PENDING_ICE) pendingIce.add(candidate)
                return
            }
        }
        applyIce(candidate)
    }

    private fun applyIce(candidate: IceCandidate) {
        if (closed.get()) return
        runCatching { peer.addIceCandidate(candidate) }
            .onFailure { Log.w(TAG, "remote ICE candidate rejected", it) }
    }

    fun sendControl(text: String) {
        synchronized(channelLock) {
            if (closed.get()) return
            val channel = control ?: return
            if (!channelOpen(channel)) return
            runCatching { channel.send(DataChannel.Buffer(ByteBuffer.wrap(text.toByteArray(Charsets.UTF_8)), false)) }
        }
    }

    /** 发送一帧视频。RESYNC 表示链路落后、已丢帧，需要请求关键帧。 */
    fun sendVideo(streamId: Int, ptsUs: Long, key: Boolean, data: ByteArray): Offer {
        synchronized(channelLock) {
            val channel = video ?: return Offer.DROPPED
            if (!ready || !channelOpen(channel)) return Offer.DROPPED
            val id = frameIds.incrementAndGet()
            if (key) awaitingKey = false
            else if (awaitingKey) return Offer.DROPPED
            if (channel.bufferedAmount() > MAX_BUFFERED_BYTES) {
                awaitingKey = true
                return Offer.RESYNC
            }
            for (chunk in VideoChunker.chunk(id, streamId, ptsUs, key, data)) {
                if (!channel.send(DataChannel.Buffer(chunk, true))) {
                    awaitingKey = true
                    return Offer.RESYNC
                }
            }
            return Offer.QUEUED
        }
    }

    fun sendAudio(packet: ByteArray): Boolean {
        synchronized(channelLock) {
            val channel = audio ?: return false
            if (!ready || !channelOpen(channel)) return false
            if (channel.bufferedAmount() > MAX_AUDIO_BUFFERED_BYTES) return false
            return channel.send(DataChannel.Buffer(ByteBuffer.wrap(packet), true))
        }
    }

    fun sendFileText(text: String): Boolean = sendFileRaw(ByteBuffer.wrap(text.toByteArray(Charsets.UTF_8)), false)

    fun sendFileBytes(bytes: ByteArray, length: Int = bytes.size): Boolean =
        sendFileRaw(ByteBuffer.wrap(bytes, 0, length), true)

    private fun sendFileRaw(data: ByteBuffer, binary: Boolean): Boolean {
        // 热路径不查 channel.state()（逐片 native 调用）：ready 已含 file 通道打开，
        // 通道真关时 send 返回 false/抛错，调用方按断开处理。
        if (!ready) return false
        val channel = file ?: return false
        return runCatching { channel.send(DataChannel.Buffer(data, binary)) }.getOrDefault(false)
    }

    fun fileBufferedAmount(): Long {
        val channel = file ?: return 0
        return runCatching { channel.bufferedAmount() }.getOrDefault(0)
    }

    fun close() {
        if (!closed.compareAndSet(false, true)) return
        teardown.execute {
            val ctl: DataChannel?
            val vid: DataChannel?
            val aud: DataChannel?
            val fil: DataChannel?
            synchronized(channelLock) {
                ctl = control; control = null
                vid = video; video = null
                aud = audio; audio = null
                fil = file; file = null
            }
            for (ch in listOfNotNull(ctl, vid, aud, fil)) {
                runCatching { ch.unregisterObserver() }
                runCatching { ch.close() }
                runCatching { ch.dispose() }
            }
            runCatching { peer.close() }.onFailure { Log.w(TAG, "Could not close peer connection", it) }
            runCatching { peer.dispose() }.onFailure { Log.w(TAG, "Could not dispose peer connection", it) }
            refreshReady()
        }
    }

    private fun reportFailure(reason: String) {
        if (!closed.get()) signal(JSONObject().put("type", "rtc_error").put("reason", reason))
    }

    private open inner class SimpleSdp : SdpObserver {
        override fun onCreateSuccess(description: SessionDescription) {}
        override fun onSetSuccess() {}
        override fun onCreateFailure(error: String?) { reportFailure("device could not create SDP") }
        override fun onSetFailure(error: String?) { reportFailure("device could not apply SDP") }
    }

    companion object {
        private const val TAG = "BBcastRtc"
        private const val MAX_PENDING_ICE = 256
        private const val MAX_CONTROL_BYTES = 512 * 1024
        private const val MAX_FILE_CHUNK_BYTES = 256 * 1024
        const val MAX_BUFFERED_BYTES = 512 * 1024L
        const val MAX_AUDIO_BUFFERED_BYTES = 32 * 1024L
    }
}