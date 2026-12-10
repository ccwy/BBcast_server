package com.bbcast.tv

import android.content.Context
import android.util.Log
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.ConcurrentHashMap

/** 运行日志（最近 200 条）、各项测试的最近结果、上次崩溃，供电视自检页、网页和导出诊断使用。 */
object Diag {
    private val lines = ArrayDeque<String>()
    private val time = SimpleDateFormat("HH:mm:ss", Locale.US)
    private lateinit var crashFile: File

    /** 测试项名称 → 最近一次结果 */
    val results = ConcurrentHashMap<String, String>()

    /** 进程崩溃时内存日志会丢失，把崩溃堆栈写进文件，下次启动后仍能导出 */
    fun init(ctx: Context) {
        crashFile = File(ctx.filesDir, "crash.txt")
        val system = Thread.getDefaultUncaughtExceptionHandler()!!
        Thread.setDefaultUncaughtExceptionHandler { thread, e ->
            crashFile.writeText("${SimpleDateFormat("MM-dd HH:mm", Locale.US).format(Date())} 线程 ${thread.name}\n最近日志：\n${recent().takeLast(20).joinToString("\n")}\n\n${Log.getStackTraceString(e)}")
            system.uncaughtException(thread, e)
        }
    }

    fun lastCrash(): String = if (crashFile.exists()) crashFile.readText() else ""

    fun lastCrashTime(): Long = crashFile.lastModified()

    @Synchronized
    fun log(msg: String) {
        Log.i("BBCast", msg)
        lines.addLast("${time.format(Date())} $msg")
        if (lines.size > 200) lines.removeFirst()
    }

    fun result(item: String, value: String) {
        results[item] = value
        log("[$item] $value")
    }

    @Synchronized
    fun recent(): List<String> = lines.toList()

    private val keyLines = ArrayDeque<String>()
    private val keyTime = SimpleDateFormat("HH:mm:ss.SSS", Locale.US)

    /** 遥控指令单独记最近 200 条，带耗时，不挤掉运行日志 */
    @Synchronized
    fun key(line: String) {
        keyLines.addLast("${keyTime.format(Date())} $line")
        if (keyLines.size > 200) keyLines.removeFirst()
    }

    @Synchronized
    fun keys(): List<String> = keyLines.toList()

    /** 诊断日志窗口的“清空”按钮：清掉运行日志与遥控指令（检测结果与崩溃文件保留） */
    @Synchronized
    fun clear() {
        lines.clear()
        keyLines.clear()
    }

    /** 诊断日志窗口展示与复制用：运行日志 + 遥控指令 + 上次崩溃 */
    fun fullText(): String = buildString {
        appendLine("== 运行日志 ==")
        recent().forEach { appendLine(it) }
        appendLine()
        appendLine("== 遥控指令 ==")
        keys().forEach { appendLine(it) }
        val crash = lastCrash()
        if (crash.isNotEmpty()) {
            appendLine()
            appendLine("== 上次崩溃 ==")
            append(crash)
        }
    }
}
