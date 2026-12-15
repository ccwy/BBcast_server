package com.bbcast.tv

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.os.Build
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
 * 采集源按现场能力自动选择：
 *  - Android 11（API 30）及以上且无障碍已开：用无障碍 takeScreenshot（约 1 帧/秒，免屏幕共享授权）；
 *  - Android 6–10，或 Android 11+ 无障碍不可用但 ADB 已授权：用本机 ADB `screencap` 截图。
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

    private enum class Source { A11Y, ADB }

    private var job: Job? = null
    @Volatile private var running = false
    @Volatile private var source = Source.A11Y
    @Volatile private var wireless = false

    fun isRunning(): Boolean = running

    /** 当前看屏采集源："a11y" / "adb" / "wireless_adb"；未运行时为空串。 */
    fun backend(): String = when {
        !running -> ""
        source == Source.ADB -> if (wireless) "wireless_adb" else "adb"
        else -> "a11y"
    }

    /** 返回实际采集源（"a11y" / "adb" / "wireless_adb"），或抛出可读异常。 */
    fun start(ctx: Context, client: AgentClient): String {
        val canA11y = Build.VERSION.SDK_INT >= 30 && BbAccessibilityService.instance != null
        val canAdb = !canA11y && Adb.available(ctx)
        if (canAdb && Adb.status(ctx).auth != Adb.Auth.AUTHORIZED) {
            throw IllegalStateException(ctx.getString(R.string.adb_need_authorize))
        }
        if (!canA11y && !canAdb) {
            throw IllegalStateException(
                if (Build.VERSION.SDK_INT < 30)
                    "看屏模式需要 ADB 调试：请在开发者选项开启 USB 调试，并确认 127.0.0.1:5555 可连接"
                else
                    "看屏模式需要先开启无障碍服务，或开启 ADB 调试（127.0.0.1:5555）"
            )
        }
        stop()
        source = if (canA11y) Source.A11Y else Source.ADB
        wireless = source == Source.ADB && Adb.isWireless(ctx)
        running = true
        job = CoroutineScope(Dispatchers.Default).launch {
            Diag.log("[看屏] 已开启（${if (source == Source.ADB) "ADB 截屏" else "无障碍截屏"}，约 1fps）")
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
                        Diag.log("[看屏] 截屏失败（${if (source == Source.ADB) "ADB" else "无障碍"}）：${e.javaClass.simpleName}: ${e.message}")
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
                Diag.log("[看屏] 已停止（${if (source == Source.ADB) "ADB 截屏" else "无障碍截屏"}）")
            }
        }
        return backend()
    }

    private suspend fun capture(ctx: Context): ByteArray {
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
        if (Adb.available(ctx) && Adb.isAuthorized(ctx)) {
            return withContext(Dispatchers.IO) { downscale(Adb.screenshot(ctx), maxSide) }
        }
        throw IllegalStateException(
            if (Build.VERSION.SDK_INT < 30) "截屏需要开启 ADB 调试（127.0.0.1:5555）"
            else "截屏需要先开启无障碍服务，或开启 ADB 调试"
        )
    }

    fun stop() {
        val wasRunning = running
        running = false
        job?.cancel(); job = null
        // 关闭日志同步记在这里：job 取消后循环的退出行不一定执行（delay/capture 抛
        // CancellationException），此前关闭看屏在诊断日志里没有任何记录。
        if (wasRunning) Diag.log("[看屏] 已关闭（${if (source == Source.ADB) "ADB 截屏" else "无障碍截屏"}）")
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
