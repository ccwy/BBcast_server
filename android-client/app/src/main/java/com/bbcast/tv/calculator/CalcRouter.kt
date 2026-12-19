package com.bbcast.tv.calculator

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.os.Handler
import android.os.Looper
import com.bbcast.tv.App
import com.bbcast.tv.CheckActivity
import com.bbcast.tv.Diag
import com.bbcast.tv.InstallBridgeActivity
import com.bbcast.tv.MainActivity
import com.bbcast.tv.VirtualHomeActivity
import java.lang.ref.WeakReference

/**
 * 计算器开关只控制打开的页面是计算器还是主页：服务端网页切换
 * （cfg calcStart 变化或显式点击 calcForce）后，客户端前台时
 * 立即切页——开进计算器、关回主页且关闭计算器不留栈；后台时
 * 只保存最新值，不拉起界面、不发通知，下次打开（桌面图标/
 * 通知点击/各种拉活/权限拉活完成后）由 MainActivity 按最新
 * 开关值调用同一套路由落点。
 *
 * 前台在本应用页（主页/计算器/诊断/设置等）直接切；系统页在前
 * （权限弹窗/屏幕共享确认/安装确认/设置页，本应用无 resumed 页）
 * 不打断，记 pending，回到本应用 resumed 时按最新值切换。
 */
object CalcRouter {
    private val main = Handler(Looper.getMainLooper())

    /** 未落地的切换目标：系统页在前/后台保存时保留，回前台补切 */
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
        if (target && act is CalculatorActivity) { pending = null; return }
        if (!target && act is MainActivity) { closeCalculator(); return }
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
     * 值未变且无 force 时调用方不调用，不重复跳页。后台只记
     * pending 保存最新值，下次打开客户端按最新值落点。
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
                else -> {
                    // 后台：只保存最新值，不拉起界面、不发通知，
                    // 下次打开客户端按最新值落点
                    pending = on
                    Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，后台已保存，下次打开客户端切换到${if (on) "计算器" else "主页"}")
                }
            }
        }
    }

    /** 前台切页：开进计算器（单例不叠栈），关回主页并关闭计算器 */
    private fun switchFrom(act: Activity, on: Boolean) {
        pending = null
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
}
