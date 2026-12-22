package com.bbcast.tv.screenrecord

import android.content.Context
import android.media.MediaRecorder
import android.os.Build
import com.bbcast.tv.BbAccessibilityService
import com.bbcast.tv.Diag
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import java.io.File
import java.io.FileOutputStream

/**
 * 无障碍通道（Android 11+ takeScreenshot，约 1 帧/秒）：
 * 客户端 MP4 把截屏帧绘制到 MediaRecorder Surface 编码落文件、
 * GIF 喂 GifEncoder；服务端 MP4 把截屏帧绘制到 MediaCodec H.264
 * 输入面实时编码上传、GIF JPEG 实时上传。声音由模块按所选档
 * （shell/screen）侧车混音或实时 AAC，本通道只录画面。
 * 无障碍未开启明确报错，不换通道。
 */
class AccessibilityChannel : ScreenRecordChannel {

    private var job: Job? = null
    private var recorder: MediaRecorder? = null
    private var h264: H264SurfaceEncoder? = null
    private var gif: GifEncoder? = null
    private var jpegSender: JpegFrameSender? = null
    private var outputFile: File? = null
    @Volatile private var running = false
    @Volatile private var captureError: String? = null
    private var frameCount = 0

    override val streamError: String?
        get() = captureError ?: h264?.error ?: jpegSender?.error

    override suspend fun start(
        ctx: Context,
        settings: ScreenRecordPolicy.Settings,
        plan: ScreenRecordPolicy.Plan,
        outputFile: File?,
        sink: ScreenRecordFrameSink?,
        startNanoUs: Long,
    ) {
        if (Build.VERSION.SDK_INT < 30) {
            throw IllegalStateException("无障碍录屏需要 Android 11+")
        }
        val a11y = BbAccessibilityService.instance
            ?: throw IllegalStateException("无障碍未开启，无法无障碍录屏")
        this.outputFile = outputFile
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        running = true
        frameCount = 0
        captureError = null
        val clientMp4 = settings.format == ScreenRecordPolicy.Format.MP4 && sink == null
        if (clientMp4) {
            startMp4Client(w, h, outputFile!!)
        }
        startFrameLoop(a11y, settings, plan, w, h, outputFile, sink, startNanoUs)
        Diag.log("[录屏] 无障碍通道已启动（${settings.mode} ${settings.format} ${w}x$h，约 1fps）")
    }

    private fun startMp4Client(w: Int, h: Int, outputFile: File) {
        @Suppress("DEPRECATION") val rec = MediaRecorder()
        try {
            rec.setVideoSource(MediaRecorder.VideoSource.SURFACE)
            rec.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
            rec.setVideoEncoder(MediaRecorder.VideoEncoder.H264)
            rec.setVideoSize(w, h)
            rec.setVideoFrameRate(10)
            rec.setVideoEncodingBitRate(4_000_000)
            rec.setOutputFile(outputFile.absolutePath)
            rec.prepare()
            rec.start()
            recorder = rec
        } catch (e: Exception) {
            try { rec.release() } catch (_: Exception) {}
            running = false
            throw e
        }
    }

    /** 无障碍截屏帧循环：按模式/格式分发到 MediaRecorder/H.264/GIF/JPEG。 */
    private fun startFrameLoop(
        a11y: BbAccessibilityService,
        settings: ScreenRecordPolicy.Settings,
        plan: ScreenRecordPolicy.Plan,
        w: Int, h: Int,
        outputFile: File?,
        sink: ScreenRecordFrameSink?,
        startNanoUs: Long,
    ) {
        val serverMp4 = settings.format == ScreenRecordPolicy.Format.MP4 && sink != null
        val encoder = if (serverMp4) {
            H264SurfaceEncoder(
                width = w, height = h, fps = 1,
                bitrate = (w.toLong() * h * 0.5).toInt().coerceIn(500_000, 8_000_000),
                iFrameIntervalSec = 10,
                frameDurationUs = plan.frameIntervalMs * 1000,
                startNanoUs = startNanoUs, sink = sink,
            ).also { it.start() }
        } else null
        h264 = encoder
        val gifEncoder = if (settings.format == ScreenRecordPolicy.Format.GIF && sink == null) {
            GifEncoder(FileOutputStream(outputFile!!), w, h)
        } else null
        gif = gifEncoder
        val sender = if (settings.format == ScreenRecordPolicy.Format.GIF && sink != null) {
            JpegFrameSender(w, h, plan.frameIntervalMs * 1000, startNanoUs, sink)
        } else null
        jpegSender = sender
        val recorderSurface = recorder?.surface
        job = CoroutineScope(Dispatchers.Default).launch {
            var lastAt = 0L
            var errors = 0
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val jpg = a11y.screenshot()
                    val bmp = ScreenRecordSize.decodeJpeg(jpg)
                    val scaled = ScreenRecordSize.scaleBitmap(bmp, w, h)
                    try {
                        when {
                            encoder != null ->
                                ScreenRecordSize.drawToSurface(encoder.surface, scaled, w, h)
                            recorderSurface != null ->
                                ScreenRecordSize.drawToSurface(recorderSurface, scaled, w, h)
                            gifEncoder != null -> {
                                val pixels = IntArray(w * h)
                                scaled.getPixels(pixels, 0, w, 0, 0, w, h)
                                val now = System.currentTimeMillis()
                                val delayMs = if (lastAt == 0L) plan.frameIntervalMs else now - lastAt
                                lastAt = now
                                synchronized(gifEncoder) { gifEncoder.addFrame(pixels, delayMs) }
                            }
                            sender != null ->
                                sender.offer(ScreenRecordSize.jpegBytes(scaled))
                        }
                    } finally {
                        if (scaled !== bmp) scaled.recycle()
                        bmp.recycle()
                    }
                    frameCount++
                    errors = 0
                } catch (e: Exception) {
                    errors++
                    if (errors == 1 || errors % 10 == 0) {
                        Diag.log("[录屏] 无障碍截屏失败：${e.javaClass.simpleName}: ${e.message}")
                    }
                    if (errors >= 10) {
                        captureError = "无障碍截屏连续失败：${e.javaClass.simpleName}: ${e.message}"
                        Diag.log("[录屏] $captureError，停止采集")
                        break
                    }
                }
                val dt = System.currentTimeMillis() - t0
                delay((plan.frameIntervalMs - dt).coerceAtLeast(100L))
            }
        }
    }

    override suspend fun stop(): File? {
        val server = h264 != null || jpegSender != null
        running = false
        job?.cancel()
        try { job?.join() } catch (_: Exception) {}
        job = null
        // 采集循环已停，再 flush 编码器/JPEG 末帧后返回。
        h264?.stopAndFlush()
        jpegSender?.let { sender ->
            sender.flush()
            Diag.log("[录屏] 无障碍服务端 GIF 已收尾（发送 ${sender.framesSent} 帧）")
        }
        recorder?.let { rec ->
            // 帧太少时 MediaRecorder.stop 可能抛（无有效帧）；文件校验在下方统一判定。
            try { rec.stop() } catch (e: Exception) {
                Diag.log("[录屏] 无障碍 MediaRecorder 停止异常：${e.javaClass.simpleName}: ${e.message}")
            }
            try { rec.release() } catch (_: Exception) {}
            recorder = null
        }
        gif?.let { encoder ->
            synchronized(encoder) { encoder.finish() }
            gif = null
        }
        Diag.log("[录屏] 无障碍通道停止（$frameCount 帧）")
        if (server) {
            if (frameCount == 0 && captureError == null &&
                h264?.error == null && jpegSender?.error == null) {
                captureError = "录屏无帧（无障碍未截到画面）"
            }
            return null
        }
        val out = outputFile ?: throw IllegalStateException("not_recording")
        if (frameCount == 0 || !out.exists() || out.length() == 0L) {
            throw IllegalStateException("录屏文件为空（无障碍未截到帧）")
        }
        return out
    }
}
