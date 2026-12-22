package com.bbcast.tv.screenrecord

import android.content.Context
import android.media.MediaExtractor
import android.media.MediaFormat
import android.os.Build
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
 * ADB 通道：客户端 MP4 用 shell `screenrecord` 后台进程落文件
 * （setsid 脱离 shell 会话，停止时 SIGINT 让其写完 moov 收尾）；
 * 服务端 MP4 用 `screencap` 帧绘制到 MediaCodec H.264 输入面实时
 * 编码上传（不依赖 screenrecord 原始流解析）；GIF 两模式都用
 * `screencap` 帧，客户端喂 GifEncoder 落文件、服务端 JPEG 实时上传。
 * ADB 未授权明确报错，不换通道。声音由模块按所选档（shell/screen）
 * 侧车混音或实时 AAC，本通道只录画面（screenrecord 本身无声音）。
 */
class AdbChannel : ScreenRecordChannel {

    private var ctx: Context? = null
    private var pid: Int = -1
    private var job: Job? = null
    private var gif: GifEncoder? = null
    private var h264: H264SurfaceEncoder? = null
    private var jpegSender: JpegFrameSender? = null
    private var outputFile: File? = null
    private var plan: ScreenRecordPolicy.Plan? = null
    private var clientMp4 = false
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
        if (!Adb.isAuthorized(ctx)) {
            throw IllegalStateException("ADB 未授权，无法 ADB 录屏")
        }
        this.ctx = ctx.applicationContext
        this.outputFile = outputFile
        this.plan = plan
        clientMp4 = settings.format == ScreenRecordPolicy.Format.MP4 && sink == null
        running = true
        frameCount = 0
        captureError = null
        when {
            settings.format == ScreenRecordPolicy.Format.MP4 && sink == null ->
                startMp4Client(ctx, plan, outputFile!!)
            else -> startFrameLoop(ctx, settings, plan, outputFile, sink, startNanoUs)
        }
        Diag.log("[录屏] ADB 通道已启动（${settings.mode} ${settings.format}）")
    }

    private suspend fun startMp4Client(ctx: Context, plan: ScreenRecordPolicy.Plan, outputFile: File) {
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        val path = outputFile.absolutePath
        val dir = outputFile.parent ?: throw IllegalStateException("录屏输出路径无效")
        if (plan.adbMp4FileAccess == ScreenRecordPolicy.AdbMp4FileAccess.APP_OWNED) {
            // Android 11+：应用先预创建空文件归应用所有，shell
            // screenrecord 只截断写入；shell 新建则归 shell 所有，
            // 停止后应用打开读被 FUSE 拒、混音 extractor 失败。
            outputFile.parentFile?.mkdirs()
            if (outputFile.exists()) outputFile.delete()
            if (!outputFile.createNewFile()) {
                throw IllegalStateException("录屏输出文件预创建失败：$path")
            }
            Diag.log("[录屏] ADB MP4 预创建应用归属文件（SDK=${Build.VERSION.SDK_INT}）")
        }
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

    /** screencap 帧循环：服务端 MP4 喂 H.264、GIF 喂 GifEncoder/JPEG 发送。 */
    private fun startFrameLoop(
        ctx: Context,
        settings: ScreenRecordPolicy.Settings,
        plan: ScreenRecordPolicy.Plan,
        outputFile: File?,
        sink: ScreenRecordFrameSink?,
        startNanoUs: Long,
    ) {
        val (w, h) = ScreenRecordSize.capped(ctx, plan.maxSide)
        val serverMp4 = settings.format == ScreenRecordPolicy.Format.MP4
        val encoder = if (serverMp4) {
            H264SurfaceEncoder(
                width = w, height = h, fps = 3,
                bitrate = (w.toLong() * h * 3 * 0.5).toInt().coerceIn(500_000, 8_000_000),
                iFrameIntervalSec = 10,
                frameDurationUs = plan.frameIntervalMs * 1000,
                startNanoUs = startNanoUs, sink = sink!!,
            ).also { it.start() }
        } else null
        h264 = encoder
        val gifEncoder = if (!serverMp4 && sink == null) {
            outputFile!!.parentFile?.mkdirs()
            GifEncoder(FileOutputStream(outputFile), w, h)
        } else null
        gif = gifEncoder
        val sender = if (!serverMp4 && sink != null) {
            JpegFrameSender(w, h, plan.frameIntervalMs * 1000, startNanoUs, sink)
        } else null
        jpegSender = sender
        job = CoroutineScope(Dispatchers.IO).launch {
            var lastAt = 0L
            var errors = 0
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val jpg = Adb.screenshot(ctx)
                    val bmp = ScreenRecordSize.decodeJpeg(jpg)
                    val scaled = ScreenRecordSize.scaleBitmap(bmp, w, h)
                    try {
                        when {
                            encoder != null ->
                                ScreenRecordSize.drawToSurface(encoder.surface, scaled, w, h)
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
                        Diag.log("[录屏] ADB 截屏失败：${e.javaClass.simpleName}: ${e.message}")
                    }
                    if (errors >= 10) {
                        captureError = "ADB 截屏连续失败：${e.javaClass.simpleName}: ${e.message}"
                        Diag.log("[录屏] $captureError，停止采集")
                        break
                    }
                }
                val dt = System.currentTimeMillis() - t0
                delay((plan.frameIntervalMs - dt).coerceAtLeast(50L))
            }
        }
    }

    override suspend fun stop(): File? {
        val server = h264 != null || jpegSender != null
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
        // 采集循环已停，再 flush 编码器/JPEG 末帧后返回。
        h264?.stopAndFlush()
        jpegSender?.let { sender ->
            sender.flush()
            Diag.log("[录屏] ADB 服务端 GIF 已收尾（发送 ${sender.framesSent} 帧）")
        }
        gif?.let { encoder ->
            synchronized(encoder) { encoder.finish() }
            gif = null
            Diag.log("[录屏] ADB GIF 已收尾（$frameCount 帧）")
        }
        if (server) {
            if (frameCount == 0 && captureError == null &&
                h264?.error == null && jpegSender?.error == null) {
                captureError = "录屏无帧（ADB 未截到画面）"
            }
            return null
        }
        val out = outputFile ?: throw IllegalStateException("not_recording")
        if (!out.exists() || out.length() == 0L) {
            throw IllegalStateException("录屏文件为空（ADB 未产生数据）：${out.absolutePath}")
        }
        return if (clientMp4) finalizeClientMp4(context, out) else out
    }

    /**
     * ADB 客户端 MP4 收尾（与启停分开的独立步骤）：
     * 等文件大小稳定（screenrecord 写完 moov 后才退出，大小不再
     * 变即收尾完成，不靠固定等待判成功），Android 11+ 再 chmod
     * 并复制到应用缓存目录（归应用所有，混音/上传读内部文件），
     * 最后 MediaExtractor 探针确认有视频轨才交模块混音/上传；
     * 探针失败明确报错并带 shell ls 诊断，不把坏文件交下去
     * 在混音层报无上下文的 extractor 错误。
     */
    private suspend fun finalizeClientMp4(ctx: Context, out: File): File {
        withContext(Dispatchers.IO) {
            var last = -1L
            var stable = 0
            val deadline = System.currentTimeMillis() + 5_000
            while (System.currentTimeMillis() < deadline) {
                val len = out.length()
                if (len > 0 && len == last) {
                    if (++stable >= 2) break
                } else {
                    stable = 0
                    last = len
                }
                delay(300)
            }
        }
        var result = out
        if (plan?.adbMp4FileAccess == ScreenRecordPolicy.AdbMp4FileAccess.APP_OWNED) {
            try {
                Adb.exec(ctx, "chmod 644 '${out.absolutePath}'; echo ok")
            } catch (e: Exception) {
                Diag.log("[录屏] ADB MP4 chmod 失败（继续复制校验）：${e.message}")
            }
            val copy = File(ctx.cacheDir, "screenrecord/${out.name}")
            copy.parentFile?.mkdirs()
            withContext(Dispatchers.IO) {
                out.inputStream().use { inp ->
                    copy.outputStream().use { o -> inp.copyTo(o) }
                }
            }
            if (copy.length() != out.length()) {
                throw IllegalStateException(
                    "ADB 录屏文件复制不完整（${copy.length()}/${out.length()} 字节）")
            }
            out.delete()
            result = copy
        }
        val tracks = probeVideoTracks(result)
        if (tracks <= 0) {
            val ls = try {
                Adb.exec(ctx, "ls -l '${result.absolutePath}' 2>&1; echo ---").trim()
            } catch (e: Exception) { e.message ?: "" }
            throw IllegalStateException(
                "ADB 录屏 MP4 无可读视频轨（SDK=${Build.VERSION.SDK_INT}，" +
                    "${result.length()} 字节，文件未收尾或无权读取）：$ls")
        }
        Diag.log("[录屏] ADB MP4 收尾校验通过（${result.length()} 字节，视频轨 $tracks）")
        return result
    }

    /** MediaExtractor 探针：返回视频轨数，打不开/无视频轨返回 0。 */
    private fun probeVideoTracks(file: File): Int {
        val extractor = MediaExtractor()
        return try {
            extractor.setDataSource(file.absolutePath)
            var n = 0
            for (i in 0 until extractor.trackCount) {
                val mime = extractor.getTrackFormat(i)
                    .getString(MediaFormat.KEY_MIME) ?: continue
                if (mime.startsWith("video/")) n++
            }
            n
        } catch (e: Exception) {
            Diag.log("[录屏] ADB MP4 探针失败：${e.javaClass.simpleName}: ${e.message}")
            0
        } finally {
            extractor.release()
        }
    }
}
