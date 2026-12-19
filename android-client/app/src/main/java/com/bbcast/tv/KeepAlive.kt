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
 *  2) 60 秒周期 Alarm 看门狗 + 划任务/服务销毁后的快速拉回 Alarm，
 *     即使进程被多任务页「清理全部」直接杀掉（来不及走 onDestroy），
 *     系统持有的闹钟也能把 Agent 拉回；存活时看门狗只续排、不重拉服务；
 *  3) 前台服务 + START_STICKY + onTaskRemoved 兜底（在 AgentService 内处理，
 *     保活看门狗关时 STICKY 改 NOT_STICKY、划任务不拉回、闹钟/Job/开机广播全停）。
 */
object KeepAlive {
    private const val ALARM_REQ = 0xBBCA57
    // 快速拉回闹钟用独立 PendingIntent：与 60 秒周期看门狗并存。
    private const val REVIVE_REQ = 0xBBCA5A
    const val ACTION_WATCHDOG = "com.bbcast.tv.WATCHDOG"
    const val EXTRA_ALARM_KIND = "alarm_kind"
    const val KIND_PERIODIC = "periodic"
    const val KIND_REVIVE = "revive"
    // 已排快速拉回的墙钟触发时刻：后续更晚的拉回（如 onDestroy 的 30 秒）
    // 不得覆盖已排的更早拉回（如划任务的 3 秒）。落盘防进程随即被杀丢失。
    private const val KEY_REVIVE_AT = "keepAliveReviveAt"
    private const val KEY_REVIVE_EXACT = "keepAliveReviveExact"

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

    /**
     * 部署周期看门狗（默认 60 秒一次，与现有 FGS/START_STICKY/持久化 Job/
     * 无障碍心跳一起保活）。进程存活时 BootReceiver 只续排下一轮，不重拉
     * 服务、不刷日志，分钟级唤醒开销可忽略；进程被清理全部直接杀掉、
     * onTaskRemoved/onDestroy 都没来得及跑时，最迟约 60 秒被闹钟拉回
     * （Doze/ROM 限流时系统可能延迟，强行停止则闹钟被系统清掉、无法拉回）。
     */
    fun scheduleWatchdog(ctx: Context, intervalMs: Long = 60_000L) {
        // 看门狗开关关：不布防并取消已有闹钟（进程被杀后不再被拉回，按用户选择）
        if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) { cancelWatchdog(ctx); return }
        scheduleAlarm(ctx, ALARM_REQ, intervalMs, "部署看门狗", KIND_PERIODIC)
    }

    /**
     * 快速拉回：划任务/服务被销毁/拉起被后台限制拦下时排一个几秒后的闹钟。
     * 闹钟由系统持有，进程随后被杀也不消失（强行停止除外：系统会清掉全部
     * 闹钟/Job 并置 stopped 状态，任何手段都唤不醒，只能手动打开）。
     * 精确闹钟触发还是 Android 12+ 后台启动前台服务的豁免情形，
     * 经 BootReceiver 拉 Agent 不会被 ForegroundServiceStartNotAllowed 拦。
     * 返回是否用了精确闹钟（未授予时是非精确闹钟，系统可能延迟触发）。
     */
    @Synchronized
    fun scheduleRevive(ctx: Context, delayMs: Long): Boolean {
        if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) { cancelRevive(ctx); return false }
        val sp = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        val now = System.currentTimeMillis()
        val wantAt = now + delayMs
        val pendingAt = sp.getLong(KEY_REVIVE_AT, 0L)
        // 已有更早（或相同）的快速拉回在排：保留它，不被更晚的覆盖。
        // 典型：划任务排 3 秒后进程被杀、onDestroy 又排 30 秒，旧实现
        // 同 PendingIntent 直接覆盖，3 秒拉回被推迟到 30 秒。
        if (pendingAt in (now + 1)..wantAt) return sp.getBoolean(KEY_REVIVE_EXACT, false)
        val exact = scheduleAlarm(ctx, REVIVE_REQ, delayMs, "部署快速拉回闹钟", KIND_REVIVE)
            ?: return false // 闹钟没排上不留标记，后续重试不被假标记挡住
        // commit 同步落盘：排完闹钟进程马上被杀，标记也不能丢
        sp.edit().putLong(KEY_REVIVE_AT, wantAt).putBoolean(KEY_REVIVE_EXACT, exact).commit()
        return exact
    }

    private fun scheduleAlarm(ctx: Context, req: Int, delayMs: Long, what: String, kind: String): Boolean? {
        val am = ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager
        val pi = watchdogIntent(ctx, req, kind)
        val triggerAt = SystemClock.elapsedRealtime() + delayMs
        // 精确闹钟权限是 Android 12+ 才引入的：API 23–30（含车机 8.1）
        // 直接 setExactAndAllowWhileIdle 即可准时，旧实现只在 12+ 走精确、
        // 旧系统反而走非精确被系统批处理延迟。12+ 未授予时退非精确。
        val canExact = Build.VERSION.SDK_INT < Build.VERSION_CODES.S || am.canScheduleExactAlarms()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M && canExact) {
            try {
                am.setExactAndAllowWhileIdle(AlarmManager.ELAPSED_REALTIME_WAKEUP, triggerAt, pi)
                return true
            } catch (e: Exception) {
                Diag.log("$what 精确闹钟失败，退非精确：${e.message}")
            }
        }
        return try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                am.setAndAllowWhileIdle(AlarmManager.ELAPSED_REALTIME_WAKEUP, triggerAt, pi)
                false
            } else {
                am.set(AlarmManager.ELAPSED_REALTIME_WAKEUP, triggerAt, pi)
                true
            }
        } catch (e: Exception) {
            Diag.log("$what 失败：${e.message}")
            null
        }
    }

    fun cancelWatchdog(ctx: Context) {
        try {
            val am = ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager
            am.cancel(watchdogIntent(ctx, ALARM_REQ, KIND_PERIODIC))
            am.cancel(watchdogIntent(ctx, REVIVE_REQ, KIND_REVIVE))
        } catch (_: Exception) {}
        clearReviveMark(ctx)
    }

    /** Agent 已成功拉起：撤销待触发的快速拉回，避免稍后重复拉服务。 */
    fun clearRevive(ctx: Context) = cancelRevive(ctx)

    /** 快速拉回闹钟已触发：清标记，后续失败重试可重新排。 */
    fun noteReviveFired(ctx: Context) = clearReviveMark(ctx)

    private fun cancelRevive(ctx: Context) {
        try {
            val am = ctx.getSystemService(Context.ALARM_SERVICE) as AlarmManager
            am.cancel(watchdogIntent(ctx, REVIVE_REQ, KIND_REVIVE))
        } catch (_: Exception) {}
        clearReviveMark(ctx)
    }

    private fun clearReviveMark(ctx: Context) {
        ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE).edit()
            .remove(KEY_REVIVE_AT).remove(KEY_REVIVE_EXACT).commit()
    }

    private fun watchdogIntent(ctx: Context, req: Int, kind: String): PendingIntent {
        val i = Intent(ctx, BootReceiver::class.java).setAction(ACTION_WATCHDOG)
            .putExtra(EXTRA_ALARM_KIND, kind)
        var flags = PendingIntent.FLAG_UPDATE_CURRENT
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
            flags = flags or PendingIntent.FLAG_IMMUTABLE
        }
        return PendingIntent.getBroadcast(ctx, req, i, flags)
    }
}
