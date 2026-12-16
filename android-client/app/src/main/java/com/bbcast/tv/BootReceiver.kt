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

    /** 写入开关并返回写入后的实际值（commit 同步落盘，刚下发就被杀/断电不回退） */
    fun set(ctx: Context, on: Boolean): Boolean {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putBoolean(KEY, on).commit()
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
        // 保活看门狗关=真关：开机/解锁/覆盖安装/看门狗闹钟一律不自动拉回，
        // 含覆盖安装自恢复（用户手动打开 App 仍正常启动，不走这里）
        if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) {
            Diag.log("收到 ${intent.action}，但保活看门狗已关闭，不自动拉起 Agent")
            return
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
        // 开机/覆盖升级后屏幕采集授权随进程消失：无障碍已开启时自动拉起客户端
        // 请求授权并由无障碍自动确认（安卓 9 直接拉，10+ 悬浮窗/全屏通知）；
        // 无障碍未开启不弹窗打扰，等服务端触发或手动授权。延迟几秒等系统就绪。
        if (Setup.accessibilityOn(ctx)) {
            val appCtx = ctx.applicationContext
            android.os.Handler(android.os.Looper.getMainLooper()).postDelayed({
                Perms.requestScreenConsent(appCtx, "开机")
            }, 5000)
        }
    }
}
