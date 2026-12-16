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
 * 监视 TvState 变化并上报 `{t:"state", data:{...}}`。
 * 无障碍这类系统设置没有统一变化通知，定时比较即可；与旧实现一致。
 */
object StatePublisher {
    private var job: Job? = null
    private var lastLogSeq = -1L
    private var lastLogSentAt = 0L

    /**
     * 上一次的权限快照（id -> "granted|detailCode"）：系统设置类权限没有统一广播，
     * 靠每 2s 对比发现是否刚被开启/关闭。权限状态只在内存里对比、上报服务端内存，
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
        lastLogSentAt = 0L
        job = scope.launch(Dispatchers.Default) {
            while (isActive) {
                sendOnce(ctx, clientProvider())
                delay(2000)
            }
        }
    }

    /** 立即上报一次（设备端开关等改动后调用，让网页无需等下一个 2s 周期） */
    fun publishNow(ctx: Context, client: AgentClient?) = sendOnce(ctx, client)

    // 同步串行：定时上报与 publishNow 并发时，慢的那帧可能后发，
    // 旧日志覆盖服务端新日志，且已报标记已推进，要等 30 秒兜底才纠正。
    @Synchronized
    private fun sendOnce(ctx: Context, client: AgentClient?) {
        try {
            logPermChanges(ctx)
            // 未连接时不组装不上报：此前照常组装并把日志标记为已上报，
            // 帧实际被丢弃，上线后 seq 没再变化就一直省略 logs，
            // 诊断日志要等 30 秒兜底才出现（低端安卓 9 握手慢更明显）。
            if (client?.isConnected() != true) return
            val now = TvState.read(ctx)
            val j = now.json()
            // 附带客户端权限状态与诊断日志（供网页左侧诊断日志 / 右侧权限面板显示）
            j.put("perms", Perms.statusJson(ctx))
            // 弹窗允许复制/允许关闭实时设置：客户端保存值上报，服务端同步到内存供网页开关显示
            j.put("notifySettings", NotifyStore.settingsJson(ctx))
            // diag 只表示设备上是否显示诊断入口；日志无论开关都照常上报，服务端诊断页始终有内容
            j.put("diag", Diag.visible)
            // 日志没变化时不重复上报 500 行（服务端用缓存补齐），降低设备与网页 CPU
            val nowMs = System.currentTimeMillis()
            val logSeq = Diag.seq
            val withLogs = logSeq != lastLogSeq || nowMs - lastLogSentAt > 30_000
            if (withLogs) {
                j.put("logs", org.json.JSONArray(Diag.recent().takeLast(Diag.maxLines)))
            }
            // 设备状态（型号/配置/网络/CPU/内存/存储/开机自启），供网页右侧「设备状态」面板
            try { j.put("dev", DevStatus.snapshot(ctx)) } catch (e: Exception) { Diag.log("设备状态采集出错：$e") }
            // 真正入队发送成功后才记已上报：发送失败/队列满时下一周期重带日志，
            // 不能先标记后发送把这一批日志吞掉。
            if (client.sendState(j) && withLogs) {
                lastLogSeq = logSeq
                lastLogSentAt = nowMs
            }
        } catch (e: Exception) {
            Diag.log("状态上报出错：$e")
        }
    }

    fun stop() {
        job?.cancel()
        job = null
    }

    /** 权限变化写入诊断日志（与网页「客户端权限」面板同一数据源，另含清单外的系统开关） */
    @Synchronized
    private fun logPermChanges(ctx: Context) {
        if (!permInit) {
            // 清掉旧版本落盘的权限快照残留；之后只用内存基线对比（首次只建基线不记日志）
            val prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
            if (prefs.contains("permSnapshot")) prefs.edit().remove("permSnapshot").apply()
            permInit = true
        }
        // id -> (中文名, granted, detailCode)；名称固定中文，诊断日志不随界面语言变
        val now = LinkedHashMap<String, Triple<String, Boolean, String>>()
        for (p in Perms.list(ctx)) {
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
