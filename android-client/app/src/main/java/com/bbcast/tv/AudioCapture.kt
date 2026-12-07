package com.bbcast.tv

import android.content.Context
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.media.MediaRecorder
import android.media.projection.MediaProjection
import android.os.Build
import android.util.Base64
import kotlin.concurrent.thread

/**
 * 音频采集：内置播放声音（系统内录，API29+，复用 MediaProjection 的 playback capture）或麦克风。
 * 采集 PCM16 单声道 44.1k，Base64 经 [AgentClient.sendAudio] 发到服务端 → 浏览器 WebAudio 播放。
 * 由服务端下发 audio_start(source) / audio_stop 控制。
 */
object AudioCapture {
    private const val SR = 44100
    @Volatile private var rec: AudioRecord? = null
    @Volatile private var running = false
    private var th: Thread? = null
    @Volatile var source: String = "mic"
        private set

    fun isRunning(): Boolean = running

    fun start(ctx: Context, client: AgentClient, src: String): Boolean {
        stop()
        source = if (src == "internal") "internal" else "mic"
        val minBuf = try { AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT) } catch (e: Exception) { -1 }
        val bufSize = if (minBuf > 0) minBuf * 2 else 8192
        val record: AudioRecord? = try {
            if (source == "internal" && Build.VERSION.SDK_INT >= 29) {
                val proj: MediaProjection = ScreenCaptureService.currentProjection()
                    ?: return false // 内录需要先开启屏幕共享（拿 MediaProjection）
                val cfg = AudioPlaybackCaptureConfiguration.Builder(proj)
                    .addMatchingUsage(AudioAttributes.USAGE_MEDIA)
                    .addMatchingUsage(AudioAttributes.USAGE_GAME)
                    .addMatchingUsage(AudioAttributes.USAGE_UNKNOWN)
                    .build()
                AudioRecord.Builder()
                    .setAudioFormat(
                        AudioFormat.Builder()
                            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                            .setSampleRate(SR)
                            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                            .build()
                    )
                    .setBufferSizeInBytes(bufSize)
                    .setAudioPlaybackCaptureConfig(cfg)
                    .build()
            } else {
                AudioRecord(MediaRecorder.AudioSource.MIC, SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT, bufSize)
            }
        } catch (e: Exception) {
            Diag.log("AudioRecord 创建失败：${e.message}")
            null
        }
        if (record == null || record.state != AudioRecord.STATE_INITIALIZED) {
            Diag.log("AudioRecord 未初始化（可能未授予麦克风权限）")
            try { record?.release() } catch (_: Exception) {}
            return false
        }
        rec = record
        running = true
        try {
            record.startRecording()
        } catch (e: Exception) {
            Diag.log("startRecording 失败：${e.message}")
            running = false
            try { record.release() } catch (_: Exception) {}
            rec = null
            return false
        }
        th = thread {
            val buf = ByteArray(2048)
            while (running) {
                val n = try { record.read(buf, 0, buf.size) } catch (e: Exception) { -1 }
                if (n > 0) {
                    val b64 = Base64.encodeToString(buf.copyOf(n), Base64.NO_WRAP)
                    client.sendAudio(b64, SR)
                } else if (n < 0) {
                    break
                }
            }
        }
        Diag.log("音频采集启动 source=$source")
        return true
    }

    fun stop() {
        running = false
        try { rec?.stop() } catch (_: Exception) {}
        try { rec?.release() } catch (_: Exception) {}
        rec = null
        th = null
        Diag.log("音频采集已停止")
    }
}
