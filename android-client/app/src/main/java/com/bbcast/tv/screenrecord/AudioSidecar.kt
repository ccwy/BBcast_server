package com.bbcast.tv.screenrecord

import android.annotation.SuppressLint
import android.content.Context
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.os.Build
import com.bbcast.tv.AudioCapture
import com.bbcast.tv.Diag
import com.bbcast.tv.Perms
import com.bbcast.tv.ScreenCaptureService
import com.bbcast.tv.ShellAudioEngine
import com.bbcast.tv.Watchdogs
import kotlinx.coroutines.delay
import java.io.File
import java.io.FileOutputStream
import kotlin.concurrent.thread

/**
 * 录屏声音 PCM 来源（两模式共用）：按所选声音档打开，
 * 客户端模式写文件停后混音、服务端模式实时编 AAC。
 * - SHELL：shell 整机输出（REMOTE_SUBMIX），复用实时画面
 *   [ShellAudioEngine] output-speaker 机制，Android 11+ 且 ADB
 *   已授权（模块启动前已检查），引擎失败明确报错不切换。
 * - SCREEN：屏幕录制内录（AudioPlaybackCapture），Android 10+
 *   且屏幕采集授权（模块启动前已确保），以下版本策略已拒绝，
 *   不拿麦克风冒充。
 * 消费者回调在采集线程同步执行，stop 返回后不再回调。
 */
internal interface PcmCapture {
    val sampleRate: Int
    val label: String
    /** 采集途中失败（引擎退出/读取失败），无错误为 null；stop 后可读。 */
    val error: String?
    fun start(consumer: (ByteArray, Int) -> Unit)
    fun stop()
}

internal object PcmCaptureFactory {

    fun open(ctx: Context, source: ScreenRecordPolicy.AudioSource): PcmCapture =
        when (source) {
            ScreenRecordPolicy.AudioSource.SHELL -> openShell(ctx)
            ScreenRecordPolicy.AudioSource.SCREEN -> openScreen()
            ScreenRecordPolicy.AudioSource.NONE ->
                throw IllegalArgumentException("无声音不打开录音")
        }

    private fun openShell(ctx: Context): PcmCapture {
        if (Build.VERSION.SDK_INT < 30) {
            throw IllegalStateException("shell 整机输出录屏声音需要 Android 11+")
        }
        // 引擎单客户端：实时画面 shell 声音正在用时明确拒绝，不杀引擎抢占。
        if (AudioCapture.isRunning && AudioCapture.source.startsWith("shell-")) {
            throw IllegalStateException(
                "实时画面 shell 声音正在使用整机输出，录屏 shell 声音不可用，请先停止实时画面声音")
        }
        val engine = try {
            ShellAudioEngine.open(
                ctx, "output-speaker", "bbcast_audio_record.log", "[录屏][shell]")
        } catch (e: ShellAudioEngine.OpenException) {
            throw IllegalStateException(
                "shell 整机输出录屏声音启动失败（${e.reason}），请确认 ADB 已授权后重试")
        }
        return ShellPcmCapture(engine)
    }

    @SuppressLint("MissingPermission")
    private fun openScreen(): PcmCapture {
        if (Build.VERSION.SDK_INT < 29) {
            throw IllegalStateException("屏幕录制内录需要 Android 10+")
        }
        val projection = ScreenCaptureService.currentProjection()
            ?: throw IllegalStateException("屏幕采集未授权，无法屏幕录制内录")
        if (!ScreenCaptureService.projectionFgsReady()) {
            throw IllegalStateException("屏幕采集前台服务类型未就绪，屏幕录制内录会被静音，已拒绝")
        }
        val config = AudioPlaybackCaptureConfiguration.Builder(projection)
            .addMatchingUsage(AudioAttributes.USAGE_MEDIA)
            .addMatchingUsage(AudioAttributes.USAGE_GAME)
            .addMatchingUsage(AudioAttributes.USAGE_UNKNOWN)
            .build()
        val rate = 44100
        val minBuf = AudioRecord.getMinBufferSize(
            rate, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val record = AudioRecord.Builder()
            .setAudioFormat(
                AudioFormat.Builder()
                    .setSampleRate(rate)
                    .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .build())
            .setBufferSizeInBytes(maxOf(minBuf * 2, 64 * 1024))
            .setAudioPlaybackCaptureConfig(config)
            .build()
        if (record.state != AudioRecord.STATE_INITIALIZED) {
            record.release()
            throw IllegalStateException("屏幕录制内录 AudioRecord 初始化失败")
        }
        return AudioRecordPcmCapture(record, rate, "屏幕录制内录")
    }

    /**
     * screen 声音档启动前确保屏幕采集授权（三通道同口径）：
     * 无投影时触发屏幕共享授权（看门狗开自动确认、关手动确认），
     * 等 25 秒仍无授权明确报错，不切换声音档。录制开始前调用，
     * 避免授权等待造成音画错位。投影通道画面本身也走同一确保逻辑。
     */
    suspend fun ensureProjection(ctx: Context) {
        if (ScreenCaptureService.currentProjection() != null) return
        Diag.log("[录屏] 无屏幕采集授权，触发屏幕共享授权")
        Perms.requestScreenConsent(ctx, "服务端录屏",
            autoConfirm = Watchdogs.enabled(ctx, Watchdogs.SCREEN_AUTO))
        val deadline = System.currentTimeMillis() + 25_000
        while (System.currentTimeMillis() < deadline) {
            if (ScreenCaptureService.currentProjection() != null) return
            delay(500)
        }
        throw IllegalStateException("屏幕共享授权未完成：请在设备上确认授权弹窗，或开启看门狗屏幕采集自动化后重试")
    }
}

private class ShellPcmCapture(private val engine: ShellAudioEngine) : PcmCapture {
    override val sampleRate: Int = engine.sampleRate
    override val label: String = "shell 整机输出"
    @Volatile override var error: String? = null
        private set
    @Volatile private var running = false
    private var worker: Thread? = null

    override fun start(consumer: (ByteArray, Int) -> Unit) {
        running = true
        worker = thread(name = "bbcast-screenrecord-shell-audio") {
            while (running) {
                val data = engine.readPcm()
                if (data == null) {
                    if (running) {
                        error = "shell 整机输出声音中断（音频引擎退出）"
                        Diag.log("[录屏] $error")
                    }
                    break
                }
                if (data.isNotEmpty()) consumer(data, data.size)
            }
        }
        Diag.log("[录屏] shell 整机输出声音已启动（${sampleRate}Hz）")
    }

    override fun stop() {
        running = false
        engine.close()
        try { worker?.join(2000) } catch (_: Exception) {}
        worker = null
    }
}

private class AudioRecordPcmCapture(
    private val record: AudioRecord,
    override val sampleRate: Int,
    override val label: String,
) : PcmCapture {
    @Volatile override var error: String? = null
        private set
    @Volatile private var running = false
    private var worker: Thread? = null

    override fun start(consumer: (ByteArray, Int) -> Unit) {
        running = true
        if (record.recordingState != AudioRecord.RECORDSTATE_RECORDING) {
            record.startRecording()
        }
        worker = thread(name = "bbcast-screenrecord-audio") {
            val buf = ByteArray(4096)
            while (running) {
                val n = record.read(buf, 0, buf.size)
                if (n > 0) {
                    consumer(buf, n)
                } else if (n < 0) {
                    if (running) {
                        error = "录屏声音读取失败 code=$n（$label）"
                        Diag.log("[录屏] $error")
                    }
                    break
                }
            }
        }
        Diag.log("[录屏] $label 声音已启动（${sampleRate}Hz）")
    }

    override fun stop() {
        running = false
        try { record.stop() } catch (_: Exception) {}
        try { worker?.join(2000) } catch (_: Exception) {}
        worker = null
        try { record.release() } catch (_: Exception) {}
    }
}

/**
 * 客户端模式声音侧车：录制期间把 PCM16 单声道写本地文件，停止后由
 * [Mp4AudioMuxer] 编 AAC 混入 MP4。服务端模式不用侧车，
 * 实时 AAC 见 [RealtimeAacEncoder]。
 */
class AudioSidecar private constructor(
    private val capture: PcmCapture,
    private val pcmFile: File,
) {
    val sampleRate: Int get() = capture.sampleRate
    val error: String? get() = capture.error
    @Volatile var peak: Int = 0
        private set
    private var out: FileOutputStream? = null

    /**
     * startPadUs：通道已先启动、声音后打开（shell 引擎握手等）的延迟，
     * 先垫等长静音再采集，停后混音音画对齐不提前。
     */
    fun start(startPadUs: Long = 0) {
        val stream = FileOutputStream(pcmFile)
        out = stream
        val padBytes = (startPadUs.coerceIn(0, 30_000_000) * sampleRate / 1_000_000 * 2)
            .toInt()
        if (padBytes > 0) {
            val zeros = ByteArray(8192)
            var left = padBytes
            while (left > 0) {
                val n = minOf(left, zeros.size)
                stream.write(zeros, 0, n)
                left -= n
            }
            Diag.log("[录屏] 声音侧车垫静音 ${startPadUs / 1000}ms 对齐画面")
        }
        capture.start { buf, n ->
            try {
                stream.write(buf, 0, n)
            } catch (e: Exception) {
                Diag.log("[录屏] 声音侧车写文件失败：${e.javaClass.simpleName}: ${e.message}")
            }
            var i = 0
            while (i + 1 < n) {
                val v = ((buf[i + 1].toInt() shl 8) or (buf[i].toInt() and 0xFF))
                    .toShort().toInt()
                val a = if (v < 0) -v else v
                if (a > peak) peak = a
                i += 2
            }
        }
        Diag.log("[录屏] 声音侧车已启动（${capture.label}，${sampleRate}Hz）")
    }

    /** 停止并返回 PCM 文件；峰值为 0 时日志明示（内录被源应用禁止等）。 */
    fun stop(): File {
        capture.stop()
        try { out?.close() } catch (_: Exception) {}
        out = null
        Diag.log("[录屏] 声音侧车停止（${capture.label}，peak=$peak，${pcmFile.length()} 字节）" +
            if (peak == 0) "，全程静音" else "")
        return pcmFile
    }

    companion object {
        fun open(ctx: Context, source: ScreenRecordPolicy.AudioSource, pcmFile: File): AudioSidecar =
            AudioSidecar(PcmCaptureFactory.open(ctx, source), pcmFile)
    }
}
