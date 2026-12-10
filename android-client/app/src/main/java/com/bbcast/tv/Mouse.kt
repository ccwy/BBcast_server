package com.bbcast.tv

import android.content.Context
import android.graphics.Point
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.view.WindowManager
import kotlin.concurrent.thread
import kotlin.math.hypot

/**
 * 触控板双轨控制器：
 * 两种模式统一由 BbAccessibilityService 渲染 iPadOS 风格半透明圆点光标（不再唤出安卓系统老式硬件黑箭头）；
 * - 遥控方式为“增强 · ADB 调试”，或无障碍不可用但 ADB 已授权时，通过本机 ADB 注入全场景坐标点击、
 *   滑动滚轮与按住拖拽（Android 13+ 走 cmd input motionevent 实时拖拽；Android 9–12 走 input tap / swipe）；
 * - 其余方式（标准、索尼 IP 控制）通过无障碍交互窗口树坐标命中执行点击、长按与列表滚动。
 * ADB 触控不依赖无障碍，但没有无障碍时不会显示圆点光标（触控本身仍然生效）。
 * 离开触控面板、网页断开或闲置 15 秒无操作时自动释放连接并淡出圆点光标。
 */
object Mouse {
    private const val IDLE_MS = 15_000L
    private val streamDrag get() = Build.VERSION.SDK_INT >= 33

    private var dragShell: AdbShellSink? = null
    private var x = -1f
    private var y = -1f
    private var downX = 0
    private var downY = 0
    private var holdingAdb = false
    private var holdingA11y = false
    private var draggedA11y = false
    private var scrolling = false
    private var pendingScroll = 0

    private val main = Handler(Looper.getMainLooper())
    private val idleTask = Runnable { thread { close() } }

    @Synchronized
    fun open(ctx: Context) {
        touchIdle()
        val adb = checkMode(ctx)
        val a11y = BbAccessibilityService.instance
        if (!adb && a11y == null) throw KeyFailed(Msg(R.string.a11y_off))
        ensureCoords(ctx)
        a11y?.moveCursor(x.toInt(), y.toInt())
    }

    @Synchronized
    fun move(ctx: Context, dx: Int, dy: Int) {
        touchIdle()
        val mx = dx.coerceIn(-500, 500)
        val my = dy.coerceIn(-500, 500)
        if (mx == 0 && my == 0) return
        val adb = checkMode(ctx)
        if (!adb && holdingA11y) {
            if (!draggedA11y) {
                draggedA11y = true
                throw KeyFailed(Msg(R.string.touch_drag_needs_adb))
            }
            return
        }
        val a11y = BbAccessibilityService.instance
        if (!adb && a11y == null) throw KeyFailed(Msg(R.string.a11y_off))
        val (w, h) = ensureCoords(ctx)
        x = (x + mx).coerceIn(0f, (w - 1).toFloat())
        y = (y + my).coerceIn(0f, (h - 1).toFloat())
        val px = x.toInt()
        val py = y.toInt()
        a11y?.moveCursor(px, py)
        if (adb && holdingAdb && streamDrag) {
            writeDrag(ctx, "MOVE", px, py)
        }
    }

    fun click(ctx: Context): String {
        val adb: Boolean
        val a11y: BbAccessibilityService?
        val px: Int
        val py: Int
        synchronized(this) {
            touchIdle()
            adb = checkMode(ctx)
            a11y = BbAccessibilityService.instance
            if (!adb && a11y == null) throw KeyFailed(Msg(R.string.a11y_off))
            ensureCoords(ctx)
            px = x.toInt()
            py = y.toInt()
            a11y?.moveCursor(px, py)
            a11y?.pulseCursor()
        }
        return if (adb) {
            try {
                Adb.tap(ctx, px, py)
            } catch (e: Exception) {
                throw Remote.adbFailed(e)
            }
            "ADB 触控点击 @($px,$py)"
        } else {
            (a11y ?: throw KeyFailed(Msg(R.string.a11y_off))).clickAt(px, py)
        }
    }

    @Synchronized
    fun down(ctx: Context) {
        touchIdle()
        val adb = checkMode(ctx)
        val a11y = BbAccessibilityService.instance
        if (!adb && a11y == null) throw KeyFailed(Msg(R.string.a11y_off))
        ensureCoords(ctx)
        val px = x.toInt()
        val py = y.toInt()
        a11y?.moveCursor(px, py)
        a11y?.setCursorHolding(true)
        if (adb) {
            holdingAdb = true
            downX = px
            downY = py
            if (streamDrag) writeDrag(ctx, "DOWN", px, py)
        } else {
            holdingA11y = true
            draggedA11y = false
        }
    }

    fun up(ctx: Context): String? {
        val adb: Boolean
        val sx: Int
        val sy: Int
        val ux: Int
        val uy: Int
        synchronized(this) {
            touchIdle()
            adb = checkMode(ctx)
            BbAccessibilityService.instance?.setCursorHolding(false)
            if (adb) {
                if (!holdingAdb) return null
                holdingAdb = false
                sx = downX
                sy = downY
                ux = x.toInt()
                uy = y.toInt()
                if (streamDrag) {
                    writeDrag(ctx, "UP", ux, uy)
                    return "ADB 按住释放 @($ux,$uy)"
                }
            } else {
                if (!holdingA11y) return null
                val dragged = draggedA11y
                holdingA11y = false
                draggedA11y = false
                if (dragged) return null
                val a11y = a11y()
                ensureCoords(ctx)
                a11y.pulseCursor()
                return a11y.longClickAt(x.toInt(), y.toInt())
            }
        }
        val moved = hypot((ux - sx).toDouble(), (uy - sy).toDouble()) >= 12.0
        try {
            if (moved) Adb.swipe(ctx, sx, sy, ux, uy, 260) else Adb.swipe(ctx, ux, uy, ux, uy, 600)
        } catch (e: Exception) {
            throw Remote.adbFailed(e)
        }
        return if (moved) "ADB 按住释放 @($sx,$sy)->($ux,$uy)" else "ADB 按住释放 @($ux,$uy)"
    }

    fun scroll(ctx: Context, dy: Int): String {
        val step0 = dy.coerceIn(-20, 20)
        if (step0 == 0) return ""
        val adb: Boolean
        val a11y: BbAccessibilityService?
        val px: Int
        val py: Int
        synchronized(this) {
            touchIdle()
            adb = checkMode(ctx)
            a11y = BbAccessibilityService.instance
            if (!adb && a11y == null) throw KeyFailed(Msg(R.string.a11y_off))
            ensureCoords(ctx)
            px = x.toInt()
            py = y.toInt()
            a11y?.moveCursor(px, py)
            if (adb) {
                pendingScroll = (pendingScroll + step0).coerceIn(-20, 20)
                if (scrolling) return ""
                scrolling = true
            }
        }
        if (!adb) return (a11y ?: throw KeyFailed(Msg(R.string.a11y_off))).scrollAt(px, py, step0)
        var lastStep = 0
        try {
            while (true) {
                val step: Int
                val cx: Int
                val cy: Int
                val ch: Int
                synchronized(this) {
                    step = pendingScroll.coerceIn(-20, 20)
                    pendingScroll = 0
                    if (step == 0) {
                        scrolling = false
                        break
                    }
                    val (_, sh) = ensureCoords(ctx)
                    cx = x.toInt()
                    cy = y.toInt()
                    ch = sh
                }
                lastStep = step
                val dist = (step * 56).coerceIn(-360, 360)
                val y1 = (cy - dist / 2).coerceIn(0, ch - 1)
                val y2 = (cy + dist / 2).coerceIn(0, ch - 1)
                try {
                    Adb.swipe(ctx, cx, y1, cx, y2, 110)
                } catch (e: Exception) {
                    throw Remote.adbFailed(e)
                }
            }
            return if (lastStep != 0) "ADB 触控滚动 $lastStep @($px,$py)" else ""
        } finally {
            synchronized(this) { scrolling = false }
        }
    }

    /** 释放连接并淡出圆点光标（可在任意线程调用） */
    fun close() {
        main.removeCallbacks(idleTask)
        BbAccessibilityService.instance?.hideCursor()
        val shell: AdbShellSink?
        val needUp: Boolean
        val ux: Int
        val uy: Int
        synchronized(this) {
            holdingA11y = false
            draggedA11y = false
            pendingScroll = 0
            needUp = holdingAdb && streamDrag
            holdingAdb = false
            ux = x.toInt().coerceAtLeast(0)
            uy = y.toInt().coerceAtLeast(0)
            shell = dragShell
            dragShell = null
        }
        if (shell != null) {
            val cleanup = {
                try {
                    if (needUp) shell.write("cmd input motionevent UP $ux $uy\n")
                    shell.close()
                } catch (_: Exception) {}
            }
            if (Looper.myLooper() == Looper.getMainLooper()) thread { cleanup() } else cleanup()
        }
    }

    /** 返回是否使用 ADB 全场景触控通道；若处于 ADB 模式但未连接则按规范直接报错 */
    private fun checkMode(ctx: Context): Boolean {
        if (Remote.mode() == Remote.Mode.ADB) {
            if (Remote.connecting) throw KeyFailed(Msg(R.string.remote_connecting))
            Remote.error?.let { throw KeyFailed(Msg(R.string.remote_down, it)) }
            return true
        }
        // 标准模式但无障碍被系统阻止：只要 ADB 已授权，就用 ADB 触控兜底
        return BbAccessibilityService.instance == null && Adb.isAuthorized(ctx)
    }

    private fun a11y(): BbAccessibilityService =
        BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))

    private fun writeDrag(ctx: Context, action: String, px: Int, py: Int) {
        try {
            val s = dragShell ?: Adb.openShell(ctx).also { dragShell = it }
            val d = if (VirtualScreen.active && VirtualScreen.displayId > 0) "-d ${VirtualScreen.displayId} " else ""
            s.write("cmd input ${d}motionevent $action $px $py\n")
        } catch (e: Exception) {
            holdingAdb = false
            try { dragShell?.close() } catch (_: Exception) {}
            dragShell = null
            throw Remote.adbFailed(e)
        }
    }

    private fun ensureCoords(ctx: Context): Pair<Int, Int> {
        val (w, h) = screenSize(ctx)
        if (x < 0f || y < 0f) {
            x = w / 2f
            y = h / 2f
        } else {
            x = x.coerceIn(0f, (w - 1).toFloat())
            y = y.coerceIn(0f, (h - 1).toFloat())
        }
        return w to h
    }

    private fun screenSize(ctx: Context): Pair<Int, Int> {
        if (VirtualScreen.active) return VirtualScreen.touchSize(ctx)
        val wm = ctx.getSystemService(WindowManager::class.java)
        return if (Build.VERSION.SDK_INT >= 30) {
            val b = wm.maximumWindowMetrics.bounds
            b.width().coerceAtLeast(1) to b.height().coerceAtLeast(1)
        } else {
            @Suppress("DEPRECATION")
            Point().also { wm.defaultDisplay.getRealSize(it) }.let { it.x.coerceAtLeast(1) to it.y.coerceAtLeast(1) }
        }
    }

    private fun touchIdle() {
        main.removeCallbacks(idleTask)
        main.postDelayed(idleTask, IDLE_MS)
    }
}
