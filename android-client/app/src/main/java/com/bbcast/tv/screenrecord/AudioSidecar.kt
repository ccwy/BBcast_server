package com.bbcast.tv.screenrecord

import android.annotation.SuppressLint
import android.content.Context
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.os.Build
import com.bbcast.tv.Diag
import com.bbcast.tv.MicCapture
import com.bbcast.tv.ScreenCaptureService
import java.io.File
import java.io.FileOutputStream
import kotlin.concurrent.thread

/**
 * 录屏声音侧车：录制期间把 PCM16 单声道写本地文件，停止后由
 * [Mp4AudioMuxer] 编 AAC 混入 MP4。来源按策略分类：
 * 屏幕采集 Android 10+ 系统内录（AudioPlaybackCapture），其余麦克风
 * （调用现有 MicCapture 选源/授权，不复制其逻辑）。
 */
class AudioSidecar private constructor(
    private val record: AudioRecord,
    val sampleRate: Int,
    private val pcmFile: File,
    private val sourceLabel: String,
) {
    @Volatile private var running = false
    private var worker: Thread? = null
    @Volatile var peak: Int = 0
        private set

    fun start() {
        running = true
        if (record.recordingState != AudioRecord.RECORDSTATE_RECORDING) record.startRecording()
        worker = thread(name = "bbcast-screenrecord-audio") {
            val buf = ByteArray(8192)
            try {
                FileOutputStream(pcmFile).use { out ->
                    while (running) {
                        val n = record.read(buf, 0, buf.size)
                        if (n > 0) {
                            out.write(buf, 0, n)
                            var i = 0
                            while (i + 1 < n) {
                                val v = ((buf[i + 1].toInt() shl 8) or (buf[i].toInt() and 0xFF))
                                    .toShort().toInt()
                                val a = if (v < 0) -v else v
                                if (a > peak) peak = a
                                i += 2
                            }
                        } else if (n < 0) {
                            Diag.log("[录屏] 声音侧车读取失败 code=$n（$sourceLabel）")
                            break
                        }
                    }
                }
            } catch (e: Exception) {
                Diag.log("[录屏] 声音侧车异常：${e.javaClass.simpleName}: ${e.message}")
            }
        }
        Diag.log("[录屏] 声音侧车已启动（$sourceLabel，${sampleRate}Hz）")
    }

    /** 停止并返回 PCM 文件；峰值为 0 时日志明示（内录被源应用禁止等）。 */
    fun stop(): File {
        running = false
        try { record.stop() } catch (_: Exception) {}
        try { worker?.join(2000) } catch (_: Exception) {}
        try { record.release() } catch (_: Exception) {}
        Diag.log("[录屏] 声音侧车停止（$sourceLabel，peak=$peak，${pcmFile.length()} 字节）" +
            if (peak == 0) "，全程静音" else "")
        return pcmFile
    }

    companion object {
        fun open(ctx: Context, source: ScreenRecordPolicy.AudioSource, pcmFile: File): AudioSidecar {
            return when (source) {
                ScreenRecordPolicy.AudioSource.INTERNAL -> openInternal(pcmFile)
                ScreenRecordPolicy.AudioSource.MIC -> openMic(ctx, pcmFile)
                ScreenRecordPolicy.AudioSource.NONE ->
                    throw IllegalArgumentException("无声音不打开侧车")
            }
        }

        @SuppressLint("MissingPermission")
        private fun openInternal(pcmFile: File): AudioSidecar {
            if (Build.VERSION.SDK_INT < 29) {
                throw IllegalStateException("系统内录需要 Android 10+")
            }
            val projection = ScreenCaptureService.currentProjection()
                ?: throw IllegalStateException("屏幕采集未授权，无法系统内录")
            if (!ScreenCaptureService.projectionFgsReady()) {
                throw IllegalStateException("屏幕采集前台服务类型未就绪，系统内录会被静音，已拒绝")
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
                throw IllegalStateException("系统内录 AudioRecord 初始化失败")
            }
            return AudioSidecar(record, rate, pcmFile, "系统内录")
        }

        private fun openMic(ctx: Context, pcmFile: File): AudioSidecar {
            val (opened, reason) = MicCapture.open(ctx, "录屏")
            if (opened == null) {
                throw IllegalStateException("麦克风不可用（$reason），录屏声音无法录制")
            }
            return AudioSidecar(opened.record, opened.sampleRate, pcmFile, "麦克风 ${opened.sourceName}")
        }
    }
}
