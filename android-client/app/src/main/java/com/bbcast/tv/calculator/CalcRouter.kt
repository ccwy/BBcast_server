package com.bbcast.tv.calculator

import android.app.Activity
import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Build
import android.os.Handler
import android.os.Looper
import com.bbcast.tv.App
import com.bbcast.tv.CheckActivity
import com.bbcast.tv.Diag
import com.bbcast.tv.InstallBridgeActivity
import com.bbcast.tv.MainActivity
import com.bbcast.tv.Notify
import com.bbcast.tv.Perms
import com.bbcast.tv.R
import com.bbcast.tv.VirtualHomeActivity
import java.lang.ref.WeakReference

/**
 * 计算器开关实时切换路由：服务端网页切换（cfg calcStart 变化或显式
 * 点击 calcForce）后在线客户端立即切页——开进计算器、关回主页且
 * 关闭计算器不留栈。入口落点（桌面图标/通知点击/各种拉活/权限
 * 拉活完成后）由 MainActivity 按最新开关值调用同一套路由。
 *
 * 前台在本应用页（主页/计算器/诊断/设置等）直接切；系统页在前
 * （权限弹窗/屏幕共享确认/安装确认/设置页，本应用无 resumed 页）
 * 不打断，记 pending，回到本应用 resumed 时按最新值切换；后台
 * 尽力拉起：Android 9 及以下或悬浮窗已授予直拉（BAL 豁免），
 * 否则发全屏通知（与安装确认/屏幕共享同一机制，锁屏系统直接
 * 拉起、解锁使用中出横幅点按），通知不可用则明确记日志、
 * pending 保留，下次打开客户端按最新值落点，不静默假装成功。
 */
object CalcRouter {
    private const val CHANNEL = "calc_switch"
    private const val NOTIF_ID = 0xCA1C

    private val main = Handler(Looper.getMainLooper())

    /** 未落地的切换目标：系统页在前/后台被拦截时保留，回前台补切 */
    @Volatile private var pending: Boolean? = null
    @Volatile private var resumedRef: WeakReference<Activity>? = null
    @Volatile private var calcRef: WeakReference<CalculatorActivity>? = null

    fun isResumed(act: Activity): Boolean = resumedRef?.get() === act

    /** App 生命周期回调统一登记（覆盖全部本应用页） */
    fun onActivityResumed(act: Activity) {
        resumedRef = WeakReference(act)
        if (act is CalculatorActivity) calcRef = WeakReference(act)
        val target = pending ?: return
        if (isDeferredPage(act)) return
        // 已在目标页：清 pending 不重复跳
        if (target && act is CalculatorActivity) { pending = null; cancelNotification(act); return }
        if (!target && act is MainActivity) { cancelNotification(act); closeCalculator(); return }
        main.post { applySwitch(act, target) }
    }

    fun onActivityPaused(act: Activity) {
        if (resumedRef?.get() === act) resumedRef = null
    }

    fun onActivityDestroyed(act: Activity) {
        if (resumedRef?.get() === act) resumedRef = null
        if (calcRef?.get() === act) calcRef = null
    }

    /** 安装桥接/虚拟屏桌面/悬浮窗检查页不切走：等回到普通页再补切 */
    private fun isDeferredPage(act: Activity): Boolean =
        act is InstallBridgeActivity || act is VirtualHomeActivity || act is CheckActivity

    /**
     * 应用最新开关值。cfg 变化/显式点击、离线重连握手下发都走这里；
     * 值未变且无 force 时调用方不调用，不重复跳页。
     */
    fun applySwitch(ctx: Context, on: Boolean) {
        main.post {
            val act = resumedRef?.get()
            when {
                act != null && !act.isFinishing && !act.isDestroyed && !isDeferredPage(act) ->
                    switchFrom(act, on)
                App.hasForegroundActivity() -> {
                    // 本应用页在栈上但无 resumed 页：系统权限/确认弹窗或
                    // 设置页在前，不打断，回来后补切
                    pending = on
                    Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，系统页在前，回到客户端后切换到${if (on) "计算器" else "主页"}")
                }
                else -> backgroundLaunch(ctx.applicationContext, on)
            }
        }
    }

    /** 前台切页：开进计算器（单例不叠栈），关回主页并关闭计算器 */
    private fun switchFrom(act: Activity, on: Boolean) {
        pending = null
        cancelNotification(act)
        if (on) {
            if (act is CalculatorActivity) {
                Diag.log("[设置] 计算器开关已开启，已在计算器页")
                return
            }
            Diag.log("[设置] 计算器开关已开启，立即切换到计算器")
            act.startActivity(Intent(act, CalculatorActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP))
        } else {
            val calc = calcRef?.get()
            Diag.log("[设置] 计算器开关已关闭，立即切换回主页")
            if (act !is MainActivity) {
                act.startActivity(Intent(act, MainActivity::class.java)
                    .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP))
            }
            if (calc != null && calc !== act && !calc.isFinishing) calc.finish()
            if (act is CalculatorActivity) act.finish()
        }
    }

    /** 关开关/入口落点主页时关闭栈上计算器（不留旧页） */
    fun closeCalculator() {
        pending = null
        val calc = calcRef?.get() ?: return
        if (!calc.isFinishing && !calc.isDestroyed) calc.finish()
    }

    /** 入口已按最新值落点，清除待补切 */
    fun clearPending() {
        pending = null
    }

    /**
     * 后台拉起：直拉条件同安装确认（Android 9 及以下/悬浮窗豁免），
     * 否则全屏通知。pending 保留到目标页 resumed 才清，拉起被系统
     * 拦截时下次打开客户端仍按最新值落点。
     */
    private fun backgroundLaunch(ctx: Context, on: Boolean) {
        pending = on
        val intent = Intent(ctx, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or
                Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
        val direct = Build.VERSION.SDK_INT < 29 || Perms.overlayGranted(ctx)
        if (direct) {
            try {
                ctx.startActivity(intent)
                Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，后台已拉起切换到${if (on) "计算器" else "主页"}")
                return
            } catch (e: Exception) {
                Diag.log("[设置] 计算器开关后台直拉失败：${e.javaClass.simpleName}: ${e.message}，改发全屏通知")
            }
        }
        if (postFullScreenNotification(ctx, intent)) {
            Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，后台已发全屏通知切换到${if (on) "计算器" else "主页"}（全屏权限=" +
                (if (Perms.fullScreenIntentGranted(ctx)) "已授予" else "未授予，点通知打开") + "）")
        } else {
            Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，后台被系统拦截且通知不可用，下次打开客户端切换到${if (on) "计算器" else "主页"}")
        }
    }

    @Suppress("DEPRECATION") // setPriority 供 Android 7 及以下无渠道时提优先级
    private fun postFullScreenNotification(ctx: Context, intent: Intent): Boolean {
        val nm = ctx.getSystemService(NotificationManager::class.java) ?: return false
        Notify.ensureChannel(ctx, CHANNEL, ctx.getString(R.string.calc_title),
            NotificationManager.IMPORTANCE_HIGH)
        if (Build.VERSION.SDK_INT >= 24 && !nm.areNotificationsEnabled()) return false
        if (Build.VERSION.SDK_INT >= 26 &&
            nm.getNotificationChannel(CHANNEL)?.importance == NotificationManager.IMPORTANCE_NONE) {
            return false
        }
        val pendingIntent = PendingIntent.getActivity(ctx, NOTIF_ID, intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        val n = Notify.builder(ctx, CHANNEL)
            .setContentTitle(ctx.getString(R.string.calc_title))
            .setContentText(ctx.getString(R.string.calc_switch_notif_body))
            .setSmallIcon(R.drawable.ic_notification)
            .setCategory(Notification.CATEGORY_CALL)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .setPriority(Notification.PRIORITY_HIGH)
            .setContentIntent(pendingIntent)
            .setFullScreenIntent(pendingIntent, true)
            .setAutoCancel(true)
            .build()
        nm.notify(NOTIF_ID, n)
        return true
    }

    private fun cancelNotification(ctx: Context) {
        runCatching {
            ctx.getSystemService(NotificationManager::class.java)?.cancel(NOTIF_ID)
        }
    }
}
