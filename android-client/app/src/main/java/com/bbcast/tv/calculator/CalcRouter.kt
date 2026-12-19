package com.bbcast.tv.calculator

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.os.Handler
import android.os.Bundle
import android.os.Looper
import com.bbcast.tv.App
import com.bbcast.tv.CheckActivity
import com.bbcast.tv.Diag
import com.bbcast.tv.InstallBridgeActivity
import com.bbcast.tv.MainActivity
import com.bbcast.tv.ServerConfig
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
 *
 * 切到其他应用/桌面/最近任务（全部 Activity stopped，非旋转
 * 重建）即清除密码解锁并按开关最新值立即落点：开拉回
 * 计算器、关拉回主页，不等下次打开。系统页（权限弹窗/设置/安装确认/
 * 屏幕共享确认）不打断，流程结束回本应用再按开关落点；
 * 后台拉起被系统拦截时明确记日志并保留下次打开落点。
 * 前台内页间切换不触发、不反复顶回。
 */
object CalcRouter {
    private val main = Handler(Looper.getMainLooper())

    /** 未落地的切换目标：系统页在前/后台保存时保留，回前台补切 */
    @Volatile private var pending: Boolean? = null
    /** 已切后台（或进程恢复任务）：回前台首个普通页 resumed 时按开关落点 */
    @Volatile private var returnLandingPending = false
    /** 本进程是否已创建过 Activity：首个带 savedInstanceState 的是任务恢复 */
    private var processActivitySeen = false
    /** 主动跳系统页时刻：紧随其后的切后台是系统流程，不拉回打断 */
    @Volatile private var systemPageAt = 0L
    /** 拉回尝试代次：新切出/回前台使旧校验失效 */
    @Volatile private var pullBackGen = 0
    @Volatile private var resumedRef: WeakReference<Activity>? = null
    @Volatile private var calcRef: WeakReference<CalculatorActivity>? = null

    /**
     * 前台解锁会话：计算器里输入密码按等号返回主页后置位，仅本次
     * 前台有效——前台内主页与计算器手动互跳不再要密码；切到其他
     * 应用/桌面（全部 Activity stopped）立即清除并记回前台落点，
     * 回来按开关最新值落点，解锁不跨这次切换保留。旋转等配置
     * 变化重建的 stopped 不算切后台（isChangingConfigurations）；
     * 进程被杀标记自然消失，任务恢复走 onActivityCreated 落点。
     */
    @Volatile private var unlocked = false

    fun isUnlocked(): Boolean = unlocked

    fun markUnlocked() {
        unlocked = true
    }

    fun clearUnlocked() {
        unlocked = false
    }

    /** 跳系统页（设置/权限弹窗/文件选择/屏幕共享确认）前登记 */
    fun expectSystemPage() {
        systemPageAt = android.os.SystemClock.elapsedRealtime()
    }

    /**
     * App 全部 Activity stopped（切其他应用/桌面/最近任务/锁屏/
     * 进系统页）：立即清除解锁。非系统流程/安装流程/锁屏时
     * 按开关最新值立即落点（开计算器、关主页）；拉起被拦截
     * 保留回前台落点。
     * 配置变化重建不算切后台。
     */
    fun onAppBackgrounded(act: Activity) {
        if (act.isChangingConfigurations) return
        unlocked = false
        returnLandingPending = true
        if (isDeferredPage(act) || com.bbcast.tv.Pushes.installUiActive()) return
        if (android.os.SystemClock.elapsedRealtime() - systemPageAt < 3000L) return
        val km = act.getSystemService(android.app.KeyguardManager::class.java)
        if (km?.isKeyguardLocked == true) return
        val gen = ++pullBackGen
        val appCtx = act.applicationContext
        // 切出瞬间窗口还在转场：短延迟后拉回，期间回前台则取消
        main.postDelayed({
            if (gen != pullBackGen || App.hasForegroundActivity()) return@postDelayed
            val on = ServerConfig.calcStart(appCtx)
            Diag.log("[界面] 切出客户端，按计算器开关立即切回${if (on) "计算器" else "主页"}")
            runCatching {
                appCtx.startActivity(Intent(appCtx,
                    if (on) CalculatorActivity::class.java else MainActivity::class.java)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or
                        Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP))
            }.onFailure {
                Diag.log("[界面] 切回${if (on) "计算器" else "主页"}拉起失败（${it.javaClass.simpleName}），下次打开按开关落点")
            }
            // 校验真拉回：BAL 静默拦截不抛异常，靠 resumed 复核
            main.postDelayed({
                if (gen != pullBackGen) return@postDelayed
                val resumed = resumedRef?.get()
                if (if (on) resumed is CalculatorActivity else resumed is MainActivity) {
                    returnLandingPending = false
                    if (!on) closeCalculator()
                } else if (!App.hasForegroundActivity()) {
                    Diag.log("[界面] 切回${if (on) "计算器" else "主页"}被系统拦截，下次打开按开关落点")
                }
            }, 1500L)
        }, 400L)
    }

    /**
     * 本进程首个 Activity 带 savedInstanceState 创建 = 进程被杀后
     * 任务恢复（同 Activity 恢复不走入口路由）：记回前台落点，
     * resumed 时按开关最新值落点。后续页重建不重复触发。
     */
    fun onActivityCreated(savedInstanceState: Bundle?) {
        if (processActivitySeen) return
        processActivitySeen = true
        if (savedInstanceState != null) returnLandingPending = true
    }

    fun isResumed(act: Activity): Boolean = resumedRef?.get() === act

    /** App 生命周期回调统一登记（覆盖全部本应用页） */
    fun onActivityResumed(act: Activity) {
        pullBackGen++
        resumedRef = WeakReference(act)
        if (act is CalculatorActivity) calcRef = WeakReference(act)
        if (isDeferredPage(act)) return
        // 安装界面等待确认期间不落点切页，避免计算器/主页盖住安装流程；
        // 落点标记保留，安装终态后下次 resumed 再补切
        if (com.bbcast.tv.Pushes.installUiActive()) return
        if (returnLandingPending) {
            // 切后台再回来/任务恢复：按开关最新值落点，解锁不保留。
            // 入口已路由时 MainActivity.routeByCalcSwitch 会先清此标记，
            // 这里只补任务恢复同 Activity 等没走入口的场景，不重复跳。
            returnLandingPending = false
            pending = null
            val on = ServerConfig.calcStart(act)
            if (on) clearUnlocked() else markUnlocked()
            if (on && act is CalculatorActivity) return
            if (!on && act is MainActivity) { closeCalculator(); return }
            Diag.log("[界面] 回到客户端，按计算器开关落点：${if (on) "计算器" else "主页"}")
            main.post { if (!act.isFinishing && !act.isDestroyed) switchFrom(act, on, logSwitch = false) }
            return
        }
        val target = pending ?: return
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
        // 服务端明确开启=重新锁定（即使前台已解锁也切计算器、返回
        // 重新要密码）；明确关闭回主页=已解锁，前台内互跳免密。
        if (on) clearUnlocked() else markUnlocked()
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
    private fun switchFrom(act: Activity, on: Boolean, logSwitch: Boolean = true) {
        pending = null
        if (on) {
            if (act is CalculatorActivity) {
                Diag.log("[设置] 计算器开关已开启，已在计算器页")
                return
            }
            if (logSwitch) Diag.log("[设置] 计算器开关已开启，立即切换到计算器")
            act.startActivity(Intent(act, CalculatorActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP))
        } else {
            val calc = calcRef?.get()
            if (logSwitch) Diag.log("[设置] 计算器开关已关闭，立即切换回主页")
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

    /** 入口已按最新值落点，清除待补切与回前台落点标记（防重复跳） */
    fun clearPending() {
        pending = null
        returnLandingPending = false
    }
}
