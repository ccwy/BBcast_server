package com.bbcast.tv.screenrecord

import android.content.Context
import android.graphics.Rect
import android.media.MediaRecorder
import android.os.Build
import com.bbcast.tv.BbAccessibilityService
import com.bbcast.tv.Diag
import com.bbcast.tv.MicCapture
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.io.FileOutputStream

/**
 * 无障碍通道（Android 11+ takeScreenshot，约 1 帧/秒）：
 * MP4 把截屏帧绘制到 MediaRecorder Surface 编码（含声音时麦克风直录），
 * GIF 把截屏帧喂 GifEncoder。无障碍未开启明确报错，不换通道。
 */
class AccessibilityChannel : ScreenRecordChannel {

    private var job: Job? = null
    private var recorder: MediaRecorder? = null
    private var gif: GifEncoder? = null
    private var outputFile: File? = null
    @Volatile private var running = false
    private var frameCount = 0

    override suspend fun start(ctx: Context, settings: ScreenRecordPolicy.Settings,
                               plan: ScreenRecordPolicy.Plan, outputFile: File) {
        if (Build.VERSION.SDK_INT < 30) {
            throw IllegalStateException("无障碍录屏需要 Android 11+")
        }
        val a11y = BbAccessibilityService.instance
            ?: throw IllegalStateException("无障碍未开启，无法无障碍录屏")
        this.outputFile = outputFile
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        running = true
        frameCount = 0
        when (settings.format) {
            ScreenRecordPolicy.Format.MP4 -> startMp4(ctx, a11y, w, h, plan, outputFile)
            ScreenRecordPolicy.Format.GIF -> startGif(a11y, w, h, plan, outputFile)
        }
        Diag.log("[录屏] 无障碍通道已启动（${settings.format} ${w}x$h，约 1fps）")
    }

    private fun startMp4(ctx: Context, a11y: BbAccessibilityService, w: Int, h: Int,
                         plan: ScreenRecordPolicy.Plan, outputFile: File) {
        @Suppress("DEPRECATION") val rec = MediaRecorder()
        try {
            if (plan.audioSource == ScreenRecordPolicy.AudioSource.MIC) {
                if (!MicCapture.ensureMicAllowed(ctx, "录屏")) {
                    throw IllegalStateException("麦克风权限未授予，录屏声音无法录制")
                }
                rec.setAudioSource(MediaRecorder.AudioSource.VOICE_COMMUNICATION)
            }
            rec.setVideoSource(MediaRecorder.VideoSource.SURFACE)
            rec.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
            if (plan.audioSource == ScreenRecordPolicy.AudioSource.MIC) {
                rec.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
                rec.setAudioSamplingRate(44100)
                rec.setAudioEncodingBitRate(128_000)
            }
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
        val surface = rec.surface
        job = CoroutineScope(Dispatchers.Default).launch {
            var errors = 0
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val jpg = a11y.screenshot()
                    val bmp = ScreenRecordSize.decodeJpeg(jpg)
                    val scaled = ScreenRecordSize.scaleBitmap(bmp, w, h)
                    val canvas = surface.lockCanvas(null)
                    try {
                        canvas.drawBitmap(scaled, null, Rect(0, 0, w, h), null)
                    } finally {
                        surface.unlockCanvasAndPost(canvas)
                    }
                    if (scaled !== bmp) scaled.recycle()
                    bmp.recycle()
                    frameCount++
                    errors = 0
                } catch (e: Exception) {
                    errors++
                    if (errors == 1 || errors % 10 == 0) {
                        Diag.log("[录屏] 无障碍截屏失败：${e.javaClass.simpleName}: ${e.message}")
                    }
                }
                val dt = System.currentTimeMillis() - t0
                delay((plan.frameIntervalMs - dt).coerceAtLeast(100L))
            }
        }
    }

    private fun startGif(a11y: BbAccessibilityService, w: Int, h: Int,
                         plan: ScreenRecordPolicy.Plan, outputFile: File) {
        val encoder = GifEncoder(FileOutputStream(outputFile), w, h)
        gif = encoder
        job = CoroutineScope(Dispatchers.Default).launch {
            var lastAt = 0L
            var errors = 0
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val jpg = a11y.screenshot()
                    val bmp = ScreenRecordSize.decodeJpeg(jpg)
                    val scaled = ScreenRecordSize.scaleBitmap(bmp, w, h)
                    val pixels = IntArray(w * h)
                    scaled.getPixels(pixels, 0, w, 0, 0, w, h)
                    if (scaled !== bmp) scaled.recycle()
                    bmp.recycle()
                    val now = System.currentTimeMillis()
                    val delayMs = if (lastAt == 0L) plan.frameIntervalMs else now - lastAt
                    lastAt = now
                    synchronized(encoder) { encoder.addFrame(pixels, delayMs) }
                    frameCount++
                    errors = 0
                } catch (e: Exception) {
                    errors++
                    if (errors == 1 || errors % 10 == 0) {
                        Diag.log("[录屏] 无障碍截屏失败：${e.javaClass.simpleName}: ${e.message}")
                    }
                }
                val dt = System.currentTimeMillis() - t0
                delay((plan.frameIntervalMs - dt).coerceAtLeast(100L))
            }
        }
    }

    override suspend fun stop(): File {
        val out = outputFile ?: throw IllegalStateException("not_recording")
        running = false
        job?.cancel()
        try { job?.join() } catch (_: Exception) {}
        job = null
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
        if (frameCount == 0 || !out.exists() || out.length() == 0L) {
            throw IllegalStateException("录屏文件为空（无障碍未截到帧）")
        }
        return withContext(Dispatchers.IO) { out }
    }
}
