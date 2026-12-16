package com.bbcast.tv

import android.media.MediaCodec
import android.media.MediaFormat
import java.nio.ByteBuffer

/**
 * 实时对讲下行：浏览器 AAC-LC 裸帧（WebCodecs 编码）→ MediaCodec 解码 → PCM 写扬声器。
 * 浏览器不支持 WebCodecs 编码时仍发 PCM，走 [AudioPlayer] 直写，不经这里。
 */
object AacTalkDecoder {
    private var codec: MediaCodec? = null
    private var sampleRate = 0
    private var ptsUs = 0L

    @Synchronized
    fun write(frame: ByteArray, sr: Int) {
        if (frame.isEmpty()) return
        val c = ensure(sr) ?: return
        try {
            var idx = c.dequeueInputBuffer(20_000)
            if (idx < 0) { drain(c); idx = c.dequeueInputBuffer(20_000) }
            if (idx < 0) return
            val buf = c.getInputBuffer(idx) ?: return
            buf.clear()
            buf.put(frame, 0, minOf(frame.size, buf.capacity()))
            c.queueInputBuffer(idx, 0, minOf(frame.size, buf.capacity()), ptsUs, 0)
            ptsUs += 1024L * 1_000_000L / sr
        } catch (e: Exception) {
            Diag.log("[通话] AAC 解码喂帧失败：${e.message}")
            stopLocked()
            return
        }
        drain(c)
    }

    private fun drain(c: MediaCodec) {
        val info = MediaCodec.BufferInfo()
        while (true) {
            val idx = try { c.dequeueOutputBuffer(info, 0) } catch (_: Exception) { return }
            if (idx < 0) return
            try {
                val buf = c.getOutputBuffer(idx)
                if (buf != null && info.size > 0) {
                    buf.position(info.offset)
                    buf.limit(info.offset + info.size)
                    val pcm = ByteArray(info.size)
                    buf.get(pcm)
                    AudioPlayer.write(pcm, sampleRate)
                }
            } catch (_: Exception) {
            } finally {
                try { c.releaseOutputBuffer(idx, false) } catch (_: Exception) {}
            }
        }
    }

    private fun ensure(sr: Int): MediaCodec? {
        val old = codec
        if (old != null && sampleRate == sr) return old
        stopLocked()
        val format = MediaFormat.createAudioFormat(MediaFormat.MIMETYPE_AUDIO_AAC, sr, 1)
        // csd-0 = AudioSpecificConfig：AAC-LC + 采样率索引 + 单声道
        val idx = when (sr) {
            96000 -> 0; 88200 -> 1; 64000 -> 2; 48000 -> 3; 44100 -> 4; 32000 -> 5
            24000 -> 6; 22050 -> 7; 16000 -> 8; 12000 -> 9; 11025 -> 10; else -> 11
        }
        val v = (2 shl 11) or (idx shl 7) or (1 shl 3)
        format.setByteBuffer("csd-0", ByteBuffer.wrap(byteArrayOf((v shr 8).toByte(), v.toByte())))
        var created: MediaCodec? = null
        val c = try {
            created = MediaCodec.createDecoderByType(MediaFormat.MIMETYPE_AUDIO_AAC)
            created.configure(format, null, null, 0)
            created.start()
            created
        } catch (e: Exception) {
            // configure/start 失败也要 release 已创建的解码器，否则泄漏实例
            try { created?.release() } catch (_: Exception) {}
            Diag.log("[通话] AAC 解码器初始化失败：${e.message}")
            return null
        }
        codec = c
        sampleRate = sr
        ptsUs = 0
        Diag.log("[通话] AAC 解码就绪 采样率=$sr")
        return c
    }

    @Synchronized
    fun stop() = stopLocked()

    private fun stopLocked() {
        val c = codec
        codec = null
        sampleRate = 0
        ptsUs = 0
        try { c?.stop() } catch (_: Exception) {}
        try { c?.release() } catch (_: Exception) {}
    }
}
