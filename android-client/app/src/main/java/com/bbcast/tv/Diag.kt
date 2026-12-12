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
 * 开关：只控制电视上「诊断日志」入口按钮和诊断窗口是否显示。
 * 默认策略：首次安装隐藏；入网失败时自动显示（方便用户自己导出日志排查）；
 * 入网成功后回到隐藏；服务端在「设备状态」里显式拨动过开关时以服务端为准。
 * 日志本身不受开关影响——始终记录、始终上报，服务端随时能看（隐藏只是让用户看不见这个入口）。
 * 顺序：对外导出一律「最新在上」，电视上的诊断窗口也是最新的排在最前面。
 */
object Diag {
    private const val KEY_UI = "diagUi"
    /** 旧版本用的是 diagEnabled（那时是真关日志），升级时沿用用户上次的选择 */
    private const val KEY_LEGACY = "diagEnabled"

    private val lines = ArrayDeque<String>()
    private val time = SimpleDateFormat("HH:mm:ss", Locale.US)
    private lateinit var crashFile: File
    private lateinit var journalFile: File
    private var prefs: SharedPreferences? = null

    /** 落盘日志上限：进程被 native 代码直接杀掉时，内存日志留不下来，只能靠这个文件。 */
    private const val JOURNAL_MAX_BYTES = 128 * 1024L

    /** 电视上是否显示诊断日志入口与窗口：首次安装默认隐藏，入网失败才显示；日志始终记录并上报 */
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

    /** 进程崩溃时内存日志会丢失，把崩溃堆栈写进文件，下次启动后仍能导出 */
    fun init(ctx: Context) {
        prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        // 没有存过（首次安装）→ 隐藏；老版本存过 diagEnabled 的沿用用户上次选择
        visible = prefs?.getBoolean(KEY_UI, prefs?.getBoolean(KEY_LEGACY, false) ?: false) ?: false
        crashFile = File(ctx.filesDir, "crash.txt")
        journalFile = File(ctx.filesDir, "diag.log")
        runCatching {
            if (journalFile.length() > JOURNAL_MAX_BYTES) {
                val tail = journalFile.readLines().takeLast(300)
                journalFile.writeText(tail.joinToString("\n", postfix = "\n"))
            }
            journalFile.appendText("---- ${SimpleDateFormat("MM-dd HH:mm:ss", Locale.US).format(Date())} 进程启动 ----\n")
        }
        val system = Thread.getDefaultUncaughtExceptionHandler()!!
        Thread.setDefaultUncaughtExceptionHandler { thread, e ->
            runCatching {
                crashFile.writeText(
                    "${SimpleDateFormat("MM-dd HH:mm", Locale.US).format(Date())} 线程 ${thread.name}\n" +
                        "最近日志（最新在上）：\n${recent().takeLast(20).asReversed().joinToString("\n")}\n\n" +
                        Log.getStackTraceString(e),
                )
            }
            system.uncaughtException(thread, e)
        }
        // 上次崩溃摘要启动即上报，服务端诊断日志能直接看到闪退原因（完整堆栈在导出诊断里）
        runCatching {
            if (crashFile.exists() && System.currentTimeMillis() - crashFile.lastModified() < 3 * 86_400_000L) {
                val head = crashFile.readLines().take(2).joinToString(" ")
                val stack = crashFile.readLines().firstOrNull { it.contains("Exception") || it.contains("Error") } ?: ""
                log("[崩溃] 上次进程崩溃：$head $stack")
            }
        }
    }

    fun lastCrash(): String = if (crashFile.exists()) crashFile.readText() else ""

    fun lastCrashTime(): Long = crashFile.lastModified()

    /** 跨进程保留的日志尾部；native 崩溃后重启也能看到崩溃前最后几步。 */
    fun lastJournal(maxChars: Int = 12000): String = runCatching {
        if (!journalFile.exists()) "" else journalFile.readText().takeLast(maxChars)
    }.getOrDefault("")

    /**
     * 服务端下发诊断入口开关，返回是否发生变化。
     * 只切换电视上按钮/窗口的显示，日志照常记录与上报，所以两种状态都留一条日志便于回溯。
     */
    fun setVisible(ctx: Context, on: Boolean): Boolean {
        if (on == visible) return false
        visible = on
        prefs?.edit()?.putBoolean(KEY_UI, on)?.apply()
        log(if (on) "[诊断] 已显示电视上的诊断日志入口" else "[诊断] 已隐藏电视上的诊断日志入口（日志仍照常记录并上报）")
        return true
    }

    @Synchronized
    fun log(msg: String) {
        // logcat 与内存日志始终记录，不受电视上入口的显示开关影响
        Log.i("BBCast", msg)
        val line = "${time.format(Date())} $msg"
        lines.addLast(line)
        if (lines.size > 200) lines.removeFirst()
        // 必须逐条落盘：RTC / MediaCodec 的 native 崩溃不会走 Java 崩溃处理器。
        runCatching {
            if (::journalFile.isInitialized) {
                if (journalFile.length() > JOURNAL_MAX_BYTES) {
                    val tail = journalFile.readLines().takeLast(300)
                    journalFile.writeText(tail.joinToString("\n", postfix = "\n"))
                }
                journalFile.appendText(line + "\n")
            }
        }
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