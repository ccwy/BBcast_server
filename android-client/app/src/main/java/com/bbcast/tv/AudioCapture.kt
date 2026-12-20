package com.bbcast.tv

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaFormat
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
 *  - "auto"     ：自动分层内录（默认），见 start() 内顺序。内录不可用时直接失败，
 *                 不自动退回麦克风（麦克风不是内录，静默回退只会误导排障）。
 *                 虚拟屏开启时优先屏蔽物理外放（playback-mute / output）。
 *  - "shell"    ：shell(uid 2000) 身份内录（AudioEngine），需 ADB 授权、Android 11+：
 *                   Android 13+ playback（AudioPolicy 回环复制，设备照常外放；App 可 opt-out 静音）
 *                   → output（REMOTE_SUBMIX 整机输出，设备本机静音）
 *                   Android 11–12 output → legacy（OEM 给 shell 额外权限时才可能成的回环复制）
 *  - "shell-mute"：同 shell，但屏蔽物理外放：Android 13+ playback-mute（只回环不渲染），
 *                 Android 11–12 output 本身即静音。
 *  - "internal" ：MediaProjection 内录（AudioPlaybackCapture，API 29+，需先开屏幕共享；
 *                 只能抓 usage=media/game/unknown 且未 opt-out 的 App）
 *  - "mic"      ：麦克风（AudioRecord）
 * 内录统一发送 PCM16 单声道（shell 引擎内下混）；麦克风监听/对讲（aac=true）发送
 * AAC-LC 裸帧（flags bit0=1，64kbps），带宽约为 PCM 的 1/10，抗抖动。采样率随帧上报。
 * 实际生效来源见 [source]（如 "shell-playback" / "shell-output" / "internal" / "mic"）。
 *
 * 低延迟：每帧读约 21–23ms 小块；热路径只做最轻量的 RMS 统计。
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
    @Volatile private var encodeAac: Boolean = false

    // shell 引擎连接
    private var shellSocket: Socket? = null
    private var appCtx: Context? = null
    private var logPath: String = ""
    private var shellOut: DataOutputStream? = null
    @Volatile private var shellGen = 0

    /**
     * 返回 "ok" 或失败原因：
     *  sdk_too_low / no_projection / record_init_failed / record_not_initialized / record_start_failed /
     *  no_record_audio / no_shell / shell_exec_failed / shell_engine_not_started / shell_handshake_failed /
     *  shell_no_permission / shell_legacy_no_permission / shell_policy_register_failed /
     *  shell_record_not_initialized / shell_record_start_failed / shell_playback_failed /
     *  shell_output_failed / shell_legacy_failed
     */
    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient, src: String, forceWs: Boolean = false, aac: Boolean = false): String {
        stop()
        this.forceWs = forceWs
        this.encodeAac = aac
        val sdk = Build.VERSION.SDK_INT
        val adbOk = try { Adb.isAuthorized(ctx) } catch (_: Exception) { false }
        val hasProj = ScreenCaptureService.currentProjection() != null

        when (src) {
            "mic" -> return startMic(ctx, client)
            "shell", "shell-mute" -> {
                // Android 10 及以下 shell 没有 MODIFY_AUDIO_ROUTING（13 才给）、
                // 直接 REMOTE_SUBMIX 也要 11+，没有通用 shell 内录，直接报不支持。
                if (sdk < 30) return "shell_unsupported_sdk"
                if (!adbOk) return "no_shell"
                val modes = when {
                    src == "shell-mute" && sdk >= 33 -> listOf("playback-mute", "output")
                    sdk >= 33 -> listOf("playback", "output")
                    src == "shell-mute" -> listOf("output")
                    else -> listOf("output", "legacy")
                }
                return tryShellModes(ctx, client, modes, src)
            }
            "internal", "projection" -> {
                if (sdk < 29) return "sdk_too_low"
                if (!hasProj) return "no_projection"
                return startProjection(ctx, client)
            }
        }

        // auto：只做内录，失败就报错，不退麦克风。Android 9 及以下没有任何通用内录路径
        //（MediaProjection 内录要 10+，shell 路径要 11+/13+），直接报不支持。
        if (sdk < 29) return "internal_unavailable_sdk"
        var last = if (!adbOk && !hasProj) "no_shell" else "internal_unavailable"

        if (VirtualScreen.active) {
            // 虚拟屏是远程独占显示，物理扬声器再出声就是泄漏：优先屏蔽外放的模式。
            if (adbOk && sdk >= 33) {
                val r = tryShellModes(ctx, client, listOf("playback-mute", "output"), "auto")
                if (r == "ok") return "ok"
                last = r
            } else if (adbOk && sdk >= 30) {
                val r = tryShellModes(ctx, client, listOf("output"), "auto")
                if (r == "ok") return "ok"
                last = r
            } else if (hasProj) {
                // Android 10 的 MediaProjection 只能复制、屏蔽不了外放，明确打日志。
                Diag.log("[音频采集] AudioCapture auto：虚拟屏下 MediaProjection 内录无法屏蔽物理外放")
                val r = startProjection(ctx, client)
                if (r == "ok") return "ok"
                last = r
                stop()
            } else if (adbOk) {
                val r = tryShellModes(ctx, client, listOf("legacy"), "auto")
                if (r == "ok") return "ok"
                last = r
            }
            Diag.log("[音频采集] AudioCapture auto：内录不可用($last)，不回退麦克风")
            return last
        }

        // 普通屏幕：优先保留设备外放的复制型内录，最后才用会让设备静音的整机输出。
        if (sdk >= 33 && adbOk) {
            val r = tryShellModes(ctx, client, listOf("playback"), "auto")
            if (r == "ok") return "ok"
            last = r
        }
        if (hasProj) {
            val r = startProjection(ctx, client)
            if (r == "ok") return "ok"
            Diag.log("[音频采集] AudioCapture auto：MediaProjection 内录失败($r)")
            last = r
            stop()
        }
        if (sdk >= 30 && adbOk) {
            val r = tryShellModes(ctx, client, listOf("output"), "auto")
            if (r == "ok") return "ok"
            last = r
        }
        if (sdk == 29 && adbOk) {
            // Android 10 无投屏时最后试 OEM legacy 回环（多数机型 shell 无权限会快速失败）。
            val r = tryShellModes(ctx, client, listOf("legacy"), "auto")
            if (r == "ok") return "ok"
            last = r
        }
        Diag.log("[音频采集] AudioCapture auto：内录不可用($last)，不回退麦克风")
        return last
    }

    /** 依次尝试 shell 引擎模式，成功返回 "ok"，全失败返回最后一个失败原因。 */
    private fun tryShellModes(ctx: Context, client: AgentClient, modes: List<String>, label: String): String {
        var last = "shell_start_failed"
        for (mode in modes) {
            val r = startShell(ctx, client, mode)
            if (r == "ok") return "ok"
            last = r
            Diag.log("[音频采集] AudioCapture $label：shell $mode 内录失败($r)" +
                if (mode != modes.last()) "，尝试下一模式" else "")
            stop()
        }
        return last
    }

    private fun safePcm(client: AgentClient, pcm: ByteArray, length: Int, sr: Int) =
        safeAudio(client, pcm, length, sr, 0)

    /** flags bit0=1 为 AAC 裸帧，否则 PCM16LE。 */
    private fun safeAudio(client: AgentClient, data: ByteArray, length: Int, sr: Int, flags: Int) {
        if (length <= 0) return
        val viaRtc = if (forceWs) false else try { RtcSession.sendAudio(data, length, sr, flags) } catch (_: Exception) { false }
        if (!viaRtc) {
            try { client.sendAudio(if (length == data.size) data else data.copyOf(length), sr, flags) } catch (_: Exception) {}
        }
        frames++
    }

    /** 麦克风 AAC-LC 编码器（64kbps 单声道）；初始化失败返回 null，调用方明确报错不静默回退 PCM。 */
    private fun createAacEncoder(sr: Int): MediaCodec? {
        var codec: MediaCodec? = null
        return try {
            val format = MediaFormat.createAudioFormat(MediaFormat.MIMETYPE_AUDIO_AAC, sr, 1).apply {
                setInteger(MediaFormat.KEY_AAC_PROFILE, MediaCodecInfo.CodecProfileLevel.AACObjectLC)
                setInteger(MediaFormat.KEY_BIT_RATE, 64_000)
                setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, 16384)
            }
            codec = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_AUDIO_AAC)
            codec.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            codec.start()
            codec
        } catch (e: Exception) {
            // configure/start 失败也要 release 已创建的编码器，否则泄漏实例
            try { codec?.release() } catch (_: Exception) {}
            Diag.log("[音频采集] AAC 编码器初始化失败：${e.javaClass.simpleName}: ${e.message}")
            null
        }
    }

    // ---------------- MediaProjection（AudioPlaybackCapture） ----------------
    @SuppressLint("MissingPermission")
    @android.annotation.TargetApi(29)
    private fun startProjection(ctx: Context, client: AgentClient): String {
        val mp: MediaProjection = ScreenCaptureService.currentProjection() ?: return "no_projection"
        // PlaybackCapture 官方要求 RECORD_AUDIO + mediaProjection 类型
        // FGS 已生效：缺任一系统喂静音或拒绝，不能报 ok 后全程无声。
        if (!MicCapture.ensureMicAllowed(ctx, "内录")) return "no_record_audio"
        if (!ScreenCaptureService.projectionFgsReady()) {
            Diag.log("[音频采集] AudioCapture[internal] mediaProjection 前台类型未生效，内录不可用")
            return "projection_fgs_unavailable"
        }
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SR)
            .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
            .build()
        val record: AudioRecord = try {
            val builder = AudioPlaybackCaptureConfiguration.Builder(mp)
            // 官方 API 只允许抓这三种 usage，加别的只会被拒/忽略；源 App 还可 opt-out。
            for (u in intArrayOf(
                AudioAttributes.USAGE_MEDIA, AudioAttributes.USAGE_GAME, AudioAttributes.USAGE_UNKNOWN
            )) {
                builder.addMatchingUsage(u)
            }
            AudioRecord.Builder()
                .setAudioFormat(fmt)
                .setBufferSizeInBytes(buf)
                .setAudioPlaybackCaptureConfig(builder.build())
                .build()
        } catch (e: Exception) {
            Diag.log("[音频采集] AudioCapture[internal] 初始化失败: ${e.javaClass.simpleName}: ${e.message}")
            return if (!hasRecordPerm(ctx)) "no_record_audio" else "record_init_failed"
        }
        return runRecord(ctx, client, record, SR, "internal")
    }

    // ---------------- 麦克风 ----------------
    @SuppressLint("MissingPermission")
    private fun startMic(ctx: Context, client: AgentClient): String {
        // 系统处理优先选源：VOICE_COMMUNICATION 首选，静音逐源回退探测非零才采用。
        val (opened, reason) = MicCapture.open(ctx, "音频采集")
        if (opened == null) return reason
        return runRecord(ctx, client, opened.record, opened.sampleRate, "mic", alreadyStarted = true)
    }

    /** 通用 AudioRecord 读循环（internal / mic 共用）。 */
    private fun runRecord(ctx: Context, client: AgentClient, record: AudioRecord, sr: Int, label: String, alreadyStarted: Boolean = false): String {
        if (record.state != AudioRecord.STATE_INITIALIZED) {
            try { record.release() } catch (_: Exception) {}
            return "record_not_initialized"
        }
        // 麦克风直接由系统处理（VOICE_COMMUNICATION 首选源，见 MicCapture）：
        // 不禁用系统降噪/回声消除/增益。
        rec = record
        running = true
        isRunning = true
        frames = 0
        try {
            if (!alreadyStarted) record.startRecording()
        } catch (e: Exception) {
            running = false; isRunning = false
            try { record.release() } catch (_: Exception) {}
            rec = null
            Diag.log("[音频采集] AudioCapture[$label] 启动失败: ${e.javaClass.simpleName}: ${e.message}")
            return if (!hasRecordPerm(ctx)) "no_record_audio" else "record_start_failed"
        }
        // 启动后必须校验真的进入 RECORDING，否则读数恒为 0 / 静音
        if (record.recordingState != AudioRecord.RECORDSTATE_RECORDING) {
            Diag.log("[音频采集] AudioCapture[$label] 未进入 RECORDING（state=${record.recordingState}）")
            running = false; isRunning = false
            try { record.release() } catch (_: Exception) {}
            rec = null
            return "record_start_failed"
        }
        // 只有麦克风监听/对讲走 AAC；内录（internal/shell）保持 PCM 不动。
        val aacCodec = if (label == "mic" && encodeAac) createAacEncoder(sr) else null
        if (label == "mic" && encodeAac && aacCodec == null) {
            try { record.stop() } catch (_: Exception) {}
            try { record.release() } catch (_: Exception) {}
            running = false; isRunning = false; rec = null
            return "aac_encoder_unavailable"
        }
        source = label
        val readChunk = minOf(TARGET_READ_BYTES, maxOf(1024, record.bufferSizeInFrames * 4))
        worker = thread(name = "bbcast-audio-$label") {
            val chunk = ByteArray(readChunk)
            var samplesSent = 0L
            var lastLog = System.currentTimeMillis()
            var accSq = 0L; var accN = 0L; var accFrames = 0L
            var silentSecs = 0; var silenceLogged = false
            while (running) {
                val n = try { record.read(chunk, 0, chunk.size) } catch (_: Exception) { -1 }
                if (n > 0) {
                    if (aacCodec != null) {
                        feedAac(aacCodec, client, chunk, n, sr, samplesSent)
                        samplesSent += n / 2
                    } else {
                        safePcm(client, chunk, n, sr)
                    }
                    accFrames++
                    var i = 0
                    while (i + 1 < n) {
                        val v = (chunk[i].toInt() and 0xFF) or ((chunk[i + 1].toInt() and 0xFF) shl 8)
                        val s = v.toShort().toLong(); accSq += s * s; accN++; i += 8
                    }
                    val now = System.currentTimeMillis()
                    if (now - lastLog >= 1000) {
                        lastRms = if (accN > 0) Math.sqrt(accSq.toDouble() / accN) / 32768.0 else 0.0
                        // 连续全零 5 秒记一次：麦克风被占用/静音/拔出时不再无声无息。
                        if (accSq == 0L) {
                            silentSecs++
                            if (silentSecs >= 5 && !silenceLogged) {
                                silenceLogged = true
                                Diag.log("[音频采集] AudioCapture[$label] 连续静音 ${silentSecs} 秒" +
                                if (label == "internal") "（源应用无媒体声/opt-out 禁止捕获/usage 不匹配）"
                                else "（麦克风可能被占用或静音）")
                            }
                        } else {
                            silentSecs = 0; silenceLogged = false
                        }
                        lastLog = now; accSq = 0L; accN = 0L; accFrames = 0
                    }
                } else if (n < 0) {
                    if (running) Diag.log("[音频采集] AudioCapture[$label] 读取失败 code=$n，采集结束")
                    break
                }
            }
            try { if (record.recordingState == AudioRecord.RECORDSTATE_RECORDING) record.stop() } catch (_: Exception) {}
            try { record.release() } catch (_: Exception) {}
            try { aacCodec?.stop() } catch (_: Exception) {}
            try { aacCodec?.release() } catch (_: Exception) {}
            running = false; isRunning = false
        }
        Diag.log("[音频采集] 开始 来源=$label 采样率=$sr" + if (aacCodec != null) " AAC编码" else "")
        return "ok"
    }

    /** 喂一帧 PCM 给 AAC 编码器并排空输出裸帧发送；编码器满时丢弃本帧保实时（不阻塞采集）。 */
    private fun feedAac(codec: MediaCodec, client: AgentClient, pcm: ByteArray, n: Int, sr: Int, samplesSent: Long) {
        try {
            val idx = codec.dequeueInputBuffer(10_000)
            if (idx >= 0) {
                val buf = codec.getInputBuffer(idx)
                if (buf != null) {
                    buf.clear()
                    buf.put(pcm, 0, minOf(n, buf.capacity()))
                    codec.queueInputBuffer(idx, 0, minOf(n, buf.capacity()),
                        samplesSent * 1_000_000L / sr, 0)
                }
            }
        } catch (_: Exception) {}
        val info = MediaCodec.BufferInfo()
        while (true) {
            val idx = try { codec.dequeueOutputBuffer(info, 0) } catch (_: Exception) { return }
            if (idx < 0) return
            try {
                val buf = codec.getOutputBuffer(idx)
                if (buf != null && info.size > 0 &&
                    (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0) {
                    buf.position(info.offset)
                    buf.limit(info.offset + info.size)
                    val frame = ByteArray(info.size)
                    buf.get(frame)
                    safeAudio(client, frame, frame.size, sr, 1)
                }
            } catch (_: Exception) {
            } finally {
                try { codec.releaseOutputBuffer(idx, false) } catch (_: Exception) {}
            }
        }
    }

    // ---------------- shell 身份内录（AudioEngine: playback / output / legacy） ----------------
    private fun startShell(ctx: Context, client: AgentClient, mode: String): String {
        appCtx = ctx.applicationContext
        logPath = EngineLog.path(ctx, "bbcast_audio.log")
        EngineLog.cleanupLegacy(ctx, "bbcast_audio.log")
        val port = freePort()
        val token = randomToken()
        val apk = ctx.applicationInfo.sourceDir.replace("'", "'\\''")
        val uid = ctx.applicationInfo.uid
        val inner = "CLASSPATH='$apk' app_process /system/bin --nice-name=bbcast_audio com.bbcast.tv.virtual.AudioEngine $port '$token' $uid $mode"
        Diag.log("[音频采集][shell/$mode] 启动音频引擎 port=$port")
        try {
            // 先清理旧引擎，再后台拉起（与虚拟屏引擎同套路）
            Adb.exec(ctx, "for p in \$(pidof bbcast_audio 2>/dev/null); do kill \$p 2>/dev/null; done; " +
                "(setsid sh -c \"$inner\" </dev/null >'$logPath' 2>&1 &); sleep 0.4")
        } catch (e: Exception) {
            Diag.log("[音频采集][shell/$mode] 引擎启动命令失败：${e.message}")
            return "shell_exec_failed"
        }

        var lastConnectError: Exception? = null
        for (attempt in 0 until 20) {
            val s = Socket()
            try {
                s.connect(InetSocketAddress("127.0.0.1", port), 700)
            } catch (e: Exception) {
                // 引擎还没 bind 时连接被拒属正常，继续等；这不是最终失败原因。
                lastConnectError = e
                try { s.close() } catch (_: Exception) {}
                try { Thread.sleep(250) } catch (_: InterruptedException) { Thread.currentThread().interrupt(); break }
                continue
            }
            // 已连上：引擎是单客户端，这次连接即被消费。握手成败都是最终结果，
            // 不能再重试——重试只会得到 ECONNREFUSED 并掩盖真正的握手错误。
            try {
                s.tcpNoDelay = true
                s.soTimeout = 6000
                val o = DataOutputStream(s.getOutputStream())
                o.writeByte(0); o.writeUTF(token); o.flush()
                val input = DataInputStream(s.getInputStream())
                while (true) {
                    val p = readPacket(input)
                        ?: throw IllegalStateException("音频引擎握手中断（EOF）")
                    when (p.type) {
                        8 -> Diag.log("[音频引擎] " + String(p.data, Charsets.UTF_8))
                        9 -> {
                            val hello = JSONObject(String(p.data, Charsets.UTF_8))
                            if (!hello.optBoolean("ok", false)) {
                                val reason = hello.optString("reason", "unknown")
                                val detail = hello.optString("detail", "")
                                Diag.log("[音频采集][shell/$mode] 引擎采集失败 reason=$reason detail=$detail")
                                try { s.close() } catch (_: Exception) {}
                                fetchEngineLog(ctx)
                                return shellReason(mode, reason)
                            }
                            val sr = hello.optInt("sampleRate", 48000)
                                .let { if (it in 8000..48000) it else 48000 }
                            val channels = hello.optInt("channels", 1)
                            if (channels != 1) {
                                Diag.log("[音频采集][shell/$mode] 引擎声道数异常 channels=$channels，按单声道处理")
                            }
                            s.soTimeout = 0
                            shellSocket = s; shellOut = o
                            running = true; isRunning = true; frames = 0; shellGen++
                            source = "shell-$mode"
                            worker = thread(name = "bbcast-audio-shell") { shellReadLoop(input, client, sr, mode) }
                            Diag.log("[音频采集][shell/$mode] 引擎就绪 sr=$sr port=$port" +
                                if (mode == "output" || mode == "playback-mute") "（已屏蔽物理外放）" else "")
                            return "ok"
                        }
                        else -> throw IllegalStateException("音频握手类型错误 type=${p.type}")
                    }
                }
            } catch (e: Exception) {
                Diag.log("[音频采集][shell/$mode] 握手失败：${e.javaClass.simpleName}: ${e.message}")
                try { s.close() } catch (_: Exception) {}
                shellSocket = null; shellOut = null
                fetchEngineLog(ctx)
                return "shell_handshake_failed"
            }
        }
        Diag.log("[音频采集][shell/$mode] 引擎未监听端口：${lastConnectError?.message}")
        fetchEngineLog(ctx)
        return "shell_engine_not_started"
    }

    /** 引擎 hello 的失败码映射为对外稳定的 reason。 */
    private fun shellReason(mode: String, reason: String): String = when (reason) {
        "no_permission" -> if (mode == "legacy") "shell_legacy_no_permission" else "shell_no_permission"
        "policy_register_failed" -> "shell_policy_register_failed"
        "record_not_initialized" -> "shell_record_not_initialized"
        "record_start_failed" -> "shell_record_start_failed"
        else -> "shell_${mode}_failed"
    }

    /** 失败时把引擎日志尾部读回来，否则引擎日志写了也没人看。 */
    private fun fetchEngineLog(ctx: Context) {
        try {
            val tail = Adb.exec(ctx, "tail -n 40 '$logPath' 2>/dev/null || true").trim()
            if (tail.isNotEmpty()) {
                Diag.log("[音频引擎日志] " + tail.takeLast(4000).replace("\n", "\n[音频引擎日志] "))
            }
        } catch (_: Exception) {
        }
    }

    private fun shellReadLoop(input: DataInputStream, client: AgentClient, sr: Int, mode: String) {
        var lastLog = System.currentTimeMillis()
        var accSq = 0L; var accN = 0L; var accFrames = 0L
        var silentSecs = 0; var silenceLogged = false
        var peak = 0; var nonzeroLogged = false; var fallbackDone = false
        val myGen = shellGen
        try {
            while (running) {
                val p = readPacket(input) ?: break
                when (p.type) {
                    1 -> {
                        safePcm(client, p.data, p.data.size, sr)
                        accFrames++
                        var i = 0
                        while (i + 1 < p.data.size) {
                            val v = (p.data[i].toInt() and 0xFF) or ((p.data[i + 1].toInt() and 0xFF) shl 8)
                            val s = v.toShort().toLong(); accSq += s * s; accN++
                            val a = kotlin.math.abs(s.toInt()); if (a > peak) peak = a
                            i += 8
                        }
                        val now = System.currentTimeMillis()
                        if (now - lastLog >= 1000) {
                            lastRms = if (accN > 0) Math.sqrt(accSq.toDouble() / accN) / 32768.0 else 0.0
                            // shell 内录连续全零 5 秒记一次：源应用 opt-out/
                            // 无媒体声时不再无声无息（不自动切会静音设备的模式）
                            if (peak > 0 && !nonzeroLogged) {
                                nonzeroLogged = true
                                Diag.log("[音频采集][shell/$mode] 采集峰值 peak=$peak")
                            }
                            if (accSq == 0L) {
                                silentSecs++
                                if (silentSecs >= 5 && !silenceLogged) {
                                    silenceLogged = true
                                    Diag.log("[音频采集][shell/$mode] 连续静音 ${silentSecs} 秒 peak=0（源应用无媒体声或 opt-out 禁止捕获）")
                                }
                                // playback-mute 全零：策略注册前已创建的播放轨
                                // 不重路由进只回环 mix（虚拟屏先播后开音频即中），
                                // 切 output(REMOTE_SUBMIX 整机输出) 同样屏蔽外放
                                if (mode == "playback-mute" && silentSecs >= 6 && !fallbackDone) {
                                    fallbackDone = true
                                    val ctx = appCtx
                                    if (ctx != null) {
                                        Diag.log("[音频采集][shell/playback-mute] 全零 6 秒，切 output 整机输出捕获")
                                        thread(name = "bbcast-audio-fallback") {
                                            if (shellGen == myGen && running) {
                                                stop()
                                                val r = startShell(ctx, client, "output")
                                                if (r != "ok") Diag.log("[音频采集] output 回退失败($r)")
                                            }
                                        }
                                    }
                                }
                            } else { silentSecs = 0; silenceLogged = false }
                            lastLog = now; accSq = 0L; accN = 0L; accFrames = 0; peak = 0
                        }
                    }
                    8 -> Diag.log("[音频引擎] " + String(p.data, Charsets.UTF_8))
                    else -> {}
                }
            }
        } catch (e: Exception) {
            if (running) Diag.log("[音频采集][shell/$mode] 读取结束：${e.message}")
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
        val wasRunning = running || isRunning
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
        appCtx?.let { EngineLog.removeFallback(it, logPath) }
        if (wasRunning) Diag.log("[音频采集] AudioCapture 停止")
    }
}
