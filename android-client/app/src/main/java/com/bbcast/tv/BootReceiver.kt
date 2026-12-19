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
        // 覆盖安装会解绑/移除无障碍：清手动关判定窗防误判永久停用自恢复，
        // 并记状态快照（设置/绑定/写权限通道）供诊断。保活关也照记，
        // 这只是清标记+日志，不拉起任何服务。
        if (intent.action == Intent.ACTION_MY_PACKAGE_REPLACED) {
            AgentService.notePackageReplaced(ctx)
        }
        // 保活看门狗关=真关：开机/解锁/覆盖安装/看门狗闹钟一律不自动拉回，
        // 含覆盖安装自恢复（用户手动打开 App 仍正常启动，不走这里）
        if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) {
            KeepAlive.cancelWatchdog(ctx)
            Diag.log("收到 ${intent.action}，但保活看门狗已关闭，不自动拉起 Agent")
            return
        }
        if (intent.action == KeepAlive.ACTION_WATCHDOG) {
            if (intent.getStringExtra(KeepAlive.EXTRA_ALARM_KIND) == KeepAlive.KIND_REVIVE) {
                KeepAlive.noteReviveFired(ctx)
            }
            // 60 秒周期看门狗：Agent 还活着只续排下一轮，不重拉服务、
            // 不刷诊断日志；进程已被清理全部杀掉时 running 随进程归零，
            // 走下面正常拉起。快速拉回触发时同理，服务已自恢复就不重复拉。
            if (AgentService.running) {
                KeepAlive.scheduleWatchdog(ctx)
                return
            }
        }
        // 开机自启受开关控制；覆盖安装自恢复与保活看门狗闹钟不受影响——
        // 看门狗归保活开关管，开机自启关时被杀仍要能拉回，避免设备掉线
        if (intent.action != Intent.ACTION_MY_PACKAGE_REPLACED &&
            intent.action != KeepAlive.ACTION_WATCHDOG && !AutoStart.enabled(ctx)) {
            Diag.log("收到 ${intent.action}，但开机自启已关闭，跳过")
            return
        }
        Diag.log("收到 ${intent.action}，启动网页服务")
        // 开机/覆盖升级后屏幕采集授权随进程消失。任务必须交给 Agent 常驻服务：
        // BroadcastReceiver 的生命周期在 onReceive 返回后即结束，Handler 延时任务
        // 可能随进程回收丢失；且开机瞬间无障碍常尚未绑定，按当时状态判断会静默跳过。
        // 看门狗闹钟也走本接收器（每 60 秒），不得误当开机反复弹授权
        val source = when (intent.action) {
            Intent.ACTION_MY_PACKAGE_REPLACED -> "覆盖升级"
            Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_LOCKED_BOOT_COMPLETED,
            "android.intent.action.QUICKBOOT_POWERON", "com.htc.intent.action.QUICKBOOT_POWERON" -> "开机"
            Intent.ACTION_USER_PRESENT -> "开机解锁"
            else -> null
        }
        // 开机类来源只在开机窗口内带标记：USER_PRESENT 每次解锁都来，
        // 日常解锁不算开机自启，不自动弹采集授权（也不刷跳过日志）。
        // 覆盖升级是显式事件，不受窗口限。
        val consentSource = source?.takeIf {
            it == "覆盖升级" || android.os.SystemClock.elapsedRealtime() <= 20 * 60_000L
        }
        val svc = Intent(ctx, AgentService::class.java)
        if (consentSource != null) svc.putExtra(AgentService.EXTRA_SCREEN_CONSENT_SOURCE, consentSource)
        var started = false
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) ctx.startForegroundService(svc) else ctx.startService(svc)
            started = true
        } catch (e: Exception) {
            Diag.log("拉起 Agent 服务失败：${e.javaClass.simpleName} ${e.message}")
            // 后台启动前台服务被拦（无障碍绑定/持久化任务等非豁免路径）时，
            // 排精确闹钟再拉：精确闹钟触发本身是豁免情形，60 秒后重试
            KeepAlive.scheduleRevive(ctx, 60_000L)
        }
        if (started && consentSource != null) Diag.log("[权限] $consentSource 屏幕采集授权任务已交给 Agent 等待无障碍绑定")
        // 重置周期看门狗，形成「被杀→闹钟→拉起→再布防」的自维持保活循环
        KeepAlive.scheduleWatchdog(ctx)
    }
}
