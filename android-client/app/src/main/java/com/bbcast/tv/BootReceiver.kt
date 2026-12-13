package com.bbcast.tv

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.os.Build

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
        // LOCKED_BOOT 时凭据加密存储未解锁，prefs/filesDir 不可用，等 BOOT_COMPLETED 再拉起
        if (intent.action == Intent.ACTION_LOCKED_BOOT_COMPLETED &&
            Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            val um = ctx.getSystemService(Context.USER_SERVICE) as android.os.UserManager
            if (!um.isUserUnlocked) return
        }
        // 开机自启受开关控制；应用被覆盖安装后的自恢复不受影响，避免升级后设备掉线
        if (intent.action != Intent.ACTION_MY_PACKAGE_REPLACED && !AutoStart.enabled(ctx)) {
            Diag.log("收到 ${intent.action}，但开机自启已关闭，跳过")
            return
        }
        Diag.log("收到 ${intent.action}，启动网页服务")
        val svc = Intent(ctx, AgentService::class.java)
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) ctx.startForegroundService(svc) else ctx.startService(svc)
        } catch (e: Exception) {
            Diag.log("拉起 Agent 服务失败：${e.javaClass.simpleName} ${e.message}")
        }
        // 重置周期看门狗，形成「被杀→闹钟→拉起→再布防」的自维持保活循环
        KeepAlive.scheduleWatchdog(ctx)
    }
}
