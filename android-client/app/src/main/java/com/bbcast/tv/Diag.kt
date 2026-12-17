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
 * 运行日志（最近 200 条）、各项测试的最近结果、上次崩溃，供设备自检页、网页和导出诊断使用。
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
    private lateinit var crashFile: File
    private lateinit var journalFile: File
    private var journalOut: java.io.BufferedOutputStream? = null
    private var journalBytes = 0L
    private var prefs: SharedPreferences? = null

    /** 落盘日志上限：进程被 native 代码直接杀掉时，内存日志留不下来，只能靠这个文件。 */
    private const val JOURNAL_MAX_BYTES = 128 * 1024L

    /** 设备上是否显示诊断日志入口与窗口：首次安装默认隐藏，入网失败才显示；日志始终记录并上报 */
    @Volatile
    var visible: Boolean = false
        private set

    /** 测试项名称 → 最近一次结果 */
    val results = ConcurrentHashMap<String, String>()

    private val versionLogged = java.util.concurrent.atomic.AtomicBoolean(false)
    private val journalLoaded = java.util.concurrent.atomic.AtomicBoolean(false)

    /** 客户端版本只上报一次（MainActivity 与 AgentService 启动时都会走到这里，避免连续两条）。 */
    fun logVersionOnce(version: String) {
        if (versionLogged.compareAndSet(false, true)) log("客户端版本 $version")
    }

    private val serverLogged = java.util.concurrent.atomic.AtomicBoolean(false)
    fun logServerOnce(domain: String) {
        if (serverLogged.compareAndSet(false, true)) log(if (domain.isEmpty()) "服务端域名：未内置" else "服务端：$domain")
    }

    /** 进程崩溃时内存日志会丢失，把崩溃堆栈写进文件，下次启动后仍能导出 */
    fun init(ctx: Context) {
        prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        // 没有存过（首次安装）→ 隐藏；老版本存过 diagEnabled 的沿用用户上次选择
        // 默认关闭；仅服务端长期开启或入网失败自动显示时为开（状态持久化，重启保持）
        visible = prefs?.getBoolean(KEY_UI, false) ?: false
        maxLines = prefs?.getInt("diagLogLines", 200)?.takeIf { it > 0 } ?: 200
        crashFile = File(ctx.filesDir, "crash.txt")
        journalFile = File(ctx.filesDir, "diag.log")
        runCatching {
            if (journalFile.length() > JOURNAL_MAX_BYTES) {
                val tail = journalFile.readLines().takeLast(maxLines)
                journalFile.writeText(tail.joinToString("\n", postfix = "\n"))
            }
            // 回载落盘日志尾部进内存环：进程重启/升级后上报的仍是
            // 日志发生时的原始时间。旧实现只写不读，重启后内存为空，
            // 历史事件靠各模块重放以当前秒重新生成，时间全错且重复。
            if (journalLoaded.compareAndSet(false, true) && journalFile.exists()) {
                synchronized(this) {
                    journalFile.readLines().filter { it.isNotBlank() }
                        .takeLast(maxLines).forEach { lines.addLast(it) }
                    seq = lines.size.toLong()
                }
            }
            // 启动标记内存+文件各一份（与 logInternal 同口径）：只写文件的话
            // 本次上报看不到、下次回载才出现；只写内存重启又丢。
            synchronized(this) {
                val marker = "---- ${SimpleDateFormat("MM-dd HH:mm:ss", Locale.US).format(Date())} 进程启动 ----"
                lines.addLast(marker)
                while (lines.size > maxLines) lines.removeFirst()
                seq++
                journalFile.appendText(marker + "\n")
            }
        }
        val system = Thread.getDefaultUncaughtExceptionHandler()!!
        Thread.setDefaultUncaughtExceptionHandler { thread, e ->
            runCatching {
                val text = "${SimpleDateFormat("MM-dd HH:mm:ss", Locale.US).format(Date())} 线程 ${thread.name}\n" +
                    "异常：${e.javaClass.name}: ${e.message}\n" +
                    "最近日志（最新在上）：\n${recent().takeLast(50).asReversed().joinToString("\n")}\n\n" +
                    Log.getStackTraceString(e)
                crashFile.writeText(text)
                // 落盘日志只追加崩溃标记与堆栈：最近日志逐条已在 journal 里，
                // 把 text（含最近 50 行）整段抄进去，重启回载会与原文重复一遍。
                if (::journalFile.isInitialized) journalFile.appendText(
                    "---- 进程崩溃 ----\n" +
                        "${SimpleDateFormat("MM-dd HH:mm:ss", Locale.US).format(Date())} 线程 ${thread.name}\n" +
                        "异常：${e.javaClass.name}: ${e.message}\n" +
                        Log.getStackTraceString(e) + "\n")
                Log.e("BBCast", "未捕获异常导致崩溃", e)
            }
            system.uncaughtException(thread, e)
        }
        // 上次崩溃摘要启动即上报，服务端诊断日志能直接看到闪退原因（完整堆栈在导出诊断里）。
        // 同一份 crash.txt 只报一次：此前 3 天内每次重启都重复报同一条。
        runCatching {
            if (crashFile.exists() && System.currentTimeMillis() - crashFile.lastModified() < 3 * 86_400_000L &&
                prefs?.getLong("diagCrashReportedAt", 0L) != crashFile.lastModified()) {
                prefs?.edit()?.putLong("diagCrashReportedAt", crashFile.lastModified())?.apply()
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
        // logcat 与内存日志始终记录，不受设备上入口的显示开关影响
        Log.i("BBCast", msg)
        val line = "${time.format(Date())} $msg"
        seq++
        lines.addLast(line)
        while (lines.size > maxLines) lines.removeFirst()
        // 逐条写常开缓冲流并 flush（不逐条开/关文件、不查 length）：
        // native 崩溃时 OS 缓冲仍在，日志不丢；减少闪存写入与系统调用。
        runCatching {
            if (::journalFile.isInitialized) {
                if (journalOut == null) {
                    journalBytes = journalFile.length()
                    journalOut = java.io.BufferedOutputStream(java.io.FileOutputStream(journalFile, true), 8192)
                }
                val bytes = (line + "\n").toByteArray()
                journalOut?.write(bytes)
                journalOut?.flush()
                journalBytes += bytes.size
                if (journalBytes > JOURNAL_MAX_BYTES) {
                    journalOut?.close(); journalOut = null
                    val tail = journalFile.readLines().takeLast(maxLines)
                    journalFile.writeText(tail.joinToString("\n", postfix = "\n"))
                    journalBytes = journalFile.length()
                }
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

    /** 诊断日志窗口的“清空”按钮：清掉运行日志与遥控指令（检测结果与崩溃文件保留） */
    @Synchronized
    fun clear() {
        lines.clear()
        keyLines.clear()
        // 落盘日志一并清：只清内存的话重启回载后旧日志又回来。
        runCatching {
            journalOut?.close(); journalOut = null
            if (::journalFile.isInitialized) journalFile.writeText("")
            journalBytes = 0
        }
    }

    /** 诊断日志窗口展示与复制用：运行日志 + 遥控指令 + 上次崩溃，均最新在上 */
    fun fullText(): String = buildString {
        appendLine("== 运行日志（最新在上） ==")
        for (line in recentNewestFirst()) appendLine(line)
        appendLine()
        appendLine("== 遥控指令（最新在上） ==")
        for (line in keysNewestFirst()) appendLine(line)
        val crash = lastCrash()
        if (crash.isNotEmpty()) {
            appendLine()
            appendLine("== 上次崩溃 ==")
            append(crash)
        }
    }
}