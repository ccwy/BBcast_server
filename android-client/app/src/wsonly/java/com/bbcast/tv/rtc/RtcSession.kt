package com.bbcast.tv.rtc

import android.content.Context
import com.bbcast.tv.AgentClient
import org.json.JSONObject

/**
 * 仅 WS 传输客户端（wsonly flavor）的 RtcSession 空实现。
 *
 * 该 flavor 不引入 WebRTC 依赖、不含 libjingle 原生库，所有实时媒体
 * （屏幕 H.264 / 看屏 JPEG / 音频 PCM16 / 相机 JPEG）一律经服务端 WSS 二进制中继。
 *
 * 为保证与 full flavor 的共享代码（AgentService/ScreenStreamer/AudioCapture/TvState）
 * 完全兼容、无需任何条件编译，这里保持与真 RtcSession 一致的方法签名：
 *   - videoActive() 恒 false → ScreenStreamer.emit() 永远走 WS
 *   - sendVideo()/sendAudio() 恒 false → 调用方自动回退 WS
 *   - sendConfig()/sendControl()/setVideoRoute()/attach()/onSignal() 空实现
 */
object RtcSession {
    @Volatile
    var ready: Boolean = false
        private set

    @Volatile
    var videoRoute: Boolean = false
        private set

    fun attach(
        ctx: Context,
        c: AgentClient,
        controlHandler: (JSONObject) -> Unit,
        fileHandler: (text: String?, bytes: ByteArray?) -> Unit,
        fileResetHandler: () -> Unit,
        keyFrameHandler: () -> Unit,
    ) {
        // no-op：wsonly flavor 无 WebRTC
    }

    fun detach() {}

    fun onSignal(data: JSONObject) {}

    fun setVideoRoute(useRtc: Boolean) {
        videoRoute = false
    }

    fun videoActive(): Boolean = false

    fun sendVideo(frame: ByteArray, key: Boolean): Boolean = false

    fun sendAudio(pcm: ByteArray, length: Int, sampleRate: Int, flags: Int = 0): Boolean = false

    fun sendConfig(codec: String, spsPpsBase64: String) {}

    fun sendControl(msg: JSONObject) {}

    fun sendFileText(text: String): Boolean = false

    fun sendFileBytes(bytes: ByteArray, length: Int = bytes.size): Boolean = false

    fun fileBufferedAmount(): Long = 0

    fun close() {
        ready = false
        videoRoute = false
    }
}
