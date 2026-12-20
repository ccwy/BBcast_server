package com.bbcast.tv

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.MediaRecorder
import android.os.Build
import android.os.Looper
import android.os.SystemClock

/**
 * 麦克风打开与实测选源（实时监听/对讲与设备录音共用）。
 *
 * 车机（如 FYT UIS7862，Android 8.1）麦克风常挂在蓝牙/语音助手通路上：
 * 某个 AudioSource 能初始化、能进入 RECORDING，却恒读到全零静音，
 * 只看 state/recordingState 会误判采集正常。因此每个候选源都要实读一小段，
 * 出现非零样本才采用；全零就换下一个源，全源静音明确报 mic_silent，
 * 不假装在采集。采样率在初始化失败时依次降档 44100 → 48000 → 16000。
 */
object MicCapture {
    class Opened(
        val record: AudioRecord,
        val sourceName: String,
        val sampleRate: Int,
        val maxAbs: Int,
    )

    private const val PROBE_MS = 700L

    /**
     * 打开麦克风并已进入 RECORDING。成功返回 Opened，失败返回原因码：
     * no_record_audio / mic_silent / record_init_failed / record_not_initialized / record_start_failed。
     * 麦克风直接由系统处理：VOICE_COMMUNICATION 为首选源（系统降噪/回声
     * 消除/增益），不禁用 NoiseSuppressor/AEC/AGC；该源静音/初始化失败时
     * 依次回退 MIC → UNPROCESSED → VOICE_RECOGNITION，实测非零才采用。
     */
    @Volatile private var lastPermAskAt = 0L

    /**
     * 麦克风权限未授予时拉起客户端当前页/落点页弹窗并等待用户允许
     * （与相机 ensureCameraAllowed 同口径）。此前直接报 no_record_audio
     * 不弹窗：首次安装从网页开监听/录音必然失败、设备上无任何提示，
     * 表现为偶发不采集。等待上限 8 秒（设备录音中继超时 10 秒内）；
     * 主线程调用不阻塞等待，只弹窗后返回未授予。
     */
    fun ensureMicAllowed(ctx: Context, logTag: String): Boolean {
        if (ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) ==
            PackageManager.PERMISSION_GRANTED) return true
        val now = SystemClock.elapsedRealtime()
        if (now - lastPermAskAt > 15000) {
            lastPermAskAt = now
            if (Perms.requestLocal(ctx, "microphone")) {
                Diag.log("[$logTag] 麦克风未授权，已请求麦克风权限")
            } else {
                Diag.log("[$logTag] 拉起麦克风授权界面失败")
            }
        }
        if (Looper.myLooper() == Looper.getMainLooper()) return false
        val deadline = SystemClock.elapsedRealtime() + 8000
        while (SystemClock.elapsedRealtime() < deadline &&
            ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            SystemClock.sleep(200)
        }
        val ok = ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) ==
            PackageManager.PERMISSION_GRANTED
        Diag.log(if (ok) "[$logTag] 用户已授权麦克风，继续采集"
            else "[$logTag] 麦克风权限未授予")
        return ok
    }

    @SuppressLint("MissingPermission")
    fun open(ctx: Context, logTag: String): Pair<Opened?, String> {
        if (!ensureMicAllowed(ctx, logTag)) return null to "no_record_audio"
        // 开麦前强制补 FGS microphone 类型（与相机打开前同口径）：
        // 首次安装在计算器页授予、开机/覆盖升级后台降级丢类型后，
        // 后台 AudioRecord 被系统喂全零静音，逐源探测全静音误报
        // mic_silent。此前只有主页 onResume 补类型，计算器落点默认
        // 开时主页不恢复，类型一直缺失。
        AgentService.refreshForegroundTypes(ctx, forceRetry = true)
        val am = ctx.getSystemService(Context.AUDIO_SERVICE) as? AudioManager
        val unprocessedOk = Build.VERSION.SDK_INT >= 24 &&
            am?.getProperty(AudioManager.PROPERTY_SUPPORT_AUDIO_SOURCE_UNPROCESSED) == "true"
        val sources = mutableListOf<Pair<Int, String>>()
        sources += MediaRecorder.AudioSource.VOICE_COMMUNICATION to "VOICE_COMMUNICATION"
        sources += MediaRecorder.AudioSource.MIC to "MIC"
        if (unprocessedOk) sources += MediaRecorder.AudioSource.UNPROCESSED to "UNPROCESSED"
        sources += MediaRecorder.AudioSource.VOICE_RECOGNITION to "VOICE_RECOGNITION"

        var lastReason = "record_init_failed"
        var sawSilent = false
        // 全源静音重试一轮：首次安装 HAL 冷启动/刚补 FGS 类型时首轮
        // 探测可能全零，隔 500ms 补类型后再测，避免偶发不采集。
        for (attempt in 0..1) {
        if (attempt == 1) {
            if (!sawSilent) break
            Diag.log("[$logTag] 麦克风全源静音，补前台类型后重试一轮")
            AgentService.refreshForegroundTypes(ctx, forceRetry = true)
            SystemClock.sleep(500)
            sawSilent = false
        }
        for ((source, name) in sources) {
            for (sr in intArrayOf(44100, 48000, 16000)) {
                val minBuf = AudioRecord.getMinBufferSize(
                    sr, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
                if (minBuf <= 0) {
                    lastReason = "record_not_initialized"
                    continue
                }
                val record = try {
                    AudioRecord.Builder()
                        .setAudioSource(source)
                        .setAudioFormat(
                            AudioFormat.Builder()
                                .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                                .setSampleRate(sr)
                                .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                                .build()
                        )
                        // 大缓冲防读/编码线程偶发阻塞时溢出丢样断音（容量不增加延迟）
                        .setBufferSizeInBytes(maxOf(minBuf * 4, 65536))
                        .build()
                } catch (e: Exception) {
                    Diag.log("[$logTag] 麦克风 $name/${sr}Hz 初始化失败：${e.javaClass.simpleName}: ${e.message}")
                    lastReason = "record_init_failed"
                    continue
                }
                if (record.state != AudioRecord.STATE_INITIALIZED) {
                    try { record.release() } catch (_: Exception) {}
                    lastReason = "record_not_initialized"
                    continue
                }
                try {
                    record.startRecording()
                } catch (e: Exception) {
                    try { record.release() } catch (_: Exception) {}
                    Diag.log("[$logTag] 麦克风 $name/${sr}Hz 启动失败：${e.javaClass.simpleName}: ${e.message}")
                    lastReason = "record_start_failed"
                    continue
                }
                if (record.recordingState != AudioRecord.RECORDSTATE_RECORDING) {
                    try { record.release() } catch (_: Exception) {}
                    lastReason = "record_start_failed"
                    continue
                }
                val maxAbs = probe(record)
                if (maxAbs > 0) {
                    val sys = if (name == "VOICE_COMMUNICATION") "系统降噪/回声消除/增益，" else ""
                    Diag.log("[$logTag] 麦克风采用 $name/${sr}Hz（${sys}探测峰值 $maxAbs）")
                    return Opened(record, name, sr, maxAbs) to "ok"
                }
                // 能录但全零：该源在本机被静音/未接通，换源而不是换采样率。
                if (maxAbs == 0) sawSilent = true else lastReason = "record_start_failed"
                Diag.log("[$logTag] 麦克风 $name/${sr}Hz 探测${if (maxAbs == 0) "全零静音" else "读取失败"}，换下一音源")
                try { record.stop() } catch (_: Exception) {}
                try { record.release() } catch (_: Exception) {}
                break
            }
        }
        }
        if (sawSilent) {
            Diag.log("[$logTag] 麦克风全部音源静音：系统麦克风静音=${am?.isMicrophoneMute} " +
                "FGS麦克风类型=${AgentService.hasMicFgsType()} AppOps=${micAppOps(ctx)} 输入设备=${inputDevices(am)}")
            return null to "mic_silent"
        }
        return null to lastReason
    }

    /** 实读至多 PROBE_MS，出现非零样本即返回峰值；全零返回 0，读错误返回 -1。 */
    private fun probe(record: AudioRecord): Int {
        val chunk = ByteArray(2048)
        val deadline = System.currentTimeMillis() + PROBE_MS
        var maxAbs = 0
        while (System.currentTimeMillis() < deadline) {
            val n = try { record.read(chunk, 0, chunk.size) } catch (_: Exception) { -1 }
            if (n < 0) return -1
            var i = 0
            while (i + 1 < n) {
                val v = ((chunk[i].toInt() and 0xFF) or ((chunk[i + 1].toInt() and 0xFF) shl 8)).toShort().toInt()
                val a = if (v < 0) -v else v
                if (a > maxAbs) maxAbs = a
                i += 2
            }
            if (maxAbs > 0) return maxAbs
        }
        return 0
    }

    /** AppOps 实际模式：权限显示已授予但系统隐私开关/AppOps 拦截时采集恒静音 */
    private fun micAppOps(ctx: Context): String = try {
        val ops = ctx.getSystemService(Context.APP_OPS_SERVICE) as? android.app.AppOpsManager
            ?: return "未知"
        val mode = if (Build.VERSION.SDK_INT >= 29) {
            ops.unsafeCheckOpNoThrow(android.app.AppOpsManager.OPSTR_RECORD_AUDIO,
                android.os.Process.myUid(), ctx.packageName)
        } else {
            @Suppress("DEPRECATION")
            ops.checkOpNoThrow(android.app.AppOpsManager.OPSTR_RECORD_AUDIO,
                android.os.Process.myUid(), ctx.packageName)
        }
        mode.toString()
    } catch (_: Exception) {
        "读取失败"
    }

    private fun inputDevices(am: AudioManager?): String {
        if (am == null || Build.VERSION.SDK_INT < 23) return "未知"
        return try {
            val list = am.getDevices(AudioManager.GET_DEVICES_INPUTS)
            if (list.isEmpty()) "无"
            else list.joinToString(",") { "${it.type}:${it.productName}" }
        } catch (_: Exception) {
            "读取失败"
        }
    }
}
