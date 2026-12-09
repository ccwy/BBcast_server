package com.bbcast.tv

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/**
 * 开机自启开关：网页「设备状态」面板可远程控制，取值持久化在 SharedPreferences。
 * 默认开启，保持升级前的既有行为。
 */
object AutoStart {
    private const val PREF = "bbcast"
    private const val KEY = "bootAutostart"

    fun enabled(ctx: Context): Boolean =
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getBoolean(KEY, true)

    /** 写入开关并返回写入后的实际值 */
    fun set(ctx: Context, on: Boolean): Boolean {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putBoolean(KEY, on).apply()
        return on
    }
}

/** 开机后自动拉起网页服务（可在网页端关闭；系统升级本应用后的自恢复始终生效） */
class BootReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        // 开机自启受开关控制；应用被覆盖安装后的自恢复不受影响，避免升级后设备掉线
        if (intent.action == Intent.ACTION_BOOT_COMPLETED && !AutoStart.enabled(ctx)) {
            Diag.log("收到 ${intent.action}，但开机自启已关闭，跳过")
            return
        }
        Diag.log("收到 ${intent.action}，启动网页服务")
        ctx.startForegroundService(Intent(ctx, AgentService::class.java))
    }
}
