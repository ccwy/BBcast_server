package com.bbcast.tv

import android.Manifest
import android.app.AlarmManager
import android.content.Context
import android.content.pm.PackageManager
import android.os.Build
import org.json.JSONObject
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
     * 靠每 2s 对比发现是否刚被开启/关闭。快照落盘持久化——在系统设置里改权限
     * （含暂停闲置应用活动）常被系统杀进程重启，纯内存基线会把这次变化吞掉。
     */
    private val lastPerms = HashMap<String, String>()
    private var permInit = false
    /** 这些项由各自模块记录（采集服务/无障碍服务都有明确日志），这里跳过避免重复 */
    private val permIgnored = setOf("screen", "screenshot", "accessibility", "boot", "app_list")

    fun start(ctx: Context, clientProvider: () -> AgentClient?, scope: CoroutineScope) {
        stop()
        job = scope.launch(Dispatchers.Default) {
            while (isActive) {
                sendOnce(ctx, clientProvider())
                delay(2000)
            }
        }
    }

    /** 立即上报一次（设备端开关等改动后调用，让网页无需等下一个 2s 周期） */
    fun publishNow(ctx: Context, client: AgentClient?) = sendOnce(ctx, client)

    private fun sendOnce(ctx: Context, client: AgentClient?) {
        try {
            logPermChanges(ctx)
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
            if (Diag.seq != lastLogSeq || nowMs - lastLogSentAt > 30_000) {
                j.put("logs", org.json.JSONArray(Diag.recent().takeLast(Diag.maxLines)))
                lastLogSeq = Diag.seq
                lastLogSentAt = nowMs
            }
            // 设备状态（型号/配置/网络/CPU/内存/存储/开机自启），供网页右侧「设备状态」面板
            try { j.put("dev", DevStatus.snapshot(ctx)) } catch (e: Exception) { Diag.log("设备状态采集出错：$e") }
            client?.takeIf { it.isConnected() }?.sendState(j)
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
        val prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        if (!permInit) {
            // 恢复上次进程的快照：进程被杀期间改掉的权限，重启后第一次对比就能记上；
            // 全新安装/旧版本升级无快照时只建基线不刷屏，之后的变化照常记。
            runCatching {
                val saved = JSONObject(prefs.getString("permSnapshot", "") ?: "")
                for (k in saved.keys()) lastPerms[k] = saved.optString(k)
            }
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
        var changed = false
        for ((id, v) in now) {
            val (name, granted, detail) = v
            val snap = "$granted|$detail"
            val old = lastPerms[id]
            if (old != null && old != snap) {
                val oldGranted = old.substringBefore('|').toBoolean()
                Diag.log("[权限] $name " + when {
                    // 闲置项 granted=已关闭（豁免），与其它项语义相反，按开关本身写
                    id == "unused_app" -> if (granted) "已关闭（不再回收权限）" else "已开启（闲置将回收权限）"
                    oldGranted != granted -> if (granted) "已开启" else "已关闭"
                    else -> "状态变化：" + detailLabel(detail) // 档位变化，如精确->大致定位
                })
                changed = true
            } else if (old == null) changed = true // 新项建基线
            lastPerms[id] = snap
        }
        if (changed) prefs.edit().putString("permSnapshot", JSONObject(lastPerms as Map<*, *>).toString()).apply()
    }

    /** detailCode 的中文说明，供档位变化日志用 */
    private fun detailLabel(code: String): String = when (code) {
        "location_approx" -> "仅大致定位"
        "sms_read_only" -> "仅可读取短信"
        "sms_send_only" -> "仅可发送短信"
        "" -> "完整授权"
        else -> if (code.startsWith("adb_")) "ADB 状态 $code" else code
    }
}
