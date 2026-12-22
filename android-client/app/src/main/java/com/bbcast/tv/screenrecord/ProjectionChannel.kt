package com.bbcast.tv.screenrecord

import android.content.Context
import android.graphics.Bitmap
import android.graphics.PixelFormat
import android.media.ImageReader
import android.media.MediaRecorder
import android.os.Handler
import android.os.HandlerThread
import com.bbcast.tv.Diag
import com.bbcast.tv.ScreenCaptureService
import kotlinx.coroutines.delay
import java.io.File
import java.io.FileOutputStream

/**
 * 屏幕采集通道：复用现有 ScreenCaptureService 持有的 MediaProjection 与
 * 唯一 VirtualDisplay（attachShotSurface 挂载输出面），不自建投影。
 * 客户端模式 MP4 用 MediaRecorder Surface 硬编落文件、GIF 用
 * ImageReader 帧喂 GifEncoder；服务端模式 MP4 用 MediaCodec H.264
 * Surface 实时编码上传、GIF 用 ImageReader 帧 JPEG 实时上传。
 * 实时画面采集进行中明确拒绝（VirtualDisplay 输出面被编码器占用），不抢占。
 */
class ProjectionChannel : ScreenRecordChannel {

    private var recorder: MediaRecorder? = null
    private var h264: H264SurfaceEncoder? = null
    private var reader: ImageReader? = null
    private var readerThread: HandlerThread? = null
    private var gif: GifEncoder? = null
    private var jpegSender: JpegFrameSender? = null
    private var outputFile: File? = null
    private var lastFrameAt = 0L
    private var frameCount = 0
    @Volatile private var gifRunning = false

    override val streamError: String?
        get() = h264?.error ?: jpegSender?.error

    override suspend fun start(
        ctx: Context,
        settings: ScreenRecordPolicy.Settings,
        plan: ScreenRecordPolicy.Plan,
        outputFile: File?,
        sink: ScreenRecordFrameSink?,
        startNanoUs: Long,
    ) {
        ensureProjection(ctx)
        if (ScreenCaptureService.capturing) {
            throw IllegalStateException("实时画面采集进行中，屏幕采集通道录屏不可用，请先停止实时画面或改用 ADB/无障碍通道")
        }
        this.outputFile = outputFile
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        val dpi = ctx.resources.displayMetrics.densityDpi
        when (settings.format) {
            ScreenRecordPolicy.Format.MP4 ->
                if (sink != null) startMp4Server(w, h, dpi, sink, startNanoUs)
                else startMp4Client(w, h, dpi, outputFile!!)
            ScreenRecordPolicy.Format.GIF ->
                startGif(w, h, dpi, plan.frameIntervalMs, outputFile, sink, startNanoUs)
        }
        Diag.log("[录屏] 屏幕采集通道已启动（${settings.mode} ${settings.format} ${w}x$h）")
    }

    private fun startMp4Client(w: Int, h: Int, dpi: Int, outputFile: File) {
        // 无 Context 构造全版本可用（API 31+ 已弃用但仍工作），避免版本分支。
        @Suppress("DEPRECATION") val rec = MediaRecorder()
        try {
            rec.setVideoSource(MediaRecorder.VideoSource.SURFACE)
            rec.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
            rec.setVideoEncoder(MediaRecorder.VideoEncoder.H264)
            rec.setVideoSize(w, h)
            rec.setVideoFrameRate(30)
            rec.setVideoEncodingBitRate((w.toLong() * h * 30 * 0.12).toInt().coerceIn(2_000_000, 12_000_000))
            rec.setOutputFile(outputFile.absolutePath)
            rec.prepare()
            if (!ScreenCaptureService.attachShotSurface(rec.surface, w, h, dpi)) {
                throw IllegalStateException("屏幕采集输出面挂载失败（实时画面可能正在采集）")
            }
            rec.start()
            recorder = rec
        } catch (e: Exception) {
            ScreenCaptureService.detachShotSurface()
            try { rec.release() } catch (_: Exception) {}
            throw e
        }
    }

    private fun startMp4Server(
        w: Int, h: Int, dpi: Int, sink: ScreenRecordFrameSink, startNanoUs: Long,
    ) {
        val encoder = H264SurfaceEncoder(
            width = w, height = h, fps = 30,
            bitrate = (w.toLong() * h * 30 * 0.12).toInt().coerceIn(2_000_000, 12_000_000),
            iFrameIntervalSec = 2,
            frameDurationUs = 1_000_000L / 30,
            startNanoUs = startNanoUs, sink = sink,
            // 静止画面 VirtualDisplay 不出新帧：重复上一帧保活，
            // 与实时画面编码器同口径（500ms）。
            repeatPreviousUs = 500_000L,
            maxFpsToEncoder = 30,
        )
        encoder.start()
        if (!ScreenCaptureService.attachShotSurface(encoder.surface, w, h, dpi)) {
            encoder.stopAndFlush()
            throw IllegalStateException("屏幕采集输出面挂载失败（实时画面可能正在采集）")
        }
        h264 = encoder
    }

    private fun startGif(
        w: Int, h: Int, dpi: Int, intervalMs: Long,
        outputFile: File?, sink: ScreenRecordFrameSink?, startNanoUs: Long,
    ) {
        val encoder = if (sink == null) GifEncoder(FileOutputStream(outputFile!!), w, h) else null
        val sender = if (sink != null) {
            JpegFrameSender(w, h, intervalMs * 1000, startNanoUs, sink)
        } else null
        val imageReader = ImageReader.newInstance(w, h, PixelFormat.RGBA_8888, 2)
        val thread = HandlerThread("bbcast-screenrecord-gif").also { it.start() }
        gif = encoder
        jpegSender = sender
        reader = imageReader
        readerThread = thread
        gifRunning = true
        lastFrameAt = 0L
        frameCount = 0
        imageReader.setOnImageAvailableListener({ r ->
            val image = try { r.acquireLatestImage() } catch (_: Exception) { null }
                ?: return@setOnImageAvailableListener
            try {
                if (!gifRunning) return@setOnImageAvailableListener
                val now = System.currentTimeMillis()
                if (lastFrameAt != 0L && now - lastFrameAt < intervalMs) return@setOnImageAvailableListener
                val delayMs = if (lastFrameAt == 0L) intervalMs else now - lastFrameAt
                lastFrameAt = now
                val plane = image.planes[0]
                val rowStride = plane.rowStride
                val pixelStride = plane.pixelStride
                val bmpWidth = w + (rowStride - pixelStride * w) / pixelStride
                val bmp = Bitmap.createBitmap(bmpWidth, h, Bitmap.Config.ARGB_8888)
                bmp.copyPixelsFromBuffer(plane.buffer)
                val cropped = if (bmpWidth == w) bmp else Bitmap.createBitmap(bmp, 0, 0, w, h)
                try {
                    if (encoder != null) {
                        val pixels = IntArray(w * h)
                        cropped.getPixels(pixels, 0, w, 0, 0, w, h)
                        synchronized(encoder) { encoder.addFrame(pixels, delayMs) }
                    } else if (sender != null) {
                        // Image 时间戳为 nanoTime 域，换算相对录制开始；
                        // 异常值（时钟域不一致）退回当前时刻。
                        val imgPtsUs = image.timestamp / 1000 - startNanoUs
                        val nowUs = elapsedUs(startNanoUs)
                        val ptsUs = if (imgPtsUs in 0..nowUs + 2_000_000) imgPtsUs else nowUs
                        sender.offer(ScreenRecordSize.jpegBytes(cropped), ptsUs)
                    }
                } finally {
                    if (cropped !== bmp) cropped.recycle()
                    bmp.recycle()
                }
                frameCount++
            } catch (e: Exception) {
                Diag.log("[录屏] GIF 帧处理失败：${e.javaClass.simpleName}: ${e.message}")
            } finally {
                image.close()
            }
        }, Handler(thread.looper))
        if (!ScreenCaptureService.attachShotSurface(imageReader.surface, w, h, dpi)) {
            gifRunning = false
            imageReader.close()
            thread.quitSafely()
            gif = null
            jpegSender = null
            reader = null
            readerThread = null
            throw IllegalStateException("屏幕采集输出面挂载失败（实时画面可能正在采集）")
        }
    }

    override suspend fun stop(): File? {
        val server = h264 != null || jpegSender != null
        recorder?.let { rec ->
            ScreenCaptureService.detachShotSurface()
            try { rec.stop() } catch (e: Exception) {
                Diag.log("[录屏] MediaRecorder 停止异常：${e.javaClass.simpleName}: ${e.message}")
            }
            try { rec.release() } catch (_: Exception) {}
            recorder = null
        }
        h264?.let { encoder ->
            ScreenCaptureService.detachShotSurface()
            encoder.stopAndFlush()
            // 保留引用供模块读 streamError/帧数，start 前会被新实例覆盖。
        }
        if (gif != null || jpegSender != null) {
            gifRunning = false
            ScreenCaptureService.detachShotSurface()
            // 等在途帧处理完再收尾，避免写一半被截断/末帧丢失。
            delay(250)
            gif?.let { encoder ->
                synchronized(encoder) { encoder.finish() }
                gif = null
                Diag.log("[录屏] GIF 已收尾（$frameCount 帧）")
            }
            jpegSender?.let { sender ->
                sender.flush()
                Diag.log("[录屏] 服务端 GIF 已收尾（发送 ${sender.framesSent} 帧）")
                if (sender.framesSent == 0L && sender.error == null) {
                    throw IllegalStateException("录屏无 GIF 帧（屏幕采集未产生数据）")
                }
            }
        }
        try { reader?.close() } catch (_: Exception) {}
        reader = null
        readerThread?.quitSafely()
        readerThread = null
        if (server) return null
        val out = outputFile ?: throw IllegalStateException("not_recording")
        if (!out.exists() || out.length() == 0L) {
            throw IllegalStateException("录屏文件为空（屏幕采集未产生数据）")
        }
        return out
    }

    /** 无投影时触发屏幕共享授权，与 screen 声音档同一确保逻辑。 */
    private suspend fun ensureProjection(ctx: Context) =
        PcmCaptureFactory.ensureProjection(ctx)
}
