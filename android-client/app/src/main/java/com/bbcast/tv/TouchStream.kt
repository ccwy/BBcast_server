package com.bbcast.tv

import android.content.Context
import android.os.Build
import kotlin.math.hypot

/**
 * 实时画面穿透流式触控会话：浏览器 down/move/up 按真实轨迹注入，
 * 长按弹出菜单后继续拖动（拖桌面图标）成立。短点按由前端分类为离散 tap，
 * 不进这里（continued stroke / motionevent 短按不可靠）。
 * 通道按能力选（down 时定死，move/up 不换）：
 * - ADB 且 Android 13+：cmd input motionevent DOWN/MOVE/UP 实时流；
 * - 无障碍且 Android 8+：continued stroke 分段续接（ADB 低版本不能流式时优先它）；
 * - 其余（ADB 低版本 / 无障碍 7.x）：缓冲轨迹，up 时合成 swipe（长按拖动为近似）。
 * 虚拟屏恒走 ADB。调用方须串行下发（AgentService touchScope 单线程），保 down/move/up 序。
 */
object TouchStream {
    private enum class Mode { ADB_STREAM, A11Y_STREAM, ADB_BUFFER, A11Y_BUFFER }

    private var mode: Mode? = null
    private var shell: AdbShellSink? = null
    private var downAt = 0L
    private var startX = 0.0
    private var startY = 0.0
    private var lastX = 0.0
    private var lastY = 0.0

    @Synchronized
    fun handle(ctx: Context, a: String, nx: Double, ny: Double, adbTouch: Boolean): Boolean {
        return when (a) {
            "down" -> down(ctx, nx, ny, adbTouch)
            "move" -> move(ctx, nx, ny)
            "up", "cancel" -> up(ctx, nx, ny)
            else -> false
        }
    }

    /** ADB shell 写失败即失效：关掉并清引用，下次 down 重开，不拿死 shell 反复写。 */
    private fun resetShell() {
        try { shell?.close() } catch (_: Exception) {}
        shell = null
    }

    private fun down(ctx: Context, nx: Double, ny: Double, adbTouch: Boolean): Boolean {
        // 上一会话未收尾（浏览器崩溃/断线漏 up）：先释放再开新会话，防手指粘住；
        // 释放失败也不能挡新会话（旧 shell 已在 up 内清理），清状态继续。
        if (mode != null) {
            try { up(ctx, lastX, lastY) } catch (_: Exception) { mode = null }
        }
        val a11y = BbAccessibilityService.instance
        val m = when {
            VirtualScreen.controlActive ->
                if (Build.VERSION.SDK_INT >= 33) Mode.ADB_STREAM else Mode.ADB_BUFFER
            adbTouch && Build.VERSION.SDK_INT >= 33 -> Mode.ADB_STREAM
            a11y != null && Build.VERSION.SDK_INT >= 26 -> Mode.A11Y_STREAM
            adbTouch -> Mode.ADB_BUFFER
            a11y != null -> Mode.A11Y_BUFFER
            else -> throw KeyFailed(Msg(R.string.a11y_off))
        }
        downAt = System.currentTimeMillis()
        startX = nx; startY = ny; lastX = nx; lastY = ny
        val ok = try {
            when (m) {
                Mode.ADB_STREAM -> {
                    val s = shell ?: Adb.openShell(ctx).also { shell = it }
                    Adb.writeMotionNormalized(ctx, s, "DOWN", nx, ny)
                    true
                }
                Mode.A11Y_STREAM -> (a11y ?: return false).remoteStreamDown(nx, ny)
                else -> true // 缓冲模式 down 不注入，up 合成
            }
        } catch (e: Exception) {
            // down 没注入成功就不留会话：否则 mode 残留，之后每次 down 都先
            // 对死会话 up 抛错，点击/拖动永久失效。
            resetShell()
            throw e
        }
        if (!ok) return false
        mode = m
        return true
    }

    private fun move(ctx: Context, nx: Double, ny: Double): Boolean {
        val m = mode ?: return false
        lastX = nx; lastY = ny
        return try {
            when (m) {
                Mode.ADB_STREAM -> {
                    val s = shell ?: return false
                    Adb.writeMotionNormalized(ctx, s, "MOVE", nx, ny)
                    true
                }
                Mode.A11Y_STREAM -> BbAccessibilityService.instance?.remoteStreamMove(nx, ny) ?: false
                else -> true
            }
        } catch (e: Exception) {
            resetShell()
            mode = null
            throw e
        }
    }

    private fun up(ctx: Context, nx: Double, ny: Double): Boolean {
        val m = mode ?: return false
        mode = null
        lastX = nx; lastY = ny
        return try {
            when (m) {
                Mode.ADB_STREAM -> {
                    val s = shell ?: return false
                    Adb.writeMotionNormalized(ctx, s, "UP", nx, ny)
                    true
                }
                Mode.A11Y_STREAM -> BbAccessibilityService.instance?.remoteStreamUp(nx, ny) ?: false
                Mode.ADB_BUFFER, Mode.A11Y_BUFFER -> {
                    val ms = (System.currentTimeMillis() - downAt).coerceIn(50, 10_000).toInt()
                    val moved = hypot(nx - startX, ny - startY) > 0.01
                    if (m == Mode.ADB_BUFFER) {
                        if (moved) Adb.swipeNormalized(ctx, startX, startY, nx, ny, ms)
                        else Adb.swipeNormalized(ctx, startX, startY, startX, startY, ms)
                        true
                    } else {
                        val a11y = BbAccessibilityService.instance ?: return false
                        if (moved) a11y.remoteSwipe(startX, startY, nx, ny, ms.coerceAtMost(1200))
                        else if (ms >= 500) a11y.remoteLongPress(startX, startY)
                        else a11y.remoteTap(startX, startY)
                    }
                }
            }
        } catch (e: Exception) {
            resetShell()
            throw e
        }
    }
}
