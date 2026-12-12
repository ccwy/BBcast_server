package com.bbcast.tv.rtc

import java.nio.ByteBuffer

/**
 * WebRTC video DataChannel 上的一帧格式（移植自 DD-Remote）：
 *
 * `0x03, flags(bit0=关键帧), frameId u32, index u16, count u16, streamId u32, ptsUs i64` 大端，
 * 其后是最多 [MAX_PAYLOAD] 字节的 H.264 Annex-B 负载。
 *
 * 每帧最多切成 [MAX_PAYLOAD] 字节的小消息，避免单个 UDP 包丢失放大成整帧丢失。
 * 即使发送端主动丢帧，frameId 也递增，浏览器能看到编号缺口并主动请求关键帧。
 */
object VideoChunker {
    const val TYPE = 0x03
    const val HEADER = 22

    // RFC 8831 建议 SCTP DataChannel 单条消息不超过 16 KiB。
    const val MAX_PAYLOAD = 15_000

    fun chunk(frameId: Int, streamId: Int, ptsUs: Long, key: Boolean, data: ByteArray): List<ByteBuffer> {
        val count = maxOf(1, (data.size + MAX_PAYLOAD - 1) / MAX_PAYLOAD)
        require(count <= 0xFFFF) { "frame too large: ${data.size}" }
        return List(count) { index ->
            val from = index * MAX_PAYLOAD
            val length = minOf(MAX_PAYLOAD, data.size - from).coerceAtLeast(0)
            ByteBuffer.allocate(HEADER + length).apply {
                put(TYPE.toByte())
                put((if (key) 1 else 0).toByte())
                putInt(frameId)
                putShort(index.toShort())
                putShort(count.toShort())
                putInt(streamId)
                putLong(ptsUs)
                put(data, from, length)
                flip()
            }
        }
    }
}