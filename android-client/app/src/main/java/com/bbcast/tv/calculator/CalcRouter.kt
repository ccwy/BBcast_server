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
import com.bbcast.tv.DiagActivity
import com.bbcast.tv.InstallBridgeActivity
import com.bbcast.tv.MainActivity
import com.bbcast.tv.PermHost
import com.bbcast.tv.Perms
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
 * 切到其他软件/桌面（返回桌面、滑动手势、最近任务）不把
 * 客户端拉回前台打扰用户：只在后台把本任务顶页切成开关
 * 落点（开计算器/关主页，关闭非落点普通页），用户停留在
 * 桌面/其他软件，下次打开直接是落点页。系统页（权限弹窗/
 * 设置/安装确认/屏幕共享确认）不打断。软件内部页间切换
 * 不额外顶回，解锁前台正常使用。诊断页仅内部互跳忽略
 * 落点（同权限弹窗）：主页↔诊断页互跳不顶回；诊断页切
 * 外部同理后台切页。服务端开关显式切换在诊断页攒 pending、
 * 离开后补切。主页/计算器返回键主动退出同理不拉回，
 * 后台切页，下次打开按开关落点。
 */
object CalcRouter {
    private val main = Handler(Looper.getMainLooper())

    /** 未落地的切换目标：系统页在前/后台保存时保留，回前台补切 */
    @Volatile private var pending: Boolean? = null
    /** 已切后台（或进程恢复任务）：回前台首个普通页 resumed 时按开关落点 */
    @Volatile private var returnLandingPending = false
    /** 本进程是否已创建过 Activity：首个带 savedInstanceState 的是任务恢复 */
    private var processActivitySeen = false
    /** 主动跳系统页时刻：紧随其后的切后台是系统流程，不切页打断 */
    @Volatile private var systemPageAt = 0L
    /** 本应用内部跳页时刻：startActivity 跳本应用页同样触发当前页
     *  onUserLeaveHint（用户离开当前页），不能误判切外部清解锁——
     *  密码验证通过跳主页时解锁刚置位就被它清掉，主页入口
     *  routeByCalcSwitch 不认解锁顶回计算器显示 0（真机日志证实） */
    @Volatile private var internalNavAt = 0L
    @Volatile private var permFlowCount = 0
    @Volatile private var resumedRef: WeakReference<Activity>? = null
    @Volatile private var calcRef: WeakReference<CalculatorActivity>? = null
    /** 本任务 Activity 栈（创建序，resumed 置顶）：切外部后台
     *  切页时关闭非落点普通页，保留落点页为顶页 */
    private val activityStack = mutableListOf<Activity>()
    /** 主页/计算器返回键主动退出中：本次切出不拉回。抑制以回前台
     *  resumed 清除为准，不靠固定时间窗——慢机全部 stopped
     *  迟到超过时间窗也不能把主动退出误判成普通切出。 */
    @Volatile private var backExitActive = false
    /** 返回键登记前的原状态：moveTaskToBack 失败时一并恢复，
     *  否则已清的解锁/已置的落点标记残留，输密码回主页会被
     *  落点分支顶回计算器、密码白输一次 */
    @Volatile private var backExitPrevUnlocked = false
    @Volatile private var backExitPrevReturnLanding = false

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

    /**
     * 密码按等号回主页：解锁且清掉一切落点残留标记，
     * 必须真进主页——切出后台切页后 returnLandingPending/
     * pending 若残留，主页 resumed 会被落点分支顶回计算器，
     * 密码白输。
     */
    fun unlockToHome() {
        unlocked = true
        pending = null
        returnLandingPending = false
    }

    fun clearUnlocked() {
        unlocked = false
    }

    /** 当前前台普通页（主页/计算器/诊断/设置/引导）：服务端权限
     *  直接在该页弹窗处理；无前台页/桥接等特殊页返回 null 走拉起通路 */
    fun currentResumedOrdinary(): Activity? {
        val act = resumedRef?.get() ?: return null
        if (act.isFinishing || act.isDestroyed || isDeferredPage(act)) return null
        return act
    }

    fun permFlowActive(): Boolean = permFlowCount > 0

    /** 当前页权限流程开始：抑制锁定切换/切出后台切页/回前台落点 */
    fun beginPermFlow() {
        permFlowCount++
    }

    /** 权限流程结束留在原页：解除抑制，清流程期间攒下的落点标记；
     *  流程期间服务端开关切换攒的 pending 此时按最新指令补切 */
    fun endPermFlow() {
        if (permFlowCount > 0) permFlowCount--
        if (permFlowCount != 0) return
        // 诊断页忽略落点：流程结束仍停诊断页，清回前台落点
        // 标记（返回主页不触发），只保留服务端显式切换 pending
        if (resumedRef?.get() is DiagActivity) {
            returnLandingPending = false
            return
        }
        returnLandingPending = false
        val target = pending ?: return
        main.post {
            val act = resumedRef?.get() ?: return@post
            if (!act.isFinishing && !act.isDestroyed && !isDeferredPage(act))
                applySwitch(act, target)
        }
    }

    /** 跳系统页（设置/权限弹窗/文件选择/屏幕共享确认）前登记 */
    fun expectSystemPage() {
        systemPageAt = android.os.SystemClock.elapsedRealtime()
    }

    /** 跳本应用页前登记（PermHostActivity.startActivity 统一）：紧随
     *  其后的 onUserLeaveHint 是内部跳页、不是切外部，不清解锁；
     *  目标页 resumed 即清登记，用户随后真切外部照常清 */
    fun expectInternalNav() {
        internalNavAt = android.os.SystemClock.elapsedRealtime()
    }

    private fun internalNavRecent(): Boolean =
        internalNavAt > 0 &&
            android.os.SystemClock.elapsedRealtime() - internalNavAt < 3000L

    private fun systemPageRecent(): Boolean =
        systemPageAt > 0 &&
            android.os.SystemClock.elapsedRealtime() - systemPageAt < 3000L

    /**
     * 主页/计算器返回键主动退出（moveTaskToBack 回桌面/上一
     * 应用）前登记：本次切出不拉回，解锁失效，下次打开仍按
     * 开关落点、密码照常。主页无此登记时默认返回退出会被
     * onUserLeaveHint 当切出处理。
     */
    /** 自动触发屏幕采集授权成功后整任务退回桌面/上一应用前登记：
     *  与返回键同一抑制（本次切出不拉回、解锁失效、
     *  下次打开按开关落点），采集授权保留在服务里。 */
    fun onAutoTaskRetreat(ctx: Context) = onBackExit(ctx)

    /** moveTaskToBack 失败：恢复登记前状态，留在处理页 */
    fun cancelAutoTaskRetreat() = cancelBackExit()

    fun onCalculatorBackExit(ctx: Context) = onBackExit(ctx)

    fun onBackExit(ctx: Context) {
        backExitPrevUnlocked = unlocked
        backExitPrevReturnLanding = returnLandingPending
        unlocked = false
        returnLandingPending = true
        backExitActive = true
    }

    /** moveTaskToBack 失败没退成：撤销抑制并恢复登记前状态，
     *  留在原页照常（解锁/落点标记不残留） */
    fun cancelCalculatorBackExit() = cancelBackExit()

    fun cancelBackExit() {
        backExitActive = false
        unlocked = backExitPrevUnlocked
        returnLandingPending = backExitPrevReturnLanding
    }

    private fun backExitSuppressed(): Boolean = backExitActive

    /**
     * 用户主动切出（Home/最近任务/切其他应用/返回键退出）：
     * 不拉回前台，只登记切出；全部 stopped 后在后台把顶页
     * 切成开关落点，用户停留在桌面/其他软件不被打扰。
     */
    fun onUserLeaveHint(act: Activity) {
        if (act.isChangingConfigurations || isDeferredPage(act)) return
        // 本应用内部跳页（密码回主页/主页↔诊断设置等）：不是切
        // 外部，不清解锁、不记落点；真切外部由全部 stopped 兜底清
        if (internalNavRecent()) return
        // 权限流程中（系统弹窗/设置页）：不切页、不清解锁
        if (permFlowActive()) return
        // 主动跳系统页（开发者选项/系统设置等）紧随的离开提示：
        // 系统页流程不是切外部。开发者模式未开时系统只弹提示就
        // 立即返回，此前被误判切出记落点，提示一出就跳回计算器；
        // 真切外部由全部 stopped 延后复核兜底
        if (systemPageRecent()) return
        unlocked = false
        returnLandingPending = true
    }

    /**
     * App 全部 Activity stopped（已切到其他应用/桌面/锁屏/
     * 进系统页）：后台切页——关闭非落点普通页，保留落点页
     * （开计算器/关主页）为顶页；栈上无落点页时普通页全关，
     * 下次打开入口按开关创建落点页。不 startActivity、不发
     * 通知，绝不把任务拉回前台。配置变化重建不算切后台；
     * 权限/安装/系统页流程不打断，落点标记保留回前台补切。
     */
    fun onAppBackgrounded(act: Activity) {
        if (act.isChangingConfigurations) return
        if (permFlowActive()) return
        // 内部跳页转场间隙全部 stopped（旧页先停、新页未起）不是
        // 切后台：延后复核，仍无前台页才是真切后台、照常清解锁
        // 后台切页，不让转场竞态把密码解锁清掉
        if (internalNavRecent()) {
            main.postDelayed({
                if (!App.hasForegroundActivity()) onAppBackgrounded(act)
            }, 1500L)
            return
        }
        // 主动跳系统页后全部 stopped：系统提示立即返回（开发者
        // 模式未开）不是切后台，延后复核、回前台即作罢不记落点；
        // 系统页停留超过登记窗仍无前台页才按真切后台处理。权限
        // 流程已登记抑制的在上面 permFlowActive 直接返回，不经此
        if (systemPageRecent()) {
            main.postDelayed({
                if (!App.hasForegroundActivity()) onAppBackgrounded(act)
            }, 1500L)
            return
        }
        unlocked = false
        returnLandingPending = true
        // 真切后台=本次前台会话结束：通知权限下次打开可再申请
        PermHost.resetNotifAskSession()
        // 切后台保留落点计算器页时引擎旧待算状态一并清掉：
        // 下次桌面/通知/最近任务打开是全新计算
        resetCalculatorEngine()
        backgroundSwitchPage(act)
    }

    /** 重置栈上计算器引擎（无计算器页时无操作）：各落点入口共用 */
    fun resetCalculatorEngine() {
        calcRef?.get()?.resetEngine()
    }

    private fun backgroundSwitchPage(act: Activity) {
        val suppressed = when {
            isDeferredPage(act) -> "安装桥接/虚拟屏/检查页"
            com.bbcast.tv.Pushes.installUiActive() -> "安装确认等待中"
            systemPageAt > 0 &&
                android.os.SystemClock.elapsedRealtime() - systemPageAt < 3000L ->
                "系统页流程"
            act.getSystemService(android.app.KeyguardManager::class.java)
                ?.isKeyguardLocked == true -> "锁屏"
            else -> null
        }
        val on = ServerConfig.calcStart(act)
        val target = if (on) "计算器" else "主页"
        if (suppressed != null) {
            Diag.log("[界面] 切出后台暂不切页：$suppressed，下次打开按开关落点$target")
            return
        }
        // 保留最顶一个落点页，关闭其余普通页（诊断/设置/引导/
        // 非落点的主页或计算器）；桥接等特殊页不动
        val stack = synchronized(activityStack) { activityStack.toList() }
        val keep = stack.lastOrNull {
            if (on) it is CalculatorActivity else it is MainActivity
        }
        var closed = 0
        for (a in stack) {
            if (a === keep || isDeferredPage(a) || a.isFinishing || a.isDestroyed) continue
            a.finish()
            closed++
        }
        Diag.log("[界面] 切出后台切页：下次打开落点$target" +
            if (closed > 0) "（已关闭非落点页 $closed 个）" else "（顶页已是落点）")
    }

    /**
     * 本进程首个 Activity 带 savedInstanceState 创建 = 进程被杀后
     * 任务恢复（同 Activity 恢复不走入口路由）：记回前台落点，
     * resumed 时按开关最新值落点。后续页重建不重复触发。
     */
    fun onActivityCreated(act: Activity, savedInstanceState: Bundle?) {
        synchronized(activityStack) {
            activityStack.remove(act)
            activityStack.add(act)
        }
        if (processActivitySeen) return
        processActivitySeen = true
        if (savedInstanceState != null) returnLandingPending = true
    }

    fun isResumed(act: Activity): Boolean = resumedRef?.get() === act

    /** App 生命周期回调统一登记（覆盖全部本应用页） */
    fun onActivityResumed(act: Activity) {
        // 已回本应用：系统页/内部跳页登记失效，用户紧接着切出
        // 不再被 3 秒窗误抑制；返回键退出标记同理清除
        systemPageAt = 0L
        internalNavAt = 0L
        backExitActive = false
        resumedRef = WeakReference(act)
        if (act is CalculatorActivity) calcRef = WeakReference(act)
        synchronized(activityStack) {
            activityStack.remove(act)
            activityStack.add(act)
        }
        if (isDeferredPage(act)) return
        // 诊断页仅内部互跳忽略落点（同权限弹窗）：主页↔诊断
        // 进入/返回都不顶回，清回前台落点标记，返回主页停留
        // 正常使用；只保留服务端显式切换 pending，离开后补切。
        // 诊断页切外部走后台切页（诊断页被关闭），不经这里
        if (act is DiagActivity) {
            returnLandingPending = false
            return
        }
        // 安装界面等待确认期间不落点切页，避免计算器/主页盖住安装流程；
        // 落点标记保留，安装终态后下次 resumed 再补切
        if (com.bbcast.tv.Pushes.installUiActive()) {
            if (returnLandingPending)
                Diag.log("[界面] 回到客户端暂不落点：安装确认等待中")
            return
        }
        // 权限流程中回原页（系统弹窗/设置返回）：留在原页，
        // 不落点不补切；pending 开关切换等流程结束后的下次 resumed
        if (permFlowActive()) return
        // 已解锁停主页（密码按等号刚回来）：残留落点/待切标记
        // 不得把主页顶回计算器，清掉停留
        if (unlocked && act is MainActivity) {
            returnLandingPending = false
            pending = null
            return
        }
        if (returnLandingPending) {
            // 切后台再回来/任务恢复：按开关最新值落点，解锁不保留。
            // 入口已路由时 MainActivity.routeByCalcSwitch 会先清此标记，
            // 这里只补任务恢复同 Activity 等没走入口的场景，不重复跳。
            returnLandingPending = false
            pending = null
            val on = ServerConfig.calcStart(act)
            if (on) clearUnlocked() else markUnlocked()
            // 切回落点计算器是新会话：清旧待算状态（切后台时已清，
            // 这里兜任务恢复/抑制切页等没清到的路径）
            if (on && act is CalculatorActivity) { act.resetEngine(); return }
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
        synchronized(activityStack) { activityStack.remove(act) }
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
            if (permFlowActive()) {
                // 权限流程中开关切换不打断弹窗，记 pending 流程后补切
                pending = on
                Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，权限流程中，结束后切换到${if (on) "计算器" else "主页"}")
                return@post
            }
            if (act is DiagActivity) {
                // 服务端显式切换是落点触发源之一：诊断页停留
                // 期间不顶回，记 pending，离开后按最新值补切
                pending = on
                Diag.log("[设置] 计算器开关${if (on) "已开启" else "已关闭"}，诊断页停留中，离开后切换到${if (on) "计算器" else "主页"}")
                return@post
            }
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
            // 服务端显式开启=重新锁定新会话：栈上旧计算器引擎
            // 待算状态清掉，输密码按等号照常回主页
            resetCalculatorEngine()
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
