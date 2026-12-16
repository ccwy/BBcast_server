package com.bbcast.tv

import android.Manifest
import android.app.AlarmManager
import android.content.Context
import android.content.pm.PackageManager
import android.os.Build
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch

/**
 * 上报 `{t:"state", data:{...}}`（权限/诊断日志/设备状态面板）。
 *
 * 按需门控（省电）：状态帧只在有人看时才有消费者。前端打开页面或
 * 服务端调用 /api/state 时，服务端下发 state_watch 租约（见服务端
 * state_watch.go），租约内每 2 秒密集上报全帧；无需求不上报——不查
 * 权限清单、不组装、不发包，服务端内存缓存无人读时不白耗电。
 * 租约到期未续自动停，服务端下发 on=false 立即停。
 * 例外（服务端调用的回显）：上线首帧、cfg/命令后的 publishNow 照常
 * 立即上报一帧，不受租约门控。连接保活靠独立 15 秒心跳帧。
 * 权限变化日志在密集上报期间逐轮对比记录；无人看期间的变化在下次
 * 打开页面首帧对比时补记（日志时刻为发现时刻）。
 */
object StatePublisher {
    private const val CHECK_MS = 2_000L
    /** 状态上报租约截止（elapsedRealtime）；0=无需求不上报 */
    @Volatile private var watchUntilMs = 0L
    /** 当前租约分片：live 全量 / pushes 推送记录 / logs 诊断日志 / perms 权限 */
    @Volatile private var watchScopes: Set<String> = emptySet()

    fun setWatch(on: Boolean, leaseSec: Int, scopes: Set<String>) {
        watchScopes = if (on) scopes else emptySet()
        watchUntilMs = if (on) {
            android.os.SystemClock.elapsedRealtime() + leaseSec.coerceIn(5, 120) * 1000L
        } else 0L
    }

    private fun watchActive() = android.os.SystemClock.elapsedRealtime() < watchUntilMs

    private var job: Job? = null
    private var lastLogSeq = -1L
    /** 上一帧发给的连接：换连接（重连）后服务端无日志缓存，首帧必须带日志 */
    private var lastSentClient: AgentClient? = null

    /**
     * 上一次的权限快照（id -> "granted|detailCode"）：系统设置类权限没有统一广播，
     * 靠密集上报期间每 2 秒对比发现是否刚被开启/关闭。权限状态只在内存里对比、上报服务端内存，
     * 不落盘；进程重启后重新建基线。
     */
    private val lastPerms = HashMap<String, String>()
    private var permInit = false
    /**
     * ADB/虚拟屏/无线调试的待确认变化（id -> 快照 to 首次出现时刻）：这几项跟随
     * adbd 端口探测，开机写回 USB 调试、adbd 重启时端口瞬时不通会让授权状态
     * 几秒内翻来翻去（虚拟屏 granted 直接跟随 ADB，两项一起抖），逐次记日志
     * 就是「已开启/已关闭/已开启」刷屏。变化持续 6 秒才记日志，中途 revert
     * 直接丢弃；只影响诊断日志，状态上报照常实时。
     */
    private val pendingPerms = HashMap<String, Pair<String, Long>>()
    private val permDebounced = setOf("adb", "virtual_screen", "wireless_debug")
    /** 这些项由各自模块记录（采集服务/无障碍服务都有明确日志），这里跳过避免重复 */
    private val permIgnored = setOf("screen", "screenshot", "accessibility", "boot", "app_list")

    fun start(ctx: Context, clientProvider: () -> AgentClient?, scope: CoroutineScope) {
        stop()
        // 服务重启（自升级拉起等）后首帧必须带完整日志：清掉上一轮的已报标记，
        // 否则 seq 没变就省略 logs，网页只能看到旧连接留下的日志。
        lastLogSeq = -1L
        watchUntilMs = 0L
        watchScopes = emptySet()
        lastSentClient = null
        job = scope.launch(Dispatchers.Default) {
            while (isActive) {
                sendOnce(ctx, clientProvider(), force = false)
                delay(CHECK_MS)
            }
        }
    }

    /** 立即上报一帧（上线/cfg/命令回显/租约开启首帧，不受租约门控） */
    fun publishNow(ctx: Context, client: AgentClient?) = sendOnce(ctx, client, force = true)

    // 同步串行：定时上报与 publishNow 并发时，慢的那帧可能后发，
    // 旧日志覆盖服务端新日志。串行后后到的一帧更新，不会倒退。
    @Synchronized
    private fun sendOnce(ctx: Context, client: AgentClient?, force: Boolean) {
        // 无需求不上报：连权限清单都不查，2 秒定时器只做一次租约判断。
        if (!force && !watchActive()) return
        try {
            if (client?.isConnected() != true) return
            // 按实际使用页面组帧：force（上线/cfg/命令回显）全量；
            // live 全量；pushes 只推送记录；logs/perms 只对应分片。
            // 不查用不到的清单（权限清单二十多项、DevStatus 读 proc/StatFs）。
            val scopes = if (force) setOf("live") else watchScopes
            val full = "live" in scopes
            val j = if (full) TvState.read(ctx).json()
            else org.json.JSONObject().put("type", "state").put("partial", true)
            if (!full && "pushes" in scopes) {
                j.put("pushes", org.json.JSONArray(Pushes.views(ctx).map { it.json() }))
            }
            if (full || "perms" in scopes) {
                // 权限清单一轮只查一遍：变化日志与上报共用同一份。
                val perms = Perms.list(ctx)
                logPermChanges(ctx, perms)
                j.put("perms", Perms.statusJson(perms))
            }
            if (full) {
                // 弹窗设置/诊断入口显隐随全量帧同步服务端内存
                j.put("notifySettings", NotifyStore.settingsJson(ctx))
                j.put("diag", Diag.visible)
            }
            if (full || "dev" in scopes) {
                // 设备状态供实时画面面板；dev 分片供证书/地址页读实际显隐
                try { j.put("dev", DevStatus.snapshot(ctx)) } catch (e: Exception) { Diag.log("设备状态采集出错：$e") }
            }
            // 日志没变化时不重复上报整环（服务端缓存合并补齐）；
            // 换了连接（重连）服务端缓存为空，首帧必须带完整日志。
            val logSeq = Diag.seq
            val withLogs = (full || "logs" in scopes) &&
                (logSeq != lastLogSeq || client !== lastSentClient)
            if (withLogs) {
                j.put("logs", org.json.JSONArray(Diag.recent().takeLast(Diag.maxLines)))
            } else if (!full && "logs" in scopes) {
                j.put("logSeq", logSeq)
            }
            // 真正入队发送成功后才记已上报日志序号：发送失败下一轮重带，
            // 不能先标记后发送把这批日志吞掉。
            if (client.sendState(j)) {
                lastSentClient = client
                if (withLogs) lastLogSeq = logSeq
            }
        } catch (e: Exception) {
            Diag.log("状态上报出错：$e")
        }
    }

    fun stop() {
        job?.cancel()
        job = null
        watchUntilMs = 0L
        watchScopes = emptySet()
    }

    /**
     * 权限变化写入诊断日志（与网页「客户端权限」面板同一数据源，另含清单外的系统开关）。
     */
    private fun logPermChanges(ctx: Context, perms: List<Perms.Item>) {
        if (!permInit) {
            // 清掉旧版本落盘的权限快照残留；之后只用内存基线对比（首次只建基线不记日志）
            val prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
            if (prefs.contains("permSnapshot")) prefs.edit().remove("permSnapshot").apply()
            permInit = true
        }
        // id -> (中文名, granted, detailCode)；名称固定中文，诊断日志不随界面语言变
        val now = LinkedHashMap<String, Triple<String, Boolean, String>>()
        for (p in perms) {
            if (p.id in permIgnored) continue
            now[p.id] = Triple(if (p.nameRes != 0) Lang.log(Msg(p.nameRes)) else p.name,
                p.granted, p.detailCode ?: "")
        }
        // 权限清单外、同样是系统开关的四项：变化一样要留痕
        if (Build.VERSION.SDK_INT >= 33) now["post_notifications"] = Triple("通知栏权限",
            ctx.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED, "")
        if (Build.VERSION.SDK_INT >= 23) now["battery_opt"] = Triple("电池优化白名单",
            KeepAlive.isIgnoringBatteryOptimizations(ctx), "")
        now["write_secure_settings"] = Triple("安全设置写入（WRITE_SECURE_SETTINGS）",
            ctx.checkSelfPermission(Manifest.permission.WRITE_SECURE_SETTINGS) == PackageManager.PERMISSION_GRANTED, "")
        if (Build.VERSION.SDK_INT >= 31) now["exact_alarm"] = Triple("精确闹钟",
            runCatching { (ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager).canScheduleExactAlarms() }
                .getOrDefault(false), "")
        val nowMs = System.currentTimeMillis()
        for ((id, v) in now) {
            val (name, granted, detail) = v
            val snap = "$granted|$detail"
            val old = lastPerms[id]
            if (old == null || old == snap) {
                pendingPerms.remove(id)
                lastPerms[id] = snap
                continue
            }
            if (id in permDebounced) {
                val pending = pendingPerms[id]
                if (pending == null || pending.first != snap) {
                    pendingPerms[id] = snap to nowMs
                    continue
                }
                if (nowMs - pending.second < 6_000) continue
                pendingPerms.remove(id)
            }
            val oldGranted = old.substringBefore('|').toBoolean()
            Diag.log("[权限] $name " + when {
                // 闲置项 granted=已关闭（豁免），与其它项语义相反，按开关本身写
                id == "unused_app" -> if (granted) "已关闭（不再回收权限）" else "已开启（闲置将回收权限）"
                oldGranted != granted -> if (granted) "已开启" else "已关闭"
                else -> "状态变化：" + detailLabel(detail) // 档位变化，如精确->大致定位
            })
            lastPerms[id] = snap
        }
    }

    /** detailCode 的中文说明，供档位变化日志用 */
    private fun detailLabel(code: String): String = when (code) {
        "location_approx" -> "仅大致定位"
        "sms_read_only" -> "仅可读取短信"
        "sms_send_only" -> "仅可发送短信"
        "wireless_paired" -> "已配对"
        "wireless_unpaired" -> "未配对"
        "wireless_off" -> "无线调试未开启"
        "wireless_no_wifi" -> "无 WiFi"
        "root_granted" -> "Root 已授权"
        "root_no_su" -> "无 su（未 root）"
        "root_denied" -> "Root 已拒绝"
        "root_unverified" -> "Root 未验证"
        "virtual_running" -> "虚拟屏运行中"
        "virtual_available" -> "虚拟屏可用"
        "virtual_need_adb" -> "虚拟屏需要 ADB 授权"
        "" -> "完整授权"
        else -> if (code.startsWith("adb_")) "ADB 状态 $code" else code
    }
}
