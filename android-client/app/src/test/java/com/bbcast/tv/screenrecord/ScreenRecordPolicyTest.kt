package com.bbcast.tv.screenrecord

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.ByteArrayOutputStream

class ScreenRecordPolicyTest {

    private fun settings(
        mode: ScreenRecordPolicy.Mode = ScreenRecordPolicy.Mode.CLIENT,
        format: ScreenRecordPolicy.Format = ScreenRecordPolicy.Format.MP4,
        channel: ScreenRecordPolicy.Channel = ScreenRecordPolicy.Channel.PROJECTION,
        soundSource: ScreenRecordPolicy.AudioSource = ScreenRecordPolicy.AudioSource.NONE,
    ) = ScreenRecordPolicy.Settings(mode, format, channel, soundSource, "test")

    @Test
    fun onlyClientAndServerModesParse() {
        assertEquals(ScreenRecordPolicy.Mode.CLIENT,
            ScreenRecordPolicy.parse("client", "mp4", "projection", "none", false, "t")?.mode)
        assertEquals(ScreenRecordPolicy.Mode.SERVER,
            ScreenRecordPolicy.parse("server", "mp4", "projection", "none", false, "t")?.mode)
        // 设备端保存相册模式已删除，不再解析。
        assertNull(ScreenRecordPolicy.parse("device", "mp4", "projection", "none", false, "t"))
        assertNull(ScreenRecordPolicy.parse("", "mp4", "projection", "none", false, "t"))
    }

    @Test
    fun gifWithSoundRejectedBothModes() {
        for (mode in ScreenRecordPolicy.Mode.values()) {
            for (src in listOf(
                ScreenRecordPolicy.AudioSource.SHELL,
                ScreenRecordPolicy.AudioSource.SCREEN,
            )) {
                val d = ScreenRecordPolicy.decide(34,
                    settings(mode, ScreenRecordPolicy.Format.GIF, soundSource = src))
                assertTrue(d is ScreenRecordPolicy.Decision.Reject)
            }
        }
    }

    @Test
    fun soundSourceParseAndLegacySoundMapping() {
        fun parsed(soundSource: String, sound: Boolean) =
            ScreenRecordPolicy.parse("server", "mp4", "adb", soundSource, sound, "t")
                ?.soundSource
        assertEquals(ScreenRecordPolicy.AudioSource.NONE, parsed("none", true))
        assertEquals(ScreenRecordPolicy.AudioSource.SHELL, parsed("shell", false))
        assertEquals(ScreenRecordPolicy.AudioSource.SCREEN, parsed("screen", false))
        // 旧 sound 布尔兼容：true 映射 screen、false 映射 none。
        assertEquals(ScreenRecordPolicy.AudioSource.SCREEN, parsed("", true))
        assertEquals(ScreenRecordPolicy.AudioSource.NONE, parsed("", false))
        assertNull(parsed("mic", true))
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
    fun screenSoundNeedsAndroid10ShellNeedsAndroid11() {
        for (mode in ScreenRecordPolicy.Mode.values()) {
            for (channel in ScreenRecordPolicy.Channel.values()) {
                // screen：Android 10+ 可用，以下明确拒绝（不冒充麦克风）。
                val screenOk = ScreenRecordPolicy.decide(29, settings(
                    mode, channel = channel,
                    soundSource = ScreenRecordPolicy.AudioSource.SCREEN))
                if (channel == ScreenRecordPolicy.Channel.ACCESSIBILITY) {
                    // 无障碍通道本身需 Android 11+，SDK 29 先被通道门槛拒绝。
                    assertTrue(screenOk is ScreenRecordPolicy.Decision.Reject)
                } else {
                    assertEquals(ScreenRecordPolicy.AudioSource.SCREEN,
                        (screenOk as ScreenRecordPolicy.Decision.Ok).plan.audioSource)
                }
                assertTrue(ScreenRecordPolicy.decide(28, settings(
                    mode, channel = channel,
                    soundSource = ScreenRecordPolicy.AudioSource.SCREEN))
                    is ScreenRecordPolicy.Decision.Reject)
                // shell：Android 11+ 可用，以下明确拒绝（不切换 screen）。
                val shellOk = ScreenRecordPolicy.decide(30, settings(
                    mode, channel = channel,
                    soundSource = ScreenRecordPolicy.AudioSource.SHELL))
                assertEquals(ScreenRecordPolicy.AudioSource.SHELL,
                    (shellOk as ScreenRecordPolicy.Decision.Ok).plan.audioSource)
                assertTrue(ScreenRecordPolicy.decide(29, settings(
                    mode, channel = channel,
                    soundSource = ScreenRecordPolicy.AudioSource.SHELL))
                    is ScreenRecordPolicy.Decision.Reject)
                // 无声低版本不受声音门槛影响（无障碍通道门槛除外）。
                val none = ScreenRecordPolicy.decide(23, settings(mode, channel = channel))
                if (channel == ScreenRecordPolicy.Channel.ACCESSIBILITY) {
                    assertTrue(none is ScreenRecordPolicy.Decision.Reject)
                } else {
                    assertEquals(ScreenRecordPolicy.AudioSource.NONE,
                        (none as ScreenRecordPolicy.Decision.Ok).plan.audioSource)
                }
            }
        }
    }

    @Test
    fun frameIntervalsByModeAndChannel() {
        fun interval(s: ScreenRecordPolicy.Settings) =
            (ScreenRecordPolicy.decide(34, s) as ScreenRecordPolicy.Decision.Ok)
                .plan.frameIntervalMs
        // ADB 客户端 MP4 走 screenrecord 进程不轮询，服务端 MP4 帧喂编码器轮询。
        assertEquals(0L, interval(settings(channel = ScreenRecordPolicy.Channel.ADB)))
        assertEquals(333L, interval(settings(
            ScreenRecordPolicy.Mode.SERVER, channel = ScreenRecordPolicy.Channel.ADB)))
        assertEquals(333L, interval(settings(
            format = ScreenRecordPolicy.Format.GIF,
            channel = ScreenRecordPolicy.Channel.ADB)))
        assertEquals(0L, interval(settings(ScreenRecordPolicy.Mode.SERVER)))
        assertEquals(200L, interval(settings(
            ScreenRecordPolicy.Mode.SERVER, ScreenRecordPolicy.Format.GIF)))
        assertEquals(1100L, interval(settings(
            ScreenRecordPolicy.Mode.SERVER,
            channel = ScreenRecordPolicy.Channel.ACCESSIBILITY)))
    }

    @Test
    fun adbClientMp4FileAccessBySdk() {
        fun access(sdk: Int, s: ScreenRecordPolicy.Settings) =
            (ScreenRecordPolicy.decide(sdk, s) as ScreenRecordPolicy.Decision.Ok)
                .plan.adbMp4FileAccess
        val adbClientMp4 = settings(channel = ScreenRecordPolicy.Channel.ADB)
        // Android 11+ 分区存储：shell 新建文件归 shell 所有，应用
        // 打开读可能被拒（安卓 14 extractor 失败），须预创建归属。
        for (sdk in listOf(30, 31, 34)) {
            assertEquals(ScreenRecordPolicy.AdbMp4FileAccess.APP_OWNED,
                access(sdk, adbClientMp4))
        }
        // Android 10 及以下直读，不走预创建/复制。
        for (sdk in listOf(23, 28, 29)) {
            assertEquals(ScreenRecordPolicy.AdbMp4FileAccess.DIRECT,
                access(sdk, adbClientMp4))
        }
        // 服务端模式/GIF/其他通道不写 shell 文件，恒 DIRECT。
        assertEquals(ScreenRecordPolicy.AdbMp4FileAccess.DIRECT,
            access(34, settings(ScreenRecordPolicy.Mode.SERVER,
                channel = ScreenRecordPolicy.Channel.ADB)))
        assertEquals(ScreenRecordPolicy.AdbMp4FileAccess.DIRECT,
            access(34, settings(format = ScreenRecordPolicy.Format.GIF,
                channel = ScreenRecordPolicy.Channel.ADB)))
        assertEquals(ScreenRecordPolicy.AdbMp4FileAccess.DIRECT,
            access(34, settings()))
    }

    @Test
    fun serverFrameHeaderLayout() {
        val payload = byteArrayOf(0x11, 0x22, 0x33)
        val frame = ScreenRecordFrame.build(
            track = ScreenRecordFrame.TRACK_H264,
            flags = ScreenRecordFrame.FLAG_KEY,
            channels = 0,
            ptsUs = 0x0102030405060708L,
            width = 1280, height = 720,
            sampleRate = 0, durationUs = 33333,
            payload = payload,
        )
        assertEquals(24 + 3, frame.size)
        assertEquals(5, frame[0].toInt())
        assertEquals(1, frame[1].toInt())
        assertEquals(1, frame[2].toInt())
        assertEquals(0, frame[3].toInt())
        // ptsUs int64 LE
        assertArrayEquals(
            byteArrayOf(0x08, 0x07, 0x06, 0x05, 0x04, 0x03, 0x02, 0x01),
            frame.copyOfRange(4, 12))
        // width/height u16 LE
        assertArrayEquals(byteArrayOf(0x00, 0x05), frame.copyOfRange(12, 14))
        assertArrayEquals(byteArrayOf(0xD0.toByte(), 0x02), frame.copyOfRange(14, 16))
        // sampleRate u32 LE = 0，durationUs u32 LE = 33333 = 0x8235
        assertArrayEquals(byteArrayOf(0, 0, 0, 0), frame.copyOfRange(16, 20))
        assertArrayEquals(byteArrayOf(0x35, 0x82.toByte(), 0, 0), frame.copyOfRange(20, 24))
        assertArrayEquals(payload, frame.copyOfRange(24, frame.size))
    }

    @Test
    fun serverAudioConfigFrameLayout() {
        val asc = byteArrayOf(0x12, 0x08)
        val frame = ScreenRecordFrame.build(
            track = ScreenRecordFrame.TRACK_AAC,
            flags = ScreenRecordFrame.FLAG_CONFIG,
            channels = 1, ptsUs = 0, width = 0, height = 0,
            sampleRate = 44100, durationUs = 0, payload = asc,
        )
        assertEquals(5, frame[0].toInt())
        assertEquals(2, frame[1].toInt())
        assertEquals(2, frame[2].toInt())
        assertEquals(1, frame[3].toInt())
        // 44100 = 0xAC44 u32 LE
        assertArrayEquals(byteArrayOf(0x44, 0xAC.toByte(), 0, 0), frame.copyOfRange(16, 20))
        assertArrayEquals(asc, frame.copyOfRange(24, frame.size))
    }

    @Test
    fun annexBNormalization() {
        // 已是 Annex-B 原样
        val annexB = byteArrayOf(0, 0, 0, 1, 0x67, 0x42, 0, 0, 0, 1, 0x68, 0xCE.toByte())
        assertArrayEquals(annexB, ScreenRecordFrame.annexB(annexB))
        // AVCC 长度前缀转起始码
        val avcc = byteArrayOf(0, 0, 0, 2, 0x67, 0x42, 0, 0, 0, 1, 0x68)
        assertArrayEquals(
            byteArrayOf(0, 0, 0, 1, 0x67, 0x42, 0, 0, 0, 1, 0x68),
            ScreenRecordFrame.annexB(avcc))
        // 裸 NAL 补起始码
        assertArrayEquals(
            byteArrayOf(0, 0, 0, 1, 0x67, 0x42),
            ScreenRecordFrame.annexB(byteArrayOf(0x67, 0x42)))
        // 配置拼接：SPS/PPS 分别归一
        assertArrayEquals(
            byteArrayOf(0, 0, 0, 1, 0x67, 0x42, 0, 0, 0, 1, 0x68),
            ScreenRecordFrame.annexBConfig(
                byteArrayOf(0x67, 0x42), byteArrayOf(0, 0, 0, 1, 0x68)))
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
