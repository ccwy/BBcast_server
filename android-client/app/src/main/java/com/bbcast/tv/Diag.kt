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
 * 运行日志（最近 200 条）、各项测试的最近结果、上次崩溃，供电视自检页、网页和导出诊断使用。
 *
 * 开关：首次安装默认开启，之后由服务端通过 WS 的 cfg 帧下发（服务端「设备状态」页可关）；
 * 关闭后 log/key 不再记录（logcat 仍输出，便于 adb 抓），崩溃文件仍然记录。
 * 顺序：对外导出一律「最新在上」，电视上的诊断窗口也是最新的排在最前面。
 */
object Diag {
    private const val KEY_ENABLED = "diagEnabled"

    private val lines = ArrayDeque<String>()
    private val time = SimpleDateFormat("HH:mm:ss", Locale.US)
    private lateinit var crashFile: File
    private var prefs: SharedPreferences? = null

    /** 诊断日志是否记录：首次安装默认开启，服务端可关闭 */
    @Volatile
    var enabled: Boolean = true
        private set

    /** 测试项名称 → 最近一次结果 */
    val results = ConcurrentHashMap<String, String>()

    /** 进程崩溃时内存日志会丢失，把崩溃堆栈写进文件，下次启动后仍能导出 */
    fun init(ctx: Context) {
        prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        enabled = prefs?.getBoolean(KEY_ENABLED, true) ?: true
        crashFile = File(ctx.filesDir, "crash.txt")
        val system = Thread.getDefaultUncaughtExceptionHandler()!!
        Thread.setDefaultUncaughtExceptionHandler { thread, e ->
            crashFile.writeText("${SimpleDateFormat("MM-dd HH:mm", Locale.US).format(Date())} 线程 ${thread.name}\n最近日志（最新在上）：\n${recent().takeLast(20).asReversed().joinToString("\n")}\n\n${Log.getStackTraceString(e)}")
            system.uncaughtException(thread, e)
        }
    }

    fun lastCrash(): String = if (crashFile.exists()) crashFile.readText() else ""

    fun lastCrashTime(): Long = crashFile.lastModified()

    /**
     * 服务端下发诊断日志开关，返回是否发生变化。
     * 关闭前先记一条痕迹，之后不再产生新日志，便于事后看出是什么时候被关掉的。
     */
    fun setEnabled(ctx: Context, on: Boolean): Boolean {
        if (on == enabled) return false
        if (on) {
            enabled = true
            prefs?.edit()?.putBoolean(KEY_ENABLED, true)?.apply()
            log("[诊断] 服务端已开启诊断日志")
        } else {
            log("[诊断] 服务端已关闭诊断日志（此后不再记录运行日志与遥控指令）")
            enabled = false
            prefs?.edit()?.putBoolean(KEY_ENABLED, false)?.apply()
        }
        return true
    }

    @Synchronized
    fun log(msg: String) {
        // logcat 始终输出（开关只影响内存诊断日志），方便 adb 现场排查
        Log.i("BBCast", msg)
        if (!enabled) return
        lines.addLast("${time.format(Date())} $msg")
        if (lines.size > 200) lines.removeFirst()
    }

    fun result(item: String, value: String) {
        results[item] = value
        log("[$item] $value")
    }

    /** 时间正序（旧→新），上报给服务端时用 */
    @Synchronized
    fun recent(): List<String> = lines.toList()

    /** 最新在上，导出与电视端展示用 */
    @Synchronized
    fun recentNewestFirst(): List<String> = lines.reversed()

    private val keyLines = ArrayDeque<String>()
    private val keyTime = SimpleDateFormat("HH:mm:ss.SSS", Locale.US)

    /** 遥控指令单独记最近 200 条，带耗时，不挤掉运行日志 */
    @Synchronized
    fun key(line: String) {
        if (!enabled) return
        keyLines.addLast("${keyTime.format(Date())} $line")
        if (keyLines.size > 200) keyLines.removeFirst()
    }

    /** 时间正序 */
    @Synchronized
    fun keys(): List<String> = keyLines.toList()

    /** 最新在上 */
    @Synchronized
    fun keysNewestFirst(): List<String> = keyLines.reversed()

    /** 诊断日志窗口的“清空”按钮：清掉运行日志与遥控指令（检测结果与崩溃文件保留） */
    @Synchronized
    fun clear() {
        lines.clear()
        keyLines.clear()
    }

    /** 诊断日志窗口展示与复制用：运行日志 + 遥控指令 + 上次崩溃，均最新在上 */
    fun fullText(): String = buildString {
        appendLine(if (enabled) "== 运行日志（最新在上） ==" else "== 运行日志（诊断日志已由服务端关闭，不再记录） ==")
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