package com.bbcast.tv.screenrecord

import java.io.ByteArrayOutputStream

/**
 * 服务端模式录屏帧协议（纯字节逻辑，无 Android 依赖，可 JVM 单测）：
 * 设备实时采集编码后逐帧上传，服务端内存封装成 MP4/GIF。
 *
 * 二进制帧 kind=5，24 字节头 + 载荷：
 *   [0]     kind = 5
 *   [1]     track：1=H264，2=AAC，3=JPEG
 *   [2]     flags：bit0=关键帧，bit1=编码配置
 *   [3]     channels（音频声道数，视频/JPEG 为 0）
 *   [4:12]  ptsUs int64 LE（相对录制开始）
 *   [12:14] width u16 LE
 *   [14:16] height u16 LE
 *   [16:20] sampleRate u32 LE（音频采样率，其余为 0）
 *   [20:24] durationUs u32 LE（本帧时长，配置帧为 0）
 * 载荷：视频配置 Annex-B SPS/PPS、视频样本 Annex-B；
 * 音频配置 AudioSpecificConfig、音频样本 raw AAC；GIF 为 JPEG。
 */
object ScreenRecordFrame {

    const val KIND = 5
    const val TRACK_H264 = 1
    const val TRACK_AAC = 2
    const val TRACK_JPEG = 3
    const val FLAG_KEY = 1
    const val FLAG_CONFIG = 2
    const val HEADER_SIZE = 24

    fun build(
        track: Int,
        flags: Int,
        channels: Int,
        ptsUs: Long,
        width: Int,
        height: Int,
        sampleRate: Int,
        durationUs: Long,
        payload: ByteArray,
    ): ByteArray {
        val out = ByteArray(HEADER_SIZE + payload.size)
        out[0] = KIND.toByte()
        out[1] = track.toByte()
        out[2] = flags.toByte()
        out[3] = channels.toByte()
        putLe64(out, 4, ptsUs)
        putLe16(out, 12, width)
        putLe16(out, 14, height)
        putLe32(out, 16, sampleRate.toLong())
        putLe32(out, 20, durationUs)
        System.arraycopy(payload, 0, out, HEADER_SIZE, payload.size)
        return out
    }

    /**
     * H.264 载荷归一为 Annex-B：已带起始码原样返回；AVCC 长度前缀
     * （4 字节大端长度逐 NAL）转起始码；裸 NAL 补起始码。
     * MediaCodec 多数输出 Annex-B，个别编码器 csd/样本为 AVCC/裸 NAL，
     * 不归一服务端封装会解不出 SPS/PPS。
     */
    fun annexB(data: ByteArray): ByteArray {
        if (data.isEmpty()) return data
        if (hasStartCode(data, 0)) return data
        // 尝试按 AVCC 解析：长度序列必须恰好消费全部字节才算数，
        // 否则是裸 NAL（首 4 字节凑巧像长度也不能误转）。
        val lengths = ArrayList<Int>()
        var off = 0
        while (off + 4 <= data.size) {
            val len = ((data[off].toInt() and 0xFF) shl 24) or
                ((data[off + 1].toInt() and 0xFF) shl 16) or
                ((data[off + 2].toInt() and 0xFF) shl 8) or
                (data[off + 3].toInt() and 0xFF)
            if (len <= 0 || len > data.size - off - 4) {
                lengths.clear()
                break
            }
            lengths.add(len)
            off += 4 + len
        }
        if (lengths.isNotEmpty() && off == data.size) {
            val out = ByteArrayOutputStream(data.size + lengths.size)
            var pos = 0
            for (len in lengths) {
                out.write(byteArrayOf(0, 0, 0, 1))
                out.write(data, pos + 4, len)
                pos += 4 + len
            }
            return out.toByteArray()
        }
        return byteArrayOf(0, 0, 0, 1) + data
    }

    /** 视频配置：csd-0(SPS)/csd-1(PPS) 分别归一后拼接成 Annex-B SPS/PPS。 */
    fun annexBConfig(vararg parts: ByteArray?): ByteArray {
        val out = ByteArrayOutputStream()
        for (part in parts) {
            if (part != null && part.isNotEmpty()) out.write(annexB(part))
        }
        return out.toByteArray()
    }

    private fun hasStartCode(data: ByteArray, off: Int): Boolean {
        if (data.size - off >= 4 &&
            data[off].toInt() == 0 && data[off + 1].toInt() == 0 &&
            data[off + 2].toInt() == 0 && data[off + 3].toInt() == 1
        ) return true
        return data.size - off >= 3 &&
            data[off].toInt() == 0 && data[off + 1].toInt() == 0 &&
            data[off + 2].toInt() == 1
    }

    private fun putLe16(out: ByteArray, off: Int, v: Int) {
        out[off] = (v and 0xFF).toByte()
        out[off + 1] = ((v ushr 8) and 0xFF).toByte()
    }

    private fun putLe32(out: ByteArray, off: Int, v: Long) {
        for (i in 0 until 4) out[off + i] = ((v ushr (8 * i)) and 0xFF).toByte()
    }

    private fun putLe64(out: ByteArray, off: Int, v: Long) {
        for (i in 0 until 8) out[off + i] = ((v ushr (8 * i)) and 0xFF).toByte()
    }
}
