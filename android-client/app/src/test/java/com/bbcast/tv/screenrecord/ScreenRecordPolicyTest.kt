package com.bbcast.tv.screenrecord

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.ByteArrayOutputStream

class ScreenRecordPolicyTest {

    private fun settings(
        format: ScreenRecordPolicy.Format = ScreenRecordPolicy.Format.MP4,
        channel: ScreenRecordPolicy.Channel = ScreenRecordPolicy.Channel.PROJECTION,
        sound: Boolean = false,
    ) = ScreenRecordPolicy.Settings(
        ScreenRecordPolicy.Mode.CLIENT, format, channel, sound, "test")

    @Test
    fun gifWithSoundRejected() {
        val d = ScreenRecordPolicy.decide(34,
            settings(ScreenRecordPolicy.Format.GIF, sound = true))
        assertTrue(d is ScreenRecordPolicy.Decision.Reject)
    }

    @Test
    fun accessibilityBelowAndroid11Rejected() {
        val d = ScreenRecordPolicy.decide(29,
            settings(channel = ScreenRecordPolicy.Channel.ACCESSIBILITY))
        assertTrue(d is ScreenRecordPolicy.Decision.Reject)
        val ok = ScreenRecordPolicy.decide(30,
            settings(channel = ScreenRecordPolicy.Channel.ACCESSIBILITY))
        assertTrue(ok is ScreenRecordPolicy.Decision.Ok)
    }

    @Test
    fun projectionSoundInternalOnAndroid10MicBelow() {
        val internal = ScreenRecordPolicy.decide(29, settings(sound = true))
            as ScreenRecordPolicy.Decision.Ok
        assertEquals(ScreenRecordPolicy.AudioSource.INTERNAL, internal.plan.audioSource)
        val mic = ScreenRecordPolicy.decide(28, settings(sound = true))
            as ScreenRecordPolicy.Decision.Ok
        assertEquals(ScreenRecordPolicy.AudioSource.MIC, mic.plan.audioSource)
    }

    @Test
    fun adbSoundIsMicAndNoSoundIsNone() {
        val mic = ScreenRecordPolicy.decide(34,
            settings(channel = ScreenRecordPolicy.Channel.ADB, sound = true))
            as ScreenRecordPolicy.Decision.Ok
        assertEquals(ScreenRecordPolicy.AudioSource.MIC, mic.plan.audioSource)
        val none = ScreenRecordPolicy.decide(34, settings())
            as ScreenRecordPolicy.Decision.Ok
        assertEquals(ScreenRecordPolicy.AudioSource.NONE, none.plan.audioSource)
    }

    @Test
    fun gifEncoderProducesValidHeaderAndTrailer() {
        val out = ByteArrayOutputStream()
        val enc = GifEncoder(out, 4, 3)
        enc.addFrame(IntArray(12) { 0xFF336699.toInt() }, 200)
        enc.addFrame(IntArray(12) { 0xFFFF0000.toInt() }, 200)
        enc.finish()
        val bytes = out.toByteArray()
        assertEquals("GIF89a", String(bytes.copyOfRange(0, 6), Charsets.US_ASCII))
        assertEquals(0x3B, bytes.last().toInt() and 0xFF)
        assertTrue(bytes.size > 800)
    }
}
