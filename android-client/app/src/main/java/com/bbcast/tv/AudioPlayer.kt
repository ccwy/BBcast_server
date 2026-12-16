package com.bbcast.tv

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import kotlin.concurrent.thread

/**
 * 实时对话：把浏览器麦克风 PCM16 通过 AudioTrack 播放到设备扬声器。
 * 连续 2 秒没有新数据就自动释放，避免网页异常断开后一直占着音频输出。
 */
object AudioPlayer {
    private var sampleRate = 44100
    private var track: AudioTrack? = null
    private var lastWrite = 0L
    private var watchdog: Thread? = null
    /** 看门狗开关（Watchdogs.apply / Agent 启动时同步）：关则 2 秒无音频不自动释放扬声器 */
    @Volatile private var watchdogEnabled = true

    @Synchronized
    fun setWatchdogEnabled(on: Boolean) {
        watchdogEnabled = on
        if (on && track != null && watchdog == null) startWatchdogLocked()
    }

    private fun startWatchdogLocked() {
        watchdog = thread(name = "bbcast-audio-out-watchdog") {
            while (true) {
                Thread.sleep(500)
                synchronized(this@AudioPlayer) {
                    if (track == null || !watchdogEnabled) { watchdog = null; return@thread }
                    if (System.currentTimeMillis() - lastWrite > 2000) {
                        Diag.log("[通话] 2 秒无音频，自动释放设备扬声器")
                        closeLocked()
                        watchdog = null
                        return@thread
                    }
                }
            }
        }
    }

    @Synchronized
    fun write(pcm: ByteArray, sr: Int = 44100) {
        if (pcm.isEmpty()) return
        if (sr != sampleRate) {
            closeLocked()
            sampleRate = sr
        }
        val t = ensure()
        if (t == null) return
        lastWrite = System.currentTimeMillis()
        try { t.write(pcm, 0, pcm.size, AudioTrack.WRITE_BLOCKING) } catch (e: Exception) {
            Diag.log("[通话] 播放失败：${e.message}")
            closeLocked()
        }
    }

    @Synchronized
    fun stop() {
        closeLocked()
    }

    private fun ensure(): AudioTrack? {
        val old = track
        if (old != null && old.playState == AudioTrack.PLAYSTATE_PLAYING) return old
        closeLocked()
        val min = AudioTrack.getMinBufferSize(sampleRate, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (min > 0) min * 4 else 16384
        val t = try {
            AudioTrack.Builder()
                .setAudioAttributes(
                    AudioAttributes.Builder()
                        .setUsage(AudioAttributes.USAGE_MEDIA)
                        .setContentType(AudioAttributes.CONTENT_TYPE_SPEECH)
                        .build()
                )
                .setAudioFormat(
                    AudioFormat.Builder()
                        .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                        .setSampleRate(sampleRate)
                        .setChannelMask(AudioFormat.CHANNEL_OUT_MONO)
                        .build()
                )
                .setBufferSizeInBytes(buf)
                .setTransferMode(AudioTrack.MODE_STREAM)
                .build()
        } catch (e: Exception) {
            Diag.log("[通话] AudioTrack 初始化失败：${e.message}")
            return null
        }
        try { t.play() } catch (e: Exception) {
            try { t.release() } catch (_: Exception) {}
            Diag.log("[通话] AudioTrack 启动失败：${e.message}")
            return null
        }
        track = t
        Diag.log("[通话] 开始播放设备扬声器 采样率=$sampleRate")
        lastWrite = System.currentTimeMillis()
        if (watchdogEnabled && watchdog == null) startWatchdogLocked()
        return t
    }

    private fun closeLocked() {
        val t = track
        track = null
        try { if (t != null && t.playState == AudioTrack.PLAYSTATE_PLAYING) t.stop() } catch (_: Exception) {}
        try { t?.release() } catch (_: Exception) {}
    }
}
