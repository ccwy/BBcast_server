package com.bbcast.tv.screenrecord

import android.content.Context
import android.graphics.Bitmap
import android.graphics.PixelFormat
import android.media.ImageReader
import android.media.MediaRecorder
import android.os.Handler
import android.os.HandlerThread
import com.bbcast.tv.Diag
import com.bbcast.tv.Perms
import com.bbcast.tv.ScreenCaptureService
import com.bbcast.tv.Watchdogs
import kotlinx.coroutines.delay
import java.io.File
import java.io.FileOutputStream

/**
 * 屏幕采集通道：复用现有 ScreenCaptureService 持有的 MediaProjection 与
 * 唯一 VirtualDisplay（attachShotSurface 挂载输出面），不自建投影。
 * MP4 用 MediaRecorder Surface 硬编；GIF 用 ImageReader 帧喂 GifEncoder。
 * 实时画面采集进行中明确拒绝（VirtualDisplay 输出面被编码器占用），不抢占。
 */
class ProjectionChannel : ScreenRecordChannel {

    private var recorder: MediaRecorder? = null
    private var reader: ImageReader? = null
    private var readerThread: HandlerThread? = null
    private var gif: GifEncoder? = null
    private var outputFile: File? = null
    private var lastFrameAt = 0L
    private var frameCount = 0
    @Volatile private var gifRunning = false

    override suspend fun start(ctx: Context, settings: ScreenRecordPolicy.Settings,
                               plan: ScreenRecordPolicy.Plan, outputFile: File) {
        ensureProjection(ctx)
        if (ScreenCaptureService.capturing) {
            throw IllegalStateException("实时画面采集进行中，屏幕采集通道录屏不可用，请先停止实时画面或改用 ADB/无障碍通道")
        }
        this.outputFile = outputFile
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        val dpi = ctx.resources.displayMetrics.densityDpi
        when (settings.format) {
            ScreenRecordPolicy.Format.MP4 -> startMp4(w, h, dpi, outputFile)
            ScreenRecordPolicy.Format.GIF -> startGif(w, h, dpi, plan.frameIntervalMs, outputFile)
        }
        Diag.log("[录屏] 屏幕采集通道已启动（${settings.format} ${w}x$h）")
    }

    private fun startMp4(w: Int, h: Int, dpi: Int, outputFile: File) {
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

    private fun startGif(w: Int, h: Int, dpi: Int, intervalMs: Long, outputFile: File) {
        val encoder = GifEncoder(FileOutputStream(outputFile), w, h)
        val imageReader = ImageReader.newInstance(w, h, PixelFormat.RGBA_8888, 2)
        val thread = HandlerThread("bbcast-screenrecord-gif").also { it.start() }
        gif = encoder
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
                val pixels = IntArray(w * h)
                cropped.getPixels(pixels, 0, w, 0, 0, w, h)
                if (cropped !== bmp) cropped.recycle()
                bmp.recycle()
                synchronized(encoder) { encoder.addFrame(pixels, delayMs) }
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
            throw IllegalStateException("屏幕采集输出面挂载失败（实时画面可能正在采集）")
        }
    }

    override suspend fun stop(): File {
        val out = outputFile ?: throw IllegalStateException("not_recording")
        recorder?.let { rec ->
            ScreenCaptureService.detachShotSurface()
            try { rec.stop() } catch (e: Exception) {
                Diag.log("[录屏] MediaRecorder 停止异常：${e.javaClass.simpleName}: ${e.message}")
            }
            try { rec.release() } catch (_: Exception) {}
            recorder = null
        }
        gif?.let { encoder ->
            gifRunning = false
            ScreenCaptureService.detachShotSurface()
            // 等在途帧处理完再收尾 GIF，避免写一半被截断。
            delay(250)
            synchronized(encoder) { encoder.finish() }
            gif = null
            Diag.log("[录屏] GIF 已收尾（$frameCount 帧）")
        }
        try { reader?.close() } catch (_: Exception) {}
        reader = null
        readerThread?.quitSafely()
        readerThread = null
        if (!out.exists() || out.length() == 0L) {
            throw IllegalStateException("录屏文件为空（屏幕采集未产生数据）")
        }
        return out
    }

    /** 无投影时触发屏幕共享授权（看门狗开自动确认、关手动确认），等 25 秒明确报错。 */
    private suspend fun ensureProjection(ctx: Context) {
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
