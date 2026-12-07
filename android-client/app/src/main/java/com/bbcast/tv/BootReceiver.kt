package com.bbcast.tv

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/** 开机、以及通过推送给自己升级后，自动拉起网页服务 */
class BootReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        Diag.log("收到 ${intent.action}，启动网页服务")
        ctx.startForegroundService(Intent(ctx, AgentService::class.java))
    }
}
