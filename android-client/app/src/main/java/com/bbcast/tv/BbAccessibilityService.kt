package com.bbcast.tv

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.content.ClipData
import android.content.ClipboardManager
import android.graphics.Bitmap
import android.graphics.Path
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.PixelFormat
import android.graphics.RadialGradient
import android.content.Intent
import android.graphics.Rect
import android.provider.Settings
import android.graphics.Shader
import android.os.Build
import android.os.Bundle
import android.view.Display
import android.view.Gravity
import android.view.View
import android.view.WindowManager
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import android.view.accessibility.AccessibilityWindowInfo
import android.view.KeyEvent
import android.widget.Button
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import java.io.ByteArrayOutputStream
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.asExecutor
import kotlinx.coroutines.delay
import kotlinx.coroutines.suspendCancellableCoroutine

/** 无障碍服务：通道 A（全局动作）、A2（焦点导航）、浮层、截屏。 */
class BbAccessibilityService : AccessibilityService() {

    /** 最近一次处于前台的窗口所属包名，用来判断安装确认页是否真的弹出来了 */
    @Volatile var foregroundPackage: String = ""

    // ---- 远程操作：把浏览器直播画面上的鼠标/触摸，用无障碍手势注入本机（RustDesk 式穿透点击）----
    private fun realScreenSize(): Pair<Int, Int> {
        val wm = getSystemService(WindowManager::class.java)
        return if (Build.VERSION.SDK_INT >= 30) {
            val b = wm.maximumWindowMetrics.bounds
            b.width().coerceAtLeast(1) to b.height().coerceAtLeast(1)
        } else {
            @Suppress("DEPRECATION")
            android.graphics.Point().also { wm.defaultDisplay.getRealSize(it) }.let { it.x.coerceAtLeast(1) to it.y.coerceAtLeast(1) }
        }
    }

    private fun px(n: Double, total: Int): Float = (n.coerceIn(0.0, 1.0) * (total - 1)).toFloat()

    fun remoteTap(nx: Double, ny: Double): Boolean {
        if (Build.VERSION.SDK_INT < 24) return false
        val (w, h) = realScreenSize()
        val path = Path().apply { moveTo(px(nx, w), px(ny, h)) }
        val gd = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0, 50)).build()
        return dispatchGesture(gd, null, null)
    }

    fun remoteLongPress(nx: Double, ny: Double): Boolean {
        if (Build.VERSION.SDK_INT < 24) return false
        val (w, h) = realScreenSize()
        val path = Path().apply { moveTo(px(nx, w), px(ny, h)) }
        val gd = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0, 650)).build()
        return dispatchGesture(gd, null, null)
    }

    fun remoteSwipe(nx1: Double, ny1: Double, nx2: Double, ny2: Double, ms: Int): Boolean {
        if (Build.VERSION.SDK_INT < 24) return false
        val (w, h) = realScreenSize()
        val path = Path().apply { moveTo(px(nx1, w), px(ny1, h)); lineTo(px(nx2, w), px(ny2, h)) }
        val gd = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0, ms.coerceIn(60, 1200).toLong())).build()
        return dispatchGesture(gd, null, null)
    }

    // ---- 流式触控（API 26+ continued stroke）：down 后手指不抬起，长按弹出
    // 菜单后继续拖动成立。事件驱动分段：move 到达才下发续接段（16ms），
    // 段在途时只记最新坐标、完成回调再链下一段（合并中间点）。
    // 不能用自时钟静止段保活：dispatchGesture 会取消在途手势，静止段反复
    // 下发会把 move 段的注入取消掉，表现为长按出菜单但拖不动图标；
    // willContinue 段完成回调后手指仍按下，静止等待不需要任何保活段。
    private val streamHandler = android.os.Handler(android.os.Looper.getMainLooper())
    private var streamStroke: GestureDescription.StrokeDescription? = null
    private var streamGen = 0
    private var streamX = 0f
    private var streamY = 0f
    private var streamLastX = 0f
    private var streamLastY = 0f
    private var streamEnding = false
    private var streamFinal = false
    private var streamInFlight = false
    private var streamUpdatedAt = 0L

    @Synchronized
    fun remoteStreamDown(nx: Double, ny: Double): Boolean {
        if (Build.VERSION.SDK_INT < 26) return false
        val (w, h) = realScreenSize()
        streamX = px(nx, w); streamY = px(ny, h)
        streamLastX = streamX; streamLastY = streamY
        streamEnding = false
        streamFinal = false
        streamUpdatedAt = System.currentTimeMillis()
        // 新会话代次递增：上一会话未收尾段的回调凭代次作废，
        // 不续接/不取消新会话的手势。
        val gen = ++streamGen
        val path = Path().apply { moveTo(streamX, streamY) }
        val stroke = GestureDescription.StrokeDescription(path, 0, 10, true)
        streamStroke = stroke
        streamInFlight = true
        val accepted = dispatchGesture(
            GestureDescription.Builder().addStroke(stroke).build(),
            streamCallback(gen), streamHandler,
        )
        if (!accepted) {
            // 系统没接手势就不留会话状态，否则 up 永远等不到回调收尾
            streamStroke = null
            streamInFlight = false
            Diag.log("[触控] 无障碍流式按下被系统拒绝")
            return false
        }
        scheduleStreamIdleCheck(gen)
        return true
    }

    @Synchronized
    fun remoteStreamMove(nx: Double, ny: Double): Boolean {
        if (streamStroke == null || streamEnding || streamFinal) return false
        val (w, h) = realScreenSize()
        streamX = px(nx, w); streamY = px(ny, h)
        streamUpdatedAt = System.currentTimeMillis()
        if (!streamInFlight) dispatchStreamNextLocked()
        return true
    }

    @Synchronized
    fun remoteStreamUp(nx: Double, ny: Double): Boolean {
        if (streamStroke == null) return false
        if (streamFinal) return true
        val (w, h) = realScreenSize()
        streamX = px(nx, w); streamY = px(ny, h)
        streamEnding = true
        streamUpdatedAt = System.currentTimeMillis()
        if (!streamInFlight) dispatchStreamNextLocked()
        return true
    }

    /** 下发下一段：收尾段 willContinue=false 抬指；move 段连到最新坐标。调用方须持锁且无段在途。 */
    private fun dispatchStreamNextLocked() {
        if (Build.VERSION.SDK_INT < 26) return
        val prev = streamStroke ?: return
        if (!streamEnding && streamX == streamLastX && streamY == streamLastY) return
        val ending = streamEnding
        val path = Path().apply {
            // 续接段起点必须与上一段终点一致
            moveTo(streamLastX, streamLastY); lineTo(streamX, streamY)
        }
        streamLastX = streamX; streamLastY = streamY
        val next = prev.continueStroke(path, 0, 16, !ending)
        streamStroke = next
        streamFinal = ending
        streamEnding = false
        streamInFlight = true
        val accepted = dispatchGesture(
            GestureDescription.Builder().addStroke(next).build(),
            streamCallback(streamGen), streamHandler,
        )
        if (!accepted) {
            streamStroke = null
            streamFinal = false
            streamInFlight = false
            Diag.log("[触控] 无障碍流式续接被系统拒绝，手指已释放")
        }
    }

    /** 浏览器崩溃/断线漏 up：15 秒无更新自释放，防手指粘住（无保活段，靠定时检查）。 */
    private fun scheduleStreamIdleCheck(gen: Int) {
        streamHandler.postDelayed({
            synchronized(this@BbAccessibilityService) {
                if (gen != streamGen || streamStroke == null || streamEnding || streamFinal) return@synchronized
                val idle = System.currentTimeMillis() - streamUpdatedAt
                if (idle >= 15_000) {
                    streamEnding = true
                    Diag.log("[触控] 无障碍流式 15 秒无更新，自释放手指")
                    if (!streamInFlight) dispatchStreamNextLocked()
                } else {
                    scheduleStreamIdleCheck(gen)
                }
            }
        }, 15_000)
    }

    private fun streamCallback(gen: Int) = object : GestureResultCallback() {
        override fun onCompleted(gestureDescription: GestureDescription?) {
            if (Build.VERSION.SDK_INT < 26) return
            synchronized(this@BbAccessibilityService) {
                if (gen != streamGen) return
                streamInFlight = false
                if (streamFinal) {
                    streamStroke = null
                    streamFinal = false
                    return
                }
                // 段在途期间积压的最新坐标/收尾请求在此链下一段；
                // 无新坐标则静止等待，手指保持按下（长按菜单靠系统计时）
                dispatchStreamNextLocked()
            }
        }

        override fun onCancelled(gestureDescription: GestureDescription?) {
            synchronized(this@BbAccessibilityService) {
                if (gen != streamGen) return
                streamStroke = null
                streamEnding = false
                streamFinal = false
                streamInFlight = false
                Diag.log("[触控] 无障碍流式手势被系统取消")
            }
        }
    }

    /** 滚轮滚动：dy>0 向下滚(内容下移=手指上滑)，dy<0 向上滚 */
    fun remoteScroll(nx: Double, ny: Double, dy: Double): Boolean {
        if (Build.VERSION.SDK_INT < 24 || dy == 0.0) return false
        val (w, h) = realScreenSize()
        val cx = px(nx, w)
        val cy = px(ny, h)
        val frac = (Math.abs(dy) / 600.0).coerceIn(0.15, 0.6)
        val dist = (h * frac).toFloat()
        val dir = if (dy > 0) 1f else -1f
        val y1 = (cy + dir * dist / 2f).coerceIn(0f, (h - 1).toFloat())
        val y2 = (cy - dir * dist / 2f).coerceIn(0f, (h - 1).toFloat())
        val path = Path().apply { moveTo(cx, y1); lineTo(cx, y2) }
        val gd = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0, 150)).build()
        return dispatchGesture(gd, null, null)
    }

    /** 最近一次填字时是否找到了可编辑目标（用于区分“没有输入框”和“输入框拒绝写入”） */
    @Volatile var lastTargetClass: String = ""
    /** 找不到输入框时附带的诊断信息（活动窗口包名/窗口数/可编辑节点数） */
    @Volatile var lastDiag: String = ""
    /** 最近一次获得焦点/被点击的可编辑节点：无障碍树一时拿不到焦点时用它兜底 */
    @Volatile private var lastEditable: AccessibilityNodeInfo? = null

    /**
     * 远程填字：把文字写进设备上已打开/已聚焦的输入框。
     * 调用前先用坐标穿透点一下目标输入框。
     *
     * 密码框的特殊处理：无障碍读回来只有掩码，没法比对，写入成功就按成功算（见 applyText 里的 isPassword 分支）。
     */
    suspend fun setFocusedText(value: String): Boolean {
        lastTargetClass = ""
        lastDiag = ""
        repeat(4) { attempt ->
            // 优先写“最近一次获得焦点/被点击”的输入框，其次再扫描窗口树
            val recent = recentEditable()
            if (recent != null && applyText(recent, value)) return true
            val targets = collectTargets()
            if (targets.isNotEmpty()) lastTargetClass = targets.first().className?.toString() ?: ""
            for (node in targets) {
                if (applyText(node, value)) return true
            }
            if (attempt == 0 && targets.isEmpty()) {
                val pkg = rootInActiveWindow?.packageName?.toString() ?: "-"
                lastDiag = "pkg=$pkg,win=${candidateRoots().size},edit=${countEditables()}"
            }
            if (attempt < 3) delay(150) // 刚点完输入框时焦点/窗口可能需要一点时间才稳定
        }
        // 无障碍写不进去：留一条诊断，导出诊断里能看到是哪个包、有几个可写控件
        Diag.log("远程输入未生效：pkg=${rootInActiveWindow?.packageName ?: "-"} 可写输入框 ${countEditables()} 个 $lastDiag")
        return false
    }

    /** 最近一次事件里的输入框；仅当它属于当前前台应用时才使用，避免写进旧页面 */
    private fun recentEditable(): AccessibilityNodeInfo? {
        val n = lastEditable ?: return null
        val activePkg = try { rootInActiveWindow?.packageName?.toString() } catch (_: Exception) { null } ?: return null
        return try {
            n.refresh()
            if (n.isEditable && n.packageName?.toString() == activePkg) n else null
        } catch (_: Exception) {
            null
        }
    }

    private fun countEditables(): Int {
        var c = 0
        for (r in candidateRoots()) {
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 3000) {
                visited++
                val n = queue.removeFirst()
                if (n.packageName == packageName) continue
                if (n.isEditable) c++
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
        }
        return c
    }

    private data class Root(val node: AccessibilityNodeInfo, val active: Boolean)

    private fun candidateRoots(): List<Root> {
        val roots = ArrayList<Root>()
        rootInActiveWindow?.let { roots.add(Root(it, true)) }
        if (Build.VERSION.SDK_INT >= 21) {
            try {
                for (w in windows ?: emptyList()) {
                    // 跳过输入法窗口（软键盘本身不是可写入的输入框）
                    if (w.type == AccessibilityWindowInfo.TYPE_INPUT_METHOD) continue
                    w.root?.let { roots.add(Root(it, w.isActive || w.isFocused)) }
                }
            } catch (_: Exception) {
                // 服务刚连接/断开时 getWindows 可能抛异常，忽略
            }
        }
        return roots
    }

    /** 节点本身不可编辑时，向上找最近的可编辑父节点（部分控件把 EditText 包在容器里） */
    private fun editableTarget(node: AccessibilityNodeInfo?): AccessibilityNodeInfo? {
        var cur = node
        var depth = 0
        while (cur != null && depth < 4) {
            if (cur.packageName == packageName) return null
            if (cur.isEditable) return cur
            cur = cur.parent
            depth++
        }
        return null
    }

    /**
     * 收集候选输入框并按可信度排序：焦点节点 > 活动窗口里的节点 > 其他窗口节点。
     * 密码弹窗常见“背景页也有输入框”，只取第一个可编辑节点容易写错地方。
     */
    private fun collectTargets(): List<AccessibilityNodeInfo> {
        val roots = candidateRoots()
        val scored = ArrayList<Pair<AccessibilityNodeInfo, Int>>()
        for (r in roots) {
            for (type in intArrayOf(AccessibilityNodeInfo.FOCUS_INPUT, AccessibilityNodeInfo.FOCUS_ACCESSIBILITY)) {
                val t = editableTarget(r.node.findFocus(type)) ?: continue
                if (t.packageName == packageName) continue
                var s = 60
                if (t.isFocused) s += 100
                scored.add(t to s)
            }
        }
        for (r in roots.sortedByDescending { it.active }) {
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 3000) {
                visited++
                val n = queue.removeFirst()
                if (n.packageName == packageName) continue
                if (n.isEditable) {
                    var s = if (r.active) 40 else 10
                    if (n.isFocused) s += 100
                    scored.add(n to s)
                }
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
        }
        return scored.sortedByDescending { it.second }.map { it.first }.take(6)
    }

    private fun applyText(node: AccessibilityNodeInfo, value: String): Boolean {
        if (!node.isFocused) node.performAction(AccessibilityNodeInfo.ACTION_FOCUS)
        val args = Bundle().apply {
            putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, value)
        }
        if (node.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) {
            node.refresh()
            if (node.isPassword) return true           // 密码框读回是掩码，无法比对
            val now = node.text?.toString()
            if (now == null || now == value) return true // 少数控件文本异步更新，按成功处理
            return false                                // 读回不一致：说明这个控件没接受写入，换下一个候选
        }
        return try {
            val cm = getSystemService(ClipboardManager::class.java)
            cm.setPrimaryClip(ClipData.newPlainText("bbcast", value))
            node.performAction(AccessibilityNodeInfo.ACTION_PASTE)
        } catch (_: Exception) {
            false
        }
    }

    /**
     * 无障碍心跳拉回：无障碍服务由系统绑定、进程优先级高，进程存活但
     * Agent 服务被单独销毁时每 60 秒检查一次拉回；进程整体被杀时系统
     * 重新绑定无障碍，onServiceConnected 直接拉 Agent。保活关不拉。
     */
    private val agentHeartbeatHandler = android.os.Handler(android.os.Looper.getMainLooper())
    private val agentHeartbeat = object : Runnable {
        override fun run() {
            try {
                if (Watchdogs.enabled(this@BbAccessibilityService, Watchdogs.KEEP_ALIVE) &&
                    !AgentService.running) {
                    Diag.log("无障碍心跳发现 Agent 未运行，拉起")
                    val svc = android.content.Intent(
                        this@BbAccessibilityService, AgentService::class.java)
                    AgentService.ensureStarted(this@BbAccessibilityService, svc)
                }
            } catch (e: Exception) {
                Diag.log("无障碍心跳拉起 Agent 失败：${e.javaClass.simpleName}，排快速拉回闹钟重试")
                KeepAlive.scheduleRevive(this@BbAccessibilityService, 3_000L)
            }
            agentHeartbeatHandler.postDelayed(this, 60_000L)
        }
    }

    private fun startAgentHeartbeat() {
        agentHeartbeatHandler.removeCallbacks(agentHeartbeat)
        agentHeartbeatHandler.postDelayed(agentHeartbeat, 60_000L)
    }

    override fun onServiceConnected() {
        super.onServiceConnected()
        try {
            instance = this
            Setup.noteAccessibilityBound()
            // 记下开启过：之后被系统关掉（强行停止）才自动恢复，刚装好还没开过时不动（见 AgentService.restoreAccessibility）
            // 重新绑定成功=已重新开启，清手动关标记与判定窗；commit 防刚绑上进程就被杀回退
            val ed = getSharedPreferences("bbcast", MODE_PRIVATE).edit()
                .putBoolean("accessibilityEver", true)
            // 自恢复写回触发的绑定不清手动关标记/判定窗：恢复期间用户手动关的
            // 信号不能被这次绑定抹掉；用户自己在设置里开启的绑定才清。
            if (!AgentService.restoringAccessibility) {
                ed.putBoolean("accessibilityUserOff", false)
                    .remove(AgentService.A11Y_OPENED_WHILE_ON_AT)
            }
            ed.commit()
            Diag.log("无障碍服务已连接")
            // 一键授权被杀中断后无障碍重绑：续跑剩余项（本进程只查一次）
            Perms.maybeResumeGrantAll(this)
            if (overlaySettingsArmed()) scheduleOverlaySettingsAttempts()
            if (grantArmed()) scheduleGrantAttempts()
            if (usbDebugArmed()) scheduleUsbDebugAttempts()
            // 武装时服务未绑定则当时没排尝试；绑定后补排，否则弹窗出现也无人扫描
            if (screenConsentArmed()) scheduleScreenConsentAttempts()
            if (installArmed()) scheduleInstallAttempts()
            if (uninstallArmed()) scheduleUninstallAttempts()
            // 开机广播未送达时（如安卓9模拟器快照恢复），无障碍绑定即拉起 Agent。
            // 无障碍服务本身是功能权限、由系统绑定，不属保活，保活关也照常绑定可用；
            // 但借绑定拉 Agent 是保活拉回，保活看门狗关时不拉（手动打开 App 照常启动）。
            if (Watchdogs.enabled(this, Watchdogs.KEEP_ALIVE)) {
                try {
                    val svc = android.content.Intent(this, AgentService::class.java)
                    // 无障碍绑定拉 Agent 是开机广播未送达时的开机自启兜底：开机
                    // 窗口内且开机自启开启带开机标记；其余绑定（手动开启/自恢复
                    // 写回/一键授权写入）带无障碍开启标记，Agent 按屏幕采集自动
                    // 化看门狗开关跑一次自动授权（开跑一次、关忽略），与 ADB
                    // 授权成功同口径。此前日常重新绑定不排任务，开关开着也
                    // 不触发，须关再开才行。
                    val bootWindow = android.os.SystemClock.elapsedRealtime() <= 20 * 60_000L &&
                        AutoStart.enabled(this)
                    svc.putExtra(AgentService.EXTRA_SCREEN_CONSENT_SOURCE,
                        if (bootWindow) "开机" else "无障碍开启")
                    AgentService.ensureStarted(this@BbAccessibilityService, svc)
                } catch (e: Exception) {
                    Diag.log("无障碍拉起 Agent 失败：${e.javaClass.simpleName}，排快速拉回闹钟重试")
                    KeepAlive.scheduleRevive(this, 3_000L)
                }
            } else {
                // 保活关不借绑定拉 Agent 做保活；但无障碍刚开启是屏幕采集
                // 自动确认通道就绪，screenAuto 开着仍须跑一次（关着在
                // notify 内直接忽略、不拉起）。
                AgentService.notifyScreenAutoChannelReady(this, "无障碍开启")
            }
            startAgentHeartbeat()
        } catch (e: Exception) {
            Diag.log("无障碍服务初始化失败：${e.javaClass.simpleName}: ${e.message}")
        }
    }

    private var activePromptDismiss: (() -> Unit)? = null

    override fun onDestroy() {
        agentHeartbeatHandler.removeCallbacks(agentHeartbeat)
        cancelScreenConsentAttempts()
        cancelInstallAttempts()
        cancelUninstallAttempts()
        cancelOverlaySettingsAttempts()
        cancelGrantAttempts()
        cancelUsbDebugAttempts()
        activePromptDismiss?.invoke()
        activePromptDismiss = null
        cursor?.let { try { getSystemService(WindowManager::class.java).removeView(it) } catch (_: Exception) {} }
        cursor = null
        cursorParams = null
        cursorShown = false
        // 浮标同样要 removeView，只置空会窗口泄漏、浮标残留屏幕
        badge?.let {
            it.removeCallbacks(hideBadge)
            try { getSystemService(WindowManager::class.java).removeView(it) } catch (_: Exception) {}
        }
        badge = null
        instance = null
        Setup.noteAccessibilityUnbound()
        Diag.log("无障碍服务已断开")
        super.onDestroy()
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent) {
        try {
            when (event.eventType) {
                AccessibilityEvent.TYPE_WINDOW_STATE_CHANGED, AccessibilityEvent.TYPE_WINDOW_CONTENT_CHANGED -> {
                    foregroundPackage = event.packageName?.toString() ?: ""
                    // 刚拉起屏幕采集授权时，系统弹窗出现即自动确认（见 tryAutoConfirmScreenConsent）
                    if (screenConsentArmed()) scheduleScreenConsentAttempts()
                    if (installArmed()) {
                        scheduleInstallAttempts()
                        // 完成页出现即扫：只排延迟尝试会错过/拖慢点完成
                        runCatching { tryAutoConfirmInstallAll() }
                    }
                    if (uninstallArmed()) {
                        scheduleUninstallAttempts()
                        runCatching { tryAutoConfirmUninstall() }
                    }
                    if (overlaySettingsArmed()) scheduleOverlaySettingsAttempts()
                    if (grantArmed()) scheduleGrantAttempts(immediate = true)
                    if (usbDebugArmed()) {
                        scheduleUsbDebugAttempts()
                        // 新版高亮滚动中 USB 行滑动经过即扫；旧版
                        // 逐页查找由停稳门控，事件扫描不会插队滑动
                        runCatching { tryUsbDebugStep() }
                    }
                }
                AccessibilityEvent.TYPE_VIEW_FOCUSED, AccessibilityEvent.TYPE_VIEW_CLICKED -> {
                    // 记下用户（穿透点按）刚点中/聚焦的输入框，填字时优先用它
                    val src = event.source ?: return
                    val t = editableTarget(src) ?: return
                    if (t.packageName == packageName) return
                    lastEditable = AccessibilityNodeInfo.obtain(t)
                }
            }
        } catch (e: Exception) {
            // 个别系统（Android 9）在窗口切换瞬间会抛节点已失效异常，不能让它把无障碍服务拖崩
            Diag.log("无障碍事件处理异常：${e.javaClass.simpleName}")
        }
    }

    override fun onInterrupt() {}

    /** 通道 A：系统全局动作。方向键和确定需要 Android 13+；待机用锁屏动作（系统让屏幕休眠） */
    fun globalAction(key: Key): String {
        val action = when (key) {
            Key.BACK -> GLOBAL_ACTION_BACK
            Key.HOME -> GLOBAL_ACTION_HOME
            Key.RECENTS -> GLOBAL_ACTION_RECENTS
            Key.POWER -> GLOBAL_ACTION_LOCK_SCREEN
            else -> {
                if (Build.VERSION.SDK_INT < 33) throw KeyFailed(Msg(R.string.key_needs_a13, key.name))
                when (key) {
                    Key.UP -> GLOBAL_ACTION_DPAD_UP
                    Key.DOWN -> GLOBAL_ACTION_DPAD_DOWN
                    Key.LEFT -> GLOBAL_ACTION_DPAD_LEFT
                    Key.RIGHT -> GLOBAL_ACTION_DPAD_RIGHT
                    Key.OK -> GLOBAL_ACTION_DPAD_CENTER
                    else -> throw KeyFailed(Msg(R.string.key_no_global_action, key.name))
                }
            }
        }
        if (!performGlobalAction(action)) throw KeyFailed(Msg(R.string.key_system_refused))
        return "已执行"
    }

    /** 安装被取消时关掉已打开的系统安装确认页：只认已知安装器包，
     *  且窗口文案须命中目标应用名/包名，避免误关无关安装确认。
     *  会话放弃/删包由 Pushes 先行，本方法只负责让确认页消失，
     *  迟到的确认点击无处可点。 */
    fun dismissInstallConfirm(label: String, pkg: String): Boolean {
        if (!isInstallerPackage(foregroundPackage)) return false
        val root = runCatching { rootInActiveWindow }.getOrNull() ?: return false
        if (!isInstallerPackage(root.packageName?.toString() ?: "")) return false
        val targets = listOf(label, pkg).map { compactText(it) }.filter { it.isNotEmpty() }
        if (targets.isEmpty()) return false
        val queue = ArrayDeque<AccessibilityNodeInfo>()
        queue.add(root)
        var seen = 0
        var hit = false
        while (queue.isNotEmpty() && seen < 400 && !hit) {
            val n = queue.removeFirst()
            seen++
            val text = compactText(n.text?.toString() ?: "")
            val desc = compactText(n.contentDescription?.toString() ?: "")
            hit = targets.any { text.contains(it) || desc.contains(it) }
            for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
        }
        if (!hit) return false
        return runCatching { performGlobalAction(GLOBAL_ACTION_BACK) }.getOrDefault(false)
    }

    /** 通道 A2：用无障碍焦点导航模拟方向键，确定键用点击。到了边上没有下一个控件不算失败，与实体遥控器一样 */
    fun focusNavigate(key: Key): String {
        if (key == Key.BACK || key == Key.HOME) return globalAction(key)
        val focused = findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
            ?: throw KeyFailed(Msg(R.string.key_no_focus, foregroundPackage))
        val before = describe(focused)
        if (key == Key.OK) {
            var node: AccessibilityNodeInfo? = focused
            while (node != null && !node.isClickable) node = node.parent
            if (node == null) throw KeyFailed(Msg(R.string.key_not_clickable, before))
            if (!node.performAction(AccessibilityNodeInfo.ACTION_CLICK)) throw KeyFailed(Msg(R.string.key_click_refused, describe(node)))
            return "已点击 ${describe(node)}"
        }
        val direction = when (key) {
            Key.UP -> View.FOCUS_UP
            Key.DOWN -> View.FOCUS_DOWN
            Key.LEFT -> View.FOCUS_LEFT
            Key.RIGHT -> View.FOCUS_RIGHT
            else -> throw KeyFailed(Msg(R.string.key_focus_unsupported, key.name))
        }
        val next = focused.focusSearch(direction)
        if (next == null || next == focused) return "该方向没有可聚焦控件（当前 $before）"
        val accepted = next.performAction(AccessibilityNodeInfo.ACTION_FOCUS)
        val after = findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
        if (after == null || after == focused) {
            throw KeyFailed(Msg(if (accepted) R.string.key_focus_unchanged_ok else R.string.key_focus_unchanged_refused, describe(next), before))
        }
        return "焦点已移动：$before → ${describe(after)}"
    }

    /**
     * 不依赖输入法的“退格 / 回车”，只作用于当前获得焦点的输入框：
     * 退格按光标位置删掉选中的文字或前一个字符（读不到光标时删末尾），再把整段文本写回去；
     * 回车 Android 11+ 用 ACTION_IME_ENTER 触发输入框的回车，更早的系统退回到点击输入框。
     */
    fun editKey(enter: Boolean): String {
        val node = findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
            ?: throw KeyFailed(Msg(R.string.key_no_focus, foregroundPackage))
        if (enter) {
            if (Build.VERSION.SDK_INT >= 30 &&
                node.performAction(AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id)
            ) return "已发送回车"
            if (node.performAction(AccessibilityNodeInfo.ACTION_CLICK)) return "已点击输入框（回车）"
            throw KeyFailed(Msg(R.string.key_system_refused))
        }
        val text = node.text?.toString().orEmpty()
        val start = node.textSelectionStart
        val end = node.textSelectionEnd
        val left = when {
            start in 0..text.length && end in start..text.length && start != end -> text.removeRange(start, end)
            start in 1..text.length -> text.removeRange(start - 1, start)
            text.isNotEmpty() -> text.dropLast(1)
            else -> throw KeyFailed(Msg(R.string.key_no_focus, foregroundPackage))
        }
        val args = Bundle().apply {
            putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, left)
        }
        if (!node.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) throw KeyFailed(Msg(R.string.key_system_refused))
        return "已删除一个字符"
    }

    private fun describe(n: AccessibilityNodeInfo): String {
        val label = n.text ?: n.contentDescription ?: n.viewIdResourceName ?: ""
        return "${n.className?.toString()?.substringAfterLast('.')}「$label」@${n.packageName}"
    }

    /**
     * 确认弹窗（新设备授权 / 接收 APK）：盖在任何应用之上，默认焦点在第一个按钮，
     * 60 秒无人操作或按返回算拒绝（false）；无障碍中途断开返回 null；请求取消时自动移除弹窗。
     */
    suspend fun prompt(icon: Int, iconColors: IntArray, title: String, detail: String, yes: String): Boolean? =
        suspendCancellableCoroutine { cont ->
            val handler = android.os.Handler(mainLooper)
            handler.post {
                if (!cont.isActive) return@post
                val wm = getSystemService(WindowManager::class.java)
                val lctx = Lang.ctx(this, Lang.app(this))
                val ctx = Ui.fit(lctx)
                val dp = { v: Float -> Ui.dp(ctx, v) }
                val root = android.widget.FrameLayout(ctx).apply { setBackgroundColor(0x8C000000.toInt()) }
                val modal = LinearLayout(ctx).apply {
                    orientation = LinearLayout.VERTICAL
                    gravity = Gravity.CENTER_HORIZONTAL
                    background = android.graphics.drawable.GradientDrawable().apply {
                        cornerRadius = dp(23f).toFloat()
                        // 设计稿是 92% 不透明 + 背景模糊；浮层做不了模糊，用不透明底，否则背后的文字会透出来（97% 时截图仍可见）
                        setColor(BbTheme.map(ctx, 0xFF2C2C30.toInt()))
                    }
                    setPadding(dp(25f), dp(29f), dp(25f), dp(23f))
                }
                val countdown = TextView(ctx).apply {
                    textSize = 10f
                    setTextColor(BbTheme.map(ctx, 0xFF8E8E93.toInt()))
                    gravity = Gravity.CENTER
                    background = android.graphics.drawable.GradientDrawable().apply {
                        shape = android.graphics.drawable.GradientDrawable.OVAL
                        setStroke(dp(2f), BbTheme.map(ctx, 0xFF8E8E93.toInt()))
                    }
                }
                val frame = android.widget.FrameLayout(ctx)
                frame.addView(modal)
                frame.addView(countdown, android.widget.FrameLayout.LayoutParams(dp(29f), dp(29f), Gravity.TOP or Gravity.END).apply {
                    setMargins(0, dp(15f), dp(15f), 0)
                })
                root.addView(frame, android.widget.FrameLayout.LayoutParams(dp(384f), android.widget.FrameLayout.LayoutParams.WRAP_CONTENT, Gravity.CENTER))

                modal.addView(ImageView(ctx).apply {
                    setImageResource(icon)
                    background = Ui.square(context, iconColors, 19f)
                    setPadding(dp(18f), dp(18f), dp(18f), dp(18f))
                }, LinearLayout.LayoutParams(dp(77f), dp(77f)))
                modal.addView(TextView(ctx).apply {
                    text = title
                    textSize = 19f
                    setTextColor(BbTheme.map(ctx, 0xFFF5F5F7.toInt()))
                    setTypeface(typeface, android.graphics.Typeface.BOLD)
                    gravity = Gravity.CENTER
                }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply { topMargin = dp(14f) })
                modal.addView(TextView(ctx).apply {
                    text = detail
                    textSize = 11f
                    setTextColor(BbTheme.map(ctx, 0xFF8E8E93.toInt()))
                }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply { topMargin = dp(8f) })

                var done = false
                var attached = false
                val finish = { allowed: Boolean? ->
                    if (!done) {
                        done = true
                        activePromptDismiss = null
                        handler.removeCallbacksAndMessages(null)
                        if (attached) try { wm.removeView(root) } catch (_: Exception) {}
                        if (cont.isActive) cont.resume(allowed)
                    }
                }
                val buttons = listOf(yes to true, lctx.getString(R.string.btn_reject) to false).map { (label, allowed) ->
                    TextView(ctx, null, 0, R.style.Btn).apply {
                        text = label
                        gravity = Gravity.CENTER
                        setPadding(dp(19f), dp(11f), dp(19f), dp(11f))
                        setOnClickListener { finish(allowed) }
                    }.also {
                        modal.addView(it, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
                            topMargin = dp(if (allowed) 18f else 8f)
                        })
                    }
                }
                Ui.scaleOnFocus(*buttons.toTypedArray())
                // 焦点始终在两个按钮之一上，返回键算拒绝
                buttons.forEach { b ->
                    b.setOnKeyListener { _, keyCode, event ->
                        if (keyCode == KeyEvent.KEYCODE_BACK && event.action == KeyEvent.ACTION_UP) finish(false)
                        keyCode == KeyEvent.KEYCODE_BACK
                    }
                }

                try {
                    wm.addView(root, WindowManager.LayoutParams(
                        WindowManager.LayoutParams.MATCH_PARENT,
                        WindowManager.LayoutParams.MATCH_PARENT,
                        WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                        0,
                        PixelFormat.TRANSLUCENT,
                    ))
                    attached = true
                    activePromptDismiss = { finish(null) }
                } catch (e: Exception) {
                    done = true
                    if (cont.isActive) cont.resume(null)
                    return@post
                }
                cont.invokeOnCancellation { handler.post { finish(null) } }
                // 刚用过虚拟鼠标或触屏设备处于触摸模式时，普通 requestFocus 会失败且吞掉第一下方向键；确保首按钮始终获得焦点并保留单击触发
                buttons[0].isFocusableInTouchMode = true
                buttons[0].setOnTouchListener { v, ev ->
                    if (ev.action == android.view.MotionEvent.ACTION_UP && !v.isFocused) { v.performClick(); true } else false
                }
                buttons[0].requestFocus()
                var left = 60
                val tick = object : Runnable {
                    override fun run() {
                        if (left == 0) return finish(false)
                        countdown.text = left.toString()
                        left--
                        handler.postDelayed(this, 1000)
                    }
                }
                tick.run()
            }
        }

    /** 截屏：Android 11+，图像拷贝与 JPEG 压缩放在后台线程并及时回收缓冲，返回 JPEG */
    suspend fun screenshot(): ByteArray {
        if (Build.VERSION.SDK_INT < 30) throw IllegalStateException("截屏需要 Android 11+")
        return suspendCancellableCoroutine { cont ->
            val handler = android.os.Handler(mainLooper)
            handler.post {
                if (!cont.isActive) return@post
                // 浮标和自绘光标是 BB Cast 自己的，截屏里不要它们：先藏起来，等下一帧画完再截
                val b = badge
                val c = cursor
                val hiding = (b != null && b.alpha > 0f) || (c != null && c.alpha > 0f)
                // 系统限制两次截屏至少隔约 1 秒，否则报错误码 3；手机和电脑同时打开遥控页时就会撞上（模拟器实测），所以排开
                val now = android.os.SystemClock.uptimeMillis()
                val at = maxOf(now + if (hiding) 100L else 0L, lastShotAt + 1100)
                lastShotAt = at
                b?.animate()?.cancel()
                b?.alpha = 0f
                c?.animate()?.cancel()
                c?.alpha = 0f
                val restoreCursor = { handler.post { if (cursorShown) cursor?.alpha = 1f } }
                val task = Runnable {
                    if (!cont.isActive || Build.VERSION.SDK_INT < 30) { restoreCursor(); return@Runnable }
                    takeScreenshot(Display.DEFAULT_DISPLAY, Dispatchers.Default.asExecutor(), object : TakeScreenshotCallback {
                        override fun onSuccess(result: ScreenshotResult) {
                            restoreCursor()
                            try {
                                val jpg = result.hardwareBuffer.use { buf ->
                                    val hw = Bitmap.wrapHardwareBuffer(buf, result.colorSpace)
                                        ?: throw IllegalStateException("无法读取截屏缓冲")
                                    try {
                                        val bmp = hw.copy(Bitmap.Config.ARGB_8888, false)
                                        try {
                                            ByteArrayOutputStream().also { bmp.compress(Bitmap.CompressFormat.JPEG, 80, it) }.toByteArray()
                                        } finally {
                                            bmp.recycle()
                                        }
                                    } finally {
                                        hw.recycle()
                                    }
                                }
                                if (cont.isActive) cont.resume(jpg)
                            } catch (e: Exception) {
                                if (cont.isActive) cont.resumeWithException(e)
                            }
                        }

                        override fun onFailure(errorCode: Int) {
                            restoreCursor()
                            if (cont.isActive) cont.resumeWithException(IllegalStateException("系统截屏失败，错误码 $errorCode"))
                        }
                    })
                }
                handler.postAtTime(task, at)
                cont.invokeOnCancellation { handler.removeCallbacks(task); restoreCursor() }
            }
        }
    }

    /** 上一次截屏排到的时间（uptimeMillis），只在主线程读写 */
    private var lastShotAt = 0L

    private var badge: TextView? = null
    private val hideBadge = Runnable { badge?.animate()?.alpha(0f)?.setDuration(300)?.start() }

    /**
     * 顶部浮标：刚收到的遥控指令和来源设备，2 秒后淡出。
     * 不抢焦点、不挡点击；连续按键时只更新文字、重新计时。在主线程调用。
     */
    fun showKey(key: Key, from: String) {
        val lctx = Lang.ctx(this, Lang.app(this))
        val b = badge ?: TextView(Ui.fit(lctx)).apply {
            textSize = 12f
            setTextColor(BbTheme.map(context, 0xFFF5F5F7.toInt()))
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.NORMAL)
            background = android.graphics.drawable.GradientDrawable().apply {
                cornerRadius = Ui.dp(context, 18f).toFloat()
                setColor(BbTheme.map(context, 0xF02C2C30.toInt()))
            }
            setPadding(Ui.dp(context, 8f), Ui.dp(context, 6f), Ui.dp(context, 14f), Ui.dp(context, 6f))
            compoundDrawablePadding = Ui.dp(context, 7f)
            Ui.setLeading(this, android.graphics.drawable.LayerDrawable(arrayOf(
                Ui.dot(BbTheme.surface(context)),
                android.graphics.drawable.InsetDrawable(Ui.icon(context, R.drawable.ic_remote, BbTheme.text(context)), Ui.dp(context, 4f)),
            )), 20f)
            getSystemService(WindowManager::class.java).addView(this, WindowManager.LayoutParams(
                WindowManager.LayoutParams.WRAP_CONTENT,
                WindowManager.LayoutParams.WRAP_CONTENT,
                WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE,
                PixelFormat.TRANSLUCENT,
            ).apply {
                gravity = Gravity.TOP or Gravity.CENTER_HORIZONTAL
                y = Ui.dp(context, 20f)
            })
        }.also { badge = it }
        b.text = "${lctx.getString(key.label)} · $from"
        b.animate().cancel()
        b.alpha = 1f
        b.removeCallbacks(hideBadge)
        b.postDelayed(hideBadge, 2000)
    }

    // ---------- 触控板圆点光标（iPadOS 风格半透明磨砂圆点）与无障碍节点命中 ----------

    private var cursor: View? = null
    private var cursorParams: WindowManager.LayoutParams? = null
    @Volatile private var cursorShown = false
    @Volatile private var cursorHolding = false
    @Volatile private var targetX = 0
    @Volatile private var targetY = 0
    @Volatile private var movePending = false
    private val mainHandler by lazy { android.os.Handler(mainLooper) }

    fun moveCursor(px: Int, py: Int) {
        targetX = px
        targetY = py
        cursorShown = true
        if (movePending) return
        movePending = true
        mainHandler.post {
            movePending = false
            if (!cursorShown) return@post
            val wm = getSystemService(WindowManager::class.java)
            val ctx = Ui.fit(this)
            val size = Ui.dp(ctx, 40f)
            val half = size / 2
            val c = cursor ?: object : View(ctx) {
                private val cx = size / 2f
                private val cy = size / 2f
                private val r = Ui.dp(ctx, 10.5f).toFloat()
                private val dp1 = Ui.dp(ctx, 1f).coerceAtLeast(1).toFloat()
                private val shadow = Paint(Paint.ANTI_ALIAS_FLAG).apply {
                    shader = RadialGradient(
                        cx, cy + dp1 * 1.5f, r * 1.65f,
                        intArrayOf(0x4A000000, 0x1F000000, 0x00000000),
                        floatArrayOf(0.45f, 0.74f, 1f),
                        Shader.TileMode.CLAMP,
                    )
                }
                private val outerEdge = Paint(Paint.ANTI_ALIAS_FLAG).apply {
                    color = 0x38000000
                    style = Paint.Style.STROKE
                    strokeWidth = dp1
                }
                private val fill = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.FILL }
                private val rim = Paint(Paint.ANTI_ALIAS_FLAG).apply {
                    style = Paint.Style.STROKE
                    strokeWidth = dp1 * 1.5f
                }
                private val holdRing = Paint(Paint.ANTI_ALIAS_FLAG).apply {
                    color = 0x702997FF
                    style = Paint.Style.STROKE
                    strokeWidth = dp1 * 2f
                }
                override fun onDraw(canvas: Canvas) {
                    canvas.drawCircle(cx, cy + dp1 * 1.5f, r * 1.65f, shadow)
                    if (cursorHolding) {
                        canvas.drawCircle(cx, cy, r + dp1 * 3.5f, holdRing)
                        fill.color = 0x7A2997FF
                        rim.color = 0xF0FFFFFF.toInt()
                    } else {
                        canvas.drawCircle(cx, cy, r + dp1 * 0.5f, outerEdge)
                        fill.color = 0x6BFFFFFF
                        rim.color = 0xE6FFFFFF.toInt()
                    }
                    canvas.drawCircle(cx, cy, r, fill)
                    canvas.drawCircle(cx, cy, r - dp1 * 0.75f, rim)
                }
            }.apply {
                pivotX = size / 2f
                pivotY = size / 2f
                val lp = WindowManager.LayoutParams(
                    size,
                    size,
                    WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                    WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                        WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or
                        WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
                        WindowManager.LayoutParams.FLAG_LAYOUT_NO_LIMITS,
                    PixelFormat.TRANSLUCENT,
                ).apply {
                    gravity = Gravity.TOP or Gravity.START
                    x = targetX - half
                    y = targetY - half
                }
                wm.addView(this, lp)
                cursorParams = lp
            }.also { cursor = it }
            val lp = cursorParams ?: return@post
            val nx = targetX - half
            val ny = targetY - half
            if (lp.x != nx || lp.y != ny) {
                lp.x = nx
                lp.y = ny
                try { wm.updateViewLayout(c, lp) } catch (_: Exception) {}
            }
            c.animate().cancel()
            c.alpha = 1f
        }
    }

    fun hideCursor() {
        cursorShown = false
        cursorHolding = false
        mainHandler.post {
            cursor?.invalidate()
            cursor?.animate()?.alpha(0f)?.scaleX(1f)?.scaleY(1f)?.setDuration(200)?.start()
        }
    }

    fun setCursorHolding(holding: Boolean) {
        cursorHolding = holding
        mainHandler.post {
            val c = cursor ?: return@post
            c.invalidate()
            val s = if (holding) 0.88f else 1f
            c.animate().scaleX(s).scaleY(s).setDuration(120).start()
        }
    }

    fun pulseCursor() {
        mainHandler.post {
            val c = cursor ?: return@post
            c.scaleX = 0.78f
            c.scaleY = 0.78f
            c.animate().scaleX(1f).scaleY(1f).setDuration(140).start()
        }
    }

    fun clickAt(px: Int, py: Int): String {
        val target = hitNode(px, py) { it.isClickable || it.actionList.any { a -> a.id == AccessibilityNodeInfo.ACTION_CLICK } }
            ?: throw KeyFailed(Msg(R.string.touch_not_clickable, foregroundPackage.ifEmpty { "?" }))
        if (!target.performAction(AccessibilityNodeInfo.ACTION_CLICK)) {
            throw KeyFailed(Msg(R.string.key_click_refused, describe(target)))
        }
        return "已点击 ${describe(target)} @($px,$py)"
    }

    fun longClickAt(px: Int, py: Int): String {
        val target = hitNode(px, py) { it.isLongClickable || it.actionList.any { a -> a.id == AccessibilityNodeInfo.ACTION_LONG_CLICK } }
            ?: throw KeyFailed(Msg(R.string.touch_not_long_clickable, foregroundPackage.ifEmpty { "?" }))
        if (!target.performAction(AccessibilityNodeInfo.ACTION_LONG_CLICK)) {
            throw KeyFailed(Msg(R.string.key_click_refused, describe(target)))
        }
        return "已长按 ${describe(target)} @($px,$py)"
    }

    fun scrollAt(px: Int, py: Int, dy: Int): String {
        val actions = if (dy < 0) {
            listOf(AccessibilityNodeInfo.AccessibilityAction.ACTION_SCROLL_DOWN.id, AccessibilityNodeInfo.ACTION_SCROLL_FORWARD)
        } else {
            listOf(AccessibilityNodeInfo.AccessibilityAction.ACTION_SCROLL_UP.id, AccessibilityNodeInfo.ACTION_SCROLL_BACKWARD)
        }
        val target = hitNode(px, py) { it.isScrollable || it.actionList.any { a -> a.id in actions } }
            ?: throw KeyFailed(Msg(R.string.touch_not_scrollable))
        if (actions.none { target.performAction(it) }) throw KeyFailed(Msg(R.string.touch_not_scrollable))
        return "已滚动 ${describe(target)} @($px,$py)"
    }

    /** 在屏幕物理坐标 (px, py) 处查找顶层交互窗口内包围盒最小且满足条件的控件 */
    private fun hitNode(px: Int, py: Int, match: (AccessibilityNodeInfo) -> Boolean): AccessibilityNodeInfo? {
        val winList = windows.sortedByDescending { it.layer }
        if (winList.isNotEmpty()) {
            val wr = Rect()
            for (w in winList) {
                if (w.type == AccessibilityWindowInfo.TYPE_ACCESSIBILITY_OVERLAY && activePromptDismiss == null) continue
                val root = w.root ?: continue
                findInTree(root, px, py, match)?.let { return it }
                w.getBoundsInScreen(wr)
                if (w.type == AccessibilityWindowInfo.TYPE_APPLICATION && wr.contains(px, py)) return null
            }
            return null
        }
        return rootInActiveWindow?.let { findInTree(it, px, py, match) }
    }

    private fun findInTree(root: AccessibilityNodeInfo, px: Int, py: Int, match: (AccessibilityNodeInfo) -> Boolean): AccessibilityNodeInfo? {
        var best: AccessibilityNodeInfo? = null
        var bestArea = Long.MAX_VALUE
        var bestDepth = -1
        val r = Rect()
        val cr = Rect()
        fun dfs(n: AccessibilityNodeInfo, depth: Int) {
            if (!n.isVisibleToUser || depth > 40) return
            n.getBoundsInScreen(r)
            if (r.contains(px, py) && r.width() > 0 && r.height() > 0) {
                var cur: AccessibilityNodeInfo? = n
                while (cur != null && !match(cur)) cur = cur.parent
                if (cur != null) {
                    cur.getBoundsInScreen(cr)
                    val area = cr.width().toLong() * cr.height().toLong()
                    if (cr.contains(px, py) && area > 0 && (area < bestArea || (area == bestArea && depth > bestDepth))) {
                        best = cur
                        bestArea = area
                        bestDepth = depth
                    }
                }
            }
            for (i in 0 until n.childCount) n.getChild(i)?.let { dfs(it, depth + 1) }
        }
        dfs(root, 0)
        return best
    }

    // ---------- 屏幕采集授权弹窗自动确认 ----------
    // 系统弹窗文案分版本：Android 13 及以下「BB Cast将开始截取您的屏幕上显示的所有内容」
    // + 复选框「不再显示」+「取消」/「立即开始」；Android 14+「要开始使用BB Cast录制或投放内容吗」
    // +「取消」/「立即开始」，无不再显示复选框（cbNode 为空直接点开始）。
    // 勾上不再显示后，后续授权不再弹此框（yu 明确要的）。
    // 只在客户端刚拉起采集授权后的短窗口内、系统包窗口、且标题含本应用名时才点，
    // 避免误确认其他应用的采集弹窗。不要求窗口 active/focused：安卓 14 模拟器上
    // 系统弹窗窗口的 active 标记可能为 false（活动窗口仍是客户端页），旧实现因此
    // 整窗跳过、弹窗停在「立即开始」没人点；包名+应用名+采集短语三重命中已足够防误点。
    // 安卓 14 实测节点树只有 6 个节点、只有 button3「取消」、没有「立即开始」：
    // 不是文案/子窗口/importantForAccessibility 问题——AOSP 给开始按钮设了
    // setFilterTouchesWhenObscured(true)，安卓 14 起这类视图自动视为敏感视图
    // （accessibilityDataSensitive AUTO），对未声明 isAccessibilityTool 的服务
    // 整节点过滤，flagIncludeNotImportantViews 也放不出来；取消按钮没设所以可见。
    // 不冒充无障碍工具声明，改走几何手势：短语+应用名双命中确认本应用弹窗后，
    // 按取消按钮与按钮面板的相对位置推算对侧开始按钮中心 dispatchGesture 点击
    // （安卓 14/15 手势不被敏感过滤拦截；16+ 拦手势时需另行决策）。

    private val screenConsentRunnables = ArrayList<Runnable>()
    private var screenConsentExpiry: Runnable? = null
    private var screenConsentAttemptsPending = 0
    private var screenConsentInProgress = false
    private var screenConsentCheckboxDone = false
    private var screenConsentMatched = false
    /** 已确认点中开始（节点点击成功，或手势后弹窗消失）；到期日志以此为准 */
    private var screenConsentConfirmed = false
    /** 手势已注入、等复查弹窗是否消失；期间不再重复手势，防弹窗已关时点到下层界面 */
    private var screenConsentGesturePendingVerify = false
    private var screenConsentGestureLogged = false
    private var screenConsentFailLogged = false
    /** 最近一次扫描的未命中摘要（窗口包名/active/短语/应用名/开始按钮），到期日志带出 */
    private var screenConsentMissSummary = ""
    private var screenConsentMissLogged = false

    private fun scheduleScreenConsentAttempts() {
        if (screenConsentAttemptsPending > 0 || screenConsentInProgress) return
        // 覆盖整个 30 秒武装期：慢设备弹窗晚出现也能命中；窗口事件也会再触发排程
        for (delayMs in longArrayOf(200, 500, 1000, 1800, 3000, 5000, 8000, 12000, 18000, 25000)) {
            lateinit var r: Runnable
            screenConsentAttemptsPending++
            r = Runnable {
                screenConsentRunnables.remove(r)
                screenConsentAttemptsPending--
                if (!screenConsentArmed()) return@Runnable
                runCatching { tryAutoConfirmScreenConsent() }
                    .onFailure { Diag.log("[权限] 无障碍自动确认屏幕采集异常：${it.javaClass.simpleName}") }
            }
            screenConsentRunnables.add(r)
            mainHandler.postDelayed(r, delayMs)
        }
        // 武装到期仍未识别：记一条日志区分「没触发」与「触发了没认出」
        if (screenConsentExpiry != null) return
        lateinit var expiry: Runnable
        expiry = Runnable {
            screenConsentExpiry = null
            // 以「已确认点中」为准：认出弹窗但点击一直失败/手势一直落空也要留日志，
            // 旧实现 matched 后到期静默，事后分不清没触发还是点了没生效
            if (!screenConsentConfirmed && !screenConsentInProgress) {
                Diag.log("[权限] 无障碍自动确认屏幕采集：30 秒内" +
                    (if (screenConsentMatched) "已识别弹窗但未确认点中开始" else "未识别到本应用授权弹窗") +
                    "，需手动确认" +
                    if (screenConsentMissSummary.isNotEmpty()) "（最近扫描：$screenConsentMissSummary）" else "（未扫到任何窗口）")
            }
            screenConsentCheckboxDone = false
            screenConsentMatched = false
            screenConsentConfirmed = false
            screenConsentGesturePendingVerify = false
            screenConsentGestureLogged = false
            screenConsentFailLogged = false
            screenConsentMissSummary = ""
            screenConsentMissLogged = false
        }
        screenConsentExpiry = expiry
        mainHandler.postDelayed(expiry, 30_500)
    }

    private fun cancelScreenConsentAttempts() {
        screenConsentRunnables.forEach { mainHandler.removeCallbacks(it) }
        screenConsentRunnables.clear()
        screenConsentAttemptsPending = 0
        screenConsentExpiry?.let { mainHandler.removeCallbacks(it) }
        screenConsentExpiry = null
        screenConsentInProgress = false
        screenConsentGesturePendingVerify = false
    }

    /** 采集弹窗扫描根：活动窗口 + 全部窗口及其子窗口（按钮可能挂子窗口，getWindows 不含子窗口） */
    private fun screenConsentRoots(): List<Root> {
        val roots = ArrayList(candidateRoots())
        if (Build.VERSION.SDK_INT >= 21) {
            runCatching {
                fun addChildren(w: AccessibilityWindowInfo, depth: Int) {
                    if (depth > 3) return
                    for (i in 0 until w.childCount) {
                        val child = w.getChild(i) ?: continue
                        if (child.type != AccessibilityWindowInfo.TYPE_INPUT_METHOD) {
                            child.root?.let { roots.add(Root(it, child.isActive || child.isFocused)) }
                        }
                        addChildren(child, depth + 1)
                    }
                }
                for (w in windows ?: emptyList()) addChildren(w, 0)
            }
        }
        return roots
    }

    /** 去全部空白/零宽字符：中文按钮文案常被插入空格（立 即 开 始），精确等值会漏命中 */
    private fun compactText(text: String): String =
        text.replace(Regex("[\\s\\u00A0\\u3000\\u200B-\\u200D\\uFEFF]+"), "")

    /** 在系统窗口里找本应用采集授权弹窗：标题含应用名才动手，先勾「不再显示」再点开始。 */
    private fun tryAutoConfirmScreenConsent() {
        if (screenConsentInProgress || screenConsentGesturePendingVerify) return
        val appLabel = runCatching {
            packageManager.getApplicationLabel(applicationInfo).toString().trim()
        }.getOrDefault("")
        // AOSP 弹窗在 SystemUI；个别 ROM/模拟器把权限类弹窗放 PermissionController，一并认。
        // 仍须同时命中本应用名+采集短语+开始按钮，不会误确认其他应用。
        val systemPkgs = setOf(
            "com.android.systemui", "android",
            "com.android.permissioncontroller", "com.google.android.permissioncontroller",
        )
        var bestScore = -1
        var bestSummary = ""
        val seenWindows = HashSet<String>()
        // 活动窗口优先，但不排除非活动窗口（安卓 14 弹窗 active 标记可能为 false）
        for (r in screenConsentRoots().sortedByDescending { it.active }) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (!seenWindows.add("$pkg/${r.node.windowId}")) continue
            if (pkg !in systemPkgs) {
                if (bestScore < 0) bestSummary = "窗口包名=$pkg active=${r.active}（非系统包）"
                continue
            }
            var capturePhraseHit = false
            var appLabelHit = false
            var checkbox: AccessibilityNodeInfo? = null
            var start: AccessibilityNodeInfo? = null
            var cancel: AccessibilityNodeInfo? = null
            var buttonPanel: AccessibilityNodeInfo? = null
            var entireScreen: AccessibilityNodeInfo? = null
            // 弹窗内容 bounds 并集（标题/正文/取消等有文案节点）：
            // buttonPanel 被敏感过滤时不能拿整窗根节点当面板推算，
            // 根节点是全屏，推算点会落到屏幕边缘错过「立即开始」
            val dialogContentBounds = Rect()
            val rootBounds = Rect().also { r.node.getBoundsInScreen(it) }
            val nodeSummary = ArrayList<String>()
            val clickableCandidates = ArrayList<AccessibilityNodeInfo>()
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 2000) {
                visited++
                val n = queue.removeFirst()
                // text 与 contentDescription 都看：新版弹窗标题/按钮可能只挂其一，
                // 旧实现 text 非空就忽略 contentDescription 会漏命中
                val texts = listOfNotNull(
                    n.text, n.contentDescription,
                    if (Build.VERSION.SDK_INT >= 26) n.hintText else null,
                    if (Build.VERSION.SDK_INT >= 30) n.stateDescription else null,
                ).map { it.toString().replace(Regex("\\s+"), " ").trim() }
                    .filter { it.isNotEmpty() }
                // 节点摘要供未命中诊断：类名|viewId尾|可点|文本，一眼看出按钮挂在哪/文案是什么
                if (nodeSummary.size < 14) {
                    val cls = n.className?.toString()?.substringAfterLast('.') ?: "?"
                    val vid = runCatching { n.viewIdResourceName }.getOrNull()
                        ?.substringAfterLast('/') ?: "-"
                    val label = texts.joinToString("/").take(28)
                    val nb = Rect(); n.getBoundsInScreen(nb)
                    nodeSummary.add("$cls|$vid|${if (n.isClickable) "可点" else "-"}|$label|bounds=$nb")
                }
                if (n.isClickable && !n.isCheckable) clickableCandidates.add(n)
                if (texts.isNotEmpty() && n !== r.node) {
                    val nb2 = Rect(); n.getBoundsInScreen(nb2)
                    if (nb2.width() > 0 && nb2.height() > 0 &&
                        (nb2.width() < rootBounds.width() * 0.98 ||
                            nb2.height() < rootBounds.height() * 0.98)) {
                        if (dialogContentBounds.isEmpty) dialogContentBounds.set(nb2)
                        else dialogContentBounds.union(nb2)
                    }
                }
                for (text in texts) {
                    val capturePhrase = listOf(
                        // 13 及以下截取类；14+ 录制或投放类（繁体一并兼容）
                        "将开始截取", "截取您的屏幕", "開始截取", "擷取您的螢幕",
                        "录制或投放", "投放内容", "錄製或投放", "投放內容",
                        "开始录制", "录制您的屏幕", "投射", "共享您的屏幕", "共享屏幕",
                        "录制屏幕", "共享整个屏幕", "整个屏幕", "屏幕录制",
                    ).any { text.contains(it) } || listOf(
                        "will start capturing", "recording or casting", "record or cast",
                        "start recording", "record your screen",
                        "cast your screen", "share your screen", "sharing your screen",
                    ).any { text.contains(it, ignoreCase = true) }
                    if (capturePhrase) capturePhraseHit = true
                    // 整窗必须出现本应用名（可与采集短语分属不同节点），防止替其他应用确认；
                    // 应用名空格可能被系统文案吞掉（BB Cast→BBCast），无空格形一并认
                    if (appLabel.isNotEmpty() &&
                        (text.contains(appLabel, ignoreCase = true) ||
                            text.replace(" ", "").contains(appLabel.replace(" ", ""), ignoreCase = true))
                    ) appLabelHit = true
                    val compact = compactText(text)
                    if (compact in listOf("不再显示", "不再提醒", "不再顯示") ||
                        compact.equals("Don'tshowagain", ignoreCase = true)
                    ) checkbox = n
                    if (compact in listOf("整个屏幕", "整個螢幕", "Entirescreen") ||
                        compact.equals("Entirescreen", ignoreCase = true)) entireScreen = n
                    if (compact in listOf("取消", "取消录制") ||
                        compact.equals("Cancel", ignoreCase = true)
                    ) cancel = n
                    // 精确（紧凑化后）命中任意节点；包含命中只认可点/Button 节点，
                    // 防标题/警告文案含「开始录制」被误当按钮。安卓 14 实测节点数仅 6、
                    // 短语+应用名命中而开始按钮未命中，文案形态与等值假设不符，故放宽至此。
                    val startExact = compact in listOf(
                        "立即开始", "立即開始", "立即开启", "开始录制", "開始錄製",
                        "开始投射", "开始共享", "开始", "開始",
                    ) || listOf("Startnow", "Startrecording", "Startcasting", "Startsharing", "Start")
                        .any { compact.equals(it, ignoreCase = true) }
                    val startContains = listOf("立即开始", "立即開始", "立即开启")
                        .any { compact.contains(it) } ||
                        listOf("Startnow", "Startrecording", "Startcasting", "Startsharing")
                            .any { compact.contains(it, ignoreCase = true) }
                    val buttonLike = n.isClickable ||
                        (n.className?.toString()?.endsWith("Button") == true)
                    if (startExact || (startContains && buttonLike)) start = n
                }
                // AOSP 弹窗开始按钮固定 android:id/button1（旧版 button_start），
                // 文案再怎么变 viewId 不变；服务已声明 flagReportViewIds 可读
                val vid = runCatching { n.viewIdResourceName }.getOrNull() ?: ""
                if (vid.endsWith(":id/button1") || vid.endsWith(":id/button_start")) start = n
                if (vid.endsWith(":id/button2") || vid.endsWith(":id/button_cancel")) cancel = n
                if (vid.endsWith(":id/buttonPanel")) buttonPanel = n
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
            // 结构兜底：短语+应用名已双命中确认是本应用弹窗，开始按钮仍未认出时，
            // 可点候选排除取消/复选框/模式下拉（Spinner）后只剩一个即它
            if (start == null && capturePhraseHit && appLabelHit) {
                val rest = clickableCandidates.filter { c ->
                    c !== cancel && c !== checkbox &&
                        c.className?.toString()?.endsWith("Spinner") != true &&
                        (runCatching { c.viewIdResourceName }.getOrNull() ?: "")
                            .let { !it.contains("spinner") && !it.contains("options") }
                }
                if (rest.size == 1) start = rest[0]
            }
            val startVisible = start?.isVisibleToUser == true
            val startBounds = Rect().also { start?.getBoundsInScreen(it) }
            // 可点节点 ACTION_CLICK 不依赖可见性，一并算可用
            val startUsable = start != null && (start.isClickable || startVisible ||
                (startBounds.width() > 0 && startBounds.height() > 0))
            // 开始节点被敏感过滤时（安卓 14+ 实测只有取消节点），按取消按钮与
            // 按钮面板几何推算对侧开始按钮中心，手势点击。只在短语+应用名双命中、
            // 取消按钮与面板同行且取消不占满整行（非竖排堆叠）时才推算，防误点。
            val gesturePoint: Pair<Int, Int>? = if (start == null && capturePhraseHit && appLabelHit) {
                val cancelBounds = Rect().also { cancel?.getBoundsInScreen(it) }
                val panelBounds = if (buttonPanel != null) Rect().also { buttonPanel.getBoundsInScreen(it) }
                    else if (!dialogContentBounds.isEmpty) Rect(dialogContentBounds)
                    else Rect().also { r.node.getBoundsInScreen(it) }
                if (cancel != null && cancelBounds.width() > 0 && cancelBounds.height() > 0 &&
                    panelBounds.width() > 0 && cancelBounds.width() < panelBounds.width() * 0.45 &&
                    cancelBounds.centerY() in panelBounds.top..panelBounds.bottom
                ) {
                    val tapY = cancelBounds.centerY()
                    val tapX = if (cancelBounds.centerX() < panelBounds.centerX()) {
                        // 取消在左（LTR）：开始在右，右边缘留白与左侧对称，
                        // 横坐标取面板右缘减左留白再减半个取消宽，落在开始按钮内
                        panelBounds.right - (cancelBounds.left - panelBounds.left) - cancelBounds.width() / 2
                    } else {
                        // 取消在右（RTL）：镜像到左侧
                        panelBounds.left + (panelBounds.right - cancelBounds.right) + cancelBounds.width() / 2
                    }
                    if (tapX in panelBounds.left..panelBounds.right) tapX to tapY else null
                } else if (cancel != null && cancelBounds.width() > 0 && cancelBounds.height() > 0) {
                    // 竖排按钮（开始在取消上方同宽）：按取消 bounds
                    // 几何推算上一行中心，不因取消占满整行放弃
                    val tapX = cancelBounds.centerX()
                    val tapY = cancelBounds.top - cancelBounds.height() / 2 - 12
                    if (tapY > panelBounds.top) tapX to tapY else null
                } else null
            } else null
            val score = (if (capturePhraseHit) 1 else 0) + (if (appLabelHit) 1 else 0) +
                (if (start != null) 1 else 0)
            if (score > bestScore) {
                bestScore = score
                bestSummary = "窗口包名=$pkg active=${r.active} 采集短语=$capturePhraseHit " +
                    "应用名=$appLabelHit 开始按钮=${start != null} 按钮可见=$startVisible 节点数=$visited " +
                    "节点=[${nodeSummary.joinToString("; ")}]"
            }
            if (!capturePhraseHit || !appLabelHit) continue
            if (!startUsable && gesturePoint == null) continue
            screenConsentMatched = true
            screenConsentMatchedFlag = true
            screenConsentInProgress = true
            val startNode = start?.let { clickableAncestor(it) ?: it }
            val cbNode = checkbox
            val clickStart = {
                if (startNode != null) {
                    clickNodeAsync(startNode) { ok ->
                        if (ok) {
                            // 节点点击返回成功不等于点中：1 秒后复查
                            // 弹窗，还在则按开始节点 bounds 几何中心
                            // 手势补点，再复查消失才记确认
                            mainHandler.postDelayed({
                                if (!screenConsentDialogPresent(appLabel)) {
                                    screenConsentInProgress = false
                                    screenConsentConfirmed = true
                                    screenConsentConfirmedFlag = true
                                    disarmScreenConsentAutoClick()
                                    cancelScreenConsentAttempts()
                                    Diag.log("[权限] 无障碍自动确认屏幕采集：已点击开始，弹窗已关闭")
                                } else if (startBounds.width() > 0 && startBounds.height() > 0) {
                                    Diag.log("[权限] 无障碍自动确认屏幕采集：节点点击后弹窗仍在，" +
                                        "改几何中心手势点击 (${startBounds.centerX()},${startBounds.centerY()}) bounds=$startBounds")
                                    clickPointAsync(startBounds.centerX(), startBounds.centerY()) { g ->
                                        mainHandler.postDelayed({
                                            screenConsentInProgress = false
                                            if (g && !screenConsentDialogPresent(appLabel)) {
                                                screenConsentConfirmed = true
                                                screenConsentConfirmedFlag = true
                                                disarmScreenConsentAutoClick()
                                                cancelScreenConsentAttempts()
                                                Diag.log("[权限] 无障碍自动确认屏幕采集：已手势点击开始，弹窗已关闭")
                                            } else if (!screenConsentFailLogged) {
                                                screenConsentFailLogged = true
                                                Diag.log("[权限] 无障碍自动确认屏幕采集：手势点击后弹窗仍在，继续重试/需手动确认")
                                            }
                                        }, 1000)
                                    }
                                } else {
                                    screenConsentInProgress = false
                                    if (!screenConsentFailLogged) {
                                        screenConsentFailLogged = true
                                        Diag.log("[权限] 无障碍自动确认屏幕采集：点击开始后弹窗仍在且 bounds 无效，继续重试/需手动确认")
                                    }
                                }
                            }, 1000)
                        } else {
                            screenConsentInProgress = false
                            if (!screenConsentFailLogged) {
                            // 不解除武装：剩余尝试继续重试；只记一次失败防刷屏
                                screenConsentFailLogged = true
                                Diag.log("[权限] 无障碍自动确认屏幕采集：点击开始失败，继续重试/需手动确认")
                            }
                        }
                    }
                } else {
                    val (tapX, tapY) = gesturePoint!!
                    if (!screenConsentGestureLogged) {
                        screenConsentGestureLogged = true
                        Diag.log("[权限] 无障碍自动确认屏幕采集：开始按钮节点被系统过滤（敏感视图），" +
                            "按取消按钮位置手势点击开始 ($tapX,$tapY)")
                    }
                    clickPointAsync(tapX, tapY) { ok ->
                        screenConsentInProgress = false
                        if (!ok) {
                            if (!screenConsentFailLogged) {
                                screenConsentFailLogged = true
                                Diag.log("[权限] 无障碍自动确认屏幕采集：手势点击开始失败，继续重试/需手动确认")
                            }
                        } else {
                            // 手势完成只说明注入成功，不说明点中：1 秒后复查弹窗是否消失，
                            // 还在则剩余尝试继续手势重试，消失才解除武装记成功
                            screenConsentGesturePendingVerify = true
                            val armedUntil = screenConsentArmedUntil
                            mainHandler.postDelayed({
                                screenConsentGesturePendingVerify = false
                                // 武装截止变了说明已进入下一轮，本轮复查作废防误确认
                                if (screenConsentArmedUntil != armedUntil ||
                                    !screenConsentArmed() || screenConsentConfirmed) return@postDelayed
                                if (!screenConsentDialogPresent(appLabel)) {
                                    screenConsentConfirmed = true
                                    screenConsentConfirmedFlag = true
                                    disarmScreenConsentAutoClick()
                                    cancelScreenConsentAttempts()
                                    Diag.log("[权限] 无障碍自动确认屏幕采集：已手势点击开始，弹窗已关闭")
                                }
                            }, 1000)
                        }
                    }
                }
            }
            val entireNode = entireScreen?.let { clickableAncestor(it) ?: it }
            if (entireNode != null && !startUsable && !entireNode.isChecked && !entireNode.isSelected) {
                val eb = Rect(); entireNode.getBoundsInScreen(eb)
                Diag.log("[权限] 无障碍自动确认屏幕采集：先选整个屏幕 bounds=$eb center=(${eb.centerX()},${eb.centerY()})")
                clickNodeAsync(entireNode) { clickStart() }
            } else if (cbNode == null || screenConsentCheckboxDone) {
                clickStart()
            } else {
                val cb = clickableAncestor(cbNode)
                val checkable = cb?.let { findCheckable(it) } ?: findCheckable(cbNode)
                when {
                    cb == null -> clickStart()
                    checkable?.isChecked == true -> {
                        screenConsentCheckboxDone = true
                        clickStart()
                    }
                    else -> clickNodeAsync(cb) { ok ->
                        // 手势完成回调后才点开始，避免两手势互相取消/落到弹窗外
                        if (ok) screenConsentCheckboxDone = true
                        else Diag.log("[权限] 无障碍自动确认屏幕采集：勾选不再显示失败，继续点开始")
                        clickStart()
                    }
                }
            }
            return
        }
        // 未命中：留摘要供到期日志；已扫到疑似弹窗（命中两项以上）却被拒时立即记一条，
        // 否则用户手动点掉后武装解除、到期日志被取消，事后无从区分未命中原因
        if (bestSummary.isNotEmpty()) screenConsentMissSummary = bestSummary
        if (bestScore >= 2 && !screenConsentMissLogged) {
            screenConsentMissLogged = true
            Diag.log("[权限] 无障碍自动确认屏幕采集暂未命中：$bestSummary，继续重试")
        }
    }

    /** 本应用采集弹窗是否还在：系统包窗口同时含采集短语与本应用名（手势点后复查用） */
    private fun screenConsentDialogPresent(appLabel: String): Boolean {
        if (appLabel.isEmpty()) return false
        val systemPkgs = setOf(
            "com.android.systemui", "android",
            "com.android.permissioncontroller", "com.google.android.permissioncontroller",
        )
        for (r in screenConsentRoots()) {
            if ((r.node.packageName?.toString() ?: continue) !in systemPkgs) continue
            var phrase = false
            var label = false
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 2000) {
                visited++
                val n = queue.removeFirst()
                val text = listOfNotNull(n.text, n.contentDescription)
                    .joinToString(" ") { it.toString() }
                if (listOf("将开始截取", "截取您的屏幕", "录制或投放", "投放内容",
                        "開始截取", "擷取您的螢幕", "錄製或投放", "投放內容")
                        .any { text.contains(it) } ||
                    listOf("will start capturing", "recording or casting", "record or cast")
                        .any { text.contains(it, ignoreCase = true) }
                ) phrase = true
                if (text.contains(appLabel, ignoreCase = true) ||
                    text.replace(" ", "").contains(appLabel.replace(" ", ""), ignoreCase = true)
                ) label = true
                if (phrase && label) return true
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
        }
        return false
    }

    // ---------- 卸载确认弹窗无障碍自动确认（批量卸载静默链一环） ----------
    // 只在自身发起卸载、拉起确认界面后的武装窗口内扫描：安装器包 +
    // 目标应用名 + 卸载短语三重命中才点卸载按钮，防误确认其他应用。
    private val uninstallRunnables = ArrayList<Runnable>()
    private var uninstallInProgress = false

    private fun scheduleUninstallAttempts() {
        if (uninstallRunnables.isNotEmpty()) return
        for (delayMs in longArrayOf(300, 800, 1500, 3000, 5000, 8000, 12000)) {
            lateinit var r: Runnable
            r = Runnable {
                uninstallRunnables.remove(r)
                if (!uninstallArmed()) return@Runnable
                runCatching { tryAutoConfirmUninstall() }
                    .onFailure { Diag.log("[应用] 无障碍自动确认卸载异常：${it.javaClass.simpleName}") }
            }
            uninstallRunnables.add(r)
            mainHandler.postDelayed(r, delayMs)
        }
    }

    private fun cancelUninstallAttempts() {
        uninstallRunnables.forEach { mainHandler.removeCallbacks(it) }
        uninstallRunnables.clear()
        uninstallInProgress = false
    }

    private fun tryAutoConfirmUninstall() {
        if (uninstallInProgress || uninstallClicked) return
        val targetPkg = uninstallPkg
        val targetLabel = uninstallLabel
        if (targetPkg.isEmpty()) return
        val phrases = listOf("卸载", "卸載", "删除此应用", "刪除此應用", "要卸载", "uninstall", "delete this app")
        val buttons = listOf("卸载", "卸載", "删除", "刪除", "确定", "確定")
        for (r in screenConsentRoots().sortedByDescending { it.active }) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (!isInstallerPackage(pkg)) continue
            var phraseHit = false
            var labelHit = false
            var confirm: AccessibilityNodeInfo? = null
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 2000) {
                visited++
                val n = queue.removeFirst()
                val texts = listOfNotNull(
                    n.text, n.contentDescription,
                    if (Build.VERSION.SDK_INT >= 26) n.hintText else null,
                ).map { it.toString().trim() }.filter { it.isNotEmpty() }
                for (text in texts) {
                    if (phrases.any { text.contains(it, ignoreCase = true) }) phraseHit = true
                    if ((targetLabel.isNotEmpty() && text.contains(targetLabel, ignoreCase = true)) ||
                        text.contains(targetPkg)) labelHit = true
                    val compact = compactText(text)
                    val buttonLike = n.isClickable ||
                        n.className?.toString()?.endsWith("Button") == true
                    if (buttonLike && confirm == null &&
                        (compact in buttons || compact.equals("Uninstall", true) ||
                            compact.equals("Delete", true) || compact.equals("OK", true))) {
                        confirm = n
                    }
                }
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
            if (!phraseHit || !labelHit || confirm == null) continue
            uninstallInProgress = true
            clickNodeAsync(clickableAncestor(confirm) ?: confirm) { ok ->
                uninstallInProgress = false
                if (ok) {
                    uninstallClicked = true
                    Diag.log("[应用] 无障碍自动确认卸载：已点击卸载 ${targetLabel.ifEmpty { targetPkg }}")
                } else {
                    Diag.log("[应用] 无障碍自动确认卸载：点击失败，继续重试/需手动确认 ${targetLabel.ifEmpty { targetPkg }}")
                    scheduleUninstallAttempts()
                }
            }
            return
        }
    }

    // ---------- 安装确认弹窗无障碍自动确认（静默不可用时兜底） ----------
    // 只在自身发起安装、拉起确认界面后的武装窗口内扫描：安装器包 +
    // 目标应用名 + 安装/更新短语三重命中才点确认按钮，防误确认其他应用
    // 的安装。确认按钮被敏感视图过滤时（AOSP setFilterTouchesWhenObscured，
    // 与采集弹窗同理）按取消按钮几何位置手势点击对侧。只点一次确认，
    // 后续多步弹窗（风险提示等）停住手动点，不常驻扫描。

    private val installRunnables = ArrayList<Runnable>()
    private val installExpiryRunnables = HashMap<Int, Runnable>()
    private var installAttemptsPending = 0

    private fun scheduleInstallAttempts() {
        // 每目标独立到期日志/解除，不因后续目标武装覆盖前一个
        for (t in installTargetsSnapshot()) {
            if (installExpiryRunnables.containsKey(t.gen)) continue
            lateinit var expiry: Runnable
            expiry = Runnable {
                installExpiryRunnables.remove(t.gen)
                if (!installTargetAlive(t.gen)) return@Runnable
                if (t.inProgress) { // 点击复查中，稍后再判到期
                    installExpiryRunnables[t.gen] = expiry
                    mainHandler.postDelayed(expiry, 5_000)
                    return@Runnable
                }
                if (t.confirmed) {
                    // 已确认、安装进行中：大包安装可超 60 秒，arm 不提前
                    // 解除，续窗等成功页点完成（确认后至多等 10 分钟）；
                    // 提前解除正是完成页停留没人点的原因
                    val nowMs = android.os.SystemClock.elapsedRealtime()
                    if (t.confirmedAt == 0L) t.confirmedAt = nowMs
                    if (nowMs - t.confirmedAt < 600_000) {
                        t.armedUntil = nowMs + 60_000
                        scheduleInstallAttempts()
                        runCatching { tryAutoConfirmInstallAll() }
                        return@Runnable
                    }
                    Diag.log("[推送] 无障碍自动确认安装：已确认但 10 分钟未见完成页/未点中完成，解除武装 ${t.label.ifEmpty { t.pkg }}")
                } else {
                    Diag.log("[推送] 无障碍自动确认安装：60 秒内" +
                        (if (t.matched) "已识别弹窗但未确认点中" else "未识别到目标应用安装弹窗") +
                        "，需手动确认 ${t.label.ifEmpty { t.pkg }}" +
                        if (t.missSummary.isNotEmpty()) "（最近扫描：${t.missSummary}）" else "")
                }
                disarmInstallAutoClick(t.pkg, t.gen)
            }
            installExpiryRunnables[t.gen] = expiry
            val delay = (t.armedUntil - android.os.SystemClock.elapsedRealtime() + 500).coerceAtLeast(500)
            mainHandler.postDelayed(expiry, delay)
        }
        if (installAttemptsPending > 0) return
        for (delayMs in longArrayOf(300, 800, 1500, 3000, 5000, 8000, 12000, 20000, 30000, 45000)) {
            lateinit var r: Runnable
            installAttemptsPending++
            r = Runnable {
                installRunnables.remove(r)
                installAttemptsPending--
                if (!installArmed()) return@Runnable
                runCatching { tryAutoConfirmInstallAll() }
                    .onFailure { Diag.log("[推送] 无障碍自动确认安装异常：${it.javaClass.simpleName}") }
            }
            installRunnables.add(r)
            mainHandler.postDelayed(r, delayMs)
        }
    }

    /** 逐个目标扫描：任一目标点中即停本轮，其余目标下轮/窗口事件继续。 */
    private fun tryAutoConfirmInstallAll() {
        for (t in installTargetsSnapshot()) {
            if (t.armedUntil <= android.os.SystemClock.elapsedRealtime()) continue
            if (tryAutoConfirmInstall(t)) return
        }
    }

    private fun cancelInstallAttempts() {
        installRunnables.forEach { mainHandler.removeCallbacks(it) }
        installRunnables.clear()
        installAttemptsPending = 0
        installExpiryRunnables.values.forEach { mainHandler.removeCallbacks(it) }
        installExpiryRunnables.clear()
        for (t in installTargetsSnapshot()) t.inProgress = false
    }

    private fun isInstallerPackage(pkg: String): Boolean = pkg in setOf(
        // 只认已知安装器包名：endsWith 会被任意应用自命名伪造弹窗绕过
        "com.android.packageinstaller", "com.google.android.packageinstaller",
        "com.miui.packageinstaller", "com.samsung.android.packageinstaller",
        "com.coloros.packageinstaller", "com.oneplus.packageinstaller",
        "com.oppo.packageinstaller", "com.vivo.packageinstaller",
        "com.huawei.packageinstaller", "com.hihonor.packageinstaller",
    )

    /** 运行时权限弹窗包：安卓10+ permissioncontroller；安卓9及
     *  以下 GrantPermissionsActivity 在 packageinstaller 包里，
     *  只认 permissioncontroller 会把安卓9弹窗整窗过滤掉，
     *  日志只剩自家窗/无系统窗节点，允许按钮永远点不到。 */
    private fun isPermissionDialogPackage(pkg: String): Boolean =
        pkg.contains("permissioncontroller") || isInstallerPackage(pkg)

    /**
     * 安装确认弹窗文案按安卓版本分档（AOSP PackageInstaller 资源演进）：
     * - Android 6–9（SDK 23–28）：长句版，带权限说明
     *   「是否要安装此应用？它将有权访问：…／是否要安装此现有应用的更新？
     *   现有数据不会丢失…」，更新按钮多为「安装」（部分 ROM 为「更新」）。
     * - Android 10–13（SDK 29–33）：简短版「要安装/更新此应用吗？」，
     *   按钮「安装/更新」。
     * - Android 14+（SDK 34+）：简短版之外新增更新所有权提醒
     *   「此应用通常从 X 接收更新／从其他来源更新后，今后可能从任何来源
     *   收到更新」，按钮「仍要更新 / Update anyway」。
     * 各档另带 ROM 常见变体（继续安装/仍要安装等风险提示按钮），
     * 但仍须安装器包 + 目标应用名 + 本档短语三重命中才点击。
     */
    private data class InstallDialogProfile(
        val name: String,
        val phrases: List<String>,
        val phrasesEn: List<String>,
        val confirmTexts: List<String>,
        val confirmTextsEn: List<String>,
    )

    private fun installDialogProfile(): InstallDialogProfile {
        val romConfirm = listOf(
            "继续安装", "繼續安裝", "仍要安装", "仍要安裝", "仍然安装", "仍然安裝",
            "确定", "確定",
        )
        val romConfirmEn = listOf("Continue", "Installanyway", "OK")
        return when {
            Build.VERSION.SDK_INT <= 28 -> InstallDialogProfile(
                name = "安卓9及以下长句版",
                phrases = listOf(
                    "是否要安装此应用", "是否要安装此现有应用的更新",
                    "是否要安装此内置应用的更新", "现有数据不会丢失",
                    // 车机 Android 8.1 改版文案：「是否要为这一现有应用安装更新？
                    // 您现有的数据不会丢失，且安装过程无需任何特殊权限。」
                    "是否要为这一现有应用安装更新", "这一现有应用",
                    "现有的数据不会丢失", "无需任何特殊权限",
                    "它将有权访问", "无需任何特殊访问权限",
                    "是否要安裝此應用", "是否要安裝此現有應用程式的更新",
                    "現有資料不會遺失", "它將有權存取", "無需任何特殊存取權限",
                    // 部分 ROM 在低版本已换简短文案，一并认
                    "要安装此应用吗", "要更新此应用吗", "要安裝此應用嗎", "要更新此應用嗎",
                ),
                phrasesEn = listOf(
                    "do you want to install this application",
                    "do you want to install an update to this existing application",
                    "do you want to install an update to this built-in application",
                    "your existing data will not be lost",
                    "it does not require any special access",
                    "do you want to install this app", "do you want to update this app",
                ),
                confirmTexts = listOf("安装", "安裝", "更新") + romConfirm,
                confirmTextsEn = listOf("Install", "Update") + romConfirmEn,
            )
            Build.VERSION.SDK_INT <= 33 -> InstallDialogProfile(
                name = "安卓10-13简短版",
                phrases = listOf(
                    "要更新此应用吗", "要安装此应用吗", "更新此应用", "安装此应用",
                    "是否安装", "是否更新", "要更新此應用嗎", "要安裝此應用嗎",
                ),
                phrasesEn = listOf(
                    "do you want to install this app", "do you want to update this app",
                    "install this app", "update this app",
                ),
                confirmTexts = listOf("更新", "安装", "安裝", "仍要更新") + romConfirm,
                confirmTextsEn = listOf("Install", "Update", "Updateanyway") + romConfirmEn,
            )
            else -> InstallDialogProfile(
                name = "安卓14+简短版+所有权提醒",
                phrases = listOf(
                    "要更新此应用吗", "要安装此应用吗", "更新此应用", "安装此应用",
                    "是否安装", "是否更新", "要更新此應用嗎", "要安裝此應用嗎",
                    // 更新所有权提醒（Android 14+）
                    "通常从", "接收更新", "从其他来源更新", "任何来源收到更新",
                    "通常從", "從其他來源更新", "任何來源收到更新",
                ),
                phrasesEn = listOf(
                    "do you want to install this app", "do you want to update this app",
                    "install this app", "update this app",
                    // update ownership reminder (Android 14+)
                    "normally receives updates from", "update this app from",
                    "receive future updates from any source",
                    "by updating from a different source",
                ),
                confirmTexts = listOf("更新", "安装", "安裝", "仍要更新") + romConfirm,
                confirmTextsEn = listOf("Install", "Update", "Updateanyway") + romConfirmEn,
            )
        }
    }

    /** 在安装器窗口里找目标应用确认弹窗：应用名+短语命中才点确认（更新/安装）。 */
    /** 返回 true 表示本目标已发起点击（本轮扫描停）。 */
    private fun tryAutoConfirmInstall(t: InstallArm): Boolean {
        if (t.inProgress) return false
        val gen = t.gen
        val targetPkg = t.pkg
        val targetLabel = t.label
        if (targetPkg.isEmpty() && targetLabel.isEmpty()) return false
        val profile = installDialogProfile()
        var bestScore = -1
        var bestSummary = ""
        val seenWindows = HashSet<String>()
        for (r in screenConsentRoots().sortedByDescending { it.active }) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (!seenWindows.add("$pkg/${r.node.windowId}")) continue
            if (!isInstallerPackage(pkg)) continue
            var phraseHit = false
            var labelHit = false
            var confirm: AccessibilityNodeInfo? = null
            var cancel: AccessibilityNodeInfo? = null
            var successHit = false
            var deleteApkHit = false
            var deleteBtn: AccessibilityNodeInfo? = null
            var doneBtn: AccessibilityNodeInfo? = null
            var openBtn: AccessibilityNodeInfo? = null
            val clickables = ArrayList<AccessibilityNodeInfo>()
            var buttonPanel: AccessibilityNodeInfo? = null
            var entireScreen: AccessibilityNodeInfo? = null
            // 弹窗内容 bounds 并集（标题/正文/取消等有文案节点）：
            // buttonPanel 被敏感过滤时不能拿整窗根节点当面板推算，
            // 根节点是全屏，推算点会落到屏幕边缘错过「立即开始」
            val dialogContentBounds = Rect()
            val rootBounds = Rect().also { r.node.getBoundsInScreen(it) }
            val nodeSummary = ArrayList<String>()
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 2000) {
                visited++
                val n = queue.removeFirst()
                val texts = listOfNotNull(
                    n.text, n.contentDescription,
                    if (Build.VERSION.SDK_INT >= 26) n.hintText else null,
                    if (Build.VERSION.SDK_INT >= 30) n.stateDescription else null,
                ).map { it.toString().replace(Regex("\\s+"), " ").trim() }
                    .filter { it.isNotEmpty() }
                if (nodeSummary.size < 14) {
                    val cls = n.className?.toString()?.substringAfterLast('.') ?: "?"
                    val vid = runCatching { n.viewIdResourceName }.getOrNull()
                        ?.substringAfterLast('/') ?: "-"
                    nodeSummary.add("$cls|$vid|${if (n.isClickable) "可点" else "-"}|" +
                        texts.joinToString("/").take(28))
                }
                for (text in texts) {
                    if (profile.phrases.any { text.contains(it) } ||
                        profile.phrasesEn.any { text.contains(it, ignoreCase = true) }
                    ) phraseHit = true
                    if ((targetLabel.isNotEmpty() &&
                            (text.contains(targetLabel, ignoreCase = true) ||
                                text.replace(" ", "").contains(
                                    targetLabel.replace(" ", ""), ignoreCase = true))) ||
                        (targetPkg.isNotEmpty() && text.contains(targetPkg))
                    ) labelHit = true
                    val compact = compactText(text)
                    if (compact.lowercase().contains("是否删除安装apk") ||
                        compact.contains("是否刪除安裝apk", ignoreCase = true)) deleteApkHit = true
                    if (compact in listOf("删除", "刪除") &&
                        (n.isClickable || n.className?.toString()?.endsWith("Button") == true)) deleteBtn = n
                    if (compact in listOf("取消", "取消安装", "取消安裝") ||
                        compact.equals("Cancel", ignoreCase = true)
                    ) cancel = n
                    if (compact.contains("安装成功") || compact.contains("安裝成功") ||
                        compact.contains("应用安装完成") || compact.contains("應用安裝完成") ||
                        compact.contains("已安装应用") || compact.contains("已安裝應用") ||
                        compact.contains("安装完成") || compact.contains("安裝完成") ||
                        compact.equals("Appinstalled", true) || compact.equals("Installed", true)) successHit = true
                    if ((compact in listOf("完成", "完成安裝", "Done") || compact.equals("Done", true)) && (n.isClickable || n.className?.toString()?.endsWith("Button") == true)) doneBtn = n
                    if ((compact in listOf("打开", "開啟", "开启") || compact.equals("Open", true)) && (n.isClickable || n.className?.toString()?.endsWith("Button") == true)) openBtn = n
                    val confirmExact = compact in profile.confirmTexts ||
                        profile.confirmTextsEn.any { compact.equals(it, ignoreCase = true) }
                    val buttonLike = n.isClickable ||
                        (n.className?.toString()?.endsWith("Button") == true)
                    if (confirmExact && buttonLike && confirm == null) confirm = n
                }
                if (n.isClickable) clickables.add(n)
                if (texts.isNotEmpty() && n !== r.node) {
                    val nb2 = Rect(); n.getBoundsInScreen(nb2)
                    if (nb2.width() > 0 && nb2.height() > 0 &&
                        (nb2.width() < rootBounds.width() * 0.98 ||
                            nb2.height() < rootBounds.height() * 0.98)) {
                        if (dialogContentBounds.isEmpty) dialogContentBounds.set(nb2)
                        else dialogContentBounds.union(nb2)
                    }
                }
                val vid = runCatching { n.viewIdResourceName }.getOrNull() ?: ""
                // AOSP 确认问句 viewId 各版本一致，文案语言未知时作结构兜底
                if (vid.endsWith(":id/install_confirm_question") ||
                    vid.endsWith(":id/install_confirm_question_update")
                ) phraseHit = true
                // AlertDialog 正按钮 button1、负按钮 button2（部分 ROM 取消挂 button3）；
                // 文案已认出的取消不被 viewId 覆盖成确认
                if (vid.endsWith(":id/button1") && confirm == null && n !== cancel) {
                    val t = compactText(n.text?.toString() ?: "")
                    // 结构兜底只认空文案（敏感过滤）或本档确认文案，任意正按钮不点
                    if (t.isEmpty() || t in profile.confirmTexts ||
                        profile.confirmTextsEn.any { t.equals(it, ignoreCase = true) }) confirm = n
                }
                if ((vid.endsWith(":id/button2") || vid.endsWith(":id/button3")) && cancel == null) {
                    val t = compactText(n.text?.toString() ?: "")
                    if (t in listOf("取消") || t.equals("Cancel", ignoreCase = true)) cancel = n
                }
                if (vid.endsWith(":id/buttonPanel")) buttonPanel = n
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
            val confirmBounds = Rect().also { confirm?.getBoundsInScreen(it) }
            val confirmUsable = confirm != null && (confirm.isClickable ||
                confirm.isVisibleToUser ||
                (confirmBounds.width() > 0 && confirmBounds.height() > 0))
            // 确认节点被敏感过滤时按取消按钮几何推算对侧（与采集弹窗同法）
            val gesturePoint: Pair<Int, Int>? =
                if (!confirmUsable && phraseHit && labelHit) {
                    val cancelBounds = Rect().also { cancel?.getBoundsInScreen(it) }
                    val panelBounds = if (buttonPanel != null) Rect().also { buttonPanel.getBoundsInScreen(it) }
                    else if (!dialogContentBounds.isEmpty) Rect(dialogContentBounds)
                    else Rect().also { r.node.getBoundsInScreen(it) }
                    if (cancel != null && cancelBounds.width() > 0 && cancelBounds.height() > 0 &&
                        panelBounds.width() > 0 && cancelBounds.width() < panelBounds.width() * 0.45 &&
                        cancelBounds.centerY() in panelBounds.top..panelBounds.bottom
                    ) {
                        val tapY = cancelBounds.centerY()
                        val tapX = if (cancelBounds.centerX() < panelBounds.centerX()) {
                            panelBounds.right - (cancelBounds.left - panelBounds.left) -
                                cancelBounds.width() / 2
                        } else {
                            panelBounds.left + (panelBounds.right - cancelBounds.right) +
                                cancelBounds.width() / 2
                        }
                        if (tapX in panelBounds.left..panelBounds.right) tapX to tapY else null
                    } else null
                } else null
            val score = (if (phraseHit) 1 else 0) + (if (labelHit) 1 else 0) +
                (if (confirm != null) 1 else 0)
            if (score > bestScore) {
                bestScore = score
                bestSummary = "窗口包名=$pkg active=${r.active} 版本档=${profile.name}(SDK${Build.VERSION.SDK_INT}) 短语=$phraseHit 应用名=$labelHit " +
                    "确认按钮=${confirm != null} 节点数=$visited 节点=[${nodeSummary.joinToString("; ")}]"
            }
            val rtl = resources.configuration.layoutDirection == View.LAYOUT_DIRECTION_RTL
            // 完成按钮文案无法识别/节点不可用：几何兜底。车机完成页「应用安装完成」
            // 完成在打开同行左侧（RTL 镜像右侧）；其它版式完成在打开下方。
            // 先找同行/下方可点节点，节点也没有就按打开按钮同行相邻位置手势点击，不点打开
            var doneGesturePoint: Pair<Int, Int>? = null
            val doneBounds0 = Rect().also { doneBtn?.getBoundsInScreen(it) }
            if (doneBtn != null && !doneBtn.isClickable && !doneBtn.isVisibleToUser &&
                (doneBounds0.width() <= 0 || doneBounds0.height() <= 0)) doneBtn = null
            if (doneBtn == null && successHit && labelHit && openBtn != null) {
                val ob = Rect().also { openBtn.getBoundsInScreen(it) }
                if (ob.width() > 0 && ob.height() > 0) {
                    val cands = clickables.filter { it !== openBtn }.map { n ->
                        n to Rect().also { n.getBoundsInScreen(it) }
                    }.filter { (_, b) -> b.width() > 0 && b.height() > 0 }
                    doneBtn = cands.filter { (_, b) ->
                        b.centerY() in ob.top..ob.bottom &&
                            (if (rtl) b.left >= ob.right - 4 else b.right <= ob.left + 4)
                    }.minByOrNull { (_, b) -> kotlin.math.abs(b.centerX() - ob.centerX()) }?.first
                        ?: cands.filter { (_, b) -> b.top >= ob.bottom - 4 }
                            .maxByOrNull { (_, b) -> b.top }?.first
                    if (doneBtn == null) {
                        val rootBounds = Rect().also { r.node.getBoundsInScreen(it) }
                        val tapX = if (rtl) ob.centerX() + ob.width() else ob.centerX() - ob.width()
                        if (tapX in rootBounds.left..rootBounds.right) {
                            doneGesturePoint = tapX to ob.centerY()
                        }
                    }
                }
            }
            // 删除安装包弹窗点「删除」；删除按钮文字节点缺失/不可用时几何兜底：
            // 删除与取消同行相邻，LTR 在取消右侧、RTL 镜像左侧，按取消按钮
            // 宽度推算相邻按钮中心手势点击
            val deleteBounds = Rect().also { deleteBtn?.getBoundsInScreen(it) }
            val deleteUsable = deleteBtn != null && (deleteBtn.isClickable ||
                deleteBtn.isVisibleToUser ||
                (deleteBounds.width() > 0 && deleteBounds.height() > 0))
            val deleteGesturePoint: Pair<Int, Int>? =
                if (!deleteUsable && deleteApkHit && cancel != null) {
                    val cb = Rect().also { cancel.getBoundsInScreen(it) }
                    val rootBounds = Rect().also { r.node.getBoundsInScreen(it) }
                    if (cb.width() > 0 && cb.height() > 0) {
                        val tapX = if (rtl) cb.centerX() - cb.width() else cb.centerX() + cb.width()
                        if (tapX in rootBounds.left..rootBounds.right &&
                            tapX !in cb.left..cb.right) tapX to cb.centerY() else null
                    } else null
                } else null
            if (deleteApkHit && cancel != null && (deleteUsable || deleteGesturePoint != null) &&
                (t.confirmed || (successHit && labelHit))) {
                t.inProgress = true
                val onDeleteClicked: (Boolean) -> Unit = deleteClicked@{ ok ->
                    t.inProgress = false
                    if (!installTargetAlive(gen)) return@deleteClicked
                    if (ok) {
                        // 已点删除；续武装窗继续等完成页点完成
                        t.confirmed = true
                        if (t.confirmedAt == 0L) t.confirmedAt = android.os.SystemClock.elapsedRealtime()
                        t.armedUntil = android.os.SystemClock.elapsedRealtime() + 60_000
                        installExpiryRunnables.remove(gen)?.let { mainHandler.removeCallbacks(it) }
                        Diag.log("[推送] 无障碍自动确认安装：删除安装包弹窗已点删除，继续等完成页 ${targetLabel.ifEmpty { targetPkg }}")
                    } else if (!t.failLogged) {
                        t.failLogged = true
                        Diag.log("[推送] 无障碍自动确认安装：删除安装包弹窗点删除失败，继续重试/需手动")
                    }
                    scheduleInstallAttempts()
                }
                if (deleteUsable) {
                    clickNodeAsync(clickableAncestor(deleteBtn!!) ?: deleteBtn, onDeleteClicked)
                } else {
                    val (tapX, tapY) = deleteGesturePoint!!
                    Diag.log("[推送] 无障碍自动确认安装：删除按钮文字无法识别，" +
                        "按取消按钮同行相邻位置手势点击删除 ($tapX,$tapY)")
                    clickPointAsync(tapX, tapY, onDeleteClicked)
                }
                return true
            }
            if (successHit && labelHit && (doneBtn != null || doneGesturePoint != null)) {
                t.inProgress = true
                val onDoneClicked: (Boolean) -> Unit = doneClicked@{ ok ->
                    if (!ok) {
                        t.inProgress = false
                        Diag.log("[推送] 无障碍自动确认安装：点击完成失败，继续重试 ${targetLabel.ifEmpty { targetPkg }}")
                        scheduleInstallAttempts()
                        return@doneClicked
                    }
                    // 点击返回 true 不等于点中：1 秒后复查成功页消失才算完成，
                    // 还停留则继续重试点完成
                    mainHandler.postDelayed({
                        t.inProgress = false
                        if (!installDialogPresent(targetPkg, targetLabel)) {
                            Diag.log("[推送] 无障碍自动确认安装：已点击完成 ${targetLabel.ifEmpty { targetPkg }}")
                            disarmInstallAutoClick(targetPkg, gen)
                        } else {
                            Diag.log("[推送] 无障碍自动确认安装：点击完成后仍停留成功页，继续重试")
                            scheduleInstallAttempts()
                        }
                    }, 1000)
                }
                if (doneBtn != null) {
                    clickNodeAsync(clickableAncestor(doneBtn) ?: doneBtn, onDoneClicked)
                } else {
                    val (tapX, tapY) = doneGesturePoint!!
                    Diag.log("[推送] 无障碍自动确认安装：完成按钮文字无法识别，" +
                        "按打开按钮同行相邻位置手势点击完成 ($tapX,$tapY)")
                    clickPointAsync(tapX, tapY, onDoneClicked)
                }
                return true
            }
            if (t.confirmed) continue
            if (!phraseHit || !labelHit) continue
            if (!confirmUsable && gesturePoint == null) continue
            t.matched = true
            t.inProgress = true
            val confirmNode = if (confirmUsable) confirm?.let { clickableAncestor(it) ?: it } else null
            val done: (Boolean) -> Unit = { ok ->
                if (!installTargetAlive(gen)) {
                    // 旧一轮回调不解除新一轮武装
                } else if (ok) {
                    // 点击返回 true 不等于点中：1 秒后复查弹窗消失才算成功，
                    // 还在则继续重试（几何点空/点中中间步不再误报成功）
                    mainHandler.postDelayed({
                        if (!installTargetAlive(gen)) return@postDelayed
                        t.inProgress = false
                        if (!installDialogPresent(targetPkg, targetLabel)) {
                            t.confirmed = true
                            t.confirmedAt = android.os.SystemClock.elapsedRealtime()
                            // 确认后保留武装等安装成功页点完成（低版本/OEM 弹完成页）
                            t.armedUntil = android.os.SystemClock.elapsedRealtime() + 60_000
                            // 到期计时按新武装窗重排（只本目标）
                            installExpiryRunnables.remove(gen)?.let { mainHandler.removeCallbacks(it) }
                            scheduleInstallAttempts()
                            Pushes.onAccessibilityInstallConfirmed(targetPkg)
                            Diag.log("[推送] 无障碍自动确认安装：已点击确认 ${targetLabel.ifEmpty { targetPkg }}")
                        } else {
                            if (!t.failLogged) {
                                t.failLogged = true
                                Diag.log("[推送] 无障碍自动确认安装：点击后弹窗仍在，继续重试/需手动确认")
                            }
                            scheduleInstallAttempts()
                        }
                    }, 1000)
                } else {
                    t.inProgress = false
                    if (!t.failLogged) {
                        t.failLogged = true
                        Diag.log("[推送] 无障碍自动确认安装：点击确认失败，继续重试/需手动确认")
                    }
                }
            }
            if (confirmNode != null) {
                clickNodeAsync(confirmNode, done)
            } else {
                val (tapX, tapY) = gesturePoint!!
                Diag.log("[推送] 无障碍自动确认安装：确认按钮节点被系统过滤（敏感视图），" +
                    "按取消按钮位置手势点击 ($tapX,$tapY)")
                clickPointAsync(tapX, tapY, done)
            }
            return true
        }
        if (bestSummary.isNotEmpty()) t.missSummary = bestSummary
        return false
    }

    /** 目标安装弹窗是否还在（点击后复查）：活动安装器窗口含短语+应用名。 */
    private fun installDialogPresent(targetPkg: String, targetLabel: String): Boolean {
        val profile = installDialogProfile()
        for (r in screenConsentRoots()) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (!isInstallerPackage(pkg)) continue
            var phrase = false
            var label = false
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 2000) {
                visited++
                val n = queue.removeFirst()
                val text = listOfNotNull(n.text, n.contentDescription)
                    .joinToString(" ") { it.toString() }
                if (profile.phrases.any { text.contains(it) } ||
                    profile.phrasesEn.any { text.contains(it, ignoreCase = true) } ||
                    text.contains("安装成功") || text.contains("安裝成功") ||
                    text.contains("应用安装完成") || text.contains("應用安裝完成") ||
                    text.contains("已安装应用") || text.contains("已安裝應用") ||
                    text.contains("安装完成") || text.contains("安裝完成") ||
                    text.contains("App installed", true)) phrase = true
                if ((targetLabel.isNotEmpty() && text.contains(targetLabel, ignoreCase = true)) ||
                    (targetPkg.isNotEmpty() && text.contains(targetPkg))) label = true
                if (phrase && label) return true
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
        }
        return false
    }


    // ---------- 一键授权自动点击（授权链无障碍阶段武装窗内） ----------
    // 只在 Perms.grantAllAsync 无障碍阶段武装：系统权限弹窗点允许类按钮，
    // 设置页点未开启的开关。非本应用窗口才点，拒绝类文案永不点。

    private val grantRunnables = ArrayList<Runnable>()
    private var grantAttemptsPending = 0
    private var grantImmediatePending = false
    private var grantInProgress = false
    private var grantSwitchMissLoggedAt = 0L
    private var grantMissLoggedAt = 0L
    private var grantMissSig = ""
    private var grantScrolls = 0

    private fun scheduleGrantAttempts(immediate: Boolean = false) {
        if (grantInProgress) return
        if (immediate && !grantImmediatePending) {
            // 电池等系统弹窗可能在已排尝试之间出现：窗口变化立即补扫，
            // 不等下一档延迟（旧逻辑 pending>0 直接返回，弹窗出现无人点）
            grantImmediatePending = true
            mainHandler.postDelayed({
                grantImmediatePending = false
                if (!grantArmed() || grantInProgress) return@postDelayed
                runCatching { tryGrantClick() }
                    .onFailure { Diag.log("[权限] 无障碍一键授权点击异常：${it.javaClass.simpleName}") }
            }, 200)
        }
        if (grantAttemptsPending > 0) return
        for (delayMs in longArrayOf(200, 500, 1000, 1800, 3000, 5000, 8000, 12000, 17000, 23000, 28000)) {
            lateinit var r: Runnable
            grantAttemptsPending++
            r = Runnable {
                grantRunnables.remove(r)
                grantAttemptsPending--
                if (!grantArmed()) return@Runnable
                runCatching { tryGrantClick() }
                    .onFailure { Diag.log("[权限] 无障碍一键授权点击异常：${it.javaClass.simpleName}") }
            }
            grantRunnables.add(r)
            mainHandler.postDelayed(r, delayMs)
        }
    }

    private fun cancelGrantAttempts() {
        grantRunnables.forEach { mainHandler.removeCallbacks(it) }
        grantRunnables.clear()
        grantAttemptsPending = 0
        grantImmediatePending = false
        grantInProgress = false
    }

    private var grantExplainStage = HashMap<String, Int>()
    private var grantLastClick = HashMap<String, Long>()
    private var grantRestrictedPending = false

    /** 电池优化系统弹窗是否仍在：标题含始终后台运行/忽略电池
     *  优化且允许/拒绝按钮成对出现。一键授权链据此等待点允许，
     *  不在弹窗残留时切到 USB 调试等后续项。 */
    private fun batteryDialogPresentInternal(): Boolean {
        for (r in candidateRoots()
            .distinctBy { "${it.node.packageName}/${it.node.windowId}" }) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (pkg == packageName) continue
            val texts = ArrayList<String>()
            val q = ArrayDeque<AccessibilityNodeInfo>(); q.add(r.node)
            var seen = 0
            while (q.isNotEmpty() && seen < 3000) {
                seen++
                val n = q.removeFirst()
                if (n.isVisibleToUser) {
                    n.text?.toString()?.trim()?.takeIf { it.isNotEmpty() }?.let { texts.add(it) }
                    n.contentDescription?.toString()?.trim()
                        ?.takeIf { it.isNotEmpty() }?.let { texts.add(it) }
                }
                for (i in 0 until n.childCount) n.getChild(i)?.let { q.add(it) }
            }
            val title = texts.any { t ->
                listOf("始终在后台运行", "始终后台运行", "忽略电池优化",
                    "always run in background", "ignore battery optimization")
                    .any { t.contains(it, true) }
            }
            if (!title) continue
            val hasAllow = texts.any {
                it == "允许" || it == "允許" || it.equals("Allow", true) ||
                    it == "不优化" || it.equals("Don't optimize", true)
            }
            val hasDeny = texts.any {
                it == "拒绝" || it == "拒絕" || it.equals("Deny", true) ||
                    it == "取消" || it.equals("Cancel", true)
            }
            if (hasAllow && hasDeny) return true
        }
        return false
    }

    private fun tryGrantClick() {
        if (grantInProgress) return
        val targetId = grantTargetId
        // ADB 项由 USB 调试状态机独占：通用扫描无目标关键词只会
        // 点允许/向下滚动，把高亮定位好的 USB 调试行滚出屏幕
        if (targetId == "adb") return
        val appLabel = runCatching {
            packageManager.getApplicationLabel(applicationInfo).toString().trim()
        }.getOrDefault("")
        fun texts(n: AccessibilityNodeInfo): List<String> =
            listOfNotNull(n.text, n.contentDescription).map { it.toString().trim() }
                .filter { it.isNotEmpty() }
        fun subtreeTexts(n: AccessibilityNodeInfo, limit: Int = 120): List<String> {
            val out = ArrayList<String>(); val q = ArrayDeque<AccessibilityNodeInfo>(); q.add(n)
            var seen = 0
            while (q.isNotEmpty() && seen < limit) {
                seen++; val cur = q.removeFirst(); out.addAll(texts(cur))
                for (i in 0 until cur.childCount) cur.getChild(i)?.let { q.add(it) }
            }
            return out
        }
        fun rowTexts(n: AccessibilityNodeInfo): List<String> {
            // 只认小行子树：祖先扩到整列表时所有单选/开关都含目标
            // 关键词（如始终允许），首个候选会点错档位
            var cur: AccessibilityNodeInfo? = n; var depth = 0
            while (cur != null && depth < 6) {
                val t = subtreeTexts(cur)
                if (t.size in 2..6) return t
                if (t.size > 6) break
                cur = cur.parent; depth++
            }
            return texts(n)
        }
        fun eqText(t: String, label: String): Boolean =
            compactText(t).equals(compactText(label), ignoreCase = true)
        // source 是文案/开关源节点：节点点击走可点祖先，几何手势与
        // 复核都认源节点 bounds。旧逻辑拿祖先容器复核，容器无文案
        // 时 stillSame 恒 false，点标题/容器也误报生效、不走手势。
        fun click(source: AccessibilityNodeInfo, label: String, pkg: String, kind: String,
                  verifyGranted: (() -> Boolean)? = null,
                  tapPoint: Pair<Int, Int>? = null): Boolean {
            // 拒绝按钮永不点：点错拒绝会变永久拒绝，入口处硬拦
            if (listOf("不允许", "不允許", "拒绝", "拒絕", "取消", "Don't allow", "Don’t allow", "Deny", "Cancel",
                    // 相册有限访问档位永不点：点中只给所选照片，
                    // 一键授权要全部允许（实测误点选择照片和视频）
                    "选择照片", "選擇照片", "有限访问", "有限存取", "仅允许访问所选",
                    "Select photos", "Limited access", "Allow limited")
                    .any { compactText(label).contains(compactText(it), true) }) {
                Diag.log("[权限] 无障碍一键授权拒绝点击「$label」（拒绝/有限访问类文案永不点）")
                return false
            }
            val sig = "$targetId|$pkg|$kind|$label"
            val now = android.os.SystemClock.elapsedRealtime()
            if (now - (grantLastClick[sig] ?: 0L) < 2500) return false
            grantLastClick[sig] = now
            grantInProgress = true
            val target = clickableAncestor(source) ?: source
            val rect = Rect(); source.getBoundsInScreen(rect)
            val actionRect = Rect(); target.getBoundsInScreen(actionRect)
            val beforeChecked = source.isChecked
            val windowsBefore = candidateRoots()
                .map { "${it.node.packageName}/${it.node.windowId}" }.toSet()
            val nodeInfo = "节点=${source.className} 文案=${texts(source)} checked=$beforeChecked bounds=$rect" +
                " center=(${rect.centerX()},${rect.centerY()}) 可点祖先=${target.className} bounds=$actionRect"
            // 节点点击可能返回成功却无实际效果（设置开关/单选常见）：
            // 800ms 后复核节点状态，未变化/按钮仍在原位则按 bounds
            // 几何中心手势点击，再复核记日志，不拿 performAction
            // 返回值当真生效。
            fun finish(ok: Boolean, verify: String) {
                grantInProgress = false
                Diag.log("[权限] 无障碍一键授权" + (if (ok) "已点击" else "点击失败") +
                    " $targetId/$kind「$label」（包=$pkg，$nodeInfo，复核=$verify）")
                if (ok) grantScrolls = 0
                if (ok && grantRestrictedPending && (label == "允许" || label == "Allow")) {
                    grantRestrictedPending = false
                    // 确认框返回应用详情，再返回来源页结束本项流程，
                    // 一键授权同项续步才会直达通知读取/无障碍开关页
                    mainHandler.postDelayed({
                        performGlobalAction(GLOBAL_ACTION_BACK)
                        Diag.log("[权限] 无障碍一键授权 $targetId 受限设置已允许，返回应用详情")
                        mainHandler.postDelayed({
                            performGlobalAction(GLOBAL_ACTION_BACK)
                            Diag.log("[权限] 无障碍一键授权 $targetId 返回来源页续步开关页")
                        }, 900)
                    }, 900)
                }
                // 点击后立即补扫下一步（通知使用权开关->允许弹窗），
                // 不等已排尝试的下一档延迟
                if (grantArmed()) scheduleGrantAttempts(immediate = true)
            }
            fun windowChanged(): Boolean {
                val now = candidateRoots()
                    .map { "${it.node.packageName}/${it.node.windowId}" }.toSet()
                return now != windowsBefore
            }
            fun stillSame(): Boolean {
                // 旧版开关行几何点击：文案节点切换后不变，只认实际
                // 授权状态复核，否则误判未生效补手势把开关点回去
                if (verifyGranted?.invoke() == true) return false
                // 新窗口出现（开关点出允许弹窗/导航进新页）即点击
                // 生效，不再对源位置补手势（会点到弹窗/外面误触）
                if (windowChanged()) return false
                val alive = runCatching { source.refresh() }.getOrDefault(false)
                if (!alive || !source.isVisibleToUser) return false
                if (source.isCheckable) return source.isChecked == beforeChecked
                val r2 = Rect(); source.getBoundsInScreen(r2)
                if (r2 != rect) return false
                val t = texts(source)
                return t.isEmpty() || t.any { eqText(it, label) }
            }
            val nodeOk = runCatching {
                target.performAction(AccessibilityNodeInfo.ACTION_CLICK)
            }.getOrDefault(false)
            mainHandler.postDelayed({
                if (!stillSame()) {
                    finish(true, if (nodeOk) "节点点击生效" else "节点点击后已离开")
                } else if (tapPoint != null ||
                    (rect.width() > 0 && rect.height() > 0) ||
                    (actionRect.width() > 0 && actionRect.height() > 0)) {
                    val tapRect = if (rect.width() > 0 && rect.height() > 0) rect else actionRect
                    // tapPoint 是调用方按行几何推导的开关位置（旧版
                    // 整行不可点、只有开关可点时用），优先于文案中心
                    val tapX = tapPoint?.first ?: tapRect.centerX()
                    val tapY = tapPoint?.second ?: tapRect.centerY()
                    Diag.log("[权限] 无障碍一键授权 $targetId/$kind「$label」节点点击无效" +
                        "（nodeOk=$nodeOk，bounds=$tapRect），改几何手势点击" +
                        " ($tapX,$tapY)")
                    clickPointAsync(tapX, tapY) { gestureOk ->
                        mainHandler.postDelayed({
                            finish(gestureOk && !stillSame(),
                                "手势点击=${if (gestureOk) "完成" else "失败"}，仍在原位=${stillSame()}")
                        }, 800)
                    }
                } else {
                    finish(false, "节点点击无效且 bounds 无效")
                }
            }, 800)
            return true
        }
        val deny = listOf("拒绝", "不允许", "取消", "拒絕", "不允許", "Deny", "Don't allow", "Don’t allow", "Cancel")
        // 相册有限访问档位：文案含照片/允许子串也不能作候选
        val limited = listOf("选择照片", "選擇照片", "有限访问", "有限存取", "仅允许访问所选",
            "Select photos", "Limited access", "Allow limited")
        // 安卓14相册弹窗档位是「全部允许」（非允许访问所有照片），
        // 须排最前；短信/麦克风「允许」、定位「仅在使用该应用时允许」
        val allow = listOf("全部允许", "全部允許", "Allow all",
            "允许访问所有照片", "允许访问所有相片", "Allow access to all photos",
            "始终允许", "Allow all the time", "仅在使用该应用时允许", "仅在使用中允许",
            "仅在使用时允许", "仅在使用期间允许", "使用应用时允许", "使用时允许",
            "While using the app", "Allow only while using the app", "While in use",
            "允许", "允許", "Allow", "仅本次允许", "只允许一次", "允许一次",
            "Only this time", "Allow only this time",
            "开启", "開啟", "Turn on", "Enable", "确定", "確定", "OK")
        val switchKeywords = when (targetId) {
            "storage" -> listOf("允许管理所有文件", "管理所有文件", "所有文件访问", "Allow access to manage all files", "All files access")
            "overlay" -> listOf("显示在其他应用的上层", "显示在其他应用上层", "在其他应用上层显示", "允许显示在其他应用的上层", "允许在其他应用上层显示", "Display over other apps", "Draw over other apps", "Appear on top", "Allow display over other apps")
            "write_settings" -> listOf("允许修改系统设置", "修改系统设置", "Allow modifying system settings")
            "install" -> listOf("允许安装未知应用", "安装未知应用", "Allow install unknown apps", "Install unknown apps")
            "full_screen_intent" -> listOf("全屏通知", "Full-screen notifications", "Manage full screen intents")
            "notify_read" -> listOf("授予通知使用权", "允许通知使用权", "允许通知读取", "通知读取", "允许通知访问", "通知访问", "通知使用权", "Allow notification access", "Notification access")
            "accessibility" -> listOf("使用 $appLabel", "Use $appLabel", appLabel)
            "unused_app" -> listOf("暂停闲置应用活动", "暂停未使用的应用活动", "暂停闲置应用", "移除权限并释放空间", "自动移除权限", "Pause app activity if unused", "Remove permissions and free up space")
            "background_location" -> listOf("始终允许", "Allow all the time")
            "battery_opt" -> listOf("始终在后台运行", "始终后台运行", "允许始终在后台运行",
                "不优化", "不要优化", "不进行优化", "允许",
                "Always run in background", "Let app always run in background",
                "Don't optimize", "Do not optimize", "Allow")
            "photos" -> listOf("全部允许", "允许访问所有照片", "允许", "Allow all", "Allow access to all photos", "Allow")
            // 永久拒绝恢复：应用详情>权限>对应项详情页允许单选
            "camera", "microphone", "sms", "call_log", "call", "contacts",
            "location", "post_notifications" -> listOf("全部允许", "始终允许",
                "仅在使用该应用时允许", "仅在使用中允许", "仅在使用时允许",
                "仅在使用期间允许", "使用时允许", "允许", "允許",
                "Allow all", "Allow all the time", "While using the app", "Allow",
                "允许通知", "显示通知", "Allow notifications", "Show notifications")
            else -> emptyList()
        }
        val navTexts = when (targetId) {
            "background_location" -> listOf("始终允许", "位置信息", "位置权限", "位置", "权限", "Allow all the time", "Location info", "Location", "Permissions")
            "photos" -> listOf("全部允许", "允许访问所有照片", "照片和视频", "权限", "Allow all", "Allow access to all photos", "Photos and videos", "Permissions")
            "notify_read" -> listOf("允许受限设置", "授予通知使用权", "通知读取", "通知使用权", "通知访问", appLabel, "Allow restricted settings", "Notification access")
            "battery_opt" -> listOf("始终在后台运行", "始终后台运行", "不优化", "不要优化",
                appLabel, "允许", "Always run in background", "Don't optimize", "Allow")
            "accessibility" -> listOf("允许受限设置", "Allow restricted settings")
            // 永久拒绝恢复导航：应用详情点权限，权限列表点对应项
            "camera" -> listOf("相机", "权限", "Camera", "Permissions")
            "microphone" -> listOf("麦克风", "权限", "Microphone", "Permissions")
            "sms" -> listOf("短信", "权限", "SMS", "Permissions")
            "call_log" -> listOf("通话记录", "权限", "Call logs", "Permissions")
            "call" -> listOf("电话", "权限", "Phone", "Permissions")
            "contacts" -> listOf("通讯录", "权限", "Contacts", "Permissions")
            "location" -> listOf("位置信息", "位置权限", "位置", "权限", "Location info", "Location", "Permissions")
            "post_notifications" -> listOf("通知", "权限", "Notifications", "Permissions")
            else -> emptyList()
        }
        // 窗口优先级按内容排，不只看 active（权限弹窗 active 常为
        // false）：允许/拒绝成对的确认弹窗最前（通知使用权开关点
        // 出的允许弹窗不能被背后设置页开关抢点），其次权限弹窗、
        // 自家说明弹窗、活动窗、设置页
        class GrantRoot(val r: Root, val pkg: String,
                        val nodes: List<AccessibilityNodeInfo>,
                        val windowTexts: List<String>, val score: Int)
        val roots = candidateRoots()
            .distinctBy { "${it.node.packageName}/${it.node.windowId}" }
            .mapNotNull { r ->
                val pkg = r.node.packageName?.toString() ?: return@mapNotNull null
                val systemPkg = pkg == packageName || pkg.contains("settings") ||
                    isPermissionDialogPackage(pkg) ||
                    // 电池弹窗可能由 android/systemui/厂商电源管理包
                    // 拉起，包名不固定；靠标题+允许/拒绝成对认准，
                    // 非本应用窗都扫，不漏点允许
                    (targetId == "battery_opt" && pkg != packageName)
                if (!systemPkg) return@mapNotNull null
                val nodes = ArrayList<AccessibilityNodeInfo>()
                val q = ArrayDeque<AccessibilityNodeInfo>(); q.add(r.node)
                while (q.isNotEmpty() && nodes.size < 3000) {
                    val n = q.removeFirst(); nodes.add(n)
                    for (i in 0 until n.childCount) n.getChild(i)?.let { q.add(it) }
                }
                val windowTexts = nodes.flatMap { texts(it) }
                val hasAllow = windowTexts.any { t -> allow.any { eqText(t, it) } }
                val hasDeny = windowTexts.any { t -> deny.any { eqText(t, it) } }
                var score = if (r.active) 10 else 0
                if (hasAllow && hasDeny) score += 100
                if (isPermissionDialogPackage(pkg)) score += 80
                if (pkg == packageName && windowTexts.any { t ->
                        listOf("打开通知读取", "打开应用详情", "打开无障碍", "打开通知设置")
                            .any { eqText(t, it) } }) score += 70
                GrantRoot(r, pkg, nodes, windowTexts, score)
            }.sortedByDescending { it.score }
        var scrollableNode: AccessibilityNodeInfo? = null
        val missCandidates = ArrayList<String>()
        for (gr in roots) {
            val r = gr.r; val pkg = gr.pkg
            val nodes = gr.nodes; val windowTexts = gr.windowTexts
            if (scrollableNode == null) scrollableNode =
                nodes.firstOrNull { it.isScrollable && it.isVisibleToUser }
            // 未命中候选位置：可见文案/可点/可勾节点带 bounds 中心
            if (missCandidates.size < 24) {
                for (n in nodes) {
                    if (missCandidates.size >= 24 || !n.isVisibleToUser) continue
                    val t = texts(n)
                    if (t.isEmpty() && !n.isCheckable) continue
                    val rect = Rect(); n.getBoundsInScreen(rect)
                    if (rect.width() <= 0 || rect.height() <= 0) continue
                    missCandidates.add("${t.joinToString("/").take(24)}@" +
                        "${n.className?.toString()?.substringAfterLast('.')}" +
                        " bounds=$rect center=(${rect.centerX()},${rect.centerY()})" +
                        (if (n.isClickable) " 可点" else "") +
                        (if (n.isCheckable) " 可勾 checked=${n.isChecked}" else ""))
                }
            }
            val windowHasLabel = appLabel.isNotEmpty() && windowTexts.any { it.contains(appLabel, true) }
            // 自家说明弹窗：此前 pkg==packageName 整窗跳过，后台定位/
            // 通知读取永远卡在说明框。按目标点穿：受限项首轮进应用
            // 详情解锁受限设置，次轮直达开关页；其余点打开类按钮。
            if (pkg == packageName) {
                val stage = grantExplainStage[targetId] ?: 0
                val buttons = when (targetId) {
                    "background_location" -> listOf("打开应用详情", "打开应用详情页", "去设置", "打开设置")
                    // 左下角「打开通知读取」直达授予通知使用权开关页
                    // 先走；开关置灰（受限设置）时次轮进应用详情
                    // 解锁，第三轮再直达开关页点开关->允许
                    "notify_read" -> if (stage == 1) listOf("打开应用详情")
                        else listOf("打开通知读取")
                    "accessibility" -> if (stage == 0) listOf("打开应用详情") else listOf("打开无障碍")
                    "sensitive_notify" -> listOf("打开通知设置")
                    else -> listOf("打开应用详情", "打开通知读取", "打开无障碍", "打开通知设置")
                }
                for (label in buttons) {
                    val n = nodes.firstOrNull { it.isVisibleToUser && it.isEnabled && texts(it).any { t -> eqText(t, label) } }
                        ?: continue
                    grantExplainStage[targetId] = stage + 1
                    if (click(n, label, pkg, "说明弹窗")) return
                }
                continue
            }
            if (!pkg.contains("settings") && !isPermissionDialogPackage(pkg) &&
                !(targetId == "battery_opt" && pkg != packageName)) continue
            // 0) 电池优化系统弹窗：「允许始终在后台运行吗」标题含
            // 允许子串，通用开关关联会先拿标题行当候选挡住按钮。
            // 认准标题后只点精确「允许/Allow/不优化」按钮几何中心。
            if (targetId == "battery_opt" && windowTexts.any { t ->
                    listOf("始终在后台运行", "始终后台运行", "忽略电池优化", "电池优化",
                        "always run in background", "ignore battery optimization",
                        "battery optimization").any { t.contains(it, true) } }) {
                val btn = nodes.filter { node ->
                    node.isVisibleToUser && node.isEnabled &&
                        texts(node).any { t -> listOf("允许", "允許", "Allow", "不优化",
                            "不要优化", "Don't optimize", "Do not optimize")
                            .any { eqText(t, it) } }
                }.sortedByDescending { node ->
                    (if (node.isClickable) 2 else 0) +
                        (if (node.className?.toString()?.contains("Button") == true) 1 else 0)
                }.firstOrNull()
                if (btn != null) {
                    val label = texts(btn).firstOrNull() ?: "允许"
                    if (click(btn, label, pkg, "电池始终后台运行允许")) return
                }
            }
            // 通知使用权开关置灰（受限设置）：点行/开关都无效，
            // 先返回来源页结束本步，同项续步进应用详情解锁受限
            // 设置，再续步直达开关页。否则停设置页等满超时，
            // 续步因流程未结束永远不发。
            if (targetId == "notify_read" &&
                windowTexts.any { it.contains("授予通知使用权") || it.contains("通知使用权") }) {
                val switchesHere = nodes.filter { it.isCheckable && it.isVisibleToUser && !it.isChecked }
                if (switchesHere.isNotEmpty() && switchesHere.none { it.isEnabled }) {
                    val sig = "$targetId|$pkg|restricted-back"
                    val now = android.os.SystemClock.elapsedRealtime()
                    if (now - (grantLastClick[sig] ?: 0L) >= 5000) {
                        grantLastClick[sig] = now
                        Diag.log("[权限] 无障碍一键授权 notify_read 授予通知使用权开关置灰" +
                            "（受限设置，bounds=${Rect().also { switchesHere.first().getBoundsInScreen(it) }}），" +
                            "返回来源页续步应用详情解锁")
                        performGlobalAction(GLOBAL_ACTION_BACK)
                    }
                    continue
                }
            }
            // 0a) 旧版（SDK 26–27）开关页：开关节点横屏可能不在
            // 可见区、行文案与新版不同，通用关联认不到。按策略
            // 模块给的开关行/应用行文案几何点击整行，复核认实际
            // 授权；确认弹窗已出现时不点行，交通用允许按钮处理。
            // SDK 28+ 策略返回空，通用路径不变。
            val legacyLabels = LegacyGrantSwitch.rowLabels(
                Build.VERSION.SDK_INT, targetId, appLabel)
            if (legacyLabels.isNotEmpty() && pkg.contains("settings") &&
                Perms.isGranted(this, targetId) != true &&
                !(windowTexts.any { t -> allow.any { eqText(t, it) } } &&
                    windowTexts.any { t -> deny.any { eqText(t, it) } })) {
                for (label in legacyLabels) {
                    val n = nodes.firstOrNull { node ->
                        if (!node.isVisibleToUser || !node.isEnabled) return@firstOrNull false
                        val b = Rect(); node.getBoundsInScreen(b)
                        b.width() > 0 && b.height() > 0 &&
                            texts(node).any { eqText(it, label) }
                    } ?: continue
                    // 只点首个命中的行：节流期内也不退去点次选文案
                    // （通知详情页应用名是页眉）或通用导航的页标题
                    val verify = { Perms.isGranted(this, targetId) == true }
                    if (!LegacyGrantSwitch.isSwitchRow(Build.VERSION.SDK_INT, targetId)) {
                        click(n, label, pkg, "旧版开关行几何", verifyGranted = verify)
                        return
                    }
                    // 车机 ROM 整行不可点、只有右侧开关可点：先找
                    // 同行未开的 checkable 开关节点点它本身
                    val labelRect = Rect(); n.getBoundsInScreen(labelRect)
                    val sw = nodes.filter { node ->
                        if (!node.isCheckable || node.isChecked || !node.isEnabled) {
                            return@filter false
                        }
                        val b = Rect(); node.getBoundsInScreen(b)
                        b.width() > 0 && b.height() > 0 &&
                            b.centerX() > labelRect.centerX() &&
                            LegacyGrantSwitch.sameRow(
                                labelRect.top, labelRect.bottom, b.centerY())
                    }.maxByOrNull { node ->
                        Rect().also { node.getBoundsInScreen(it) }.centerX()
                    }
                    if (sw != null) {
                        click(sw, label, pkg, "旧版开关节点", verifyGranted = verify)
                        return
                    }
                    // 开关节点不在无障碍树：按行祖先 bounds 右端
                    // 几何点开关位置（行 bounds 推导，非固定坐标）
                    var rowRect = labelRect
                    var cur = n.parent
                    var depth = 0
                    while (cur != null && depth < 6) {
                        val b = Rect(); cur.getBoundsInScreen(b)
                        if (b.width() > rowRect.width() &&
                            b.height() in 1..(labelRect.height() * 4)) {
                            rowRect = b
                        }
                        cur = cur.parent; depth++
                    }
                    val tapX = LegacyGrantSwitch.switchTapX(
                        rowRect.left, rowRect.right, rowRect.height())
                    click(n, label, pkg, "旧版开关行右端几何",
                        verifyGranted = verify,
                        tapPoint = tapX?.let { it to labelRect.centerY() })
                    return
                }
            }
            // 0b) 运行时权限弹窗（安卓10+ permissioncontroller/
            // 安卓9 packageinstaller）允许按钮
            // 绝对优先：先点「仅在使用该应用时允许/允许」，不先
            // 走开关/导航关联（弹窗背后设置页/单选关联会抢点或
            // 误点拒绝档位）。viewId 定位优先，文案等值兜底，
            // 拒绝 id/文案永不点（click 入口硬拦）。
            if (isPermissionDialogPackage(pkg)) {
                val byId = nodes.filter { node ->
                    val vid = runCatching { node.viewIdResourceName }.getOrNull() ?: ""
                    node.isVisibleToUser && node.isEnabled && vid.contains("permission_allow") &&
                        !vid.contains("deny") && !vid.contains("dont") &&
                        !vid.contains("limited") && !vid.contains("select") &&
                        !vid.contains("partial") &&
                        texts(node).none { t -> (deny + limited).any { d ->
                            compactText(t).contains(compactText(d), true) } }
                }.filter { node ->
                    targetId != "photos" ||
                        (runCatching { node.viewIdResourceName }.getOrNull() ?: "")
                            .contains("allow_all") ||
                        texts(node).any { t ->
                            listOf("全部允许", "全部允許", "允许访问所有照片",
                                "允许访问所有相片", "Allow all",
                                "Allow access to all photos")
                                .any { eqText(t, it) } }
                }.sortedByDescending { node ->
                    val vid = runCatching { node.viewIdResourceName }.getOrNull() ?: ""
                    when {
                        texts(node).any { eqText(it, "全部允许") || eqText(it, "Allow all") } -> 3
                        vid.contains("allow_all") -> 2
                        texts(node).any { t -> allow.any { eqText(t, it) } } -> 1
                        else -> 0
                    }
                }.firstOrNull()
                if (byId != null) {
                    val label = texts(byId).firstOrNull() ?: "允许"
                    if (click(byId, label, pkg, "权限弹窗允许(viewId)")) return
                }
                for (label in allow) {
                    if (targetId == "background_location" &&
                        (label.contains("仅在使用") || label.contains("使用应用时") ||
                            label.contains("使用时允许") ||
                            label.contains("while using", true))) continue
                    val n = nodes.firstOrNull { node ->
                        node.isVisibleToUser && node.isEnabled && texts(node).any { t ->
                            (deny + limited).none { d ->
                                compactText(t).contains(compactText(d), true) } &&
                                eqText(t, label)
                        }
                    } ?: continue
                    if (click(n, label, pkg, "权限弹窗允许")) return
                }
            }
            // 1) 目标开关/单选：关键词关联行内 checkable。暂停闲置
            // 是已开开关点关，其余未开点开；类名不限 Switch（ROM
            // 有 Toggle/CheckBox/RadioButton 变体）。
            if (switchKeywords.isNotEmpty()) {
                val wantChecked = targetId == "unused_app"
                // 关键词文案节点 bounds：开关/单选与文案不在同一小
                // 子树时（通知使用权开关、始终允许单选实测），按
                // 同行几何关联（中心 Y 落在文案行高内）认候选
                val keywordRects = nodes.filter { n ->
                    n.isVisibleToUser && texts(n).any { t ->
                        (deny + limited).none { d -> compactText(t).contains(compactText(d), true) } &&
                            switchKeywords.any { k -> t.contains(k, true) } }
                }.map { n -> Rect().also { n.getBoundsInScreen(it) } }
                    .filter { it.width() > 0 && it.height() > 0 }
                val candidates = nodes.filter { n ->
                    n.isCheckable && n.isVisibleToUser && n.isEnabled && n.isChecked == wantChecked &&
                        // 不允许单选含允许子串：拒绝档位永不作候选
                        texts(n).none { t -> (deny + limited).any { d ->
                            compactText(t).contains(compactText(d), true) } } &&
                        (rowTexts(n).any { t -> switchKeywords.any { k -> t.contains(k, true) } } ||
                            keywordRects.any { kr ->
                                val b = Rect(); n.getBoundsInScreen(b)
                                b.width() > 0 && b.centerY() in
                                    (kr.top - kr.height() / 2)..(kr.bottom + kr.height() / 2)
                            })
                }
                val sw = candidates.sortedByDescending { n ->
                    texts(n).any { t -> switchKeywords.any { k -> t.contains(k, true) } }
                }.firstOrNull()
                if (sw != null) {
                    val label = rowTexts(sw).firstOrNull { t -> switchKeywords.any { t.contains(it, true) } }
                        ?: switchKeywords.first()
                    if (click(sw, label, pkg, if (wantChecked) "关闭开关" else "打开开关")) return
                }
            }
            // 1b) 开关/单选节点不可勾或关联不上时，直接点目标文案
            // 行几何中心（授予通知使用权开关行、始终允许单选行、
            // 电池不优化/允许按钮），节点无效 click() 改手势复核
            val rowLabels = when (targetId) {
                "notify_read" -> listOf("授予通知使用权", "允许通知使用权", "Allow notification access")
                "background_location" -> listOf("始终允许", "Allow all the time")
                "battery_opt" -> listOf("不优化", "不要优化", "不进行优化",
                    "Don't optimize", "Do not optimize", "允许", "Allow")
                else -> emptyList()
            }
            for (label in rowLabels) {
                val n = nodes.firstOrNull { node ->
                    node.isVisibleToUser && node.isEnabled &&
                        texts(node).any { eqText(it, label) }
                } ?: continue
                if (click(n, label, pkg, "目标行几何")) return
            }
            // 2a) 权限弹窗允许按钮按 viewId 定位（文案节点可能被
            // 过滤/不可见，bounds 几何中心手势兜底）；拒绝 id 永不点
            if (isPermissionDialogPackage(pkg)) {
                // 有限访问按钮 id 同样含 permission_allow 且排在全部
                // 允许前，firstOrNull 会误点选择照片和视频：排除
                // limited/select/partial，全部允许文案/id 优先排序；
                // 相册项只认全部允许档，不拿通用允许 id 凑数。
                val allowNode = nodes.filter { node ->
                    val vid = runCatching { node.viewIdResourceName }.getOrNull() ?: ""
                    node.isVisibleToUser && node.isEnabled && vid.contains("permission_allow") &&
                        !vid.contains("deny") && !vid.contains("dont") &&
                        !vid.contains("limited") && !vid.contains("select") &&
                        !vid.contains("partial") &&
                        texts(node).none { t -> (deny + limited).any { d ->
                            compactText(t).contains(compactText(d), true) } }
                }.filter { node ->
                    targetId != "photos" ||
                        (runCatching { node.viewIdResourceName }.getOrNull() ?: "")
                            .contains("allow_all") ||
                        texts(node).any { t ->
                            listOf("全部允许", "全部允許", "允许访问所有照片",
                                "允许访问所有相片", "Allow all",
                                "Allow access to all photos")
                                .any { eqText(t, it) } }
                }.sortedByDescending { node ->
                    val vid = runCatching { node.viewIdResourceName }.getOrNull() ?: ""
                    when {
                        texts(node).any { eqText(it, "全部允许") || eqText(it, "Allow all") } -> 3
                        vid.contains("allow_all") -> 2
                        texts(node).any { t -> allow.any { eqText(t, it) } } -> 1
                        else -> 0
                    }
                }.firstOrNull()
                if (allowNode != null) {
                    val label = texts(allowNode).firstOrNull() ?: "允许"
                    if (click(allowNode, label, pkg, "允许按钮(viewId)")) return
                }
            }
            // 2) 系统权限弹窗允许类（含照片所有照片档），拒绝永不点
            for (label in allow) {
                // 后台定位权限列表副标题是当前档位「仅在使用…」，
                // 点它不进位置详情还会挡导航：只认始终允许/位置行
                if (targetId == "background_location" &&
                    (label.contains("仅在使用") || label.contains("使用应用时") ||
                        label.contains("while using", true))) continue
                val n = nodes.firstOrNull { node ->
                    node.isVisibleToUser && node.isEnabled && texts(node).any { t ->
                        // 只认等值：通讯录/发送通知弹窗标题含「允许」
                        // 子串，包含匹配会先点标题/容器误报生效，
                        // 真正的允许按钮永远点不到
                        (deny + limited).none { d -> compactText(t).contains(compactText(d), true) } &&
                            eqText(t, label)
                    }
                } ?: continue
                if (click(n, label, pkg, "允许按钮")) return
            }
            // 3) 设置导航行：权限>位置>始终允许、权限>照片和视频、
            // 应用详情菜单允许受限设置
            for (label in navTexts) {
                val n = nodes.firstOrNull { node ->
                    node.isVisibleToUser && node.isEnabled && texts(node).any { eqText(it, label) }
                } ?: continue
                if (label.contains("受限") || label.contains("restricted", true)) grantRestrictedPending = true
                if (click(n, label, pkg, "设置导航")) return
            }
            // 4) 受限设置在应用详情右上角菜单里
            if ((targetId == "notify_read" || targetId == "accessibility") && windowHasLabel &&
                // 设备和应用通知列表/授予通知使用权详情页右上角不是
                // 受限设置菜单，几何点它会挡应用行/开关
                windowTexts.none { it.contains("设备和应用通知") ||
                    it.contains("授予通知使用权") || it.contains("通知使用权") }) {
                val n = nodes.firstOrNull { node ->
                    node.isVisibleToUser && node.isEnabled &&
                        texts(node).any { it == "更多选项" || it.equals("More options", true) }
                }
                if (n != null && click(n, "更多选项", pkg, "设置导航")) return
                // 更多选项只有图标无文案：应用详情右上角可点节点几何定位
                val rootRect = Rect(); r.node.getBoundsInScreen(rootRect)
                val overflow = nodes.filter { node ->
                    if (!node.isVisibleToUser || !node.isEnabled || !node.isClickable) return@filter false
                    val b = Rect(); node.getBoundsInScreen(b)
                    b.width() in 1..240 && b.height() in 1..240 &&
                        b.top < rootRect.top + 260 && b.right > rootRect.right - 240
                }.minByOrNull { node ->
                    val b = Rect(); node.getBoundsInScreen(b); b.width() * b.height()
                }
                if (overflow != null && click(overflow, "更多选项", pkg, "设置导航(右上角几何)")) return
            }
            // 5) 列表页本应用行（悬浮窗/通知读取/无障碍列表）
            if (targetId in listOf("overlay", "notify_read", "accessibility") && appLabel.isNotEmpty()) {
                val n = nodes.firstOrNull { node ->
                    node.isVisibleToUser && node.isEnabled && texts(node).any { it.equals(appLabel, true) }
                }
                if (n != null && click(n, appLabel, pkg, "应用行")) return
            }
            // 6) 兜底单开关详情页
            val switches = nodes.filter { n ->
                n.isCheckable && n.isVisibleToUser && n.isEnabled &&
                    n.isChecked == (targetId == "unused_app")
            }
            val titleHit = switchKeywords.any { k -> windowTexts.any { it.contains(k, true) } }
            val sw = switches.singleOrNull()?.takeIf { windowHasLabel || titleHit }
            if (sw != null && click(sw, rowTexts(sw).firstOrNull() ?: "开关", pkg, "单开关")) return
            if (switches.isNotEmpty() &&
                android.os.SystemClock.elapsedRealtime() - grantSwitchMissLoggedAt > 10_000) {
                grantSwitchMissLoggedAt = android.os.SystemClock.elapsedRealtime()
                val sample = switches.take(3).joinToString(";") {
                    "${it.className} checked=${it.isChecked} row=${rowTexts(it).take(3)}"
                }
                Diag.log("[权限] 无障碍一键授权未点开关 $targetId：候选 ${switches.size} 个" +
                    "（包=$pkg，窗含应用名=$windowHasLabel，节点=$sample）")
            }
        }
        // 目标行在折叠下方（应用详情权限行/权限列表对应项常见）：
        // 先滚动查找，滚动动作无效改可滚区域 bounds 几何上滑
        val sc = scrollableNode
        if (sc != null && grantScrolls < 6) {
            grantScrolls++
            var ok = runCatching {
                sc.performAction(AccessibilityNodeInfo.ACTION_SCROLL_FORWARD)
            }.getOrDefault(false)
            if (!ok && Build.VERSION.SDK_INT >= 24) {
                val rect = Rect(); sc.getBoundsInScreen(rect)
                if (rect.width() > 0 && rect.height() > 0) {
                    val path = Path().apply {
                        moveTo(rect.centerX().toFloat(), rect.top + rect.height() * 0.75f)
                        lineTo(rect.centerX().toFloat(), rect.top + rect.height() * 0.25f)
                    }
                    ok = dispatchGesture(GestureDescription.Builder()
                        .addStroke(GestureDescription.StrokeDescription(path, 0, 300)).build(),
                        null, null)
                }
            }
            Diag.log("[权限] 无障碍一键授权 $targetId 目标未可见，向下滚动第 $grantScrolls 次（ok=$ok）")
            if (grantArmed()) scheduleGrantAttempts()
            return
        }
        // 本次扫描没点中任何目标：输出窗口节点候选位置（同签名
        // 4 秒节流），下次按文案/bounds 对位，不再只有找不到
        val sig = "$targetId|${missCandidates.hashCode()}"
        val nowMs = android.os.SystemClock.elapsedRealtime()
        if (sig != grantMissSig || nowMs - grantMissLoggedAt > 4000) {
            grantMissSig = sig; grantMissLoggedAt = nowMs
            Diag.log("[权限] 无障碍一键授权未定位 $targetId：候选位置=" +
                if (missCandidates.isEmpty()) "无系统窗节点（窗=${roots.map { "${it.pkg} active=${it.r.active}" }}）"
                else missCandidates.joinToString("; "))
        }
    }


    // ---------- 无障碍开启 USB 调试（多步状态机） ----------
    // 入口 PermHost.openAdbDebug 未开启且无障碍已绑定时武装：
    // 检测开发者模式 -> 未开跳关于页面连点版本号开启开发者选项
    // -> 开发者选项开 USB 调试开关 -> 点确认弹窗 -> 复核
    // adb_enabled 后自动发起 ADB 握手。已开开发者模式直达开发者
    // 选项。节点点击无效改 bounds 几何中心手势点击，每步日志。

    private val usbRunnables = ArrayList<Runnable>()
    private var usbAttemptsPending = 0
    private var usbInProgress = false
    private var usbStage = ""          // about / dev
    private var usbOpenedPage = false
    private var usbBuildClicks = 0
    private var usbScrolls = 0
    private var usbSwitchClicks = 0
    private var usbNavClicked = HashSet<String>()
    private var usbLastClickAt = 0L
    private var usbMissLoggedAt = 0L
    private var usbPageOpenedAt = 0L
    private var usbHighlightRetries = 0
    // 检测值说开发者模式已开、但开发者选项页始终不出现（实测：
    // 高亮 intent 已发起却进不去，静默等到一键授权 45 秒超时）：
    // 判定实际未开启，强制转关于页连点 Build 号后再高亮 USB 项，
    // 只兜底一次防 about/dev 循环。usbPageRetries 是系统页未出现
    // 时的重开次数。
    private var usbForceAbout = false
    private var usbForceAboutUsed = false
    private var usbPageRetries = 0
    private var usbExpiry: Runnable? = null
    // 旧版（SDK≤28）竖屏定位状态，策略见 UsbDebugEnablePolicy：
    // 本轮已识别过 USB 行、行 bounds 稳定计时、逐页慢速查找进度
    private var usbRowRecognized = false
    private var usbRowBounds: Rect? = null
    private var usbRowStableSince = 0L
    // 开发者选项页首次出现时刻（页/可滚区域未出现等待计时）。
    // 旧版普通打开后逐页慢速滑动：每页停稳扫描，先向上扫到
    // 顶部，再向下扫到底部，不靠高亮快速滚动定位
    private var usbDevPageSeenAt = 0L
    private var usbLegacyPagePhase = UsbDebugEnablePolicy.PagePhase.UP
    private var usbLegacyPageUpScrolls = 0
    private var usbLegacyPageDownScrolls = 0
    private var usbLegacyPartialScrolls = 0
    private var usbLegacyPageSignature = ""
    private var usbLegacyPageStableSince = 0L
    private var usbLegacyPageBeforeSignature = ""
    private var usbLegacyPageMovePending = false
    private var usbLegacyPageRescanPending = false

    private fun resetUsbLegacyPageSearch() {
        usbLegacyPagePhase = UsbDebugEnablePolicy.PagePhase.UP
        usbLegacyPageUpScrolls = 0
        usbLegacyPageDownScrolls = 0
        usbLegacyPartialScrolls = 0
        usbLegacyPageSignature = ""
        usbLegacyPageStableSince = 0L
        usbLegacyPageBeforeSignature = ""
        usbLegacyPageMovePending = false
        usbLegacyPageRescanPending = false
        usbRowBounds = null
        usbRowStableSince = 0L
    }

    /** 当前设置窗可见节点签名：文案+位置+勾选态。滑动中位置
     *  持续变化，停稳后签名不变，据此判定每页是否停稳/是否到边。 */
    private fun usbPageSignature(nodes: List<AccessibilityNodeInfo>): String {
        val (screenW, screenH) = realScreenSize()
        return nodes.mapNotNull { n ->
            val rect = Rect(); n.getBoundsInScreen(rect)
            if (rect.width() <= 0 || rect.height() <= 0 ||
                rect.bottom <= 0 || rect.top >= screenH ||
                rect.right <= 0 || rect.left >= screenW) return@mapNotNull null
            // 数字归一：内存用量等动态文案变化不误判页面未停稳
            val text = listOfNotNull(n.text, n.contentDescription)
                .joinToString(" ") { it.toString().trim() }.trim()
                .replace(Regex("[0-9]"), "#")
            if (text.isEmpty() && !n.isCheckable) return@mapNotNull null
            Triple(rect.top, rect.left,
                "$text@${rect.left},${rect.top},${rect.right},${rect.bottom}" +
                    if (n.isCheckable) ":${n.isChecked}" else "")
        }.sortedWith(compareBy({ it.first }, { it.second }, { it.third }))
            .take(120).joinToString("|") { it.third }
    }

    /** 旧版当前页是否停稳：签名变化重置计时，连续不变达到
     *  PAGE_SETTLE_MS 才允许下扫描结论、点击或滑下一页。 */
    private fun usbLegacyPageSettled(signature: String): Boolean {
        val nowMs = android.os.SystemClock.elapsedRealtime()
        if (signature != usbLegacyPageSignature) {
            usbLegacyPageSignature = signature
            usbLegacyPageStableSince = nowMs
            return false
        }
        if (usbLegacyPageStableSince == 0L) {
            usbLegacyPageStableSince = nowMs
            return false
        }
        return UsbDebugEnablePolicy.pageSettled(
            Build.VERSION.SDK_INT, nowMs - usbLegacyPageStableSince)
    }

    /** 旧版停稳复扫只排一个，避免窗口事件/排程尝试叠加扫描。 */
    private fun scheduleUsbLegacyRescan() {
        if (usbLegacyPageRescanPending) return
        usbLegacyPageRescanPending = true
        val token = usbDebugArmedUntil
        mainHandler.postDelayed({
            usbLegacyPageRescanPending = false
            if (token == usbDebugArmedUntil && usbDebugArmed()) tryUsbDebugStep()
        }, UsbDebugEnablePolicy.PAGE_RESCAN_MS)
    }

    /** 旧版逐页慢速滑动一页：手势约半屏、700ms，滑后等惯性
     *  结束再停稳扫描。滑动+等待期间 usbInProgress 锁定，窗口
     *  事件/排程尝试不能插队连续滑动。返回是否已发起。 */
    private fun scrollUsbLegacyPage(
        scrollable: AccessibilityNodeInfo,
        action: UsbDebugEnablePolicy.PageAction,
        percent: Int,
        beforeSignature: String,
        partial: Boolean = false,
    ): Boolean {
        if (!UsbDebugEnablePolicy.pageSearch(Build.VERSION.SDK_INT) ||
            usbInProgress || action == UsbDebugEnablePolicy.PageAction.DONE) return false
        val rect = Rect(); scrollable.getBoundsInScreen(rect)
        if (rect.width() <= 0 || rect.height() <= 0) return false
        usbInProgress = true
        usbLegacyPagePhase = UsbDebugEnablePolicy.phaseAfter(action)
        usbLegacyPageBeforeSignature = beforeSignature
        usbLegacyPageMovePending = !partial
        if (partial) usbLegacyPartialScrolls++
        else if (action == UsbDebugEnablePolicy.PageAction.SCROLL_UP) {
            usbLegacyPageUpScrolls++
        } else {
            usbLegacyPageDownScrolls++
        }
        val pageNo = if (partial) usbLegacyPartialScrolls
            else if (action == UsbDebugEnablePolicy.PageAction.SCROLL_UP) {
                usbLegacyPageUpScrolls
            } else {
                usbLegacyPageDownScrolls
            }
        val token = usbDebugArmedUntil
        var finished = false
        lateinit var timeout: Runnable
        fun finish(ok: Boolean, how: String) {
            if (finished) return
            finished = true
            mainHandler.removeCallbacks(timeout)
            Diag.log("[ADB] 无障碍开启 USB 调试逐页慢速查找：" +
                (if (partial) "USB 行小步调整" else
                    if (action == UsbDebugEnablePolicy.PageAction.SCROLL_UP) {
                        "向上第 $pageNo 页"
                    } else {
                        "向下第 $pageNo 页"
                    }) +
                "滑动${if (ok) "完成" else "未完成"}（$how），停稳后扫描")
            mainHandler.postDelayed({
                if (token != usbDebugArmedUntil || !usbDebugArmed()) {
                    usbInProgress = false
                    return@postDelayed
                }
                usbInProgress = false
                usbLegacyPageSignature = ""
                usbLegacyPageStableSince = 0L
                usbRowBounds = null
                usbRowStableSince = 0L
                tryUsbDebugStep()
            }, UsbDebugEnablePolicy.PAGE_AFTER_SCROLL_WAIT_MS)
        }
        timeout = Runnable { finish(false, "手势回调超时") }
        fun accessibilityScroll(): Boolean = runCatching {
            scrollable.performAction(
                if (action == UsbDebugEnablePolicy.PageAction.SCROLL_UP) {
                    AccessibilityNodeInfo.ACTION_SCROLL_BACKWARD
                } else {
                    AccessibilityNodeInfo.ACTION_SCROLL_FORWARD
                })
        }.getOrDefault(false)
        if (Build.VERSION.SDK_INT < 24) {
            finish(accessibilityScroll(), "无障碍滚动动作")
            return true
        }
        val distance = rect.height() * percent / 100f
        val centerY = rect.centerY().toFloat()
        val x = rect.left + rect.width() * 0.35f
        // SCROLL_DOWN=查看下方内容，手指上滑；SCROLL_UP 反之
        val y1 = if (action == UsbDebugEnablePolicy.PageAction.SCROLL_DOWN) {
            centerY + distance / 2
        } else {
            centerY - distance / 2
        }
        val y2 = if (action == UsbDebugEnablePolicy.PageAction.SCROLL_DOWN) {
            centerY - distance / 2
        } else {
            centerY + distance / 2
        }
        val path = Path().apply { moveTo(x, y1); lineTo(x, y2) }
        val gesture = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(
                path, 0, UsbDebugEnablePolicy.PAGE_SWIPE_MS)).build()
        mainHandler.postDelayed(timeout, 3_000)
        val accepted = dispatchGesture(gesture, object : GestureResultCallback() {
            override fun onCompleted(gestureDescription: GestureDescription?) {
                finish(true, "慢速手势")
            }
            override fun onCancelled(gestureDescription: GestureDescription?) {
                finish(false, "慢速手势取消")
            }
        }, mainHandler)
        if (!accepted) finish(accessibilityScroll(), "手势被拒改无障碍滚动动作")
        return true
    }

    private fun devModeOn(): Boolean = runCatching {
        Settings.Global.getInt(contentResolver,
            Settings.Global.DEVELOPMENT_SETTINGS_ENABLED, 0) == 1
    }.getOrDefault(false)

    private fun usbDebugOn(): Boolean = runCatching {
        Settings.Global.getInt(contentResolver, Settings.Global.ADB_ENABLED, 0) == 1
    }.getOrDefault(false)

    private fun scheduleUsbDebugAttempts() {
        if (usbAttemptsPending > 0 || usbInProgress) return
        for (delayMs in longArrayOf(200, 500, 900, 1400, 2200, 3500, 5500, 8000, 12000, 18000, 26000, 34000)) {
            lateinit var r: Runnable
            usbAttemptsPending++
            r = Runnable {
                usbRunnables.remove(r)
                usbAttemptsPending--
                if (!usbDebugArmed()) return@Runnable
                runCatching { tryUsbDebugStep() }
                    .onFailure { Diag.log("[ADB] 无障碍开启 USB 调试异常：${it.javaClass.simpleName}") }
            }
            usbRunnables.add(r)
            mainHandler.postDelayed(r, delayMs)
        }
    }

    private fun cancelUsbDebugAttempts(keepExpiry: Boolean = false) {
        if (!keepExpiry) {
            usbExpiry?.let { mainHandler.removeCallbacks(it) }
            usbExpiry = null
        }
        usbRunnables.forEach { mainHandler.removeCallbacks(it) }
        usbRunnables.clear()
        usbAttemptsPending = 0
        usbInProgress = false
    }

    private fun usbFinish(ok: Boolean, why: String) {
        Diag.log("[ADB] 无障碍开启 USB 调试" + (if (ok) "完成" else "未完成") +
            "：$why（开发者模式=${devModeOn()}，USB调试=${usbDebugOn()}，" +
            "版本号点击=$usbBuildClicks 次，开关点击=$usbSwitchClicks 次）")
        disarmUsbDebugAutoEnable()
        if (ok) Adb.authorizeAfterUsbEnabled(this)
    }

    /** 开发者模式已开：新版与主页 USB 调试按钮同一高亮 intent
     *  直达 enable_adb 行（系统自动滚动+高亮），不滑动找行。
     *  旧版（SDK≤28）普通打开开发者选项逐页慢速滑动识别，
     *  每页停稳扫描、几何确认 USB 行再点，不靠高亮快速滚动。
     *  取消旧排程立即重排，避免等远期 attempt 才转阶段。 */
    private fun openDevHighlight(reason: String) {
        usbForceAbout = false
        usbPageRetries = 0
        usbStage = "dev"
        usbOpenedPage = true
        usbScrolls = 0
        resetUsbLegacyPageSearch()
        usbDevPageSeenAt = 0L
        usbPageOpenedAt = android.os.SystemClock.elapsedRealtime()
        if (UsbDebugEnablePolicy.plainOpenFirst(Build.VERSION.SDK_INT)) {
            val ok = DevSettings.openUsbDebuggingPlain(this)
            Diag.log("[ADB] 无障碍开启 USB 调试：$reason，普通打开开发者选项" +
                "逐页慢速滑动识别 USB 调试行（旧版不高亮滚动，已发起=$ok）")
            if (!ok) { usbFinish(false, "开发者选项打开失败"); return }
        } else {
            val ok = DevSettings.openUsbDebugging(this)
            Diag.log("[ADB] 无障碍开启 USB 调试：$reason，高亮定位 USB 调试项" +
                "（key=${DevSettings.KEY_USB_DEBUGGING}，已发起=$ok）")
            if (!ok) { usbFinish(false, "开发者选项打开失败"); return }
        }
        cancelUsbDebugAttempts(keepExpiry = true)
        scheduleUsbDebugAttempts()
    }

    /** 开发者选项进不去（页未出现/高亮后始终无 USB 项）：判定
     *  开发者模式实际未开启，转关于页连点 Build 号后再高亮。 */
    private fun forceAboutFallback(reason: String) {
        usbForceAboutUsed = true
        usbForceAbout = true
        usbStage = "about"
        usbOpenedPage = false
        usbBuildClicks = 0
        usbScrolls = 0
        usbPageRetries = 0
        usbNavClicked.clear()
        Diag.log("[ADB] 无障碍开启 USB 调试：$reason" +
            "（开发者模式检测=${devModeOn()}），判定实际未开启，" +
            "转关于页连点 Build 号开启后再高亮 USB 调试项")
        cancelUsbDebugAttempts(keepExpiry = true)
        scheduleUsbDebugAttempts()
    }

    /** Build 号连续快点：间隔约 300ms，不走通用 700ms 复核+
     *  900ms 节流（间隔太长系统连点计数会断）。节点点击被接受
     *  即计数，拒绝才几何中心手势；每点后复核开发者模式，
     *  开了立即高亮定位 USB 项。 */
    private fun clickBuildFast(target: AccessibilityNodeInfo) {
        val now = android.os.SystemClock.elapsedRealtime()
        if (now - usbLastClickAt < 200) {
            mainHandler.postDelayed({ if (usbDebugArmed()) tryUsbDebugStep() }, 220)
            return
        }
        usbLastClickAt = now
        usbInProgress = true
        usbBuildClicks++
        val n = usbBuildClicks
        val rect = Rect(); target.getBoundsInScreen(rect)
        val nodeOk = runCatching {
            target.performAction(AccessibilityNodeInfo.ACTION_CLICK)
        }.getOrDefault(false)
        fun next(how: String) {
            usbInProgress = false
            Diag.log("[ADB] 无障碍开启 USB 调试连点 Build 号第 $n 次" +
                "（$how，bounds=$rect，开发者模式=${devModeOn()}）")
            if (!usbDebugArmed()) return
            // 强制关于页兜底：检测值本就为开，不能点一次就误判
            // 已开启跳回高亮；连点满 7 次（AOSP 口径）再高亮 USB
            if (usbForceAbout && n < 7) {
                mainHandler.postDelayed({ if (usbDebugArmed()) tryUsbDebugStep() }, 150)
                return
            }
            if (devModeOn() || usbForceAbout) {
                openDevHighlight("开发者模式已开启"); return
            }
            if (n >= 10) {
                usbFinish(false, "版本号已点 $n 次开发者模式仍未开启"); return
            }
            mainHandler.postDelayed({ if (usbDebugArmed()) tryUsbDebugStep() }, 150)
        }
        if (nodeOk) {
            mainHandler.postDelayed({ next("节点点击") }, 150)
        } else if (rect.width() > 0 && rect.height() > 0) {
            clickPointAsync(rect.centerX(), rect.centerY()) { g ->
                mainHandler.postDelayed({ next("几何手势=${if (g) "完成" else "失败"}") }, 200)
            }
        } else {
            mainHandler.postDelayed({ next("节点点击被拒且 bounds 无效") }, 150)
        }
    }

    /** USB 调试确认弹窗是否已出现（点开关后 adb_enabled 尚未开，
     *  不能把弹窗出现误判点击无效再几何补点，补点可能落弹窗按钮） */
    private fun usbConfirmPresent(): Boolean {
        for (r in candidateRoots()) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (pkg == packageName || !pkg.contains("settings")) continue
            val q = ArrayDeque<AccessibilityNodeInfo>(); q.add(r.node)
            var seen = 0
            while (q.isNotEmpty() && seen < 1500) {
                seen++; val n = q.removeFirst()
                val t = listOfNotNull(n.text, n.contentDescription)
                    .joinToString(" ") { it.toString() }
                if (t.contains("允许 USB 调试") || t.contains("允許 USB 調試") ||
                    t.contains("Allow USB debugging", true)) return true
                for (i in 0 until n.childCount) n.getChild(i)?.let { q.add(it) }
            }
        }
        return false
    }

    /** 节点点击，700ms 后 verify 复核，无效改几何手势再复核。
     *  point 指定手势落点（USB 行开关位置），缺省 target 中心；
     *  节流未真点返回 false，调用方不计点击次数。 */
    private fun clickUsb(target: AccessibilityNodeInfo, label: String,
                         verify: () -> Boolean, after: (Boolean) -> Unit,
                         nodeOkCounts: Boolean = false,
                         point: Pair<Int, Int>? = null): Boolean {
        val now = android.os.SystemClock.elapsedRealtime()
        if (now - usbLastClickAt < 900) return false
        usbLastClickAt = now
        usbInProgress = true
        val rect = Rect(); target.getBoundsInScreen(rect)
        val px = point?.first ?: rect.centerX()
        val py = point?.second ?: rect.centerY()
        val info = "节点=${target.className} bounds=$rect 几何点=($px,$py)"
        fun done(ok: Boolean, how: String) {
            usbInProgress = false
            Diag.log("[ADB] 无障碍开启 USB 调试点击「$label」" +
                (if (ok) "生效" else "未生效") + "（$how，$info）")
            after(ok)
            if (usbDebugArmed()) scheduleUsbDebugAttempts()
        }
        val nodeOk = runCatching {
            target.performAction(AccessibilityNodeInfo.ACTION_CLICK)
        }.getOrDefault(false)
        mainHandler.postDelayed({
            if (verify() || usbConfirmPresent() || (nodeOk && nodeOkCounts)) {
                done(true, "节点点击 nodeOk=$nodeOk"); return@postDelayed
            }
            if (rect.width() <= 0 || rect.height() <= 0) {
                done(false, "节点点击无效且 bounds 无效"); return@postDelayed
            }
            Diag.log("[ADB] 无障碍开启 USB 调试「$label」节点点击无效" +
                "（nodeOk=$nodeOk，bounds=$rect），改几何手势点击 ($px,$py)")
            clickPointAsync(px, py) { g ->
                mainHandler.postDelayed({
                    done(g && (verify() || usbConfirmPresent()),
                        "手势点击=${if (g) "完成" else "失败"}")
                }, 700)
            }
        }, 700)
        return true
    }

    /** 旧版（SDK≤28）几何识别确认后点 USB 行：先整行节点点击，
     *  700ms 复核开关/确认弹窗；未生效且行位置未变才几何补点
     *  开关中心，位置已变不补点（防乱点其他开关），回扫描重新
     *  几何识别。节流未真点返回 false 等近重试。 */
    private fun clickUsbLegacyRow(title: AccessibilityNodeInfo,
                                  sw: AccessibilityNodeInfo,
                                  rowRect: Rect, switchRect: Rect): Boolean {
        val now = android.os.SystemClock.elapsedRealtime()
        if (now - usbLastClickAt < 900) return false
        usbLastClickAt = now
        usbInProgress = true
        usbSwitchClicks++
        val n = usbSwitchClicks
        fun verified(): Boolean = usbDebugOn() || usbConfirmPresent() ||
            runCatching { sw.refresh(); sw.isChecked }.getOrDefault(false)
        fun done(ok: Boolean, how: String) {
            usbInProgress = false
            Diag.log("[ADB] 无障碍开启 USB 调试点击「USB调试开关」" +
                (if (ok) "生效" else "未生效") +
                "（$how，第 $n 次，行 bounds=$rowRect 开关 bounds=$switchRect）")
            if (usbDebugArmed()) scheduleUsbDebugAttempts()
        }
        val target = clickableAncestor(title) ?: title
        val nodeOk = runCatching {
            target.performAction(AccessibilityNodeInfo.ACTION_CLICK)
        }.getOrDefault(false)
        mainHandler.postDelayed({
            if (verified()) { done(true, "整行节点点击 nodeOk=$nodeOk"); return@postDelayed }
            // 几何补点前复核：标题/开关仍在原位且开关未开，
            // 位置已变说明页面滑动，旧坐标可能落其他开关，不点
            val tr2 = Rect(); val sr2 = Rect()
            val samePlace = runCatching {
                title.refresh(); sw.refresh()
                title.getBoundsInScreen(tr2); sw.getBoundsInScreen(sr2)
                sr2 == switchRect && !sw.isChecked &&
                    tr2.top in (rowRect.top - 4)..(rowRect.bottom + 4)
            }.getOrDefault(false)
            if (!samePlace) {
                usbInProgress = false
                Diag.log("[ADB] 无障碍开启 USB 调试整行节点点击未生效" +
                    "（nodeOk=$nodeOk），行位置已变不几何补点，重新几何识别")
                mainHandler.postDelayed(
                    { if (usbDebugArmed()) tryUsbDebugStep() }, 300)
                return@postDelayed
            }
            Diag.log("[ADB] 无障碍开启 USB 调试整行节点点击未生效" +
                "（nodeOk=$nodeOk），行位置未变，几何补点开关中心" +
                " (${switchRect.centerX()},${switchRect.centerY()})")
            clickPointAsync(switchRect.centerX(), switchRect.centerY()) { g ->
                mainHandler.postDelayed({
                    done(g && verified(),
                        "几何补点=${if (g) "完成" else "失败"}")
                }, 700)
            }
        }, 700)
        return true
    }

    private fun tryUsbDebugStep() {
        if (usbInProgress) return
        if (usbDebugOn()) { usbFinish(true, "adb_enabled 已开启"); return }
        // 阶段判定：先检测开发者模式，未开先关于页面连点 Build
        // 号，开了才高亮定位 USB 项；强制兜底时不看检测值
        val wantStage = if (devModeOn() && !usbForceAbout) "dev" else "about"
        if (usbStage != wantStage) {
            usbStage = wantStage
            usbOpenedPage = false
            usbScrolls = 0
            usbHighlightRetries = 0
            if (UsbDebugEnablePolicy.legacy(Build.VERSION.SDK_INT)) {
                resetUsbLegacyPageSearch()
                usbDevPageSeenAt = 0L
            }
            Diag.log("[ADB] 无障碍开启 USB 调试：开发者模式=${devModeOn()}，" +
                if (wantStage == "about") "跳关于页面点版本号开启开发者选项"
                else "直达开发者选项开 USB 调试")
        }
        if (!usbOpenedPage) {
            usbOpenedPage = true
            val ok = if (wantStage == "about") {
                runCatching {
                    startActivity(Intent(Settings.ACTION_DEVICE_INFO_SETTINGS)
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)); true
                }.getOrDefault(false) || runCatching {
                    startActivity(Intent(Settings.ACTION_SETTINGS)
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)); true
                }.getOrDefault(false)
            } else if (UsbDebugEnablePolicy.plainOpenFirst(Build.VERSION.SDK_INT)) {
                // 旧版普通打开逐页慢速滑动识别，不靠高亮快速滚动
                DevSettings.openUsbDebuggingPlain(this)
            } else {
                DevSettings.openUsbDebugging(this)
            }
            Diag.log("[ADB] 无障碍开启 USB 调试打开" +
                (if (wantStage == "about") "关于页面" else
                    if (UsbDebugEnablePolicy.plainOpenFirst(Build.VERSION.SDK_INT))
                        "开发者选项（旧版普通打开逐页慢速滑动识别）"
                    else "开发者选项高亮定位（key=${DevSettings.KEY_USB_DEBUGGING}）") +
                if (ok) "已发起" else "失败，请手动打开")
            usbPageOpenedAt = android.os.SystemClock.elapsedRealtime()
            if (!ok) { usbFinish(false, "系统页面打开失败"); return }
            scheduleUsbDebugAttempts()
            return
        }
        fun texts(n: AccessibilityNodeInfo): List<String> =
            listOfNotNull(n.text, n.contentDescription).map { it.toString().trim() }
                .filter { it.isNotEmpty() }
        fun subtreeTexts(n: AccessibilityNodeInfo, limit: Int = 80): List<String> {
            val out = ArrayList<String>(); val q = ArrayDeque<AccessibilityNodeInfo>(); q.add(n)
            var seen = 0
            while (q.isNotEmpty() && seen < limit) {
                seen++; val cur = q.removeFirst(); out.addAll(texts(cur))
                for (i in 0 until cur.childCount) cur.getChild(i)?.let { q.add(it) }
            }
            return out
        }
        fun rowTexts(n: AccessibilityNodeInfo): List<String> {
            var cur: AccessibilityNodeInfo? = n; var depth = 0
            while (cur != null && depth < 6) {
                val t = subtreeTexts(cur)
                if (t.size in 2..6) return t
                if (t.size > 6) break
                cur = cur.parent; depth++
            }
            return texts(n)
        }
        // 活动窗优先，无活动设置窗时扫非活动设置窗（active 标记
        // 可能为 false，同权限弹窗实测）
        val usbRoots = candidateRoots().sortedByDescending { it.active }
            .distinctBy { "${it.node.packageName}/${it.node.windowId}" }
        var sawSettings = false
        var sawDevRow = false
        // 旧版逐页查找快照：开发者选项窗的可滚区域+页面签名，
        // 全部设置窗扫完未确认 USB 行时据此停稳判定/滑下一页
        var legacyDevScrollable: AccessibilityNodeInfo? = null
        var legacyDevSignature = ""
        var legacyDevCheckableCount = -1
        for (r in usbRoots) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (pkg == packageName || !pkg.contains("settings")) continue
            // 全部设置窗都扫：活动窗可能是设置首页/背景页，USB 行
            // 或确认弹窗在另一设置窗时旧逻辑扫完一窗就返回漏掉
            sawSettings = true
            val nodes = ArrayList<AccessibilityNodeInfo>(); val q = ArrayDeque<AccessibilityNodeInfo>()
            q.add(r.node)
            while (q.isNotEmpty() && nodes.size < 3000) {
                val n = q.removeFirst(); nodes.add(n)
                for (i in 0 until n.childCount) n.getChild(i)?.let { q.add(it) }
            }
            val windowTexts = nodes.flatMap { texts(it) }
            if (wantStage == "dev" &&
                UsbDebugEnablePolicy.pageSearch(Build.VERSION.SDK_INT)) {
                val checkableCount = nodes.count { it.isCheckable }
                val scrollable = nodes.filter {
                    it.isScrollable && it.isVisibleToUser
                }.maxByOrNull {
                    val r = Rect(); it.getBoundsInScreen(r)
                    r.width().toLong() * r.height().toLong()
                }
                val compactTexts = windowTexts.map { compactText(it) }
                val isDevPage = scrollable != null && checkableCount >= 2 &&
                    compactTexts.any {
                        it == "开发者选项" || it == "開發者選項" ||
                            it.equals("Developeroptions", true)
                    } && compactTexts.any {
                        it == "开启" || it == "開啟" || it.equals("On", true) ||
                            it in listOf("内存", "提交错误报告", "错误报告快捷方式",
                                "选择模拟位置信息应用", "后台进程限制",
                                "Memory", "Bugreport", "Mocklocationapp",
                                "Backgroundprocesslimit")
                    }
                if (isDevPage && checkableCount > legacyDevCheckableCount) {
                    legacyDevCheckableCount = checkableCount
                    legacyDevScrollable = scrollable
                    legacyDevSignature = usbPageSignature(nodes)
                    if (usbDevPageSeenAt == 0L) {
                        usbDevPageSeenAt = android.os.SystemClock.elapsedRealtime()
                    }
                }
            }
            fun findText(labels: List<String>, exact: Boolean = true): AccessibilityNodeInfo? =
                nodes.firstOrNull { n ->
                    n.isVisibleToUser && n.isEnabled && texts(n).any { t ->
                        labels.any { compactText(t).equals(compactText(it), true) }
                    }
                } ?: if (exact) nodes.firstOrNull { n ->
                    // 版本号行文案可能带值（版本号 14）：等值未中再包含
                    n.isVisibleToUser && n.isEnabled && texts(n).any { t ->
                        labels.any { compactText(t).contains(compactText(it), true) }
                    }
                } else null
            fun clickFound(n: AccessibilityNodeInfo?, label: String,
                           verify: () -> Boolean, after: (Boolean) -> Unit,
                           nodeOkCounts: Boolean = false,
                           point: Pair<Int, Int>? = null): Boolean {
                // 不可点文案节点也用其 bounds 几何手势点击；节流
                // 未真点返回 false，调用方不计次数、等下次扫描
                val t = n?.let { clickableAncestor(it) ?: it } ?: return false
                return clickUsb(t, label, verify, after, nodeOkCounts, point)
            }
            if (wantStage == "about") {
                // 版本号行（AOSP 7 次、部分 ROM 5 次）：逐次点并复核
                // development_settings_enabled，开了立即转开发者选项，
                // 上限 10 次防无限点。
                if (usbBuildClicks >= 10) {
                    usbFinish(false, "版本号已点 $usbBuildClicks 次开发者模式仍未开启"); return
                }
                val buildLabels = listOf("版本号", "内部版本号", "编译编号", "版本號", "內部版本號",
                    "Build 号", "构建号", "构建编号", "構建號", "構建編號",
                    "Build number", "Build Number")
                // 标题变体未收录时按本机 Build.DISPLAY 值定位同一行
                // （关于页 Build 号下方的 UQ1A... release-keys 即此值）。
                val buildNode = findText(buildLabels) ?: nodes.firstOrNull { n ->
                    n.isVisibleToUser && n.isEnabled && Build.DISPLAY.isNotBlank() &&
                        texts(n).any { compactText(it) == compactText(Build.DISPLAY) }
                }
                if (buildNode != null) {
                    clickBuildFast(clickableAncestor(buildNode) ?: buildNode)
                    return
                }
                // 关于页子页导航（三星软件信息/小米版本信息等），每标签只点一次
                val navLabels = listOf("软件信息", "软件版本信息", "版本信息", "系统信息",
                    "关于手机", "关于本机", "关于设备", "Software information",
                    "About phone", "About device")
                for (label in navLabels) {
                    if (label in usbNavClicked) continue
                    val n = findText(listOf(label)) ?: continue
                    usbNavClicked.add(label)
                    Diag.log("[ADB] 无障碍开启 USB 调试：关于页面导航「$label」")
                    if (clickFound(n, label, verify = { true }, after = {})) return
                }
            } else {
                // 确认弹窗优先：允许 USB 调试？确定/允许/OK，取消永不点
                val confirmHit = windowTexts.any {
                    it.contains("允许 USB 调试") || it.contains("允許 USB 調試") ||
                        it.contains("Allow USB debugging", true)
                }
                if (confirmHit) {
                    val btn = findText(listOf("确定", "確定", "允许", "允許", "OK"))
                    if (btn != null && clickFound(btn, "USB调试确认",
                            verify = { usbDebugOn() }, after = {})) return
                }
                // USB 调试行几何识别：标题紧凑匹配（USB调试/USB 调试
                // 都认，排除无线/安全设置与长摘要），再按同行 Y 几何
                // 关联右侧开关节点。旧逻辑靠开关祖先行子树文案 2..6
                // 条关联，行文案超限/标题无空格就识别不到，行滑动
                // 经过也点不中。bounds 在屏内即认，不要求 isVisible
                // （高亮滚动中半行可见时该标记可能为 false）。
                val (screenW, screenH) = realScreenSize()
                fun boundsOf(n: AccessibilityNodeInfo): Rect {
                    val r = Rect(); n.getBoundsInScreen(r); return r
                }
                fun onScreen(r: Rect): Boolean =
                    r.width() > 0 && r.height() > 0 &&
                        r.bottom > 0 && r.top < screenH && r.right > 0 && r.left < screenW
                fun isUsbTitle(t: String): Boolean {
                    val c = compactText(t)
                    if (listOf("无线", "無線", "安全设置", "安全設置")
                            .any { c.contains(it) }) return false
                    if (c.contains("wireless", true) ||
                        c.contains("securitysettings", true)) return false
                    return c == "USB调试" || c == "USB調試" ||
                        c.equals("USBdebugging", true) ||
                        (c.startsWith("USB调试") && c.length <= 10) ||
                        (c.startsWith("USB調試") && c.length <= 10) ||
                        (c.startsWith("USBdebugging", true) && c.length <= 16)
                }
                val titles = nodes.filter { n ->
                    texts(n).any { isUsbTitle(it) } && onScreen(boundsOf(n))
                }.sortedBy { boundsOf(it).height() }
                for (title in titles) {
                    val tr = boundsOf(title)
                    // 标题祖先行：向上取高度合理的最宽行 bounds，
                    // 开关在行右端；祖先扩到整列表（过高）即停
                    var rowRect = tr
                    var cur: AccessibilityNodeInfo? = title.parent
                    var depth = 0
                    while (cur != null && depth < 5) {
                        val r = boundsOf(cur)
                        if (r.height() > screenH * 0.3) break
                        if (r.width() >= rowRect.width() && r.height() >= tr.height()) rowRect = r
                        cur = cur.parent; depth++
                    }
                    if (UsbDebugEnablePolicy.legacy(Build.VERSION.SDK_INT)) {
                        usbRowRecognized = true
                    }
                    val sw = nodes.filter { n ->
                        n.isCheckable && !n.isChecked && n.isEnabled &&
                            onScreen(boundsOf(n))
                    }.map { it to boundsOf(it) }
                        .filter { (_, r) ->
                            // 同行：开关中心 Y 落标题行范围内、X 在标题右侧
                            r.centerY() in (rowRect.top - tr.height() / 2)..
                                (rowRect.bottom + tr.height() / 2) &&
                                r.centerX() > tr.centerX()
                        }
                        .minByOrNull { (_, r) ->
                            kotlin.math.abs(r.centerY() - rowRect.centerY())
                        }?.first
                    if (usbSwitchClicks >= 3) {
                        usbFinish(false, "USB 调试行已点 $usbSwitchClicks 次仍未开启"); return
                    }
                    if (UsbDebugEnablePolicy.legacy(Build.VERSION.SDK_INT)) {
                        // 每页停稳扫描：页面签名连续不变才下结论。
                        // 滑动经过时只等停稳，不点击、不继续滑动
                        if (!usbLegacyPageSettled(usbPageSignature(nodes))) {
                            scheduleUsbLegacyRescan()
                            return
                        }
                        // 几何识别确认：标题精确匹配（isUsbTitle）+
                        // 同行右侧未开开关+整行/开关完全可见，缺一
                        // 不点、不猜行右端位置；半行只小步调整后复扫
                        val sr = sw?.let { boundsOf(it) }
                        if (sw == null || sr == null ||
                            !UsbDebugEnablePolicy.rowFullyVisible(
                                rowRect.top, rowRect.bottom, screenH) ||
                            !UsbDebugEnablePolicy.rowFullyVisible(
                                sr.top, sr.bottom, screenH)) {
                            val scrollable = nodes.filter {
                                it.isScrollable && it.isVisibleToUser
                            }.maxByOrNull {
                                val r = Rect(); it.getBoundsInScreen(r)
                                r.width().toLong() * r.height().toLong()
                            }
                            if (scrollable == null ||
                                usbLegacyPartialScrolls >=
                                    UsbDebugEnablePolicy.PARTIAL_ROW_MAX) {
                                usbFinish(false,
                                    "USB 调试行已识别但开关未几何确认")
                                return
                            }
                            val action = if (rowRect.top < 0 ||
                                (sr != null && sr.top < 0)) {
                                UsbDebugEnablePolicy.PageAction.SCROLL_UP
                            } else {
                                UsbDebugEnablePolicy.PageAction.SCROLL_DOWN
                            }
                            if (!scrollUsbLegacyPage(
                                    scrollable, action,
                                    UsbDebugEnablePolicy.PARTIAL_ROW_SCROLL_PERCENT,
                                    usbLegacyPageSignature, partial = true)) {
                                usbFinish(false, "USB 调试行小步调整滑动失败")
                            }
                            return
                        }
                        // 页面已停稳后行 bounds 再短暂稳定才点
                        val nowMs = android.os.SystemClock.elapsedRealtime()
                        if (usbRowBounds != rowRect) {
                            usbRowBounds = Rect(rowRect)
                            usbRowStableSince = nowMs
                        }
                        if (nowMs - usbRowStableSince <
                            UsbDebugEnablePolicy.ROW_STABLE_MS) {
                            mainHandler.postDelayed(
                                { if (usbDebugArmed()) tryUsbDebugStep() }, 150)
                            return
                        }
                        Diag.log("[ADB] 无障碍开启 USB 调试几何识别 USB 行：" +
                            "标题 bounds=$tr 行 bounds=$rowRect 开关 bounds=$sr")
                        if (!clickUsbLegacyRow(title, sw, rowRect, sr)) {
                            mainHandler.postDelayed(
                                { if (usbDebugArmed()) tryUsbDebugStep() }, 400)
                        }
                        return
                    }
                    val before = usbSwitchClicks
                    if (sw != null) {
                        val sr = boundsOf(sw)
                        Diag.log("[ADB] 无障碍开启 USB 调试识别 USB 行：标题 bounds=$tr " +
                            "行 bounds=$rowRect 开关 bounds=$sr 几何点=(${sr.centerX()},${sr.centerY()})")
                        // 旧版开关节点 ACTION_CLICK 被拒（实测
                        // nodeOk=false），整行节点点击即切换开关；
                        // 新版保持点开关节点原路径
                        val clickTarget =
                            if (UsbDebugEnablePolicy.clickRowNode(Build.VERSION.SDK_INT))
                                title else sw
                        if (clickFound(clickTarget, "USB调试开关",
                                verify = { usbDebugOn() ||
                                    runCatching { sw.refresh(); sw.isChecked }
                                        .getOrDefault(false) },
                                after = { usbSwitchClicks = before + 1 },
                                point = sr.centerX() to sr.centerY())) return
                    } else {
                        // 开关节点不可见/非 checkable 变体：点行右端
                        // 开关几何位置，不点行中心（中心可能落摘要区）
                        val px = rowRect.right - maxOf(48, rowRect.height() / 2)
                        val py = rowRect.centerY()
                        Diag.log("[ADB] 无障碍开启 USB 调试识别 USB 行（无开关节点）：" +
                            "标题 bounds=$tr 行 bounds=$rowRect 几何点=($px,$py)")
                        if (clickFound(title, "USB调试行开关位置",
                                verify = { usbDebugOn() },
                                after = { usbSwitchClicks = before + 1 },
                                point = px to py)) return
                    }
                    // 节流未真点：不再扫其他标题，等下次扫描
                    scheduleUsbDebugAttempts(); return
                }
                // 落在设置首页/系统页只记录，扫完其他设置窗再重发
                // 高亮（另一窗可能已是开发者选项 USB 行）
                if (findText(listOf("开发者选项", "開發者選項", "Developer options")) != null) {
                    sawDevRow = true
                }
            }
            // 开发者选项阶段本窗未识别 USB 行：继续扫其他设置窗，
            // 全部扫完仍无才在循环后重发高亮，不滑动找行把高亮
            // 行滚出屏幕
            if (wantStage == "dev") continue
            // 关于页目标不在可见区：向下滚找 Build 号行，限次
            val scrollable = nodes.firstOrNull { it.isScrollable && it.isVisibleToUser }
            if (scrollable != null && usbScrolls < 8) {
                usbScrolls++
                var ok = runCatching {
                    scrollable.performAction(AccessibilityNodeInfo.ACTION_SCROLL_FORWARD)
                }.getOrDefault(false)
                if (!ok && Build.VERSION.SDK_INT >= 24) {
                    // 滚动动作无效：按可滚区域 bounds 几何上滑手势
                    val rect = Rect(); scrollable.getBoundsInScreen(rect)
                    if (rect.width() > 0 && rect.height() > 0) {
                        val path = Path().apply {
                            moveTo(rect.centerX().toFloat(), (rect.top + rect.height() * 0.75f))
                            lineTo(rect.centerX().toFloat(), (rect.top + rect.height() * 0.25f))
                        }
                        ok = dispatchGesture(GestureDescription.Builder()
                            .addStroke(GestureDescription.StrokeDescription(path, 0, 300)).build(),
                            null, null)
                    }
                }
                Diag.log("[ADB] 无障碍开启 USB 调试：目标未可见，向下滚动第 $usbScrolls 次（ok=$ok，阶段=$wantStage）")
                scheduleUsbDebugAttempts()
                return
            }
            if (android.os.SystemClock.elapsedRealtime() - usbMissLoggedAt > 4_000) {
                usbMissLoggedAt = android.os.SystemClock.elapsedRealtime()
                val cand = nodes.filter { it.isVisibleToUser && (texts(it).isNotEmpty() || it.isCheckable) }
                    .take(20).joinToString("; ") { n ->
                        val rect = Rect(); n.getBoundsInScreen(rect)
                        "${texts(n).joinToString("/").take(24)}@" +
                            "${n.className?.toString()?.substringAfterLast('.')} bounds=$rect" +
                            " center=(${rect.centerX()},${rect.centerY()})" +
                            (if (n.isCheckable) " 可勾 checked=${n.isChecked}" else "")
                    }
                Diag.log("[ADB] 无障碍开启 USB 调试未定位目标（阶段=$wantStage，包=$pkg，" +
                    "候选位置=$cand）")
            }
        }
        // 全部设置窗扫完仍未确认 USB 行：新版等高亮落定重扫，
        // 落在设置首页 1.5 秒/高亮后 5 秒仍无行则同主页按钮
        // 触发重发高亮跳转（限 2 次）；仍无判定开发者模式实际
        // 未开。旧版（SDK≤28）逐页慢速滑动识别：当前页停稳
        // 扫描后才滑下一页，先向上扫到顶部，再向下扫到底部，
        // 不快速滑到底、不靠高亮定位
        if (sawSettings && wantStage == "dev" && usbPageOpenedAt > 0) {
            val elapsed = android.os.SystemClock.elapsedRealtime() - usbPageOpenedAt
            val sdk = Build.VERSION.SDK_INT
            if (UsbDebugEnablePolicy.pageSearch(sdk) && devModeOn()) {
                val scrollable = legacyDevScrollable
                if (scrollable == null) {
                    val waitStart = if (usbDevPageSeenAt > 0)
                        usbDevPageSeenAt else usbPageOpenedAt
                    if (UsbDebugEnablePolicy.pageWaitExpired(
                            sdk,
                            android.os.SystemClock.elapsedRealtime() - waitStart)) {
                        usbFinish(false, "开发者选项页未识别，无法逐页查找")
                    } else {
                        mainHandler.postDelayed(
                            { if (usbDebugArmed()) tryUsbDebugStep() }, 500)
                    }
                    return
                }
                if (!usbLegacyPageSettled(legacyDevSignature)) {
                    scheduleUsbLegacyRescan()
                    return
                }
                val moved = if (usbLegacyPageMovePending) {
                    legacyDevSignature != usbLegacyPageBeforeSignature
                } else {
                    true
                }
                usbLegacyPageMovePending = false
                val action = UsbDebugEnablePolicy.nextPageAction(
                    sdk, usbLegacyPagePhase, moved,
                    usbLegacyPageUpScrolls, usbLegacyPageDownScrolls)
                if (action == UsbDebugEnablePolicy.PageAction.DONE) {
                    usbFinish(false,
                        "逐页慢速查找未定位 USB 调试行" +
                            "（向上 $usbLegacyPageUpScrolls 页，" +
                            "向下 $usbLegacyPageDownScrolls 页）")
                    return
                }
                if (!scrollUsbLegacyPage(
                        scrollable, action,
                        UsbDebugEnablePolicy.PAGE_SCROLL_PERCENT,
                        legacyDevSignature)) {
                    usbFinish(false, "开发者选项逐页滑动失败")
                }
                return
            }
            if (usbHighlightRetries < 2 && ((sawDevRow && elapsed > 1_500) || elapsed > 5_000)) {
                usbHighlightRetries++
                openDevHighlight("全部设置窗未识别 USB 行，第 $usbHighlightRetries 次")
            } else if (usbHighlightRetries >= 2 && !usbForceAboutUsed && elapsed > 5_000) {
                if (UsbDebugEnablePolicy.forceAboutAllowed(sdk, devModeOn(), usbRowRecognized)) {
                    forceAboutFallback("高亮后始终未扫描到 USB 项")
                } else {
                    usbFinish(false, "开发者模式已开启但 USB 调试行未定位")
                }
            } else {
                scheduleUsbDebugAttempts()
            }
            return
        }
        // 系统设置窗始终没出现：旧逻辑静默重扫到一键授权 45 秒
        // 超时判失败（实测开发者模式未开却直接高亮开发者选项，
        // 进不去）。开发者选项阶段判定实际未开启，转关于页连点
        // Build 号开启后再高亮 USB 项；关于页未出现限次重开，
        // 仍不出现明确判失败，不再静默等超时。
        if (!sawSettings && usbPageOpenedAt > 0 &&
            android.os.SystemClock.elapsedRealtime() - usbPageOpenedAt > 4_000) {
            if (wantStage == "dev" && !usbForceAboutUsed &&
                UsbDebugEnablePolicy.forceAboutAllowed(
                    Build.VERSION.SDK_INT, devModeOn(), usbRowRecognized)) {
                forceAboutFallback("开发者选项页未出现")
            } else if (usbPageRetries < 2) {
                usbPageRetries++
                usbOpenedPage = false
                Diag.log("[ADB] 无障碍开启 USB 调试：系统页面未出现" +
                    "（阶段=$wantStage），第 $usbPageRetries 次重开")
                cancelUsbDebugAttempts(keepExpiry = true)
                scheduleUsbDebugAttempts()
            } else {
                usbFinish(false, "系统页面未出现（阶段=$wantStage）")
            }
        }
    }

    // ---------- 悬浮窗授权列表自动进入本应用页 ----------
    // Android 11+ 公开 intent 忽略 package URI 强制进列表；武装后在列表里点本应用行，
    // 直达开关页（截图页）。只导航不点开关，授予与否仍由用户决定。

    private val overlayRunnables = ArrayList<Runnable>()
    private var overlayExpiry: Runnable? = null
    private var overlayAttemptsPending = 0
    private var overlayInProgress = false
    private var overlayMatched = false
    private var overlayFailLogged = false

    private fun scheduleOverlaySettingsAttempts() {
        if (overlayAttemptsPending > 0 || overlayInProgress) return
        for (delayMs in longArrayOf(300, 800, 1500, 3000, 5000, 8000, 12000)) {
            lateinit var r: Runnable
            overlayAttemptsPending++
            r = Runnable {
                overlayRunnables.remove(r)
                overlayAttemptsPending--
                if (!overlaySettingsArmed()) return@Runnable
                runCatching { tryOpenOverlayAppPage() }
                    .onFailure { Diag.log("[权限] 无障碍进入悬浮窗本应用页异常：${it.javaClass.simpleName}") }
            }
            overlayRunnables.add(r)
            mainHandler.postDelayed(r, delayMs)
        }
        if (overlayExpiry != null) return
        lateinit var expiry: Runnable
        expiry = Runnable {
            overlayExpiry = null
            if (!overlayMatched && !overlayInProgress) {
                Diag.log("[权限] 无障碍进入悬浮窗本应用页：15 秒内未识别到列表，请手动选择本应用")
            }
            overlayMatched = false
            overlayFailLogged = false
        }
        overlayExpiry = expiry
        mainHandler.postDelayed(expiry, 15_500)
    }

    private fun cancelOverlaySettingsAttempts() {
        overlayRunnables.forEach { mainHandler.removeCallbacks(it) }
        overlayRunnables.clear()
        overlayAttemptsPending = 0
        overlayExpiry?.let { mainHandler.removeCallbacks(it) }
        overlayExpiry = null
        overlayInProgress = false
    }

    private fun tryOpenOverlayAppPage() {
        if (overlayInProgress) return
        val appLabel = runCatching {
            packageManager.getApplicationLabel(applicationInfo).toString().trim()
        }.getOrDefault("")
        if (appLabel.isEmpty()) return
        for (r in candidateRoots().sortedByDescending { it.active }) {
            val pkg = r.node.packageName?.toString() ?: continue
            if (pkg == packageName || !pkg.contains("settings")) continue
            var titleHit = false
            var detailHit = false
            var appNode: AccessibilityNodeInfo? = null
            var scrollable: AccessibilityNodeInfo? = null
            val queue = ArrayDeque<AccessibilityNodeInfo>()
            queue.add(r.node)
            var visited = 0
            while (queue.isNotEmpty() && visited < 2000) {
                visited++
                val n = queue.removeFirst()
                if (scrollable == null && n.isScrollable && n.isVisibleToUser) scrollable = n
                val text = (n.text ?: n.contentDescription)?.toString()?.trim().orEmpty()
                if (text.isNotEmpty()) {
                    if (listOf("显示在其他应用的上层", "显示在其他应用上层", "在其他应用上层显示",
                            "允许显示在其他应用的上层").any { text.contains(it) } ||
                        listOf("Display over other apps", "Draw over other apps", "Appear on top",
                            "Allow display over other apps", "Allow drawing over other apps")
                            .any { text.contains(it, ignoreCase = true) }
                    ) titleHit = true
                    if (text.contains("允许显示在其他应用的上层") ||
                        text.contains("Allow display over other apps", ignoreCase = true) ||
                        text.contains("Allow drawing over other apps", ignoreCase = true)
                    ) detailHit = true
                    if (appNode == null && text.equals(appLabel, ignoreCase = true) && n.isVisibleToUser) {
                        appNode = n
                    }
                }
                for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
            }
            if (!titleHit) continue
            // 已在本应用开关页（旧系统直达/用户已点进）：不点开关，直接解除武装
            if (detailHit && appNode != null) {
                overlayMatched = true
                disarmOverlaySettingsAutoClick()
                Diag.log("[权限] 已直达悬浮窗本应用页")
                return
            }
            val target0 = appNode
            if (target0 == null) {
                // 本应用不在当前可见行：向下滚列表，剩余尝试继续找
                scrollable?.performAction(AccessibilityNodeInfo.ACTION_SCROLL_FORWARD)
                continue
            }
            overlayMatched = true
            overlayInProgress = true
            val target = clickableAncestor(target0) ?: target0
            val tb = Rect(); target.getBoundsInScreen(tb)
            Diag.log("[权限] 无障碍悬浮窗列表定位本应用行 bounds=$tb center=(${tb.centerX()},${tb.centerY()})")
            clickNodeAsync(target) { ok ->
                overlayInProgress = false
                if (ok) {
                    disarmOverlaySettingsAutoClick()
                    Diag.log("[权限] 无障碍已从悬浮窗列表进入本应用页")
                } else if (!overlayFailLogged) {
                    overlayFailLogged = true
                    Diag.log("[权限] 无障碍进入悬浮窗本应用页失败，继续重试/请手动选择本应用")
                }
            }
            return
        }
    }

    /** 在节点及其子树里找 checkable 节点（读已勾状态，防二次切换取消） */
    private fun findCheckable(node: AccessibilityNodeInfo): AccessibilityNodeInfo? {
        if (node.isCheckable) return node
        val queue = ArrayDeque<AccessibilityNodeInfo>()
        queue.add(node)
        var visited = 0
        while (queue.isNotEmpty() && visited < 50) {
            visited++
            val n = queue.removeFirst()
            if (n.isCheckable) return n
            for (i in 0 until n.childCount) n.getChild(i)?.let { queue.add(it) }
        }
        // 文字行本身不可勾时，checkable 可能在父行下
        return node.parent?.let { p ->
            for (i in 0 until p.childCount) {
                p.getChild(i)?.let { if (it.isCheckable) return it }
            }
            null
        }
    }

    /** 节点本身不可点时向上找可点父节点（复选框文字常挂在可点行上）；拒绝爬到全屏容器 */
    private fun clickableAncestor(node: AccessibilityNodeInfo): AccessibilityNodeInfo? {
        var cur: AccessibilityNodeInfo? = node
        var depth = 0
        val (sw, sh) = realScreenSize()
        while (cur != null && depth < 4) {
            if (cur.isClickable || cur.isCheckable) {
                val rect = Rect()
                cur.getBoundsInScreen(rect)
                if (rect.width() > sw * 0.9 && rect.height() > sh * 0.5) return null
                return cur
            }
            cur = cur.parent
            depth++
        }
        return null
    }

    /** 优先无障碍点击；失败用手势，手势以完成/取消回调为准，不预记成功 */
    private fun clickNodeAsync(node: AccessibilityNodeInfo, done: (Boolean) -> Unit) {
        if (runCatching { node.performAction(AccessibilityNodeInfo.ACTION_CLICK) }.getOrDefault(false)) {
            done(true)
            return
        }
        val rect = Rect()
        node.getBoundsInScreen(rect)
        if (rect.width() <= 0 || rect.height() <= 0) { done(false); return }
        clickPointAsync(rect.centerX(), rect.centerY(), done)
    }

    /** 手势点击屏幕坐标；回调以完成/取消为准，3 秒无回调按失败（见 clickNodeAsync 注释） */
    private fun clickPointAsync(x: Int, y: Int, done: (Boolean) -> Unit) {
        if (Build.VERSION.SDK_INT < 24) { done(false); return }
        val path = Path().apply { moveTo(x.toFloat(), y.toFloat()) }
        val gd = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0, 50)).build()
        // 手势回调可能永不返回（模拟器/ROM 异常）：3 秒超时按失败回调，
        // 否则 inProgress 卡死、后续尝试全被挡且到期日志也不出，表现为弹窗没反应
        var finished = false
        lateinit var timeout: Runnable
        val finish = { ok: Boolean ->
            if (!finished) {
                finished = true
                mainHandler.removeCallbacks(timeout)
                done(ok)
            }
        }
        timeout = Runnable {
            Diag.log("[权限] 无障碍手势点击回调超时（3 秒），按失败重试")
            finish(false)
        }
        mainHandler.postDelayed(timeout, 3000)
        val accepted = dispatchGesture(gd, object : GestureResultCallback() {
            override fun onCompleted(gestureDescription: GestureDescription?) { finish(true) }
            override fun onCancelled(gestureDescription: GestureDescription?) { finish(false) }
        }, mainHandler)
        if (!accepted) finish(false)
    }

    companion object {
        @Volatile var instance: BbAccessibilityService? = null

        /** 屏幕采集自动确认武装截止（elapsedRealtime）；0=未武装 */
        @Volatile private var screenConsentArmedUntil = 0L

        /** 开机自启/覆盖升级拉起屏幕采集授权前调用（唯一允许入口，见 MainActivity）：
         *  之后 20 秒内出现的系统弹窗由无障碍自动确认。手动/服务端触发不调用。 */
        /** 本轮无障碍已确认点中开始（ScreenConsentAuto 编排等结果用） */
        @Volatile var screenConsentConfirmedFlag = false
            private set

        /** 本轮已识别到本应用采集弹窗（区分弹窗未出现就被取消与点中失败） */
        @Volatile var screenConsentMatchedFlag = false
            private set

        fun armScreenConsentAutoClick() {
            screenConsentConfirmedFlag = false
            screenConsentMatchedFlag = false
            screenConsentArmedUntil = android.os.SystemClock.elapsedRealtime() + 30_000
            // 弹窗可能已在前台（如重复拉起）：已连接时立即排一次尝试；
            // 先清旧排程/状态，避免上一轮到期日志误报本轮
            instance?.let {
                it.cancelScreenConsentAttempts()
                it.screenConsentCheckboxDone = false
                it.screenConsentMatched = false
                it.screenConsentConfirmed = false
                it.screenConsentGestureLogged = false
                it.screenConsentFailLogged = false
                it.screenConsentMissSummary = ""
                it.screenConsentMissLogged = false
                it.scheduleScreenConsentAttempts()
            }
        }

        fun disarmScreenConsentAutoClick() {
            screenConsentArmedUntil = 0L
            instance?.cancelScreenConsentAttempts()
        }

        private fun screenConsentArmed(): Boolean =
            screenConsentArmedUntil > android.os.SystemClock.elapsedRealtime()


        /** 一键授权自动点击武装截止（elapsedRealtime）；0=未武装 */
        @Volatile private var grantArmedUntil = 0L

        /** 当前活动窗口包名（无障碍未绑定为 null）：一键授权完成
         *  判定用户停在设置页还是已回桌面/来源应用 */
        fun grantBack() { instance?.performGlobalAction(GLOBAL_ACTION_BACK) }

        /** 直接回桌面（不回上一页/来源应用）：一键授权任务完成用 */
        fun goHome(): Boolean =
            instance?.performGlobalAction(GLOBAL_ACTION_HOME) == true

        fun activePackage(): String? = instance?.let {
            runCatching { it.rootInActiveWindow?.packageName?.toString() }.getOrNull()
        }

        @Volatile private var grantTargetId = ""

        fun armGrantAutoClick(id: String = "") {
            if (id.isNotEmpty() && id != grantTargetId) {
                grantTargetId = id
                // 新项重置说明弹窗阶段/点击去重/未定位节流，上一项
                // 或上一轮的 stage 不带入本项
                instance?.let {
                    it.grantExplainStage.remove(id)
                    it.grantLastClick.keys.removeAll { k -> k.startsWith("$id|") }
                    it.grantMissSig = ""
                    it.grantScrolls = 0
                }
            }
            grantArmedUntil = android.os.SystemClock.elapsedRealtime() + 120_000
            // 旧版开关项（车机安装未知应用实测）：首轮多项在前，
            // 尝试排期是上一项武装时排的、间隔已拉长到数秒，设置
            // 应用冷启动页面就绪时扫描已稀疏，点击落空后等很久
            // 才重试，整项卡到超时；任务完成后二轮设置已热、项
            // 少，反而顺利。武装本项时取消旧排期重新排密尝试。
            // 只限 SDK 26–27 开关项，其他版本/目标排期不变。
            if (LegacyGrantSwitch.isSwitchRow(Build.VERSION.SDK_INT, id)) {
                instance?.cancelGrantAttempts()
            }
            instance?.scheduleGrantAttempts()
        }

        fun disarmGrantAutoClick() {
            grantArmedUntil = 0L
            grantTargetId = ""
            instance?.cancelGrantAttempts()
        }

        /** 电池优化弹窗仍在（无障碍未绑定为 false） */
        fun batteryDialogPresent(): Boolean =
            runCatching { instance?.batteryDialogPresentInternal() }.getOrNull() ?: false

        private fun grantArmed(): Boolean =
            grantArmedUntil > android.os.SystemClock.elapsedRealtime()


        /** 无障碍开启 USB 调试武装截止（elapsedRealtime）；0=未武装 */
        @Volatile private var usbDebugArmedUntil = 0L

        /** ADB 未开启且无障碍已绑定时调用：55 秒内走完开发者模式
         *  检测/关于页点版本号/开发者选项开 USB 调试/确认弹窗。
         *  pageOpened=true 表示调用方已用高亮 intent 打开开发者
         *  选项，状态机不再重开。未绑定返回 false。 */
        fun armUsbDebugAutoEnable(pageOpened: Boolean = false): Boolean {
            val svc = instance ?: return false
            // 武装窗须长于 expiry：旧值武装 40 秒、expiry 42 秒才
            // 检查 usbDebugArmed()，恒为 false，超时永不判失败、
            // 无日志（实测静默等满一键授权 45 秒）
            usbDebugArmedUntil = android.os.SystemClock.elapsedRealtime() + 60_000
            svc.mainHandler.post {
                svc.cancelUsbDebugAttempts()
                svc.usbStage = if (pageOpened) "dev" else ""
                svc.usbOpenedPage = pageOpened
                svc.usbPageOpenedAt = if (pageOpened)
                    android.os.SystemClock.elapsedRealtime() else 0L
                svc.usbBuildClicks = 0
                svc.usbScrolls = 0
                svc.usbSwitchClicks = 0
                svc.usbHighlightRetries = 0
                svc.usbForceAbout = false
                svc.usbForceAboutUsed = false
                svc.usbPageRetries = 0
                svc.usbRowRecognized = false
                svc.resetUsbLegacyPageSearch()
                svc.usbDevPageSeenAt = 0L
                // 调用方已打开开发者选项时旧版从当前页逐页慢速
                // 查找，不再重发高亮快速滚动；新版路径不变
                svc.usbNavClicked.clear()
                lateinit var expiry: Runnable
                expiry = Runnable {
                    svc.usbExpiry = null
                    if (usbDebugArmed() && !svc.usbDebugOn()) {
                        svc.usbFinish(false, "55 秒超时")
                    }
                }
                svc.usbExpiry = expiry
                svc.mainHandler.postDelayed(expiry, 55_000)
                svc.scheduleUsbDebugAttempts()
            }
            return true
        }

        fun disarmUsbDebugAutoEnable() {
            usbDebugArmedUntil = 0L
            instance?.cancelUsbDebugAttempts()
        }

        private fun usbDebugArmed(): Boolean =
            usbDebugArmedUntil > android.os.SystemClock.elapsedRealtime()

        /** 悬浮窗列表自动进入武装截止（elapsedRealtime）；0=未武装 */
        @Volatile private var overlayArmedUntil = 0L

        /** 打开悬浮窗授权前调用：之后 15 秒内列表出现时由无障碍点进本应用页 */
        fun armOverlaySettingsAutoClick() {
            overlayArmedUntil = android.os.SystemClock.elapsedRealtime() + 15_000
            instance?.let {
                it.cancelOverlaySettingsAttempts()
                it.overlayMatched = false
                it.overlayFailLogged = false
                it.scheduleOverlaySettingsAttempts()
            }
        }

        fun disarmOverlaySettingsAutoClick() {
            overlayArmedUntil = 0L
            instance?.cancelOverlaySettingsAttempts()
        }

        private fun overlaySettingsArmed(): Boolean =
            overlayArmedUntil > android.os.SystemClock.elapsedRealtime()

        /** 单个安装目标武装：多软件下发时每目标独立武装窗/状态，
         *  后续 arm 不覆盖前一个的完成页监听。 */
        class InstallArm(val pkg: String, val label: String, val gen: Int) {
            @Volatile var armedUntil = android.os.SystemClock.elapsedRealtime() + 60_000
            @Volatile var inProgress = false
            @Volatile var matched = false
            @Volatile var confirmed = false
            @Volatile var confirmedAt = 0L
            @Volatile var failLogged = false
            @Volatile var missSummary = ""
        }

        private val installTargets = ArrayList<InstallArm>()
        private var installGeneration = 0
        private val installLock = Any()

        private fun installTargetsSnapshot(): List<InstallArm> =
            synchronized(installLock) { ArrayList(installTargets) }

        private fun installTargetAlive(gen: Int): Boolean =
            synchronized(installLock) { installTargets.any { it.gen == gen } }

        /** 拉起安装确认界面前调用（Pushes 唯一入口）：之后 60 秒内出现的
         *  目标应用安装器弹窗由无障碍自动点确认、成功页点完成。同包重武装
         *  替换旧目标（桥接晚点），不同包并存。状态变更统一投主线程。 */
        fun armInstallAutoClick(pkg: String, label: String) {
            if (instance?.let { !Watchdogs.enabled(it, Watchdogs.SILENT_INSTALL) } == true) return
            val arm = synchronized(installLock) {
                installTargets.removeAll { it.pkg == pkg }
                InstallArm(pkg, label, ++installGeneration).also { installTargets.add(it) }
            }
            instance?.let { svc ->
                svc.mainHandler.post {
                    if (!installTargetAlive(arm.gen)) return@post
                    svc.scheduleInstallAttempts()
                    runCatching { svc.tryAutoConfirmInstallAll() }
                }
            }
        }

        /**
         * 安装已成功（Pushes INSTALLED）后补/续武装等完成页点完成：
         * arm 可能已在长安装中到期解除，完成页却刚出现。已有目标只续窗，
         * 无目标新建已确认武装（只点完成/删除，不再点确认）。
         */
        fun renewInstallArmForDone(pkg: String, label: String) {
            if (instance?.let { !Watchdogs.enabled(it, Watchdogs.SILENT_INSTALL) } == true) return
            val now = android.os.SystemClock.elapsedRealtime()
            val arm = synchronized(installLock) {
                installTargets.firstOrNull { it.pkg == pkg }?.also {
                    it.confirmed = true
                    if (it.confirmedAt == 0L) it.confirmedAt = now
                    it.armedUntil = now + 60_000
                } ?: InstallArm(pkg, label, ++installGeneration).also {
                    it.confirmed = true
                    it.confirmedAt = now
                    installTargets.add(it)
                }
            }
            instance?.let { svc ->
                svc.mainHandler.post {
                    if (!installTargetAlive(arm.gen)) return@post
                    svc.scheduleInstallAttempts()
                    runCatching { svc.tryAutoConfirmInstallAll() }
                }
            }
        }

        /** 安装自动确认武装状态快照（静默链等待/诊断心跳用）：
         *  armed=武装窗内，matched=已识别目标弹窗，confirmed=已点中
         *  确认且复核弹窗消失，missSummary=最近一次未命中扫描摘要。 */
        data class InstallArmState(
            val armed: Boolean,
            val matched: Boolean,
            val confirmed: Boolean,
            val missSummary: String,
        )

        fun installArmState(pkg: String): InstallArmState? =
            synchronized(installLock) {
                installTargets.firstOrNull { it.pkg == pkg }?.let {
                    InstallArmState(
                        armed = it.armedUntil > android.os.SystemClock.elapsedRealtime(),
                        matched = it.matched,
                        confirmed = it.confirmed,
                        missSummary = it.missSummary,
                    )
                }
            }

        /** 解除武装；pkg 非空只移除该目标（gen 非空再限代次），
         *  pkg 空全清（看门狗关）。其余目标监听不受影响。 */
        fun disarmInstallAutoClick(pkg: String? = null, gen: Int? = null) {
            synchronized(installLock) {
                if (pkg == null) installTargets.clear()
                else installTargets.removeAll { it.pkg == pkg && (gen == null || it.gen == gen) }
            }
            instance?.let { svc ->
                svc.mainHandler.post {
                    if (installArmed()) svc.scheduleInstallAttempts()
                    else svc.cancelInstallAttempts()
                }
            }
        }

        /** 安装取消时关确认页（见实例方法）；无障碍未绑定返回 false，
         *  调用方靠放弃会话/删包/撤销授权保证迟到确认装不上。 */
        fun dismissInstallConfirm(label: String, pkg: String): Boolean =
            instance?.dismissInstallConfirm(label, pkg) == true

        // 卸载自动确认武装（单目标，批量卸载逐个武装）：静默安装看门狗
        // 关时不武装；删除设备卸载自身为显式指令，force 时不受看门狗拦截。
        @Volatile private var uninstallPkg = ""
        @Volatile private var uninstallLabel = ""
        @Volatile private var uninstallArmedUntil = 0L
        @Volatile private var uninstallClicked = false

        fun armUninstallAutoClick(pkg: String, label: String, force: Boolean = false): Boolean {
            if (!force && instance?.let { !Watchdogs.enabled(it, Watchdogs.SILENT_INSTALL) } == true) return false
            uninstallPkg = pkg
            uninstallLabel = label
            uninstallClicked = false
            uninstallArmedUntil = android.os.SystemClock.elapsedRealtime() + 30_000
            instance?.let { svc ->
                svc.mainHandler.post {
                    svc.scheduleUninstallAttempts()
                    runCatching { svc.tryAutoConfirmUninstall() }
                }
            }
            return instance != null
        }

        fun disarmUninstallAutoClick(pkg: String? = null) {
            if (pkg != null && pkg != uninstallPkg) return
            uninstallPkg = ""
            uninstallLabel = ""
            uninstallArmedUntil = 0L
            uninstallClicked = false
            instance?.let { svc -> svc.mainHandler.post { svc.cancelUninstallAttempts() } }
        }

        private fun uninstallArmed(): Boolean =
            uninstallPkg.isNotEmpty() &&
                uninstallArmedUntil > android.os.SystemClock.elapsedRealtime()

        private fun installArmed(): Boolean {
            val now = android.os.SystemClock.elapsedRealtime()
            return synchronized(installLock) { installTargets.any { it.armedUntil > now } }
        }
    }
}
