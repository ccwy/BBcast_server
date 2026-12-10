package com.bbcast.tv

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.os.Build
import android.util.Base64
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import java.io.ByteArrayOutputStream

/**
 * 「看屏模式」：Android 11+ 用无障碍 takeScreenshot 轮询出图（约 1 帧/秒），
 * 无需每次屏幕共享(MediaProjection)手动授权，设备重启后只要无障碍仍开启即可免授权看屏。
 * 默认关闭，由控制端手动开启。帧经 AgentClient.sendScreenFrame(JPEG) 下发，
 * 网页用 <img> 渲染（与 H.264 视频路径互斥）。
 */
object ScreenShotMode {
    private const val INTERVAL_MS = 1200L      // 系统限制两次截屏至少约 1 秒，这里取 1.2s
    private const val MAX_SIDE = 1280          // 下采样长边，控制带宽

    private var job: Job? = null
    @Volatile private var running = false

    fun isRunning(): Boolean = running

    /** 返回 "ok" 或抛出可读异常（SDK<30 / 无障碍未开）。 */
    fun start(ctx: Context, client: AgentClient): String {
        if (Build.VERSION.SDK_INT < 30) throw IllegalStateException("看屏模式需要 Android 11+（系统没有无障碍截屏接口）")
        if (BbAccessibilityService.instance == null) throw IllegalStateException("看屏模式需要先开启无障碍服务")
        stop()
        running = true
        job = CoroutineScope(Dispatchers.Default).launch {
            Diag.log("[看屏] 已开启（无障碍截屏，约 1fps）")
            while (isActive && running) {
                val t0 = System.currentTimeMillis()
                try {
                    val a11y = BbAccessibilityService.instance
                    if (a11y == null) { Diag.log("[看屏] 无障碍已断开，退出"); break }
                    val jpg = a11y.screenshot()
                    val small = downscale(jpg, MAX_SIDE)
                    client.sendScreenFrame(Base64.encodeToString(small, Base64.NO_WRAP))
                } catch (e: Exception) {
                    Diag.log("[看屏] 截屏失败：${e.javaClass.simpleName}: ${e.message}")
                }
                val dt = System.currentTimeMillis() - t0
                delay((INTERVAL_MS - dt).coerceAtLeast(200L))
            }
            Diag.log("[看屏] 循环退出")
        }
        return "ok"
    }

    fun stop() {
        running = false
        job?.cancel(); job = null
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
