package com.bbcast.tv

import android.content.Context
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

    /** 上一次的权限快照：系统设置类权限没有统一广播，靠每 2s 对比发现是否刚被开启/关闭 */
    private val lastPerms = HashMap<String, Boolean>()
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

    /** 权限变化写入诊断日志（与网页「客户端权限」面板同一数据源） */
    private fun logPermChanges(ctx: Context) {
        val perms = Perms.list(ctx)
        if (!permInit) {
            for (p in perms) lastPerms[p.id] = p.granted
            permInit = true
            return
        }
        for (p in perms) {
            val old = lastPerms[p.id]
            if (old != null && old != p.granted && p.id !in permIgnored) {
                Diag.log("[权限] ${if (p.nameRes != 0) Lang.log(Msg(p.nameRes)) else p.name} " + if (p.granted) "已开启" else "已关闭")
            }
            lastPerms[p.id] = p.granted
        }
    }
}
