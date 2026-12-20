package com.bbcast.tv

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import kotlin.concurrent.thread

/**
 * 实时对话：把浏览器麦克风 PCM16 通过 AudioTrack 播放到设备扬声器。
 * 多方对讲按 slot 分路（媒体帧 flags bits1-3，服务端按参与者分配）：
 * 每路一条 AudioTrack，系统混音，多人同时说话互通不串音。
 * 某路连续 2 秒没有新数据就自动释放该路，避免网页异常断开后占着输出。
 */
object AudioPlayer {
    private class Lane(var sampleRate: Int = 44100) {
        var track: AudioTrack? = null
        var lastWrite = 0L
    }

    private val lanes = HashMap<Int, Lane>()
    private var watchdog: Thread? = null
    /** 看门狗开关（Watchdogs.apply / Agent 启动时同步）：关则 2 秒无音频不自动释放扬声器 */
    @Volatile private var watchdogEnabled = true

    @Synchronized
    fun setWatchdogEnabled(on: Boolean) {
        watchdogEnabled = on
        if (on && lanes.values.any { it.track != null } && watchdog == null) startWatchdogLocked()
    }

    private fun startWatchdogLocked() {
        watchdog = thread(name = "bbcast-audio-out-watchdog") {
            while (true) {
                try { Thread.sleep(500) } catch (_: InterruptedException) { synchronized(this@AudioPlayer) { watchdog = null }; return@thread }
                synchronized(this@AudioPlayer) {
                    if (!watchdogEnabled || lanes.values.none { it.track != null }) {
                        watchdog = null
                        return@thread
                    }
                    val now = System.currentTimeMillis()
                    for ((slot, lane) in lanes) {
                        if (lane.track != null && now - lane.lastWrite > 2000) {
                            Diag.log("[通话] 2 秒无音频，自动释放设备扬声器 slot=$slot")
                            closeLaneLocked(lane)
                        }
                    }
                }
            }
        }
    }

    @Synchronized
    fun write(pcm: ByteArray, sr: Int = 44100, slot: Int = 0) {
        if (pcm.isEmpty()) return
        val lane = lanes.getOrPut(slot) { Lane(sr) }
        if (sr != lane.sampleRate) {
            closeLaneLocked(lane)
            lane.sampleRate = sr
        }
        val t = ensure(lane, slot) ?: return
        lane.lastWrite = System.currentTimeMillis()
        try { t.write(pcm, 0, pcm.size, AudioTrack.WRITE_BLOCKING) } catch (e: Exception) {
            Diag.log("[通话] 播放失败 slot=$slot：${e.message}")
            closeLaneLocked(lane)
        }
    }

    /** 任一参与者结束对讲：停全部路扬声器播放。 */
    @Synchronized
    fun stop() {
        for (lane in lanes.values) closeLaneLocked(lane)
        lanes.clear()
    }

    private fun ensure(lane: Lane, slot: Int): AudioTrack? {
        val old = lane.track
        if (old != null && old.playState == AudioTrack.PLAYSTATE_PLAYING) return old
        closeLaneLocked(lane)
        val min = AudioTrack.getMinBufferSize(lane.sampleRate, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT)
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
                        .setSampleRate(lane.sampleRate)
                        .setChannelMask(AudioFormat.CHANNEL_OUT_MONO)
                        .build()
                )
                .setBufferSizeInBytes(buf)
                .setTransferMode(AudioTrack.MODE_STREAM)
                .build()
        } catch (e: Exception) {
            Diag.log("[通话] AudioTrack 初始化失败 slot=$slot：${e.message}")
            return null
        }
        try { t.play() } catch (e: Exception) {
            try { t.release() } catch (_: Exception) {}
            Diag.log("[通话] AudioTrack 启动失败 slot=$slot：${e.message}")
            return null
        }
        lane.track = t
        Diag.log("[通话] 开始播放设备扬声器 slot=$slot 采样率=${lane.sampleRate}")
        lane.lastWrite = System.currentTimeMillis()
        if (watchdogEnabled && watchdog == null) startWatchdogLocked()
        return t
    }

    private fun closeLaneLocked(lane: Lane) {
        val t = lane.track
        lane.track = null
        try { if (t != null && t.playState == AudioTrack.PLAYSTATE_PLAYING) t.stop() } catch (_: Exception) {}
        try { t?.release() } catch (_: Exception) {}
    }
}
