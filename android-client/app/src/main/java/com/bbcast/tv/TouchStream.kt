package com.bbcast.tv

import android.content.Context
import android.os.Build
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import kotlin.math.hypot

/**
 * 实时画面穿透流式触控会话：浏览器 down/move/up 按真实轨迹注入，
 * 长按弹出菜单后继续拖动（拖桌面图标）成立。短点按（500ms 内松手）由前端
 * 分类为离散 tap，不进这里（continued stroke / motionevent 短按不可靠，
 * 且注入时延会把单击拉过系统长按线）；down 到达即长按或滑动意图。
 * 通道按能力选（down 时定死，move/up 不换）：
 * - ADB 且 Android 13+：cmd input motionevent DOWN/MOVE/UP 实时流；
 * - 无障碍且 Android 8+：continued stroke 分段续接（ADB 低版本不能流式时优先它）；
 * - 其余（ADB 低版本 / 无障碍 7.x）：缓冲轨迹，up 时合成 swipe（长按拖动为近似）。
 * 虚拟屏恒走 ADB。调用方须串行下发（AgentService touchScope 单线程），保 down/move/up 序。
 * ADB_STREAM 的 MOVE 合并限速 33ms：每条 cmd input 都要在 shell 里起进程，
 * 前端 16ms 一帧逐条写会让 stale MOVE 在 shell 管道里排队，图标跟不上手、
 * 松手后才一串补执行。只保留最新坐标定时刷出，UP/CANCEL 带终点 supersede 待刷 MOVE。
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
    private var maxDisp = 0.0
    private var moveCount = 0
    private var sessionGen = 0
    private var appCtx: Context? = null
    private var pendingMove: Pair<Double, Double>? = null
    private var lastMoveWriteAt = 0L
    private var moveFlushScheduled = false
    private val moveScheduler = Executors.newSingleThreadScheduledExecutor { r ->
        Thread(r, "bbcast-touch-move").apply { isDaemon = true }
    }

    @Synchronized
    fun handle(ctx: Context, a: String, nx: Double, ny: Double, adbTouch: Boolean): Boolean {
        return when (a) {
            "down" -> down(ctx, nx, ny, adbTouch)
            "move" -> move(ctx, nx, ny)
            "up" -> up(ctx, nx, ny)
            "cancel" -> cancel(ctx, nx, ny)
            else -> false
        }
    }

    /** ADB shell 写失败即失效：关掉并清引用，下次 down 重开，不拿死 shell 反复写。 */
    private fun resetShell() {
        try { shell?.close() } catch (_: Exception) {}
        shell = null
    }

    private fun down(ctx: Context, nx: Double, ny: Double, adbTouch: Boolean): Boolean {
        // 上一会话未收尾（浏览器崩溃/断线漏 up）：先取消释放再开新会话，防手指
        // 粘住；取消不合成点击/长按。释放失败也不能挡新会话，清状态继续。
        if (mode != null) {
            try { cancel(ctx, lastX, lastY) } catch (_: Exception) { mode = null }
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
        startX = nx; startY = ny; lastX = nx; lastY = ny; maxDisp = 0.0
        moveCount = 0
        sessionGen++
        appCtx = ctx.applicationContext
        pendingMove = null
        lastMoveWriteAt = 0L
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
        moveCount++
        maxDisp = maxOf(maxDisp, hypot(nx - startX, ny - startY))
        return try {
            when (m) {
                Mode.ADB_STREAM -> {
                    val s = shell ?: return false
                    val now = System.currentTimeMillis()
                    if (now - lastMoveWriteAt >= 33) {
                        pendingMove = null
                        lastMoveWriteAt = now
                        Adb.writeMotionNormalized(ctx, s, "MOVE", nx, ny)
                    } else {
                        // 限速窗口内只留最新坐标，到点刷出；不逐条排队进 shell
                        pendingMove = nx to ny
                        scheduleMoveFlush(sessionGen, 33 - (now - lastMoveWriteAt))
                    }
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

    private fun scheduleMoveFlush(gen: Int, delayMs: Long) {
        if (moveFlushScheduled) return
        moveFlushScheduled = true
        moveScheduler.schedule({
            synchronized(this@TouchStream) {
                moveFlushScheduled = false
                if (gen != sessionGen || mode != Mode.ADB_STREAM) return@synchronized
                val pending = pendingMove ?: return@synchronized
                pendingMove = null
                val s = shell ?: return@synchronized
                val c = appCtx ?: return@synchronized
                try {
                    lastMoveWriteAt = System.currentTimeMillis()
                    Adb.writeMotionNormalized(c, s, "MOVE", pending.first, pending.second)
                } catch (e: Exception) {
                    resetShell()
                    mode = null
                    Diag.log("[触控] ADB 流式 MOVE 写入失败，手指已释放：${e.message}")
                }
            }
        }, delayMs.coerceAtLeast(1), TimeUnit.MILLISECONDS)
    }

    /** 会话结束一行诊断：定层用（moves=0 前端没发 move；moves>0 看 mode 通道）。 */
    private fun logSessionEnd(m: Mode, action: String) {
        Diag.log(
            "[触控] 流式$action mode=$m moves=$moveCount " +
                "maxDisp=${(maxDisp * 100).toInt()}% dur=${System.currentTimeMillis() - downAt}ms",
        )
    }

    private fun up(ctx: Context, nx: Double, ny: Double): Boolean {
        val m = mode ?: return false
        mode = null
        sessionGen++
        pendingMove = null
        lastX = nx; lastY = ny
        logSessionEnd(m, "抬起")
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
                    // 滑出再滑回原点也算滑动，不能按终点位移误判长按
                    val moved = maxDisp > 0.01 || hypot(nx - startX, ny - startY) > 0.01
                    if (m == Mode.ADB_BUFFER) {
                        // 前端 down 只在按住满 500ms（长按）或移动超阈值后下发：
                        // 静止 up 即长按意图，合成完整长按时长，不再按 down 后
                        // 的毫秒数判（阈值抬到 500 后那样要按满 1000ms 才长按）
                        if (moved) Adb.swipeNormalized(ctx, startX, startY, nx, ny, ms)
                        else Adb.swipeNormalized(ctx, startX, startY, startX, startY, maxOf(ms, 650))
                        true
                    } else {
                        val a11y = BbAccessibilityService.instance ?: return false
                        if (moved) a11y.remoteSwipe(startX, startY, nx, ny, ms.coerceAtMost(1200))
                        else a11y.remoteLongPress(startX, startY)
                    }
                }
            }
        } catch (e: Exception) {
            resetShell()
            throw e
        }
    }

    /** 取消只释放手指，不合成点击/长按/滑动（切页/失焦/旧会话清理）。 */
    private fun cancel(ctx: Context, nx: Double, ny: Double): Boolean {
        val m = mode ?: return false
        mode = null
        sessionGen++
        pendingMove = null
        lastX = nx; lastY = ny
        logSessionEnd(m, "取消")
        return try {
            when (m) {
                Mode.ADB_STREAM -> {
                    val s = shell ?: return false
                    Adb.writeMotionNormalized(ctx, s, "CANCEL", nx, ny)
                    true
                }
                // 无障碍 continued stroke 无取消注入，收尾段释放即抬起
                Mode.A11Y_STREAM -> BbAccessibilityService.instance?.remoteStreamUp(nx, ny) ?: false
                Mode.ADB_BUFFER, Mode.A11Y_BUFFER -> true // 未注入，无需释放
            }
        } catch (e: Exception) {
            resetShell()
            throw e
        }
    }
}
