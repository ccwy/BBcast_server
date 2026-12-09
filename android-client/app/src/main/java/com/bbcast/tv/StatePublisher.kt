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
 * 输入法、无障碍这类系统设置没有统一变化通知，定时比较即可；与旧实现一致。
 */
object StatePublisher {
    private var job: Job? = null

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
            val now = TvState.read(ctx)
            val j = now.json()
            // 附带客户端权限状态与诊断日志（供网页左侧诊断日志 / 右侧权限面板显示）
            j.put("perms", Perms.statusJson(ctx))
            j.put("logs", org.json.JSONArray(Diag.recent().takeLast(120)))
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
}
