package com.bbcast.tv

import android.app.Activity
import android.app.Application
import android.content.ComponentName
import android.content.Context
import android.content.pm.PackageManager
import android.os.Bundle
import com.bbcast.tv.calculator.CalcRouter

class App : Application() {
    override fun onCreate() {
        super.onCreate()
        ctx = this
        processStartedAtElapsed = android.os.SystemClock.elapsedRealtime()
        // 已 started 的 Activity 数：推送安装时判断本应用是否有可见窗口。
        // Android 10+ 后台直接 startActivity 会被 BAL 静默拦截（不抛异常），
        // 无可见窗口时必须改走全屏通知拉起桥接页，不能靠 startActivity 返回判断。
        registerActivityLifecycleCallbacks(object : ActivityLifecycleCallbacks {
            override fun onActivityStarted(activity: Activity) {
                synchronized(startedActivities) { startedActivities.add(activity) }
            }
            override fun onActivityStopped(activity: Activity) {
                val empty = synchronized(startedActivities) {
                    startedActivities.remove(activity)
                    startedActivities.isEmpty()
                }
                // 全部 stopped=切到其他应用/桌面/最近任务：解锁失效，
                // 后台切顶页为开关落点不拉回前台（旋转/系统页不算）。集合计数防
                // started/stopped 不配对时计数漂移永不归零、切出漏检
                if (empty)
                    CalcRouter.onAppBackgrounded(activity)
            }
            override fun onActivityCreated(activity: Activity, savedInstanceState: Bundle?) {
                // 进程被杀后任务恢复同 Activity：resumed 时按开关落点
                CalcRouter.onActivityCreated(activity, savedInstanceState)
            }
            // 计算器开关实时切换：登记当前 resumed 页，系统页在前时
            // 延后的切换在回到本应用页时补上（见 CalcRouter）
            override fun onActivityResumed(activity: Activity) { CalcRouter.onActivityResumed(activity) }
            override fun onActivityPaused(activity: Activity) { CalcRouter.onActivityPaused(activity) }
            override fun onActivitySaveInstanceState(activity: Activity, outState: Bundle) {}
            override fun onActivityDestroyed(activity: Activity) {
                synchronized(startedActivities) { startedActivities.remove(activity) }
                CalcRouter.onActivityDestroyed(activity)
            }
        })
        Diag.init(this)
        logLastExitReason()
        // 一键授权被 permission-change kill 中断时跨进程续跑；
        // 无障碍重绑时也会再调（本进程只查一次）
        Perms.maybeResumeGrantAll(this)
        // 桌面图标自恢复：MainActivity 组件若被禁用（状态跨覆盖升级保留），
        // 服务照常跑但桌面图标消失；启动时发现就重新启用（不杀进程）。
        try {
            val cn = ComponentName(this, MainActivity::class.java)
            val state = packageManager.getComponentEnabledSetting(cn)
            if (state != PackageManager.COMPONENT_ENABLED_STATE_DEFAULT &&
                state != PackageManager.COMPONENT_ENABLED_STATE_ENABLED
            ) {
                packageManager.setComponentEnabledSetting(
                    cn, PackageManager.COMPONENT_ENABLED_STATE_ENABLED,
                    PackageManager.DONT_KILL_APP
                )
                Diag.log("[启动] MainActivity 组件曾被禁用（state=$state），已重新启用恢复桌面图标")
            }
        } catch (e: Exception) {
            Diag.log("[启动] 桌面图标自恢复失败：${e.javaClass.simpleName}: ${e.message}")
        }
        // 各模块初始化互相隔离：单个数据文件损坏不能让整个客户端启动闪退循环
        for ((name, init) in listOf<Pair<String, () -> Unit>>(
            "Auth" to { Auth.init(this) },
            "Pushes" to { Pushes.init(this) },
            "Remote" to { Remote.init(this) },
        )) {
            try {
                init()
            } catch (e: Exception) {
                Diag.log("[启动] $name 初始化失败（已隔离，继续启动）：${e.javaClass.simpleName}: ${e.message}")
            }
        }
        // 缓存启动清理 + 定期清理 + 空闲内存释放（Pushes 已初始化，
        // 待安装包由其按 WAITING 记录管理，清理器不碰 push/）。
        try {
            ResourceCleaner.start(this)
        } catch (e: Exception) {
            Diag.log("[启动] 资源清理器启动失败（已隔离）：${e.javaClass.simpleName}: ${e.message}")
        }
        // root 自动授权零弹窗：启动不执行 su 尝试获取授权，未授权
        // 直接跳过 root 静默阶段；只有手动点击 Root 权限项才弹
        // 管理器授权框（PermHost.requestRoot）。
    }

    /**
     * 上一进程退出原因（API 30+）：区分 permission-change kill
     * （点后台定位「始终允许」等权限变更被系统杀）与崩溃/低内存，
     * 否则日志只见「进程启动」无从定因。每次进程启动记一条。
     */
    private fun logLastExitReason() {
        if (android.os.Build.VERSION.SDK_INT < 30) return
        try {
            val am = getSystemService(android.app.ActivityManager::class.java) ?: return
            val info = am.getHistoricalProcessExitReasons(packageName, 0, 1)
                .firstOrNull() ?: return
            val reason = when (info.reason) {
                android.app.ApplicationExitInfo.REASON_PERMISSION_CHANGE ->
                    "权限变更被系统杀(permission-change)"
                android.app.ApplicationExitInfo.REASON_CRASH -> "崩溃"
                android.app.ApplicationExitInfo.REASON_CRASH_NATIVE -> "原生崩溃"
                android.app.ApplicationExitInfo.REASON_ANR -> "ANR"
                android.app.ApplicationExitInfo.REASON_LOW_MEMORY -> "低内存"
                android.app.ApplicationExitInfo.REASON_USER_REQUESTED -> "用户请求停止"
                android.app.ApplicationExitInfo.REASON_USER_STOPPED -> "用户强行停止"
                android.app.ApplicationExitInfo.REASON_SIGNALED -> "信号终止"
                android.app.ApplicationExitInfo.REASON_EXIT_SELF -> "自行退出"
                android.app.ApplicationExitInfo.REASON_OTHER -> "其他"
                else -> "未知(${info.reason})"
            }
            Diag.log("[启动] 上一进程退出原因：$reason" +
                (info.description?.takeIf { it.isNotBlank() }?.let { "，$it" } ?: ""))
        } catch (e: Exception) {
            Diag.log("[启动] 读取上一进程退出原因失败：${e.javaClass.simpleName}")
        }
    }

    companion object {
        /** 按设备系统语言生成文字（日志、没有界面的代码）；系统语言变了它的资源也跟着变 */
        lateinit var ctx: Context
            private set

        /** 已 started 的 Activity 集合（同一实例只记一次，防计数漂移） */
        private val startedActivities =
            java.util.Collections.newSetFromMap(java.util.IdentityHashMap<Activity, Boolean>())

        val foregroundActivities: Int
            get() = synchronized(startedActivities) { startedActivities.size }

        /** 本进程启动时刻（elapsedRealtime）：覆盖升级后系统重新绑定无障碍
         *  在慢速车机上可能超过 5 秒，启动宽限期内不判 Crashed/未授权。 */
        @Volatile var processStartedAtElapsed = 0L
            private set

        fun hasForegroundActivity(): Boolean = foregroundActivities > 0

        /** 该 Activity 是否仍 started（窗口仍可见/转场中，BAL 可直拉） */
        fun isStarted(activity: Activity): Boolean =
            synchronized(startedActivities) { activity in startedActivities }
    }
}
