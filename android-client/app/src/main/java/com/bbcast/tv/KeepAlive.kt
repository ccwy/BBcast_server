package com.bbcast.tv

import android.app.AlarmManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.PowerManager
import android.os.SystemClock
import android.provider.Settings

/**
 * 跨 Android 6(API 23) ~ Android 17 的保活辅助。
 *
 * 保活在不同版本面临的限制不同：
 *  - Android 6+：Doze / App Standby，系统会在息屏后限制后台网络与唤醒；
 *  - Android 8+：后台服务限制，必须前台服务才能长期存活（本 App 已是前台服务）；
 *  - Android 9+：省电策略更激进；
 *  - Android 12+：前台服务启动限制、精确闹钟需权限；
 *  - Android 13+：通知需 POST_NOTIFICATIONS 权限；Android 14+：前台服务类型必须声明。
 *
 * 这里提供三件与版本无关、且都不需要危险权限的手段：
 *  1) 引导加入电池优化白名单（Doze 下大幅降低被杀概率）；
 *  2) 用 setAndAllowWhileIdle 的周期 Alarm 作为「看门狗」，即使进程被杀也能定期拉回；
 *  3) 前台服务 + START_STICKY + onTaskRemoved 兜底（在 AgentService 内处理，
 *     保活看门狗关时 STICKY 改 NOT_STICKY、划任务不拉回、闹钟/Job/开机广播全停）。
 */
object KeepAlive {
    private const val ALARM_REQ = 0xBBCA57
    // 快速拉回闹钟用独立 PendingIntent：与 15 分钟周期看门狗并存，
    // onDestroy 等后续布防不会把已排的 3 秒拉回覆盖成 15 分钟。
    private const val REVIVE_REQ = 0xBBCA5A
    const val ACTION_WATCHDOG = "com.bbcast.tv.WATCHDOG"

    /** 是否已在电池优化白名单（API 23 以下恒 true） */
    fun isIgnoringBatteryOptimizations(ctx: Context): Boolean {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.M) return true
        return try {
            val pm = ctx.getSystemService(Context.POWER_SERVICE) as PowerManager
            pm.isIgnoringBatteryOptimizations(ctx.packageName)
        } catch (_: Exception) {
            true
        }
    }

    /**
     * 弹系统对话框请求忽略电池优化；无此页的 ROM 回退到电池优化列表设置页。
     * 必须在前台（Activity）调用，后台 startActivity 会被系统拦截。
     * 自动申请带 7 天冷却（拒绝后不会每次打开都弹）；用户主动点击时 force 跳过冷却。
     */
    fun requestIgnoreBatteryOptimizations(ctx: Context, force: Boolean = false) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.M) return
        if (isIgnoringBatteryOptimizations(ctx)) return
        val sp = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        val now = System.currentTimeMillis()
        if (!force && now - sp.getLong("battOptAskedAt", 0L) < 7 * 24 * 3600_000L) return
        sp.edit().putLong("battOptAskedAt", now).apply()
        try {
            val i = Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS)
            i.data = Uri.parse("package:" + ctx.packageName)
            i.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            ctx.startActivity(i)
            Diag.log("[权限] 打开电池优化白名单申请")
        } catch (e: Exception) {
            try {
                val i = Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS)
                i.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                ctx.startActivity(i)
            } catch (_: Exception) {
                Diag.log("请求电池优化白名单失败：${e.message}")
            }
        }
    }

    /** 部署周期看门狗（默认 15 分钟一次）。API 23+ 用 setAndAllowWhileIdle，Doze 下仍能有限唤醒。 */
    fun scheduleWatchdog(ctx: Context, intervalMs: Long = 15 * 60 * 1000L) {
        // 看门狗开关关：不布防并取消已有闹钟（进程被杀后不再被拉回，按用户选择）
        if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) { cancelWatchdog(ctx); return }
        scheduleAlarm(ctx, ALARM_REQ, intervalMs, "部署看门狗")
    }

    /**
     * 快速拉回：划任务/服务被销毁/拉起被后台限制拦下时排一个几秒后的闹钟。
     * 闹钟由系统持有，进程随后被杀也不消失（强行停止除外：系统会清掉全部
     * 闹钟/Job 并置 stopped 状态，任何手段都唤不醒，只能手动打开）。
     * 精确闹钟触发还是 Android 12+ 后台启动前台服务的豁免情形，
     * 经 BootReceiver 拉 Agent 不会被 ForegroundServiceStartNotAllowed 拦。
     * 返回是否用了精确闹钟（未授予时是非精确闹钟，系统可能延迟触发）。
     */
    fun scheduleRevive(ctx: Context, delayMs: Long): Boolean {
        if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) { cancelRevive(ctx); return false }
        return scheduleAlarm(ctx, REVIVE_REQ, delayMs, "部署快速拉回闹钟")
    }

    private fun scheduleAlarm(ctx: Context, req: Int, delayMs: Long, what: String): Boolean {
        return try {
            val am = ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager
            val pi = watchdogIntent(ctx, req)
            val triggerAt = SystemClock.elapsedRealtime() + delayMs
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && am.canScheduleExactAlarms()) {
                am.setExactAndAllowWhileIdle(AlarmManager.ELAPSED_REALTIME_WAKEUP, triggerAt, pi)
                true
            } else if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                am.setAndAllowWhileIdle(AlarmManager.ELAPSED_REALTIME_WAKEUP, triggerAt, pi)
                false
            } else {
                am.set(AlarmManager.ELAPSED_REALTIME_WAKEUP, triggerAt, pi)
                true
            }
        } catch (e: Exception) {
            Diag.log("$what 失败：${e.message}")
            false
        }
    }

    fun cancelWatchdog(ctx: Context) {
        try {
            val am = ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager
            am.cancel(watchdogIntent(ctx, ALARM_REQ))
            am.cancel(watchdogIntent(ctx, REVIVE_REQ))
        } catch (_: Exception) {}
    }

    private fun cancelRevive(ctx: Context) {
        try {
            val am = ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager
            am.cancel(watchdogIntent(ctx, REVIVE_REQ))
        } catch (_: Exception) {}
    }

    private fun watchdogIntent(ctx: Context, req: Int): PendingIntent {
        val i = Intent(ctx, BootReceiver::class.java).setAction(ACTION_WATCHDOG)
        var flags = PendingIntent.FLAG_UPDATE_CURRENT
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
            flags = flags or PendingIntent.FLAG_IMMUTABLE
        }
        return PendingIntent.getBroadcast(ctx, req, i, flags)
    }
}
