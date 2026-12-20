package com.bbcast.tv

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.PixelFormat
import android.media.ImageReader
import android.media.projection.MediaProjection
import android.os.Build
import android.os.HandlerThread
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.ByteArrayOutputStream

/**
 * 「看屏模式」：低频 JPEG 截屏轮询，和 H.264 实时画面互斥。
 *
 * 采集源按现场能力自动选择（无障碍 → ADB → 屏幕共享投影）：
 *  - Android 11（API 30）及以上且无障碍已开：用无障碍 takeScreenshot（约 1 帧/秒，免屏幕共享授权）；
 *    该 API 是 Android 11 才有的，Android 6–10 开无障碍也调不了；
 *  - ADB 已授权：用本机 ADB `screencap` 截图（免弹窗）；
 *  - 已有屏幕共享授权（投影保留中，含 Android 11+）：用投影截帧，与实时画面
 *    共用 ScreenCaptureService 唯一 VirtualDisplay（Android 14+ 一份投影只能建一次）；
 *  - 以上皆无：服务端触发屏幕共享授权，ADB/无障碍/root 自动确认
 *    （screenAuto 看门狗开时；关时手动确认），拿到投影后同上截帧。
 *    `screencap` 命令本身从 Android 4.0（API 14）起可用；本项目 minSdk 23，因此命令层不设上限。
 *    但本项目走固定 127.0.0.1:5555，该端口在 Android 6–10 最可靠；Android 11+ 默认改用无线调试
 *    的随机端口，只有已经通过 USB/无线调试授权且 5555 可连接时才把 ADB 作为兜底。
 *    通过 shell v2 直接读 `screencap -p` 的原始 PNG 字节，压成 JPEG 后走二进制帧上传。
 *    不依赖 MediaProjection，也不依赖无障碍。
 *
 * 帧经 AgentClient.sendScreenFrameJpeg() 以二进制下发，网页用 Blob URL + <img> 渲染。
 */
object ScreenShotMode {
    private const val INTERVAL_MS = 1200L      // 系统限制两次无障碍截屏至少约 1 秒，这里取 1.2s
    private const val MAX_SIDE = 1280          // 下采样长边，控制带宽

    private enum class Source { A11Y, ADB, PROJECTION }

    private var job: Job? = null
    @Volatile private var running = false
    @Volatile private var source = Source.A11Y
    @Volatile private var wireless = false

    // 投影截帧：ImageReader 挂到 ScreenCaptureService 共用 VirtualDisplay，
    // 与采集编码管线互斥使用，停止看屏只摘 Surface 不释放 VirtualDisplay
    // （Android 14+ 一份投影只能 createVirtualDisplay 一次）；
    // lastProjJpeg 供静态画面无新帧时重发上一帧。
    private val projLock = Any()
    private var projReader: ImageReader? = null
    private var projThread: HandlerThread? = null
    private var projInstance: MediaProjection? = null
    private var projW = 0
    private var projH = 0
    @Volatile private var lastProjJpeg: ByteArray? = null

    fun isRunning(): Boolean = running

    /** 当前看屏采集源："a11y" / "adb" / "wireless_adb" / "projection"；未运行时为空串。 */
    fun backend(): String = when {
        !running -> ""
        source == Source.ADB -> if (wireless) "wireless_adb" else "adb"
        source == Source.PROJECTION -> "projection"
        else -> "a11y"
    }

    private fun sourceLabel(): String = when (source) {
        Source.ADB -> "ADB 截屏"
        Source.PROJECTION -> "屏幕共享截屏"
        Source.A11Y -> "无障碍截屏"
    }

    /**
     * 返回实际采集源（"a11y" / "adb" / "wireless_adb" / "projection"），或抛出可读异常。
     * 优先无障碍（Android 11+）、其次 ADB 已授权；皆无时用已授权保留的
     * 屏幕共享投影截帧，未授权则服务端触发授权并等自动/手动确认，
     * 超时明确报错，不假装已开启。
     */
    suspend fun start(ctx: Context, client: AgentClient): String {
        val canA11y = Build.VERSION.SDK_INT >= 30 && BbAccessibilityService.instance != null
        val adbAuthorized = !canA11y && Adb.available(ctx) &&
            Adb.status(ctx).auth == Adb.Auth.AUTHORIZED
        val projRunning = !canA11y && !adbAuthorized &&
            ScreenCaptureService.currentProjection() != null
        val canProjectionConsent = !canA11y && !adbAuthorized && !projRunning
        if (canProjectionConsent) ensureProjection(ctx)
        stop()
        source = when {
            canA11y -> Source.A11Y
            projRunning || canProjectionConsent -> Source.PROJECTION
            else -> Source.ADB
        }
        wireless = source == Source.ADB && Adb.isWireless(ctx)
        running = true
        job = CoroutineScope(Dispatchers.Default).launch {
            Diag.log("[看屏] 已开启（${sourceLabel()}，约 1fps）")
            var errors = 0
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val jpg = capture(ctx)
                    errors = 0
                    val small = downscale(jpg, MAX_SIDE)
                    client.sendScreenFrameJpeg(small)
                } catch (e: CancellationException) {
                    throw e // 主动关闭的取消不是截屏失败，不能吞掉后记失败/继续循环
                } catch (e: Exception) {
                    errors++
                    if (errors == 1 || errors % 10 == 0) {
                        Diag.log("[看屏] 截屏失败（${sourceLabel()}）：${e.javaClass.simpleName}: ${e.message}")
                    }
                    // 无障碍服务实例还在、但 takeScreenshot 被系统拦下时，若 ADB 可用就降级。
                    // 这样 Android 11+ 无障碍被策略阻止时仍有兜底，而不是每 1.2 秒空转。
                    if (source == Source.A11Y && Adb.isAuthorized(ctx) && Adb.available(ctx)) {
                        source = Source.ADB
                        wireless = Adb.isWireless(ctx)
                        Diag.log("[看屏] 无障碍截屏失败，切换到 ADB 截屏")
                        errors = 0
                        continue
                    }
                    // ADB 未授权时不再每 1.2 秒重试，避免反复弹“允许 USB 调试”
                    if (source == Source.ADB && errors >= 3 && Adb.status(ctx).auth != Adb.Auth.AUTHORIZED) {
                        Diag.log("[看屏] ADB 未授权，停止截屏；请先在客户端设置里授权")
                        break
                    }
                }
                val dt = System.currentTimeMillis() - t0
                delay((INTERVAL_MS - dt).coerceAtLeast(200L))
            }
            // 自行退出（ADB 未授权等）：stop() 未被调用，running 仍为 true，在此清状态并记日志；
            // 主动关闭时 stop() 已先置 running=false 并记“已关闭”，这里不重复记。
            if (running) {
                running = false
                releaseProjectionDisplay()
                Diag.log("[看屏] 已停止（${sourceLabel()}）")
            }
        }
        return backend()
    }

    private suspend fun capture(ctx: Context): ByteArray {
        if (source == Source.PROJECTION) {
            if (ScreenCaptureService.currentProjection() != null) return captureProjection(ctx)
            // 投影在运行中被系统收回时，无障碍/ADB 还可用就无缝换过去，不让看屏直接断掉。
            releaseProjectionDisplay()
            if (Build.VERSION.SDK_INT >= 30 && BbAccessibilityService.instance != null) {
                source = Source.A11Y
                Diag.log("[看屏] 屏幕共享授权已失效，切换到无障碍截屏")
            } else if (Adb.isAuthorized(ctx) && Adb.available(ctx)) {
                source = Source.ADB
                wireless = Adb.isWireless(ctx)
                Diag.log("[看屏] 屏幕共享授权已失效，切换到 ADB 截屏")
            } else {
                throw IllegalStateException("屏幕共享授权已失效，且无障碍/ADB 不可用")
            }
        }
        if (source == Source.A11Y) {
            val a11y = BbAccessibilityService.instance
            if (a11y != null) return a11y.screenshot()
            // 无障碍在运行中被系统关掉时，如果 ADB 还可用就无缝换过去，不让看屏直接断掉。
            if (Adb.isAuthorized(ctx) && Adb.available(ctx)) {
                source = Source.ADB
                Diag.log("[看屏] 无障碍已断开，切换到 ADB 截屏")
            } else {
                throw IllegalStateException("无障碍服务已断开，且 ADB 不可用")
            }
        }
        return withContext(Dispatchers.IO) { Adb.screenshot(ctx) }
    }

    /** 一次性截屏（供网页“截屏保存到媒体库”调用）：用与看屏相同的采集源抓一帧，返回 JPEG 字节。 */
    suspend fun captureOnce(ctx: Context, maxSide: Int = 1280): ByteArray {
        val canA11y = Build.VERSION.SDK_INT >= 30 && BbAccessibilityService.instance != null
        if (canA11y) {
            val a11y = BbAccessibilityService.instance
            if (a11y != null) {
                try {
                    return downscale(a11y.screenshot(), maxSide)
                } catch (e: Exception) {
                    Diag.log("[截屏] 无障碍截屏失败：${e.javaClass.simpleName}: ${e.message}")
                }
            }
        }
        // ADB 已授权次之；已授权投影直接截帧；未授权触发屏幕共享授权后截帧。
        if (Adb.available(ctx) && Adb.isAuthorized(ctx)) {
            return withContext(Dispatchers.IO) { downscale(Adb.screenshot(ctx), maxSide) }
        }
        if (ScreenCaptureService.currentProjection() == null) ensureProjection(ctx)
        return downscale(captureProjectionOnce(ctx), maxSide)
    }

    /**
     * 无无障碍/ADB 通道且无投影时服务端触发屏幕共享授权：screenAuto 看门狗开则
     * ADB/无障碍/root 自动确认，关则等手动确认；25 秒未拿到投影明确报错
     * （与采集自动确认同一入口与冷却）。
     */
    private suspend fun ensureProjection(ctx: Context) {
        if (ScreenCaptureService.currentProjection() != null) return
        Diag.log("[看屏] 无无障碍/ADB 截屏通道，触发屏幕共享授权截帧")
        Perms.requestScreenConsent(ctx, "服务端看屏",
            autoConfirm = Watchdogs.enabled(ctx, Watchdogs.SCREEN_AUTO))
        val deadline = System.currentTimeMillis() + 25_000
        while (System.currentTimeMillis() < deadline) {
            if (ScreenCaptureService.currentProjection() != null) return
            delay(500)
        }
        throw IllegalStateException("屏幕共享授权未完成：请在设备上确认授权弹窗，或开启看门狗屏幕采集自动化后重试")
    }

    /** 一次性投影截帧：看屏未运行时用完即摘截帧 Surface，不留悬挂镜像。 */
    private suspend fun captureProjectionOnce(ctx: Context): ByteArray {
        try {
            return captureProjection(ctx)
        } finally {
            if (!running) releaseProjectionDisplay()
        }
    }

    /**
     * 投影截帧：共用 VirtualDisplay（长边 ≤1280）镜像到 ImageReader，取最新帧转 JPEG。
     * 静态画面无新帧时重发上一帧；首帧 2.5 秒未到明确报错由上层计数重试。
     */
    private suspend fun captureProjection(ctx: Context): ByteArray {
        val proj = ScreenCaptureService.currentProjection()
            ?: throw IllegalStateException("屏幕共享授权已失效")
        val dm = ctx.resources.displayMetrics
        val scale = minOf(1f, MAX_SIDE.toFloat() / maxOf(dm.widthPixels, dm.heightPixels).toFloat())
        val w = (dm.widthPixels * scale).toInt().coerceAtLeast(2)
        val h = (dm.heightPixels * scale).toInt().coerceAtLeast(2)
        synchronized(projLock) {
            if (projReader == null || projInstance !== proj || projW != w || projH != h) {
                releaseProjectionDisplayLocked()
                val thread = HandlerThread("bbcast-shot").also { it.start() }
                val reader = ImageReader.newInstance(w, h, PixelFormat.RGBA_8888, 2)
                if (!ScreenCaptureService.attachShotSurface(reader.surface, w, h, dm.densityDpi)) {
                    try { reader.close() } catch (_: Exception) {}
                    thread.quitSafely()
                    throw IllegalStateException("屏幕共享截帧挂载失败（投影已失效或实时画面采集中）")
                }
                projThread = thread
                projReader = reader
                projInstance = proj
                projW = w; projH = h
                lastProjJpeg = null
            }
        }
        val deadline = System.currentTimeMillis() + 2_500
        while (true) {
            val jpg = synchronized(projLock) {
                val reader = projReader ?: return@synchronized null
                val image = try { reader.acquireLatestImage() } catch (_: Exception) { null }
                    ?: return@synchronized null
                try {
                    val plane = image.planes[0]
                    val pixelStride = plane.pixelStride
                    val rowPadding = plane.rowStride - pixelStride * w
                    val padded = Bitmap.createBitmap(
                        w + rowPadding / pixelStride, h, Bitmap.Config.ARGB_8888)
                    try {
                        padded.copyPixelsFromBuffer(plane.buffer)
                        val bmp = if (rowPadding == 0) padded
                            else Bitmap.createBitmap(padded, 0, 0, w, h)
                        try {
                            ByteArrayOutputStream().also {
                                bmp.compress(Bitmap.CompressFormat.JPEG, 80, it)
                            }.toByteArray()
                        } finally {
                            if (bmp !== padded) bmp.recycle()
                        }
                    } finally {
                        padded.recycle()
                    }
                } finally {
                    image.close()
                }
            }
            if (jpg != null) {
                lastProjJpeg = jpg
                return jpg
            }
            lastProjJpeg?.let { return it }
            if (System.currentTimeMillis() >= deadline) {
                throw IllegalStateException("屏幕共享截帧无画面")
            }
            delay(100)
        }
    }

    private fun releaseProjectionDisplay() {
        synchronized(projLock) { releaseProjectionDisplayLocked() }
    }

    /** 调用方须持有 projLock。只摘截帧 Surface，共用 VirtualDisplay 留给实时画面。 */
    private fun releaseProjectionDisplayLocked() {
        ScreenCaptureService.detachShotSurface()
        try { projReader?.close() } catch (_: Exception) {}
        try { projThread?.quitSafely() } catch (_: Exception) {}
        projReader = null; projThread = null
        projInstance = null; projW = 0; projH = 0; lastProjJpeg = null
    }

    fun stop() {
        val wasRunning = running
        running = false
        job?.cancel(); job = null
        releaseProjectionDisplay()
        // 关闭日志同步记在这里：job 取消后循环的退出行不一定执行（delay/capture 抛
        // CancellationException），此前关闭看屏在诊断日志里没有任何记录。
        if (wasRunning) Diag.log("[看屏] 已关闭（${sourceLabel()}）")
    }

    private fun downscale(src: ByteArray, maxSide: Int): ByteArray {
        val bmp = BitmapFactory.decodeByteArray(src, 0, src.size) ?: return src
        return try {
            val w = bmp.width
            val h = bmp.height
            val scale = if (w > 0 && h > 0) minOf(1f, maxSide.toFloat() / maxOf(w, h).toFloat()) else 1f
            val out = if (scale < 1f && w > 0 && h > 0)
                Bitmap.createScaledBitmap(bmp, (w * scale).toInt().coerceAtLeast(1), (h * scale).toInt().coerceAtLeast(1), true)
            else bmp
            try {
                val bos = ByteArrayOutputStream()
                out.compress(Bitmap.CompressFormat.JPEG, 70, bos)
                bos.toByteArray()
            } finally {
                if (out !== bmp) out.recycle()
            }
        } finally {
            bmp.recycle()
        }
    }
}
