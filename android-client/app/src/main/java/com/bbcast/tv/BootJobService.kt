package com.bbcast.tv

import android.app.job.JobInfo
import android.app.job.JobParameters
import android.app.job.JobScheduler
import android.app.job.JobService
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.os.Build

/** 持久化周期任务：重启后系统自动恢复调度，开机广播未送达时兜底拉起 Agent */
class BootJobService : JobService() {
    override fun onStartJob(params: JobParameters?): Boolean {
        Diag.log("持久化任务触发，拉起 Agent")
        try {
            val svc = Intent(this, AgentService::class.java)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(svc)
            else startService(svc)
        } catch (e: Exception) {
            Diag.log("持久化任务拉起失败：${e.javaClass.simpleName}")
        }
        return false
    }
    override fun onStopJob(params: JobParameters?): Boolean = false

    companion object {
        fun schedule(ctx: Context) {
            try {
                val js = ctx.getSystemService(Context.JOB_SCHEDULER_SERVICE) as JobScheduler
                val info = JobInfo.Builder(0xBBCA58, ComponentName(ctx, BootJobService::class.java))
                    .setPeriodic(15 * 60 * 1000L)
                    .setPersisted(true)
                    .build()
                js.schedule(info)
                // 一次性持久化任务：重启后立即触发，不等周期窗口
                val once = JobInfo.Builder(0xBBCA59, ComponentName(ctx, BootJobService::class.java))
                    .setMinimumLatency(0)
                    .setPersisted(true)
                    .build()
                js.schedule(once)
            } catch (e: Exception) {
                Diag.log("部署持久化任务失败：${e.message}")
            }
        }
    }
}
