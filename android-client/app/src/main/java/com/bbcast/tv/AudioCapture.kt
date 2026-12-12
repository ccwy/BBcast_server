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
import com.bbcast.tv.rtc.RtcSession
import org.json.JSONObject
import java.io.DataInputStream
import java.io.DataOutputStream
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.security.SecureRandom
import kotlin.concurrent.thread

/**
 * 采集设备声音并推给服务端。采集来源（source）：
 *  - "auto"     ：自动，按 **shell(系统内录) → MediaProjection(系统内录) → 麦克风** 逐级回退（默认）
 *  - "shell"    ：shell 权限内录（B 方案）。以 shell(uid 2000) 跑 AudioEngine，用 AudioPolicy/AudioMix
 *                 回环 + REMOTE_SUBMIX 抓系统内其它 App 的声音；需 ADB 授权、API 26+。能覆盖 TV 直通/多数 App。
 *  - "internal" ：MediaProjection 内录（A 方案 AudioPlaybackCapture，API 29+，需先开屏幕共享）
 *  - "mic"      ：麦克风（AudioRecord）
 * 统一按引擎/采集器实际采样率发送 PCM16。start() 返回 "ok" 或失败原因，便于网页排障。
 *
 * 低延迟：每帧读约 23ms 小块；热路径只做最轻量的 RMS 统计。
 */
object AudioCapture {
    private const val SR = 44100
    private const val TARGET_READ_BYTES = 2048 // ≈23ms @44.1k
    private var rec: AudioRecord? = null
    private var worker: Thread? = null
    @Volatile private var running = false
    @Volatile var source: String = "mic"; private set
    @Volatile var lastRms: Double = 0.0; private set
    @Volatile var frames: Long = 0; private set
    @Volatile var isRunning: Boolean = false; private set
    @Volatile private var forceWs: Boolean = false

    // shell 引擎连接
    private var shellSocket: Socket? = null
    private var shellOut: DataOutputStream? = null

    /**
     * 返回 "ok" 或失败原因：
     *  sdk_too_low / no_projection / record_init_failed / record_not_initialized / record_start_failed /
     *  no_record_audio / no_shell / sdk_too_low_shell / shell_exec_failed / shell_start_failed
     */
    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient, src: String, forceWs: Boolean = false): String {
        stop()
        this.forceWs = forceWs
        val sdk = Build.VERSION.SDK_INT
        val adbOk = try { Adb.isAuthorized(ctx) } catch (_: Exception) { false }
        val hasProj = ScreenCaptureService.currentProjection() != null

        when (src) {
            "mic" -> { source = "mic"; return startMic(ctx, client) }
            "shell" -> {
                source = "shell"
                if (sdk < 26) return "sdk_too_low_shell"
                if (!adbOk) return "no_shell"
                return startShell(ctx, client)
            }
            "internal", "projection" -> {
                source = "internal"
                if (sdk < 29) return "sdk_too_low"
                if (!hasProj) return "no_projection"
                return startProjection(ctx, client)
            }
        }
        // auto（默认/空/未知）：shell 优先 → MediaProjection → 麦克风
        if (adbOk && sdk >= 26) {
            source = "shell"
            val r = startShell(ctx, client)
            if (r == "ok") return "ok"
            Diag.log("AudioCapture auto：shell 内录失败($r)，尝试 MediaProjection")
            stop()
        }
        if (sdk >= 29 && hasProj) {
            source = "internal"
            val r = startProjection(ctx, client)
            if (r == "ok") return "ok"
            Diag.log("AudioCapture auto：MediaProjection 内录失败($r)，尝试麦克风")
            stop()
        }
        source = "mic"
        return startMic(ctx, client)
    }

    private fun safePcm(client: AgentClient, pcm: ByteArray, length: Int, sr: Int) {
        if (length <= 0) return
        val viaRtc = if (forceWs) false else try { RtcSession.sendAudio(pcm, length, sr) } catch (_: Exception) { false }
        if (!viaRtc) {
            try { client.sendAudio(if (length == pcm.size) pcm else pcm.copyOf(length), sr) } catch (_: Exception) {}
        }
        frames++
    }

    // ---------------- MediaProjection（AudioPlaybackCapture，A 方案） ----------------
    @SuppressLint("MissingPermission")
    private fun startProjection(ctx: Context, client: AgentClient): String {
        val mp: MediaProjection = ScreenCaptureService.currentProjection() ?: return "no_projection"
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SR)
            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
            .build()
        val record: AudioRecord = try {
            val builder = AudioPlaybackCaptureConfiguration.Builder(mp)
            val usages = intArrayOf(
                AudioAttributes.USAGE_MEDIA, AudioAttributes.USAGE_GAME, AudioAttributes.USAGE_UNKNOWN,
                AudioAttributes.USAGE_ALARM, AudioAttributes.USAGE_NOTIFICATION,
                AudioAttributes.USAGE_NOTIFICATION_RINGTONE, AudioAttributes.USAGE_NOTIFICATION_EVENT,
                AudioAttributes.USAGE_ASSISTANCE_NAVIGATION_GUIDANCE, AudioAttributes.USAGE_ASSISTANCE_SONIFICATION,
                AudioAttributes.USAGE_ASSISTANT,
            )
            for (u in usages) { try { builder.addMatchingUsage(u) } catch (_: Exception) {} }
            AudioRecord.Builder()
                .setAudioFormat(fmt)
                .setBufferSizeInBytes(buf)
                .setAudioPlaybackCaptureConfig(builder.build())
                .build()
        } catch (e: Exception) {
            Diag.log("AudioCapture[internal] 初始化失败: ${e.javaClass.simpleName}: ${e.message}")
            return if (!hasRecordPerm(ctx)) "no_record_audio" else "record_init_failed"
        }
        return runRecord(ctx, client, record, SR, "internal")
    }

    // ---------------- 麦克风 ----------------
    @SuppressLint("MissingPermission")
    private fun startMic(ctx: Context, client: AgentClient): String {
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SR)
            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
            .build()
        val record: AudioRecord = try {
            AudioRecord.Builder()
                .setAudioSource(MediaRecorder.AudioSource.MIC)
                .setAudioFormat(fmt)
                .setBufferSizeInBytes(buf)
                .build()
        } catch (e: Exception) {
            Diag.log("AudioCapture[mic] 初始化失败: ${e.javaClass.simpleName}: ${e.message}")
            return if (!hasRecordPerm(ctx)) "no_record_audio" else "record_init_failed"
        }
        return runRecord(ctx, client, record, SR, "mic")
    }

    /** 通用 AudioRecord 读循环（internal / mic 共用）。 */
    private fun runRecord(ctx: Context, client: AgentClient, record: AudioRecord, sr: Int, label: String): String {
        if (record.state != AudioRecord.STATE_INITIALIZED) {
            try { record.release() } catch (_: Exception) {}
            return "record_not_initialized"
        }
        rec = record
        running = true
        isRunning = true
        frames = 0
        try {
            record.startRecording()
        } catch (e: Exception) {
            running = false; isRunning = false
            try { record.release() } catch (_: Exception) {}
            rec = null
            Diag.log("AudioCapture[$label] 启动失败: ${e.javaClass.simpleName}: ${e.message}")
            return if (!hasRecordPerm(ctx)) "no_record_audio" else "record_start_failed"
        }
        // RustDesk 同款：启动后必须校验真的进入 RECORDING，否则读数恒为 0 / 静音
        if (record.recordingState != AudioRecord.RECORDSTATE_RECORDING) {
            Diag.log("AudioCapture[$label] 未进入 RECORDING（state=${record.recordingState}）")
            running = false; isRunning = false
            try { record.release() } catch (_: Exception) {}
            rec = null
            return "record_start_failed"
        }
        val readChunk = minOf(TARGET_READ_BYTES, maxOf(1024, record.bufferSizeInFrames * 4))
        worker = thread(name = "bbcast-audio-$label") {
            val chunk = ByteArray(readChunk)
            var lastLog = System.currentTimeMillis()
            var accSq = 0L; var accN = 0L; var accFrames = 0L
            while (running) {
                val n = try { record.read(chunk, 0, chunk.size) } catch (_: Exception) { -1 }
                if (n > 0) {
                    safePcm(client, chunk, n, sr)
                    accFrames++
                    var i = 0
                    while (i + 1 < n) {
                        val v = (chunk[i].toInt() and 0xFF) or ((chunk[i + 1].toInt() and 0xFF) shl 8)
                        val s = v.toShort().toLong(); accSq += s * s; accN++; i += 8
                    }
                    val now = System.currentTimeMillis()
                    if (now - lastLog >= 1000) {
                        lastRms = if (accN > 0) Math.sqrt(accSq.toDouble() / accN) / 32768.0 else 0.0
                        Diag.log("AudioCapture[$label] rms=" + "%.4f".format(lastRms) + " +frames=" + accFrames + " total=" + frames)
                        lastLog = now; accSq = 0L; accN = 0L; accFrames = 0
                    }
                } else if (n < 0) break
            }
            try { if (record.recordingState == AudioRecord.RECORDSTATE_RECORDING) record.stop() } catch (_: Exception) {}
            try { record.release() } catch (_: Exception) {}
            running = false; isRunning = false
        }
        Diag.log("AudioCapture[$label] 开始 sr=$sr")
        return "ok"
    }

    // ---------------- shell 权限内录（B 方案，AudioPolicy/AudioMix + REMOTE_SUBMIX） ----------------
    private fun startShell(ctx: Context, client: AgentClient): String {
        val port = freePort()
        val token = randomToken()
        val apk = ctx.applicationInfo.sourceDir.replace("'", "'\\''")
        val uid = ctx.applicationInfo.uid
        val inner = "CLASSPATH='$apk' app_process /system/bin --nice-name=bbcast_audio com.bbcast.tv.virtual.AudioEngine $port '$token' $uid"
        Diag.log("[AudioCapture][shell] 启动音频引擎 port=$port")
        try {
            // 先清理旧引擎，再后台拉起（与虚拟屏引擎同套路）
            Adb.exec(ctx, "for p in \$(pidof bbcast_audio 2>/dev/null); do kill \$p 2>/dev/null; done; " +
                "(setsid sh -c \"$inner\" </dev/null >/data/local/tmp/bbcast_audio.log 2>&1 &); sleep 0.4")
        } catch (e: Exception) {
            Diag.log("[AudioCapture][shell] 引擎启动失败：${e.message}")
            return "shell_exec_failed"
        }
        var last: Exception? = null
        for (i in 0 until 30) {
            var probe: Socket? = null
            try {
                val s = Socket(); probe = s
                s.tcpNoDelay = true
                s.connect(InetSocketAddress("127.0.0.1", port), 700)
                s.soTimeout = 4000
                val o = DataOutputStream(s.getOutputStream())
                o.writeByte(0); o.writeUTF(token); o.flush()
                val input = DataInputStream(s.getInputStream())
                val p = readPacket(input) ?: throw IllegalStateException("音频引擎无握手")
                if (p.type != 9) throw IllegalStateException("音频握手类型错误")
                val hello = JSONObject(String(p.data, Charsets.UTF_8))
                val sr = hello.optInt("sampleRate", 48000).let { if (it in 8000..48000) it else 48000 }
                s.soTimeout = 0
                shellSocket = s; shellOut = o
                probe = null
                running = true; isRunning = true; frames = 0
                worker = thread(name = "bbcast-audio-shell") { shellReadLoop(input, client, sr) }
                Diag.log("[AudioCapture][shell] 引擎就绪 sr=$sr port=$port")
                return "ok"
            } catch (e: Exception) {
                last = e
                try { probe?.close() } catch (_: Exception) {}
                try { shellSocket?.close() } catch (_: Exception) {}
                shellSocket = null; shellOut = null
                Thread.sleep(300)
            }
        }
        Diag.log("[AudioCapture][shell] 连接引擎失败：${last?.message}")
        return "shell_start_failed"
    }

    private fun shellReadLoop(input: DataInputStream, client: AgentClient, sr: Int) {
        var lastLog = System.currentTimeMillis()
        try {
            while (running) {
                val p = readPacket(input) ?: break
                when (p.type) {
                    1 -> {
                        safePcm(client, p.data, p.data.size, sr)
                        val now = System.currentTimeMillis()
                        if (now - lastLog >= 1000) { Diag.log("[AudioCapture][shell] 已收 frames=$frames sr=$sr"); lastLog = now }
                    }
                    8 -> Diag.log("[音频引擎] " + String(p.data, Charsets.UTF_8))
                    else -> {}
                }
            }
        } catch (e: Exception) {
            if (running) Diag.log("[AudioCapture][shell] 读取结束：${e.message}")
        } finally {
            running = false; isRunning = false
        }
    }

    private data class Packet(val type: Int, val flags: Int, val data: ByteArray)

    private fun readPacket(input: DataInputStream): Packet? {
        val type = try { input.readUnsignedByte() } catch (_: Exception) { return null }
        val flags = input.readUnsignedByte()
        val len = input.readInt()
        if (len < 0 || len > 4 * 1024 * 1024) throw IllegalStateException("音频帧长度异常：$len")
        val data = ByteArray(len)
        input.readFully(data)
        return Packet(type, flags, data)
    }

    private fun hasRecordPerm(ctx: Context): Boolean =
        ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED

    private fun freePort(): Int =
        ServerSocket(0, 1, InetAddress.getByName("127.0.0.1")).use { it.localPort }

    private fun randomToken(): String {
        val b = ByteArray(16); SecureRandom().nextBytes(b)
        return b.joinToString("") { "%02x".format(it.toInt() and 0xff) }
    }

    @Synchronized
    fun stop() {
        running = false
        isRunning = false
        val r = rec
        rec = null
        try { if (r != null && r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
        try { r?.release() } catch (_: Exception) {}
        // 停 shell 引擎：发 QUIT + 关 socket
        try { shellOut?.write('Q'.code); shellOut?.flush() } catch (_: Exception) {}
        try { shellSocket?.close() } catch (_: Exception) {}
        shellSocket = null; shellOut = null
        val w = worker
        worker = null
        if (w != null && Thread.currentThread() != w) { try { w.join(300) } catch (_: Exception) {} }
        Diag.log("AudioCapture 停止")
    }
}
