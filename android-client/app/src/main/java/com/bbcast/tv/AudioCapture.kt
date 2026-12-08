package com.bbcast.tv

import android.annotation.SuppressLint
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
 * 采集设备声音并推给服务端。
 *  source = "internal"：内置/媒体声（AudioPlaybackCapture，需屏幕共享投影，API 29+）
 *  source = "mic"     ：麦克风（AudioRecord）
 * 统一 PCM16 单声道 44.1kHz，Base64 后经 AgentClient.sendAudio 上报；由服务端控制启停。
 */
object AudioCapture {
    private const val SR = 44100
    private var rec: AudioRecord? = null
    private var worker: Thread? = null
    @Volatile private var running = false
    @Volatile var source: String = "mic"; private set

    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient, src: String): Boolean {
        stop()
        source = src
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SR)
            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
            .build()
        val record: AudioRecord? = try {
            if (src == "internal") {
                if (Build.VERSION.SDK_INT < 29) return false
                val mp: MediaProjection = ScreenCaptureService.currentProjection() ?: return false
                val cfg = AudioPlaybackCaptureConfiguration.Builder(mp)
                    .addMatchingUsage(AudioAttributes.USAGE_MEDIA)
                    .addMatchingUsage(AudioAttributes.USAGE_GAME)
                    .addMatchingUsage(AudioAttributes.USAGE_UNKNOWN)
                    .build()
                AudioRecord.Builder()
                    .setAudioFormat(fmt)
                    .setBufferSizeInBytes(buf)
                    .setAudioPlaybackCaptureConfig(cfg)
                    .build()
            } else {
                AudioRecord.Builder()
                    .setAudioSource(MediaRecorder.AudioSource.MIC)
                    .setAudioFormat(fmt)
                    .setBufferSizeInBytes(buf)
                    .build()
            }
        } catch (e: Exception) {
            Diag.log("AudioCapture 初始化失败: $e")
            null
        }
        val r = record ?: return false
        if (r.state != AudioRecord.STATE_INITIALIZED) {
            try { r.release() } catch (_: Exception) {}
            return false
        }
        rec = r
        running = true
        try {
            r.startRecording()
        } catch (e: Exception) {
            running = false
            try { r.release() } catch (_: Exception) {}
            rec = null
            return false
        }
        worker = thread(name = "bbcast-audio") {
            val chunk = ByteArray(buf)
            while (running) {
                val n = try { r.read(chunk, 0, chunk.size) } catch (e: Exception) { -1 }
                if (n > 0) {
                    val b64 = Base64.encodeToString(chunk, 0, n, Base64.NO_WRAP)
                    try { client.sendAudio(b64, SR) } catch (_: Exception) {}
                } else if (n < 0) {
                    break
                }
            }
            try { if (r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
            try { r.release() } catch (_: Exception) {}
        }
        Diag.log("AudioCapture 开始 source=$src")
        return true
    }

    @Synchronized
    fun stop() {
        running = false
        val r = rec
        rec = null
        try { if (r != null && r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
        try { r?.release() } catch (_: Exception) {}
        val w = worker
        worker = null
        if (w != null && Thread.currentThread() != w) {
            try { w.join(300) } catch (_: Exception) {}
        }
        Diag.log("AudioCapture 停止")
    }
}
