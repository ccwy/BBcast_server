package com.bbcast.tv

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.media.MediaRecorder
import android.media.projection.MediaProjection
import android.os.Build
import android.util.Base64
import com.bbcast.tv.rtc.RtcSession
import kotlin.concurrent.thread

/**
 * 采集设备声音并推给服务端。
 *  source = "internal"：内置/媒体声（AudioPlaybackCapture，需【先开启屏幕共享】拿到的 MediaProjection，API 29+）
 *  source = "mic"     ：麦克风（AudioRecord）
 * 统一 PCM16 单声道 44.1kHz。start() 返回状态字符串（"ok" 或失败原因），便于服务端/网页展示排障。
 *
 * 低延迟要点：
 *  - 每帧只读约 23ms 的小块（readChunk），避免整块大缓冲导致的高延迟；
 *  - 读取→发送的热路径尽量不做重活：RMS 用「每 4 个采样取 1 个 + 整数累加 + 每秒才算一次 sqrt」，
 *    避免在弱机（低端 TV）上把音频读取线程拖慢导致 AudioRecord 积压、延迟越拖越高。
 */
object AudioCapture {
    private const val SR = 44100
    private const val TARGET_READ_BYTES = 2048 // ≈23ms @44.1k 单声道 16bit
    private var rec: AudioRecord? = null
    private var worker: Thread? = null
    @Volatile private var running = false
    @Volatile var source: String = "mic"; private set
    @Volatile var lastRms: Double = 0.0; private set
    @Volatile var frames: Long = 0; private set
    @Volatile var isRunning: Boolean = false; private set
    // 服务端录音必须让音频回到服务端 WS（才能写入 WAV）；此时不再走 RTC DataChannel。
    @Volatile private var forceWs: Boolean = false

    /** 返回 "ok" 或失败原因：sdk_too_low / no_projection / record_init_failed / record_not_initialized / record_start_failed */
    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient, src: String, forceWs: Boolean = false): String {
        stop()
        this.forceWs = forceWs
        source = src
        val mp: MediaProjection? = if (src == "internal") {
            if (Build.VERSION.SDK_INT < 29) return "sdk_too_low"
            ScreenCaptureService.currentProjection() ?: return "no_projection"
        } else null
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val readChunk = minOf(buf, TARGET_READ_BYTES)
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SR)
            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
            .build()
        val record: AudioRecord? = try {
            if (src == "internal") {
                val builder = AudioPlaybackCaptureConfiguration.Builder(mp!!)
                // 尽可能覆盖媒体/游戏/系统提示音；漏掉某类会出现“采集成功但一直静音”
                val usages = intArrayOf(
                    AudioAttributes.USAGE_MEDIA, AudioAttributes.USAGE_GAME, AudioAttributes.USAGE_UNKNOWN,
                    AudioAttributes.USAGE_ALARM, AudioAttributes.USAGE_NOTIFICATION,
                    AudioAttributes.USAGE_NOTIFICATION_RINGTONE, AudioAttributes.USAGE_NOTIFICATION_EVENT,
                    AudioAttributes.USAGE_NOTIFICATION_COMMUNICATION_REQUEST,
                    AudioAttributes.USAGE_NOTIFICATION_COMMUNICATION_INSTANT,
                    AudioAttributes.USAGE_NOTIFICATION_COMMUNICATION_DELAYED,
                    AudioAttributes.USAGE_ASSISTANCE_ACCESSIBILITY,
                    AudioAttributes.USAGE_ASSISTANCE_NAVIGATION_GUIDANCE,
                    AudioAttributes.USAGE_ASSISTANCE_SONIFICATION,
                    AudioAttributes.USAGE_ASSISTANT,
                )
                for (u in usages) {
                    try { builder.addMatchingUsage(u) } catch (_: Exception) {}
                }
                val cfg = builder.build()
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
            Diag.log("AudioCapture 初始化失败: ${e.javaClass.simpleName}: ${e.message}")
            val hasRec = ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
            return if (!hasRec) "no_record_audio" else "record_init_failed"
        }
        val r = record ?: return "record_init_failed"
        if (r.state != AudioRecord.STATE_INITIALIZED) {
            try { r.release() } catch (_: Exception) {}
            return "record_not_initialized"
        }
        rec = r
        running = true
        isRunning = true
        frames = 0
        try {
            r.startRecording()
        } catch (e: Exception) {
            running = false
            try { r.release() } catch (_: Exception) {}
            rec = null
            Diag.log("AudioCapture 启动失败: ${e.javaClass.simpleName}: ${e.message}")
            val hasRec = ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
            return if (!hasRec) "no_record_audio" else "record_start_failed"
        }
        worker = thread(name = "bbcast-audio") {
            val chunk = ByteArray(readChunk)
            var lastLog = System.currentTimeMillis()
            val startedAt = lastLog
            var silentLogged = false
            var accSq = 0L
            var accN = 0L
            var accFrames = 0L
            while (running) {
                val n = try { r.read(chunk, 0, chunk.size) } catch (e: Exception) { -1 }
                if (n > 0) {
                    // RTC 已就绪时音频走 DataChannel（UDP/TURN），不再重复 base64 编码；
                    // 未就绪/打洞失败时继续走原来的 WS 中继。
                    val viaRtc = if (forceWs) false else try { RtcSession.sendAudio(chunk, n, SR) } catch (_: Exception) { false }
                    if (!viaRtc) {
                        val b64 = Base64.encodeToString(chunk, 0, n, Base64.NO_WRAP)
                        try { client.sendAudio(b64, SR) } catch (_: Exception) {}
                    }
                    frames++
                    accFrames++
                    // 极轻量 RMS：每 4 个采样取 1 个、整数平方累加（sqrt 每秒算一次），不拖慢读取线程
                    var i = 0
                    while (i + 1 < n) {
                        val v = (chunk[i].toInt() and 0xFF) or ((chunk[i + 1].toInt() and 0xFF) shl 8)
                        val s = v.toShort().toLong()
                        accSq += s * s
                        accN++
                        i += 8
                    }
                    val now = System.currentTimeMillis()
                    if (now - lastLog >= 1000) {
                        lastRms = if (accN > 0) Math.sqrt(accSq.toDouble() / accN) / 32768.0 else 0.0
                        Diag.log("AudioCapture[$source] rms=" + "%.4f".format(lastRms) + " +frames=" + accFrames + " total=" + frames)
                        if (src == "internal" && !silentLogged && frames > 0 && now - startedAt > 3000 && lastRms == 0.0) {
                            silentLogged = true
                            Diag.log("AudioCapture[internal] 连续静音：请确认系统正在播放声音，且该应用允许被录制（部分系统/模拟器不支持内录）")
                        }
                        lastLog = now; accSq = 0L; accN = 0L; accFrames = 0
                    }
                } else if (n < 0) {
                    break
                }
            }
            try { if (r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
            try { r.release() } catch (_: Exception) {}
            running = false
            isRunning = false
        }
        Diag.log("AudioCapture 开始 source=$src readChunk=$readChunk buf=$buf")
        return "ok"
    }

    @Synchronized
    fun stop() {
        running = false
        isRunning = false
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
