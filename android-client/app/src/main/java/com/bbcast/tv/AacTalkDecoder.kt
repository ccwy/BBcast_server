package com.bbcast.tv

import android.media.MediaCodec
import android.media.MediaFormat
import java.nio.ByteBuffer

/**
 * 实时对讲下行：浏览器 AAC-LC 裸帧（WebCodecs 编码）→ MediaCodec 解码 → PCM 写扬声器。
 * 多方对讲按 slot 分路解码（媒体帧 flags bits1-3）：每位参与者一条
 * AAC 流一个解码器，多路帧交错到达不串音；解出 PCM 按同 slot 播放。
 * 浏览器不支持 WebCodecs 编码时仍发 PCM，走 [AudioPlayer] 直写，不经这里。
 */
object AacTalkDecoder {
    private class Lane {
        var codec: MediaCodec? = null
        var sampleRate = 0
        var ptsUs = 0L
    }

    private val lanes = HashMap<Int, Lane>()

    @Synchronized
    fun write(frame: ByteArray, sr: Int, slot: Int = 0) {
        if (frame.isEmpty()) return
        val lane = lanes.getOrPut(slot) { Lane() }
        val c = ensure(lane, sr, slot) ?: return
        try {
            var idx = c.dequeueInputBuffer(20_000)
            if (idx < 0) { drain(lane, slot); idx = c.dequeueInputBuffer(20_000) }
            if (idx < 0) return
            val buf = c.getInputBuffer(idx) ?: return
            buf.clear()
            buf.put(frame, 0, minOf(frame.size, buf.capacity()))
            c.queueInputBuffer(idx, 0, minOf(frame.size, buf.capacity()), lane.ptsUs, 0)
            lane.ptsUs += 1024L * 1_000_000L / sr
        } catch (e: Exception) {
            Diag.log("[通话] AAC 解码喂帧失败 slot=$slot：${e.message}")
            stopLaneLocked(lane)
            return
        }
        drain(lane, slot)
    }

    private fun drain(lane: Lane, slot: Int) {
        val c = lane.codec ?: return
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
                    AudioPlayer.write(pcm, lane.sampleRate, slot)
                }
            } catch (_: Exception) {
            } finally {
                try { c.releaseOutputBuffer(idx, false) } catch (_: Exception) {}
            }
        }
    }

    private fun ensure(lane: Lane, sr: Int, slot: Int): MediaCodec? {
        val old = lane.codec
        if (old != null && lane.sampleRate == sr) return old
        stopLaneLocked(lane)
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
            Diag.log("[通话] AAC 解码器初始化失败 slot=$slot：${e.message}")
            return null
        }
        lane.codec = c
        lane.sampleRate = sr
        lane.ptsUs = 0
        Diag.log("[通话] AAC 解码就绪 slot=$slot 采样率=$sr")
        return c
    }

    /** 任一参与者结束对讲：停全部路解码器。 */
    @Synchronized
    fun stop() {
        for (lane in lanes.values) stopLaneLocked(lane)
        lanes.clear()
    }

    private fun stopLaneLocked(lane: Lane) {
        val c = lane.codec
        lane.codec = null
        lane.sampleRate = 0
        lane.ptsUs = 0
        try { c?.stop() } catch (_: Exception) {}
        try { c?.release() } catch (_: Exception) {}
    }
}
