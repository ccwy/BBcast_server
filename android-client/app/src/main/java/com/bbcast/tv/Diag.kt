package com.bbcast.tv

import android.content.Context
import android.content.SharedPreferences
import android.util.Log
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.ConcurrentHashMap

/**
 * 运行日志（最近 200 条）、各项测试的最近结果，供设备自检页、网页和导出诊断使用。
 * 日志只存内存环形缓冲，客户端与服务端都不落盘，进程/服务端重启即消失。
 *
 * 开关：只控制设备上「诊断日志」入口按钮和诊断窗口是否显示。
 * 默认策略：首次安装隐藏；入网失败时自动显示（方便用户自己导出日志排查）；
 * 入网成功后回到隐藏；服务端在「设备状态」里显式拨动过开关时以服务端为准。
 * 日志本身不受开关影响——始终记录、始终上报，服务端随时能看（隐藏只是让用户看不见这个入口）。
 * 顺序：对外导出一律「最新在上」，设备上的诊断窗口也是最新的排在最前面。
 */
object Diag {
    private const val KEY_UI = "diagUi"
    private const val KEY_SERVER_ON = "diagServerOn"
    private const val KEY_AUTO_SHOWN = "diagAutoShown"
    private const val KEY_FAIL_STREAK = "diagEnrollFailStreak"
    /** 旧版本用的是 diagEnabled（那时是真关日志），升级时沿用用户上次的选择 */
    private const val KEY_LEGACY = "diagEnabled"

    /** 诊断日志保留条数：默认 500，服务端经 DIAG_LOG_LINES 下发后应用并持久化 */
    @Volatile var maxLines: Int = 500
        private set

    @Synchronized
    fun setMaxLines(n: Int) {
        if (n <= 0 || n == maxLines) return
        maxLines = n
        prefs?.edit()?.putInt("diagLogLines", n)?.apply()
        while (lines.size > maxLines) lines.removeFirst()
        log("[诊断] 日志保留条数已设为 $n 条")
    }

    /** 日志序号：状态上报据此判断日志是否有变化，没变化就不重复带 500 行 */
    @Volatile var seq: Long = 0
        private set

    private val lines = ArrayDeque<String>()
    private val time = SimpleDateFormat("HH:mm:ss", Locale.US)
    private var prefs: SharedPreferences? = null

    /** 本进程内最近一次崩溃文本（只内存，重启消失） */
    @Volatile private var crashText: String = ""
    @Volatile private var crashAt: Long = 0L

    /** 设备上是否显示诊断日志入口与窗口：首次安装默认隐藏，入网失败才显示；日志始终记录并上报 */
    @Volatile
    var visible: Boolean = false
        private set

    /** 测试项名称 → 最近一次结果 */
    val results = ConcurrentHashMap<String, String>()

    private val versionLogged = java.util.concurrent.atomic.AtomicBoolean(false)

    /** 客户端版本只上报一次（MainActivity 与 AgentService 启动时都会走到这里，避免连续两条）。 */
    fun logVersionOnce(version: String) {
        if (versionLogged.compareAndSet(false, true)) log("客户端版本 $version")
    }

    private val serverLogged = java.util.concurrent.atomic.AtomicBoolean(false)
    fun logServerOnce(domain: String) {
        if (serverLogged.compareAndSet(false, true)) log(if (domain.isEmpty()) "服务端域名：未内置" else "服务端：$domain")
    }

    /** 初始化：清掉旧版本落盘的日志/崩溃文件残留；日志只内存，崩溃只记 logcat 与内存。 */
    fun init(ctx: Context) {
        prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        // 没有存过（首次安装）→ 隐藏；老版本存过 diagEnabled 的沿用用户上次选择
        // 默认关闭；仅服务端长期开启或入网失败自动显示时为开（状态持久化，重启保持）
        visible = prefs?.getBoolean(KEY_UI, false) ?: false
        maxLines = prefs?.getInt("diagLogLines", 200)?.takeIf { it > 0 } ?: 200
        runCatching { File(ctx.filesDir, "diag.log").delete() }
        runCatching { File(ctx.filesDir, "crash.txt").delete() }
        val system = Thread.getDefaultUncaughtExceptionHandler()!!
        Thread.setDefaultUncaughtExceptionHandler { thread, e ->
            runCatching {
                crashText = "${SimpleDateFormat("MM-dd HH:mm:ss", Locale.US).format(Date())} 线程 ${thread.name}\n" +
                    "异常：${e.javaClass.name}: ${e.message}\n" +
                    "最近日志（最新在上）：\n${recent().takeLast(50).asReversed().joinToString("\n")}\n\n" +
                    Log.getStackTraceString(e)
                crashAt = System.currentTimeMillis()
                Log.e("BBCast", "未捕获异常导致崩溃", e)
            }
            system.uncaughtException(thread, e)
        }
    }

    fun lastCrash(): String = crashText

    fun lastCrashTime(): Long = crashAt

    /** 内存日志尾部（diag_dump 用）；不落盘，重启即空。 */
    fun lastJournal(maxChars: Int = 12000): String =
        recent().joinToString("\n").takeLast(maxChars)

    /**
     * 诊断窗口显示规则：
     * - 默认关闭；
     * - 连续 3 次入网失败自动打开，重新入网成功自动隐藏；
     * - 服务端下发开启后长期开启，直到服务端下发关闭；
     * - 服务端开启期间若出现“入网失败 3 次触发显示 → 重新入网成功”，按自动规则隐藏（长期开启随之解除）。
     */
    private fun applyVisible(on: Boolean, reason: String): Boolean {
        if (on == visible) return false
        visible = on
        prefs?.edit()?.putBoolean(KEY_UI, on)?.apply()
        log(if (on) "[诊断] 已显示设备上的诊断日志入口（$reason）" else "[诊断] 已隐藏设备上的诊断日志入口（$reason，日志仍照常记录并上报）")
        return true
    }

    /** 服务端下发诊断入口开关（长期开启/关闭），返回是否发生变化。 */
    fun setVisible(ctx: Context, on: Boolean): Boolean {
        prefs?.edit()?.putBoolean(KEY_SERVER_ON, on)?.putBoolean(KEY_AUTO_SHOWN, false)?.apply()
        return applyVisible(on, if (on) "服务端指令开启" else "服务端指令关闭")
    }

    /** 入网失败计数：连续 3 次自动打开诊断窗口。 */
    fun onEnrollFailure() = onFailure("入网")

    /** 连接失败计数：与入网共用连续失败计数，连续 3 次自动打开诊断窗口。
     *  此前只有入网失败计数：已入网设备连接/验签一直失败时诊断窗口永不显示。 */
    fun onConnectFailure() = onFailure("连接")

    private fun onFailure(kind: String) {
        val streak = (prefs?.getInt(KEY_FAIL_STREAK, 0) ?: 0) + 1
        prefs?.edit()?.putInt(KEY_FAIL_STREAK, streak)?.apply()
        if (streak >= 3) {
            prefs?.edit()?.putBoolean(KEY_AUTO_SHOWN, true)?.apply()
            applyVisible(true, "连续 $streak 次${kind}失败自动打开")
        }
    }

    /** 入网成功：清失败计数；自动打开的按规则隐藏，服务端长期开启的保持。 */
    fun onEnrollSuccess() = onSuccess("入网")

    /** 连接成功：清失败计数；自动打开的按规则隐藏，服务端长期开启的保持。 */
    fun onConnectSuccess() = onSuccess("连接")

    private fun onSuccess(kind: String) {
        val autoShown = prefs?.getBoolean(KEY_AUTO_SHOWN, false) ?: false
        prefs?.edit()?.putInt(KEY_FAIL_STREAK, 0)?.putBoolean(KEY_AUTO_SHOWN, false)?.apply()
        if (autoShown) {
            // 自动显示周期结束：隐藏并解除服务端长期开启
            prefs?.edit()?.putBoolean(KEY_SERVER_ON, false)?.apply()
            applyVisible(false, "重新${kind}成功自动隐藏")
        } else if (!(prefs?.getBoolean(KEY_SERVER_ON, false) ?: false)) {
            applyVisible(false, "${kind}成功")
        }
    }

    private var lastMsg: String? = null
    private var lastMsgAt = 0L
    private var suppressedDup = 0

    @Synchronized
    fun log(msg: String) {
        // 防刷屏：60 秒内与上一条完全相同的日志合并计数，不逐条记录
        // （每帧发送失败、重复状态等高频同文日志）；出现不同日志时补一条汇总。
        val nowMs = System.currentTimeMillis()
        if (msg == lastMsg && nowMs - lastMsgAt < 60_000) {
            suppressedDup++
            lastMsgAt = nowMs
            return
        }
        if (suppressedDup > 0) {
            val dup = suppressedDup; suppressedDup = 0
            logInternal("[诊断] 上一条相同日志重复 $dup 次已合并（防刷屏）")
        }
        lastMsg = msg; lastMsgAt = nowMs
        logInternal(msg)
    }

    @Synchronized
    private fun logInternal(msg: String) {
        // logcat 与内存日志始终记录，不受设备上入口的显示开关影响；不写任何文件
        Log.i("BBCast", msg)
        val line = "${time.format(Date())} $msg"
        seq++
        lines.addLast(line)
        while (lines.size > maxLines) lines.removeFirst()
    }

    fun result(item: String, value: String) {
        results[item] = value
        log("[$item] $value")
    }

    /** 时间正序（旧→新），上报给服务端时用 */
    @Synchronized
    fun recent(): List<String> = lines.toList()

    /** 最新在上，导出与设备端展示用 */
    @Synchronized
    fun recentNewestFirst(): List<String> = lines.reversed()

    private val keyLines = ArrayDeque<String>()
    private val keyTime = SimpleDateFormat("HH:mm:ss.SSS", Locale.US)

    /** 遥控指令单独记最近 200 条，带耗时，不挤掉运行日志 */
    @Synchronized
    fun key(line: String) {
        keyLines.addLast("${keyTime.format(Date())} $line")
        if (keyLines.size > 200) keyLines.removeFirst()
    }

    /** 时间正序 */
    @Synchronized
    fun keys(): List<String> = keyLines.toList()

    /** 最新在上 */
    @Synchronized
    fun keysNewestFirst(): List<String> = keyLines.reversed()

    /** 诊断日志窗口的“清空”按钮：清掉运行日志与遥控指令（检测结果保留） */
    @Synchronized
    fun clear() {
        lines.clear()
        keyLines.clear()
    }

    /** 诊断日志窗口展示与复制用：运行日志 + 遥控指令 + 本进程崩溃，均最新在上 */
    fun fullText(): String = buildString {
        appendLine("== 运行日志（最新在上） ==")
        recentNewestFirst().forEach { appendLine(it) }
        appendLine()
        appendLine("== 遥控指令（最新在上） ==")
        keysNewestFirst().forEach { appendLine(it) }
        val crash = lastCrash()
        if (crash.isNotEmpty()) {
            appendLine()
            appendLine("== 上次崩溃 ==")
            append(crash)
        }
    }
}