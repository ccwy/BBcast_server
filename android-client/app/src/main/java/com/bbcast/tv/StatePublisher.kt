package com.bbcast.tv

import android.Manifest
import android.app.AlarmManager
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioManager
import android.os.Build
import com.bbcast.tv.rtc.RtcSession
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch

/**
 * 监视 TvState 变化并上报 `{t:"state", data:{...}}`。
 *
 * 上报节奏（省电）：每 2 秒只做一次本地轻量签名比对（权限清单查一遍 +
 * 若干内存标志/开关，不组装全帧、不采 DevStatus、不发包）；签名或诊断
 * 日志序号有变化立即上报全帧，无变化不发；另每 60 秒强制上报一次全帧
 * （全局上报），刷新签名外的易变指标（CPU/内存/存储/流量/电量/运行时长）。
 * 服务端变更（cfg/命令）走 publishNow 立即上报，不等签名比对。
 * 连接保活靠独立的 15 秒心跳帧，不依赖状态帧频率。
 * 无障碍这类系统设置没有统一变化通知，靠 2 秒签名比对发现，延迟至多 2 秒。
 */
object StatePublisher {
    private const val CHECK_MS = 2_000L
    private const val GLOBAL_MS = 60_000L

    private var job: Job? = null
    private var lastLogSeq = -1L
    /** 上一帧成功上报时的签名与时刻：签名未变且未到全局周期就不发 */
    private var lastSignature: String? = null
    private var lastSentAt = 0L
    /** 上一帧发给的连接：换连接（重连）后服务端无日志缓存，首帧必须带日志 */
    private var lastSentClient: AgentClient? = null

    /**
     * 上一次的权限快照（id -> "granted|detailCode"）：系统设置类权限没有统一广播，
     * 靠每 2 秒签名比对发现是否刚被开启/关闭。权限状态只在内存里对比、上报服务端内存，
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
        lastSignature = null
        lastSentAt = 0L
        lastSentClient = null
        job = scope.launch(Dispatchers.Default) {
            while (isActive) {
                sendOnce(ctx, clientProvider(), force = false)
                delay(CHECK_MS)
            }
        }
    }

    /** 立即上报一次（上线/cfg/设备端开关等改动后调用，不等签名比对与全局周期） */
    fun publishNow(ctx: Context, client: AgentClient?) = sendOnce(ctx, client, force = true)

    // 同步串行：定时比对与 publishNow 并发时，慢的那帧可能后发，
    // 旧日志覆盖服务端新日志。串行后后到的一帧签名更新，不会倒退。
    @Synchronized
    private fun sendOnce(ctx: Context, client: AgentClient?, force: Boolean) {
        try {
            // 权限清单一轮只查一遍：变化日志、签名、全帧共用同一份，
            // 不再像旧实现那样 logPermChanges 与 statusJson 各查一遍。
            val perms = Perms.list(ctx)
            val extraPerms = logPermChanges(ctx, perms)
            // 未连接时不组装不上报，也不推进签名/全局计时：此前照常组装并把
            // 日志标记为已上报，帧实际被丢弃，上线后 seq 没再变化就一直省略
            // logs，诊断日志要等兜底才出现（低端安卓 9 握手慢更明显）。
            if (client?.isConnected() != true) return
            val nowMs = System.currentTimeMillis()
            val signature = signature(ctx, perms, extraPerms)
            // 无变化且未到 60 秒全局周期：不组装全帧、不发包（省射频与 CPU）。
            // 易变指标（CPU/内存/电量等）不在签名里，靠全局帧刷新。
            if (!force && signature == lastSignature && nowMs - lastSentAt < GLOBAL_MS) return
            val j = TvState.read(ctx).json()
            // 附带客户端权限状态与诊断日志（供网页左侧诊断日志 / 右侧权限面板显示）
            j.put("perms", Perms.statusJson(perms))
            // 弹窗允许复制/允许关闭实时设置：客户端保存值上报，服务端同步到内存供网页开关显示
            j.put("notifySettings", NotifyStore.settingsJson(ctx))
            // diag 只表示设备上是否显示诊断入口；日志无论开关都照常上报，服务端诊断页始终有内容
            j.put("diag", Diag.visible)
            // 日志没变化时不重复上报整环（服务端用上一帧缓存补齐）；
            // 换了连接（重连）服务端缓存为空，首帧必须带完整日志。
            val logSeq = Diag.seq
            val withLogs = logSeq != lastLogSeq || client !== lastSentClient
            if (withLogs) {
                j.put("logs", org.json.JSONArray(Diag.recent().takeLast(Diag.maxLines)))
            }
            // 设备状态（型号/配置/网络/CPU/内存/存储/开机自启），供网页右侧「设备状态」面板
            try { j.put("dev", DevStatus.snapshot(ctx)) } catch (e: Exception) { Diag.log("设备状态采集出错：$e") }
            // 真正入队发送成功后才记已上报：发送失败/队列满时下一轮（2 秒后）
            // 签名仍与 lastSignature 不同会重发，不能先标记后发送把变化吞掉。
            if (client.sendState(j)) {
                lastSignature = signature
                lastSentAt = nowMs
                lastSentClient = client
                if (withLogs) lastLogSeq = logSeq
            }
        } catch (e: Exception) {
            Diag.log("状态上报出错：$e")
        }
    }

    /**
     * 变化签名：状态帧里「有意义的变化」才进签名，易变指标不进。
     * 进：诊断日志序号、权限清单、采集方式/传输、音量、功能可用性输入
     * （无障碍/ADB/安装/遥控/连接错误）、设备名、各类开关与地址配置、
     * 推送记录状态。不进：CPU/内存/存储/累计流量/电量/运行时长/应用占用
     * ——这些每轮都在变，进了签名就等于每 2 秒必发，靠 60 秒全局帧刷新。
     * 网络类型/SSID/充电状态变化通常伴随诊断日志（网络恢复等）触发上报，
     * 其余情况最迟 60 秒全局帧带出。
     */
    private fun signature(ctx: Context, perms: List<Perms.Item>, extraPerms: String): String {
        val sb = StringBuilder(512)
        sb.append(Diag.seq).append('|').append(Diag.visible).append('|').append(Lang.effective(ctx))
        sb.append('|').append(TvState.tvName(ctx))
        for (p in perms) {
            sb.append('|').append(p.id).append('=').append(p.granted).append(':').append(p.detailCode ?: "")
        }
        sb.append('|').append(extraPerms)
        // 采集方式与传输通道（与 TvState.read 同口径，只读内存标志）
        sb.append('|').append(
            when {
                VirtualScreen.controlActive -> "virtual"
                ScreenStreamer.streaming -> "screen"
                ScreenShotMode.isRunning() -> ScreenShotMode.backend()
                else -> "none"
            }
        ).append(':').append(
            when {
                RtcSession.videoActive() -> "rtc"
                ScreenStreamer.streaming -> "ws"
                else -> "none"
            }
        )
        // 音量/静音：硬件音量键改动没有日志，靠签名发现
        runCatching {
            val audio = ctx.getSystemService(AudioManager::class.java)
            val max = audio.getStreamMaxVolume(AudioManager.STREAM_MUSIC)
            val vol = if (max > 0) audio.getStreamVolume(AudioManager.STREAM_MUSIC) * 100 / max else 0
            sb.append('|').append(vol).append(':').append(audio.isStreamMute(AudioManager.STREAM_MUSIC))
        }
        // 功能可用性（features）的其余输入：连接错误、遥控模式/连接中/错误
        sb.append('|').append(AgentService.startError?.hashCode() ?: 0)
        sb.append('|').append(Remote.mode()).append(':').append(Remote.connecting)
            .append(':').append(Remote.error?.hashCode() ?: 0)
        // 弹窗设置、开机自启、看门狗、服务端地址与显隐配置
        sb.append('|').append(NotifyStore.allowCopy(ctx)).append(':').append(NotifyStore.allowClose(ctx))
        sb.append('|').append(AutoStart.enabled(ctx)).append('|').append(Watchdogs.all(ctx))
        // 显隐只取服务端持久化原值（prefs 读）：addrInputVisible/certPickVisible
        // 含文件/assets 检查，不进 2 秒签名；本地临时隐藏由 cfg 的 publishNow
        // 或伴随诊断日志触发上报，最迟 60 秒全局帧带出。
        sb.append('|').append(ServerConfig.baseUrl(ctx))
            .append(':').append(ServerConfig.serverAddrInputShow(ctx))
            .append(':').append(ServerConfig.serverCertPickShow(ctx))
        // 推送记录（状态/备注/held；上传进度有独立进度帧，不进签名）
        sb.append('|').append(Pushes.signature())
        return sb.toString()
    }

    fun stop() {
        job?.cancel()
        job = null
    }

    /**
     * 权限变化写入诊断日志（与网页「客户端权限」面板同一数据源，另含清单外的系统开关）。
     * 返回清单外四项的快照串，供变化签名使用（这四项不在 perms 里，
     * 不进签名的话它们的变化要等 60 秒全局帧才上报）。
     */
    private fun logPermChanges(ctx: Context, perms: List<Perms.Item>): String {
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
        return listOf("post_notifications", "battery_opt", "write_secure_settings", "exact_alarm")
            .joinToString(",") { id -> "$id=${now[id]?.second}" }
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
