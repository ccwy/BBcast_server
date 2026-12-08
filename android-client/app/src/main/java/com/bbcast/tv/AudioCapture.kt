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
 *  source = "internal"：内置/媒体声（AudioPlaybackCapture，需【先开启屏幕共享】拿到的 MediaProjection，API 29+）
 *  source = "mic"     ：麦克风（AudioRecord）
 * 统一 PCM16 单声道 44.1kHz。start() 返回状态字符串（"ok" 或失败原因），便于服务端/网页展示排障。
 */
object AudioCapture {
    private const val SR = 44100
    private var rec: AudioRecord? = null
    private var worker: Thread? = null
    @Volatile private var running = false
    @Volatile var source: String = "mic"; private set
    @Volatile var lastRms: Double = 0.0; private set
    @Volatile var frames: Long = 0; private set

    /** 返回 "ok" 或失败原因：sdk_too_low / no_projection / record_init_failed / record_not_initialized / record_start_failed */
    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient, src: String): String {
        stop()
        source = src
        val mp: MediaProjection? = if (src == "internal") {
            if (Build.VERSION.SDK_INT < 29) return "sdk_too_low"
            ScreenCaptureService.currentProjection() ?: return "no_projection"
        } else null
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SR)
            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
            .build()
        val record: AudioRecord? = try {
            if (src == "internal") {
                val cfg = AudioPlaybackCaptureConfiguration.Builder(mp!!)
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
            return "record_init_failed"
        }
        val r = record ?: return "record_init_failed"
        if (r.state != AudioRecord.STATE_INITIALIZED) {
            try { r.release() } catch (_: Exception) {}
            return "record_not_initialized"
        }
        rec = r
        running = true
        frames = 0
        try {
            r.startRecording()
        } catch (e: Exception) {
            running = false
            try { r.release() } catch (_: Exception) {}
            rec = null
            return "record_start_failed"
        }
        worker = thread(name = "bbcast-audio") {
            val chunk = ByteArray(buf)
            var lastLog = System.currentTimeMillis()
            var accSum = 0.0
            var accCnt = 0
            var accFrames = 0L
            while (running) {
                val n = try { r.read(chunk, 0, chunk.size) } catch (e: Exception) { -1 }
                if (n > 0) {
                    val b64 = Base64.encodeToString(chunk, 0, n, Base64.NO_WRAP)
                    try { client.sendAudio(b64, SR) } catch (_: Exception) {}
                    frames++
                    accFrames++
                    // RMS（PCM16 小端单声道）：区分“没抓到”与“抓到但静音”
                    var i = 0
                    var sq = 0.0
                    var c = 0
                    while (i + 1 < n) {
                        val v = (chunk[i].toInt() and 0xFF) or ((chunk[i + 1].toInt() and 0xFF) shl 8)
                        val f = v.toShort() / 32768.0
                        sq += f * f
                        c++
                        i += 2
                    }
                    if (c > 0) {
                        accSum += Math.sqrt(sq / c)
                        accCnt++
                    }
                    val now = System.currentTimeMillis()
                    if (now - lastLog >= 1000) {
                        lastRms = if (accCnt > 0) accSum / accCnt else 0.0
                        Diag.log("AudioCapture[$source] rms=" + "%.4f".format(lastRms) + " +frames=" + accFrames + " total=" + frames)
                        lastLog = now; accSum = 0.0; accCnt = 0; accFrames = 0
                    }
                } else if (n < 0) {
                    break
                }
            }
            try { if (r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
            try { r.release() } catch (_: Exception) {}
        }
        Diag.log("AudioCapture 开始 source=$src")
        return "ok"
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
