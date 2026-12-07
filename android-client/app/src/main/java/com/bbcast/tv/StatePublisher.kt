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
            var last: TvState? = null
            while (isActive) {
                try {
                    val now = TvState.read(ctx)
                    if (last == null || now != last) {
                        clientProvider()?.takeIf { it.isConnected() }?.sendState(now.json())
                        last = now
                    }
                } catch (e: Exception) {
                    Diag.log("状态上报出错：$e")
                }
                delay(2000)
            }
        }
    }

    fun stop() {
        job?.cancel()
        job = null
    }
}
