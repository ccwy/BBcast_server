package com.bbcast.tv

import android.app.job.JobInfo
import android.app.job.JobParameters
import android.app.job.JobScheduler
import android.app.job.JobService
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.os.Build

/**
 * 持久化周期任务：重启后系统自动恢复调度，开机广播未送达时兜底拉起 Agent。
 * 属保活拉回路径：保活看门狗关时不布防、已布防的撤销，残留触发也不拉 Agent。
 */
class BootJobService : JobService() {
    override fun onStartJob(params: JobParameters?): Boolean {
        if (!Watchdogs.enabled(this, Watchdogs.KEEP_ALIVE)) {
            Diag.log("持久化任务触发，但保活看门狗已关闭，不拉起 Agent 并撤销任务")
            cancel(this)
            return false
        }
        Diag.log("持久化任务触发，拉起 Agent")
        try {
            val svc = Intent(this, AgentService::class.java)
            // 持久化任务是开机广播未送达时的开机自启兜底：只在开机窗口内且
            // 开机自启开启时带屏幕采集自动授权标记；周期触发（开机 20 分钟后）
            // 只保活拉 Agent，不自动弹采集授权（Agent 侧另有窗口校验）。
            if (android.os.SystemClock.elapsedRealtime() <= 20 * 60_000L && AutoStart.enabled(this)) {
                svc.putExtra(AgentService.EXTRA_SCREEN_CONSENT_SOURCE, "开机")
            }
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(svc)
            else startService(svc)
        } catch (e: Exception) {
            Diag.log("持久化任务拉起失败：${e.javaClass.simpleName}，排快速拉回闹钟重试")
            // Job 触发不是后台启动前台服务的豁免情形，Android 12+ 常被拦；
            // 精确闹钟触发是豁免，3 秒后经 BootReceiver 再拉
            KeepAlive.scheduleRevive(this, 3_000L)
        }
        return false
    }
    override fun onStopJob(params: JobParameters?): Boolean = false

    companion object {
        private const val JOB_PERIODIC = 0xBBCA58
        private const val JOB_ONCE = 0xBBCA59

        fun schedule(ctx: Context) {
            // 保活关：不布防并撤销已有持久化任务（旧版本/关开关前布下的重启后还会触发）
            if (!Watchdogs.enabled(ctx, Watchdogs.KEEP_ALIVE)) { cancel(ctx); return }
            try {
                val js = ctx.getSystemService(Context.JOB_SCHEDULER_SERVICE) as JobScheduler
                val info = JobInfo.Builder(JOB_PERIODIC, ComponentName(ctx, BootJobService::class.java))
                    .setPeriodic(15 * 60 * 1000L)
                    .setPersisted(true)
                    .build()
                js.schedule(info)
                // 一次性持久化任务：重启后立即触发，不等周期窗口
                val once = JobInfo.Builder(JOB_ONCE, ComponentName(ctx, BootJobService::class.java))
                    .setMinimumLatency(0)
                    .setPersisted(true)
                    .build()
                js.schedule(once)
            } catch (e: Exception) {
                Diag.log("部署持久化任务失败：${e.message}")
            }
        }

        /** 撤销周期+一次性两个持久化任务（保活关闭时调用，重启后不再被系统恢复调度） */
        fun cancel(ctx: Context) {
            try {
                val js = ctx.getSystemService(Context.JOB_SCHEDULER_SERVICE) as JobScheduler
                js.cancel(JOB_PERIODIC)
                js.cancel(JOB_ONCE)
            } catch (_: Exception) {}
        }
    }
}
