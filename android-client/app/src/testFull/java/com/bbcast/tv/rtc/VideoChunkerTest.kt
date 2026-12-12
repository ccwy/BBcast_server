package com.bbcast.tv.rtc

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.nio.ByteBuffer

class VideoChunkerTest {
    @Test
    fun splitsAtPayloadLimitAndKeepsHeader() {
        val data = ByteArray(VideoChunker.MAX_PAYLOAD * 2 + 123) { (it % 251).toByte() }
        val chunks = VideoChunker.chunk(frameId = 7, streamId = 1, ptsUs = 9000, key = true, data = data)
        assertEquals(3, chunks.size)

        val rebuilt = ByteArray(data.size)
        var at = 0
        chunks.forEachIndexed { index, buffer ->
            val b = buffer.duplicate()
            assertEquals(VideoChunker.TYPE.toByte(), b.get())
            assertEquals(1, b.get().toInt() and 1)
            assertEquals(7, b.int)
            assertEquals(index, b.short.toInt())
            assertEquals(chunks.size, b.short.toInt())
            assertEquals(1, b.int)
            assertEquals(9000L, b.long)
            val payload = b.remaining()
            b.get(rebuilt, at, payload)
            at += payload
        }
        assertTrue(data.contentEquals(rebuilt))
    }

    @Test
    fun emptyFrameStillProducesOneChunk() {
        val chunks = VideoChunker.chunk(1, 1, 0, false, ByteArray(0))
        assertEquals(1, chunks.size)
        assertEquals(VideoChunker.HEADER, chunks[0].remaining())
    }
}