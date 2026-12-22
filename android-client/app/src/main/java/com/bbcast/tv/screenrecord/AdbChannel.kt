package com.bbcast.tv.screenrecord

import android.content.Context
import com.bbcast.tv.Adb
import com.bbcast.tv.Diag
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
 * ADB 通道：MP4 用 shell `screenrecord` 后台进程（setsid 脱离 shell 会话，
 * 停止时 SIGINT 让其写完 moov 收尾）；GIF 用 `screencap` 帧喂 GifEncoder。
 * ADB 未授权明确报错，不换通道。screenrecord 本身无声音，含声音时由
 * 模块声音侧车录麦克风后混入。
 */
class AdbChannel : ScreenRecordChannel {

    private var ctx: Context? = null
    private var pid: Int = -1
    private var job: Job? = null
    private var gif: GifEncoder? = null
    private var outputFile: File? = null
    @Volatile private var running = false
    private var frameCount = 0

    override suspend fun start(ctx: Context, settings: ScreenRecordPolicy.Settings,
                               plan: ScreenRecordPolicy.Plan, outputFile: File) {
        if (!Adb.isAuthorized(ctx)) {
            throw IllegalStateException("ADB 未授权，无法 ADB 录屏")
        }
        this.ctx = ctx.applicationContext
        this.outputFile = outputFile
        running = true
        frameCount = 0
        when (settings.format) {
            ScreenRecordPolicy.Format.MP4 -> startMp4(ctx, plan, outputFile)
            ScreenRecordPolicy.Format.GIF -> startGif(ctx, plan, outputFile)
        }
        Diag.log("[录屏] ADB 通道已启动（${settings.format}）")
    }

    private suspend fun startMp4(ctx: Context, plan: ScreenRecordPolicy.Plan, outputFile: File) {
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        val path = outputFile.absolutePath
        val dir = outputFile.parent ?: throw IllegalStateException("录屏输出路径无效")
        withContext(Dispatchers.IO) {
            Adb.exec(ctx, "mkdir -p '$dir'")
            val setsid = try {
                Adb.exec(ctx, "command -v setsid; echo ok").contains("setsid")
            } catch (_: Exception) { false }
            val prefix = if (setsid) "setsid " else ""
            fun launch(sizeArg: String): Int {
                val out = Adb.exec(ctx,
                    "${prefix}screenrecord --bit-rate 8000000 $sizeArg '$path' </dev/null >/dev/null 2>&1 & echo \$!")
                return out.trim().lines().lastOrNull()?.trim()?.toIntOrNull()
                    ?: throw IllegalStateException("screenrecord 启动无进程号：${out.trim()}")
            }
            pid = launch("--size ${w}x$h")
            delay(800)
            if (!alive(ctx)) {
                // 个别 ROM 不接受 --size：去掉尺寸重试一次，仍失败明确报错。
                Diag.log("[录屏] screenrecord 带尺寸启动后退出，去尺寸重试")
                pid = launch("")
                delay(800)
                if (!alive(ctx)) {
                    throw IllegalStateException("screenrecord 启动失败（进程已退出），该设备可能不支持 shell 录屏")
                }
            }
            Diag.log("[录屏] screenrecord 已启动 pid=$pid ${w}x$h -> $path")
        }
    }

    private fun alive(ctx: Context): Boolean {
        if (pid <= 0) return false
        return try {
            Adb.exec(ctx, "kill -0 $pid 2>/dev/null && echo alive || echo dead").contains("alive")
        } catch (_: Exception) { false }
    }

    private fun startGif(ctx: Context, plan: ScreenRecordPolicy.Plan, outputFile: File) {
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        outputFile.parentFile?.mkdirs()
        val encoder = GifEncoder(FileOutputStream(outputFile), w, h)
        gif = encoder
        job = CoroutineScope(Dispatchers.IO).launch {
            var lastAt = 0L
            var errors = 0
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val jpg = Adb.screenshot(ctx)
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
                        Diag.log("[录屏] ADB 截屏失败：${e.javaClass.simpleName}: ${e.message}")
                    }
                }
                val dt = System.currentTimeMillis() - t0
                delay((plan.frameIntervalMs - dt).coerceAtLeast(50L))
            }
        }
    }

    override suspend fun stop(): File {
        val out = outputFile ?: throw IllegalStateException("not_recording")
        val context = ctx ?: throw IllegalStateException("not_recording")
        running = false
        if (pid > 0) {
            withContext(Dispatchers.IO) {
                if (alive(context)) {
                    try { Adb.exec(context, "kill -INT $pid; echo ok") } catch (_: Exception) {}
                    val deadline = System.currentTimeMillis() + 10_000
                    while (System.currentTimeMillis() < deadline && alive(context)) delay(300)
                    if (alive(context)) {
                        Diag.log("[录屏] screenrecord SIGINT 后未退出，强制结束 pid=$pid")
                        try { Adb.exec(context, "kill -9 $pid; echo ok") } catch (_: Exception) {}
                    }
                } else {
                    Diag.log("[录屏] screenrecord 进程已自行结束（可能达到系统时长上限）")
                }
            }
            pid = -1
        }
        job?.cancel()
        try { job?.join() } catch (_: Exception) {}
        job = null
        gif?.let { encoder ->
            synchronized(encoder) { encoder.finish() }
            gif = null
            Diag.log("[录屏] ADB GIF 已收尾（$frameCount 帧）")
        }
        if (!out.exists() || out.length() == 0L) {
            throw IllegalStateException("录屏文件为空（ADB 未产生数据）：${out.absolutePath}")
        }
        return out
    }
}
