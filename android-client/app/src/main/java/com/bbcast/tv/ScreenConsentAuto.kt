package com.bbcast.tv

import android.content.Context
import android.os.SystemClock
import java.util.concurrent.atomic.AtomicInteger
import kotlin.concurrent.thread

/**
 * 屏幕采集授权弹窗自动确认编排：默认 ADB 优先，其次无障碍，最后 root；
 * 自动一键授权看门狗开时 root 优先（ROOT_FIRST），关时不用 root（NO_ROOT），
 * 其次 ADB，再无障碍。
 * 与静默安装同口径顺序执行防三路抢点：上一路确认成功（弹窗消失/采集
 * 已授权）即停，失败/不可用才退下一路，全失败留弹窗手动确认。
 * 只由 MainActivity 在自动触发（开机/自身升级/服务端）且 screenAuto
 * 看门狗开时启动；手动触发与看门狗关都 stop() 清残留。
 * ADB/root 路径：shell uiautomator dump 读节点 bounds 再 input tap，
 * 不依赖固定坐标（各设备 UI 位置不同）；仍须应用名+采集短语双命中
 * 才动手，防误确认其他应用弹窗。root 只用已授权 su，不弹授权框
 * 遮挡弹窗。uiautomator dump 会临时解绑无障碍，故必须顺序执行，
 * 不能与无障碍武装并行。
 */
object ScreenConsentAuto {
    private val generation = AtomicInteger(0)
    @Volatile private var currentRootMode = ROOT_DEFAULT

    // dump 失败打标记：复合命令退出码以 rm 为准会掩盖 uiautomator
    // 失败（xml 为空误判未见弹窗白等 20 秒），必须显式区分。
    // 界面持续变化时 dump 等满 10 秒打印 "ERROR: could not get idle
    // state." 且退出码仍是 0，只看退出码会 cat 到上一轮残留 XML 的
    // 旧 bounds 误 tap。故 dump 前先删旧 XML（cat 到的必是本轮新写），
    // 捕获输出核对 ERROR 文本，命中或本轮无文件一律打失败标记不 cat，
    // 由上层连续两次失败退无障碍路
    const val ROOT_DEFAULT = 0  // ADB -> 无障碍 -> root（开机/升级/服务端触发）
    const val ROOT_FIRST = 1    // 一键授权且看门狗 adbGrant 开：root -> ADB -> 无障碍
    const val NO_ROOT = 2       // 一键授权且看门狗 adbGrant 关：ADB -> 无障碍，不用 root

    private const val DUMP_FAIL = "__BBCAST_DUMP_FAIL__"
    private const val DUMP_CMD =
        "rm -f /data/local/tmp/bbcast_dump.xml; " +
            "out=\$(uiautomator dump /data/local/tmp/bbcast_dump.xml 2>&1); " +
            "case \"\$out\" in *ERROR*) echo $DUMP_FAIL;; " +
            "*) if [ -s /data/local/tmp/bbcast_dump.xml ]; " +
            "then cat /data/local/tmp/bbcast_dump.xml; else echo $DUMP_FAIL; fi;; esac; " +
            "rm -f /data/local/tmp/bbcast_dump.xml"

    fun start(ctx: Context, rootMode: Int = ROOT_DEFAULT) {
        currentRootMode = rootMode
        val gen = generation.incrementAndGet()
        val appCtx = ctx.applicationContext
        thread(name = "screen-consent-auto") { run(appCtx, gen, rootMode) }
    }

    fun stop() {
        currentRootMode = ROOT_DEFAULT
        generation.incrementAndGet()
        BbAccessibilityService.disarmScreenConsentAutoClick()
    }

    /** 看门狗 screenAuto 关/服务端断开只停看门狗控制的默认触发；
     *  一键授权独立点击（ROOT_FIRST/NO_ROOT）不受其开关控制，
     *  开关下发/断开不能误停正在点「立即开始」的一键任务。 */
    fun stopIfWatchdogControlled() {
        if (currentRootMode == ROOT_DEFAULT) stop()
    }

    /** 中断即放弃本轮自动确认，不让 InterruptedException 未捕获杀进程 */
    private fun sleepMs(ms: Long): Boolean = try { Thread.sleep(ms); true } catch (_: InterruptedException) { Thread.currentThread().interrupt(); false }

    // 一键授权模式（ROOT_FIRST/NO_ROOT）是用户明确触发的整链授权，
    // 不受 screenAuto 看门狗关影响，必须点「立即开始」；默认触发
    // （开机/升级/服务端）仍受 screenAuto 门控
    private fun active(ctx: Context, gen: Int, rootMode: Int): Boolean =
        generation.get() == gen &&
            (rootMode != ROOT_DEFAULT || Watchdogs.enabled(ctx, Watchdogs.SCREEN_AUTO))

    private fun done(ctx: Context): Boolean = ScreenCaptureService.running

    private fun run(ctx: Context, gen: Int, rootMode: Int) {
        // shell 路径的 uiautomator dump 会临时解绑无障碍：任一 shell
        // 路径试过后，退无障碍前等重绑（见 accessibilityPhase）。
        var shellTried = false
        fun adbPhase(): Boolean {
            // ADB 只走真实授权证据：未授权直接回退，不发起握手弹授权框；
            // 先短超时验活，授权证据过期快速失败退下一路，不堵在最长
            // 30 秒读超时/授权弹窗上占 ADB 全局锁
            if (!active(ctx, gen, rootMode) || !Adb.isAuthorized(ctx)) return false
            val alive = try {
                Adb.verifyForInstall(ctx); true
            } catch (e: Exception) {
                Diag.log("[权限] 屏幕采集自动确认：ADB 验活失败（${e.message?.take(120)}），退下一路")
                false
            }
            if (!alive) return false
            shellTried = true
            return shellPhase(ctx, gen, rootMode, "ADB") { cmd -> Adb.exec(ctx, cmd) }
        }
        fun rootPhase(): Boolean {
            // root 只用已授权 su 静默点击，未授权直接回退不弹授权框
            if (!active(ctx, gen, rootMode) || !Root.isGranted(ctx)) return false
            shellTried = true
            return shellPhase(ctx, gen, rootMode, "root") { cmd -> rootExec(ctx, cmd) }
        }
        fun accessibilityPhase(): Boolean {
            if (!active(ctx, gen, rootMode) || done(ctx)) return true
            // shell dump 后 instance 可能还没重绑：设置里开着就等重绑
            // （最多 6 秒）再判不可用，否则会误跳过无障碍路
            if (shellTried && BbAccessibilityService.instance == null &&
                Setup.accessibilitySettingOn(ctx)) {
                val rebindDeadline = SystemClock.elapsedRealtime() + 6_000
                while (active(ctx, gen, rootMode) && !done(ctx) &&
                    BbAccessibilityService.instance == null &&
                    SystemClock.elapsedRealtime() < rebindDeadline) {
                    if (!sleepMs(300)) return true
                }
                if (BbAccessibilityService.instance == null && active(ctx, gen, rootMode) && !done(ctx)) {
                    Diag.log("[权限] 屏幕采集自动确认：无障碍未重绑，跳过无障碍路")
                }
            }
            if (!active(ctx, gen, rootMode) || done(ctx)) return true
            if (BbAccessibilityService.instance == null) return false
            Diag.log("[权限] 屏幕采集自动确认：退无障碍自动点击")
            BbAccessibilityService.armScreenConsentAutoClick()
            val deadline = SystemClock.elapsedRealtime() + 35_000
            while (active(ctx, gen, rootMode) && SystemClock.elapsedRealtime() < deadline) {
                if (done(ctx) || BbAccessibilityService.screenConsentConfirmedFlag) {
                    BbAccessibilityService.disarmScreenConsentAutoClick()
                    return true
                }
                if (!sleepMs(500)) { BbAccessibilityService.disarmScreenConsentAutoClick(); return true }
            }
            BbAccessibilityService.disarmScreenConsentAutoClick()
            return done(ctx)
        }
        // 自动一键授权看门狗开：root -> ADB -> 无障碍 -> 弹窗手动确认；
        // 看门狗关：ADB -> 无障碍 -> 弹窗，不用 root；
        // 其他自动触发保持既定 ADB -> 无障碍 -> root -> 弹窗。
        val phases: List<() -> Boolean> = when (rootMode) {
            ROOT_FIRST -> listOf({ rootPhase() }, { adbPhase() }, { accessibilityPhase() })
            NO_ROOT -> listOf({ adbPhase() }, { accessibilityPhase() })
            else -> listOf({ adbPhase() }, { accessibilityPhase() }, { rootPhase() })
        }
        for (phase in phases) {
            if (!active(ctx, gen, rootMode) || done(ctx)) return
            if (phase()) return
        }
        if (active(ctx, gen, rootMode) && !done(ctx)) {
            Diag.log("[权限] 屏幕采集自动确认：" +
                (when (rootMode) { ROOT_FIRST -> "root/ADB/无障碍"; NO_ROOT -> "ADB/无障碍"; else -> "ADB/无障碍/root" }) +
                " 均未确认，需手动确认")
        }
    }

    private data class Node(
        val text: String, val desc: String, val resId: String,
        val bounds: IntArray, val checkable: Boolean, val checked: Boolean,
    )

    private fun parseNodes(xml: String): List<Node> {
        val out = ArrayList<Node>()
        val nodeRe = Regex("<node\\b[^>]*>")
        fun attr(tag: String, name: String): String =
            Regex("$name=\"([^\"]*)\"").find(tag)?.groupValues?.get(1) ?: ""
        for (m in nodeRe.findAll(xml)) {
            val tag = m.value
            val b = Regex("\\[(\\d+),(\\d+)\\]\\[(\\d+),(\\d+)\\]")
                .find(attr(tag, "bounds")) ?: continue
            out.add(Node(
                text = unescape(attr(tag, "text")),
                desc = unescape(attr(tag, "content-desc")),
                resId = attr(tag, "resource-id"),
                bounds = intArrayOf(
                    b.groupValues[1].toInt(), b.groupValues[2].toInt(),
                    b.groupValues[3].toInt(), b.groupValues[4].toInt()),
                checkable = attr(tag, "checkable") == "true",
                checked = attr(tag, "checked") == "true",
            ))
        }
        return out
    }

    private fun unescape(s: String): String = s
        .replace("&quot;", "\"").replace("&apos;", "'")
        .replace("&lt;", "<").replace("&gt;", ">").replace("&amp;", "&")

    private fun compact(s: String): String =
        s.replace(Regex("[\\s\\u00A0\\u3000\\u200B-\\u200D\\uFEFF]+"), "")

    private val CAPTURE_PHRASES = listOf(
        "将开始截取", "截取您的屏幕", "開始截取", "擷取您的螢幕",
        "录制或投放", "投放内容", "錄製或投放", "投放內容",
        "开始录制", "录制您的屏幕", "投射", "共享您的屏幕", "共享屏幕", "录制屏幕", "共享整个屏幕", "整个屏幕", "屏幕录制",
    )
    private val START_TEXTS = listOf(
        "立即开始", "立即開始", "立即开启", "开始录制", "開始錄製",
        "开始投射", "开始共享", "开始", "開始",
    )
    private val CHECKBOX_TEXTS = listOf("不再显示", "不再提醒", "不再顯示")

    /** 弹窗判定结果：开始点（可空）、复选框节点（可空）、是否本应用弹窗 */
    private class Dialog(val start: Pair<Int, Int>?, val checkbox: Node?, val present: Boolean)

    private fun findDialog(nodes: List<Node>, appLabel: String): Dialog {
        var phrase = false
        var label = false
        var start: Node? = null
        var cancel: Node? = null
        var panel: Node? = null
        var checkbox: Node? = null
        // 弹窗内容 bounds 并集：buttonPanel 被过滤时不能拿最宽
        // 节点（整窗根节点全屏）当面板，推算点落屏幕边缘
        var content: IntArray? = null
        val rootW = nodes.maxOfOrNull { it.bounds[2] - it.bounds[0] } ?: 0
        val rootH = nodes.maxOfOrNull { it.bounds[3] - it.bounds[1] } ?: 0
        for (n in nodes) {
            if ((n.text.isNotEmpty() || n.desc.isNotEmpty()) &&
                n.bounds[2] > n.bounds[0] && n.bounds[3] > n.bounds[1] &&
                (n.bounds[2] - n.bounds[0] < rootW * 0.98 ||
                    n.bounds[3] - n.bounds[1] < rootH * 0.98)) {
                content = if (content == null) n.bounds.copyOf() else intArrayOf(
                    minOf(content[0], n.bounds[0]), minOf(content[1], n.bounds[1]),
                    maxOf(content[2], n.bounds[2]), maxOf(content[3], n.bounds[3]))
            }
            for (t in listOf(n.text, n.desc)) {
                if (t.isEmpty()) continue
                if (CAPTURE_PHRASES.any { t.contains(it) } ||
                    listOf("will start capturing", "recording or casting", "record or cast",
                        "start recording", "record your screen", "cast your screen",
                        "share your screen", "sharing your screen")
                        .any { t.contains(it, ignoreCase = true) }) phrase = true
                if (appLabel.isNotEmpty() &&
                    (t.contains(appLabel, ignoreCase = true) ||
                        t.replace(" ", "").contains(appLabel.replace(" ", ""), ignoreCase = true))
                ) label = true
                val c = compact(t)
                if (c in START_TEXTS ||
                    listOf("Startnow", "Startrecording", "Startcasting", "Startsharing", "Start")
                        .any { c.equals(it, ignoreCase = true) }) start = n
                if (c in listOf("取消", "取消录制") || c.equals("Cancel", ignoreCase = true)) cancel = n
                if (c in CHECKBOX_TEXTS || c.equals("Don'tshowagain", ignoreCase = true)) checkbox = n
            }
            if (n.resId.endsWith(":id/button1") || n.resId.endsWith(":id/button_start")) start = n
            if (n.resId.endsWith(":id/button2") || n.resId.endsWith(":id/button_cancel")) cancel = n
            if (n.resId.endsWith(":id/buttonPanel")) panel = n
            if (n.checkable && checkbox == null && phrase) checkbox = n
        }
        if (!phrase || !label) return Dialog(null, null, false)
        val point = start?.let { center(it) } ?: run {
            // 开始节点被敏感过滤时按取消与面板几何推算对侧（同无障碍口径）
            val cb = cancel ?: return@run null
            // buttonPanel 被过滤时用弹窗内容 bounds 并集推算
            val pb = panel?.bounds ?: content ?: return@run null
            val b = cb.bounds
            val cw = b[2] - b[0]
            if (cw <= 0 || pb[2] - pb[0] <= 0) return@run null
            if (cw >= (pb[2] - pb[0]) * 0.45) {
                // 竖排按钮：开始在取消上方同宽，按取消 bounds 推算上一行
                val tapY = b[1] - (b[3] - b[1]) / 2 - 12
                return@run if (tapY > pb[1]) (b[0] + b[2]) / 2 to tapY else null
            }
            val cy = (b[1] + b[3]) / 2
            if (cy !in pb[1]..pb[3]) return@run null
            val cx = if ((b[0] + b[2]) / 2 < (pb[0] + pb[2]) / 2)
                pb[2] - (b[0] - pb[0]) - cw / 2
            else pb[0] + (pb[2] - b[2]) + cw / 2
            if (cx in pb[0]..pb[2]) cx to cy else null
        }
        return Dialog(point, checkbox, true)
    }

    private fun center(n: Node): Pair<Int, Int> =
        (n.bounds[0] + n.bounds[2]) / 2 to (n.bounds[1] + n.bounds[3]) / 2

    /**
     * shell 路径（ADB/root 共用）：dump 找弹窗→勾不再显示→tap 开始→
     * 复查弹窗消失。弹窗未出现等至 20 秒（全屏通知晚点开）；弹窗已
     * 出现但连续 3 次没点中就退下一路，不无限重试。
     */
    private fun shellPhase(
        ctx: Context, gen: Int, rootMode: Int, via: String, exec: (String) -> String,
    ): Boolean {
        val appLabel = runCatching {
            ctx.packageManager.getApplicationLabel(ctx.applicationInfo).toString().trim()
        }.getOrDefault("")
        val waitDeadline = SystemClock.elapsedRealtime() + 20_000
        var failAttempts = 0
        var dumpFails = 0
        var checkboxDone = false
        while (active(ctx, gen, rootMode)) {
            if (done(ctx)) return true
            val xml = try {
                exec(DUMP_CMD)
            } catch (e: Exception) {
                Diag.log("[权限] 屏幕采集自动确认：$via 读取弹窗失败（${e.message?.take(120)}），退下一路")
                return false
            }
            // dump 本身失败（ROM 无 uiautomator/命令不可用）与「弹窗
            // 还没出现」必须分开：前者等满 20 秒也不会好，连续两次
            // （容忍一次界面动画期瞬时失败）立即退下一路
            if (DUMP_FAIL in xml || "could not get idle state" in xml ||
                "<hierarchy" !in xml) {
                if (++dumpFails >= 2) {
                    Diag.log("[权限] 屏幕采集自动确认：$via uiautomator dump 失败，退下一路")
                    return false
                }
                if (!sleepMs(700)) return false
                continue
            }
            dumpFails = 0
            val dialog = findDialog(parseNodes(xml), appLabel)
            if (!dialog.present) {
                if (SystemClock.elapsedRealtime() >= waitDeadline) {
                    Diag.log("[权限] 屏幕采集自动确认：$via 20 秒未见本应用弹窗，退下一路")
                    return false
                }
                if (!sleepMs(700)) return false
                continue
            }
            val point = dialog.start
            if (point == null) {
                if (++failAttempts >= 3) {
                    val cand = parseNodes(xml).filter { it.text.isNotEmpty() || it.desc.isNotEmpty() }
                        .take(16).joinToString("; ") {
                            "${it.text.ifEmpty { it.desc }} bounds=${it.bounds.contentToString()}"
                        }
                    Diag.log("[权限] 屏幕采集自动确认：$via 已见弹窗但未定位开始按钮，候选位置=$cand，退下一路")
                    return false
                }
                if (!sleepMs(700)) return false
                continue
            }
            try {
                val cb = dialog.checkbox
                if (cb != null && !checkboxDone && !cb.checked) {
                    val (cx, cy) = center(cb)
                    exec("input tap $cx $cy")
                    checkboxDone = true
                    sleepMs(400)
                }
                exec("input tap ${point.first} ${point.second}")
            } catch (e: Exception) {
                Diag.log("[权限] 屏幕采集自动确认：$via 点击失败（${e.message?.take(120)}），退下一路")
                return false
            }
            if (!sleepMs(900)) return false
            if (done(ctx)) {
                Diag.log("[权限] 屏幕采集自动确认：$via 已点击开始")
                return true
            }
            // 复查弹窗是否消失（采集服务可能还没起来）
            val xml2 = runCatching { exec(DUMP_CMD) }.getOrDefault("")
            if (DUMP_FAIL !in xml2 && "could not get idle state" !in xml2 &&
                "<hierarchy" in xml2 &&
                !findDialog(parseNodes(xml2), appLabel).present) {
                Diag.log("[权限] 屏幕采集自动确认：$via 已点击开始，弹窗已关闭")
                return true
            }
            if (++failAttempts >= 3) {
                Diag.log("[权限] 屏幕采集自动确认：$via 点击后弹窗仍在，退下一路")
                return false
            }
        }
        return done(ctx)
    }

    /** su 执行一条命令取 stdout；10 秒超时强杀，失败抛异常。
     *  只由已授权证据门控调用；明确被拒记 denied，后续不再执行 su 弹框。 */
    private fun rootExec(ctx: Context, cmd: String): String {
        if (!Root.isGranted(ctx)) throw IllegalStateException("Root 未授权，跳过不弹授权框")
        var lastErr = ""
        for (su in Root.suCommands()) {
            val proc = try {
                ProcessBuilder(su, "-c", cmd).redirectErrorStream(true).start()
            } catch (e: Exception) {
                lastErr = e.message ?: ""
                continue
            }
            val out = StringBuilder()
            val reader = thread {
                try { proc.inputStream.bufferedReader().forEachLine { out.append(it).append('\n') } }
                catch (_: Exception) {}
            }
            if (!ProcWait.await(proc, 10_000)) {
                ProcWait.destroyForcibly(proc)
                throw IllegalStateException("root 执行超时")
            }
            reader.join(1000)
            if (proc.exitValue() == 0) return out.toString()
            lastErr = out.toString().trim()
            if (lastErr.contains("denied", true) || lastErr.contains("not allowed", true)) {
                Root.noteDenied(ctx)
                break
            }
        }
        throw IllegalStateException(lastErr.take(200).ifEmpty { "su 不可用" })
    }
}
