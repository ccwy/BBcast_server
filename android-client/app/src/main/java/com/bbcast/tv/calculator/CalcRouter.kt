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
import com.bbcast.tv.Notify
import com.bbcast.tv.Perms
import com.bbcast.tv.R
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
 * 切到其他软件/桌面（返回桌面、滑动手势、最近任务）即清除
 * 密码解锁并按开关最新值立即拉回：开计算器、关主页，不等
 * 下次打开。检测提前到 onUserLeaveHint（窗口仍可见），全部
 * stopped 兜底；直拉被 BAL 拦截再走全屏通知。系统页（权限
 * 弹窗/设置/安装确认/屏幕共享确认）不打断，流程结束回本
 * 应用再按开关落点。软件内部页间切换不额外顶回，解锁前台
 * 正常使用。诊断页仅内部互跳忽略落点（同权限弹窗）：主页↔
 * 诊断页互跳不顶回，返回主页停留正常使用；诊断页切到其他
 * 软件/回桌面算切出，立即按开关最新值拉回。服务端开关显式
 * 切换在诊断页攒 pending、离开后补切。例外：计算器页按
 * 返回键主动退出到桌面/上一应用，本次不拉回，下次打开仍
 * 按开关落点。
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
    /** 已排程拉回（切出提示与全部 stopped 两路检测去重） */
    @Volatile private var pullBackPending = false
    /** 拉回已发出待落地：目标开关值/发出时刻/是否旧系统/是否已发全屏通知。
     *  慢设备直拉落地可达数秒（安卓9实测1~2秒），靠目标页 resumed
     *  判定已落地，不靠短复核窗猜拦截。 */
    @Volatile private var pullBackTarget: Boolean? = null
    @Volatile private var pullBackSentAt = 0L
    @Volatile private var pullBackLegacy = false
    @Volatile private var pullBackNotifSent = false
    /** 当前页权限流程进行中计数：期间锁定/拉回/落点全部抑制，
     *  流程结束留在原页（PermHost 登记） */
    @Volatile private var permFlowCount = 0
    @Volatile private var resumedRef: WeakReference<Activity>? = null
    @Volatile private var calcRef: WeakReference<CalculatorActivity>? = null
    /** 计算器返回键主动退出中：本次切出不拉回。抑制以回前台
     *  resumed 清除为准，不靠固定时间窗——慢机全部 stopped
     *  迟到超过时间窗也不能把主动退出误判成切出拉回。 */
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

    /** 当前页权限流程开始：抑制锁定切换/切出拉回/回前台落点 */
    fun beginPermFlow() {
        permFlowCount++
        // 已排程的拉回作废，防权限弹窗刚起就被顶走
        pullBackGen++
        pullBackPending = false
        pullBackTarget = null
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

    /**
     * 计算器返回键主动退出（moveTaskToBack 回桌面/上一应用）前登记：
     * 本次切出不拉回，解锁失效，下次打开仍按开关落点、密码照常。
     * 已排程/已发出的拉回一并作废，防退出后又被顶回。
     */
    /** 自动触发屏幕采集授权成功后整任务退回桌面/上一应用前登记：
     *  与计算器返回键同一抑制（本次切出不拉回、解锁失效、
     *  下次打开按开关落点），采集授权保留在服务里。 */
    fun onAutoTaskRetreat(ctx: Context) = onCalculatorBackExit(ctx)

    /** moveTaskToBack 失败：恢复登记前状态，留在处理页 */
    fun cancelAutoTaskRetreat() = cancelCalculatorBackExit()

    fun onCalculatorBackExit(ctx: Context) {
        backExitPrevUnlocked = unlocked
        backExitPrevReturnLanding = returnLandingPending
        unlocked = false
        returnLandingPending = true
        backExitActive = true
        pullBackGen++
        pullBackPending = false
        pullBackTarget = null
        // 已发出的全屏拉回通知一并作废，防退出后通知又把任务顶回
        cancelLandingNotification(ctx)
    }

    /** moveTaskToBack 失败没退成：撤销抑制并恢复登记前状态，
     *  留在计算器照常（解锁/落点标记不残留） */
    fun cancelCalculatorBackExit() {
        backExitActive = false
        unlocked = backExitPrevUnlocked
        returnLandingPending = backExitPrevReturnLanding
    }

    private fun backExitSuppressed(): Boolean = backExitActive

    /**
     * 用户主动切出（Home/最近任务/切其他应用）：onUserLeaveHint 在
     * 窗口仍可见时先到，比全部 stopped 早一拍——旧逻辑等全部
     * stopped 后 400ms 再用 applicationContext 拉回，Android 10+
     * 无可见窗口被 BAL 静默拦截（无悬浮窗必拦），切回必失败。
     * 提前检测后短延迟拉回，窗口转场中/悬浮窗豁免直拉，
     * 被拦再走全屏通知。
     */
    fun onUserLeaveHint(act: Activity) {
        if (act.isChangingConfigurations || isDeferredPage(act)) return
        // 权限流程中（系统弹窗/设置页）：不拉回、不清解锁、不记落点
        if (permFlowActive()) return
        // 计算器返回键主动退出：本次不拉回（日志在返回键处一条）
        if (backExitSuppressed()) return
        Diag.log("[界面] 检测到切出客户端（${act.javaClass.simpleName}）")
        unlocked = false
        returnLandingPending = true
        schedulePullBack(act, "切出提示")
    }

    /**
     * App 全部 Activity stopped（切其他应用/桌面/最近任务/锁屏/
     * 进系统页）：切出提示没覆盖的路径（通知点进其他应用等）
     * 在此兜底检测。配置变化重建不算切后台。
     */
    fun onAppBackgrounded(act: Activity) {
        if (act.isChangingConfigurations) return
        // 权限流程中进系统页：全部 stopped 是流程本身，不算切出
        if (permFlowActive()) return
        unlocked = false
        returnLandingPending = true
        // 计算器返回键主动退出：本次不拉回（解锁/落点标记已置）
        if (backExitSuppressed()) return
        Diag.log("[界面] 检测到切出客户端（全部页面已停止）")
        schedulePullBack(act, "全部停止")
    }

    /** 抑制原因：系统流程/安装确认/锁屏不拉回打断，逐因记日志 */
    private fun pullBackSuppressed(act: Activity): String? {
        if (permFlowActive()) return "权限流程处理中"
        if (isDeferredPage(act)) return "安装桥接/虚拟屏/检查页"
        if (com.bbcast.tv.Pushes.installUiActive()) return "安装确认等待中"
        val since = android.os.SystemClock.elapsedRealtime() - systemPageAt
        if (systemPageAt > 0 && since < 3000L) return "系统页流程（${since}ms 前登记）"
        val km = act.getSystemService(android.app.KeyguardManager::class.java)
        if (km?.isKeyguardLocked == true) return "锁屏"
        return null
    }

    private fun schedulePullBack(act: Activity, source: String) {
        pullBackSuppressed(act)?.let {
            Diag.log("[界面] 切出不拉回：$it，下次打开按开关落点")
            return
        }
        if (pullBackPending) return
        pullBackPending = true
        val gen = ++pullBackGen
        val actRef = WeakReference(act)
        val appCtx = act.applicationContext
        // 切出转场中尽快拉回：100ms 已越过手势/按键的切出判定，
        // 再长只会让用户先看到桌面、观感不立即
        main.postDelayed({
            pullBackPending = false
            if (gen != pullBackGen) return@postDelayed
            val on = ServerConfig.calcStart(appCtx)
            val target = if (on) "计算器" else "主页"
            val resumed = resumedRef?.get()
            if (if (on) resumed is CalculatorActivity else resumed is MainActivity) {
                returnLandingPending = false
                return@postDelayed
            }
            if (resumed != null && resumed !is DiagActivity && App.hasForegroundActivity()) {
                // 已快速回到本应用普通页：回前台落点逻辑接管，不重复拉
                Diag.log("[界面] 切出后已回客户端，按开关落点$target")
                return@postDelayed
            }
            val from = actRef.get()
            val legacy = android.os.Build.VERSION.SDK_INT < 29
            val overlay = !legacy && Perms.overlayGranted(appCtx)
            val visible = from != null && App.isStarted(from)
            val intent = Intent(appCtx,
                if (on) CalculatorActivity::class.java else MainActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or
                    Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            val sent = runCatching {
                // 窗口仍可见时从原 Activity 拉（BAL 豁免）；已停止靠
                // 悬浮窗/旧系统豁免用 applicationContext 拉
                if (visible && !from!!.isFinishing && !from.isDestroyed)
                    from.startActivity(intent)
                else appCtx.startActivity(intent)
            }.onFailure {
                Diag.log("[界面] 切回${target}拉回发出失败（${it.javaClass.simpleName}）")
            }.isSuccess
            pullBackTarget = on
            pullBackSentAt = android.os.SystemClock.elapsedRealtime()
            pullBackLegacy = legacy
            pullBackNotifSent = false
            if (sent) Diag.log("[界面] 切出拉回已发出：$target（$source，窗口可见=$visible 悬浮窗=$overlay 旧系统=$legacy）")
            verifyPullBack(gen, appCtx, 0)
        }, 100L)
    }

    /** 分段复核时刻（拉回发出后 ms）：慢落地数秒内只等不误报，
     *  目标页 resumed 即在 onActivityResumed 记已落地并清状态 */
    private val pullBackCheckAt = longArrayOf(700L, 1500L, 2500L, 4000L, 6000L)

    private fun verifyPullBack(gen: Int, appCtx: Context, stage: Int) {
        if (stage >= pullBackCheckAt.size) return
        val delay = pullBackCheckAt[stage] -
            (if (stage == 0) 0L else pullBackCheckAt[stage - 1])
        main.postDelayed({
            if (gen != pullBackGen || pullBackTarget == null) return@postDelayed
            val on = pullBackTarget!!
            val target = if (on) "计算器" else "主页"
            val r = resumedRef?.get()
            if (if (on) r is CalculatorActivity else r is MainActivity) {
                completePullBack(appCtx, on)
                return@postDelayed
            }
            val last = stage == pullBackCheckAt.lastIndex
            if (!App.hasForegroundActivity() && !pullBackLegacy &&
                !pullBackNotifSent && pullBackCheckAt[stage] >= 2500L) {
                // 现代系统直拉 2.5 秒未落地才改全屏通知（慢落地先等满，
                // 不再 1.2 秒就断言被拦截）；安卓9及以下直拉无 BAL，
                // 已发出就不发通知、不报拦截，只等落地/超时
                pullBackNotifSent = true
                Diag.log("[界面] 切回${target}直拉未落地，改发全屏通知")
                postLandingNotification(appCtx, on)
            }
            if (last) {
                pullBackTarget = null
                if (!App.hasForegroundActivity()) {
                    val extra = if (pullBackLegacy) "直拉已发出"
                    else "全屏权限=" + (if (Perms.fullScreenIntentGranted(appCtx)) "已授予" else "未授予") +
                        " 悬浮窗=" + Perms.overlayGranted(appCtx)
                    Diag.log("[界面] 切回${target}超时未落地（$extra），下次打开按开关落点")
                }
                return@postDelayed
            }
            verifyPullBack(gen, appCtx, stage + 1)
        }, delay)
    }

    /** 拉回目标页已 resumed：记已落地耗时，清待落地与回前台标记 */
    private fun completePullBack(appCtx: Context, on: Boolean) {
        if (pullBackTarget != on) return
        val elapsed = android.os.SystemClock.elapsedRealtime() - pullBackSentAt
        pullBackTarget = null
        returnLandingPending = false
        cancelLandingNotification(appCtx)
        if (!on) closeCalculator()
        Diag.log("[界面] 切出拉回已落地：${if (on) "计算器" else "主页"}（耗时 ${elapsed}ms）")
    }

    private const val LANDING_CHANNEL = "bbcast_calc_landing"
    private const val LANDING_NOTIF_ID = 0xCA1C

    private fun postLandingNotification(ctx: Context, on: Boolean) {
        val nm = ctx.getSystemService(android.app.NotificationManager::class.java) ?: return
        Notify.ensureChannel(ctx, LANDING_CHANNEL, ctx.getString(R.string.calc_landing_notif_title),
            android.app.NotificationManager.IMPORTANCE_HIGH)
        if (android.os.Build.VERSION.SDK_INT >= 24 && !nm.areNotificationsEnabled()) {
            Diag.log("[界面] 切回全屏通知不可用：通知权限未授予")
            return
        }
        val intent = Intent(ctx,
            if (on) CalculatorActivity::class.java else MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or
                Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
        val pending = android.app.PendingIntent.getActivity(ctx, LANDING_NOTIF_ID, intent,
            android.app.PendingIntent.FLAG_UPDATE_CURRENT or
                android.app.PendingIntent.FLAG_IMMUTABLE)
        val n = Notify.builder(ctx, LANDING_CHANNEL)
            .setContentTitle(ctx.getString(R.string.calc_landing_notif_title))
            .setContentText(ctx.getString(R.string.calc_landing_notif_body))
            .setSmallIcon(R.drawable.ic_notification)
            .setCategory(android.app.Notification.CATEGORY_CALL)
            .setVisibility(android.app.Notification.VISIBILITY_PUBLIC)
            .setContentIntent(pending)
            .setFullScreenIntent(pending, true)
            .setAutoCancel(true)
            .build()
        runCatching { nm.notify(LANDING_NOTIF_ID, n) }
            .onFailure { Diag.log("[界面] 切回全屏通知发送失败：$it") }
    }

    private fun cancelLandingNotification(ctx: Context) {
        runCatching {
            ctx.getSystemService(android.app.NotificationManager::class.java)
                ?.cancel(LANDING_NOTIF_ID)
        }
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
        pullBackPending = false
        // 已回本应用：系统页登记失效，用户紧接着切出不再被 3 秒窗误抑制；
        // 返回键退出抑制同理清除，下次切出照常拉回
        systemPageAt = 0L
        backExitActive = false
        resumedRef = WeakReference(act)
        if (act is CalculatorActivity) calcRef = WeakReference(act)
        // 拉回目标页落地（慢落地也算，不等复核窗）：记已落地清状态；
        // 非目标页 resumed 不作废复核，回前台落点切到目标后再落地
        pullBackTarget?.let { on ->
            if (if (on) act is CalculatorActivity else act is MainActivity)
                completePullBack(act.applicationContext, on)
        }
        if (act is CalculatorActivity || act is MainActivity || act is DiagActivity)
            cancelLandingNotification(act.applicationContext)
        if (isDeferredPage(act)) return
        // 诊断页仅内部互跳忽略落点（同权限弹窗）：主页↔诊断
        // 进入/返回都不顶回，清回前台落点标记，返回主页停留
        // 正常使用；只保留服务端显式切换 pending，离开后补切。
        // 诊断页切外部已排程/已发出拉回时不清除，等拉回落地
        if (act is DiagActivity) {
            if (!pullBackPending && pullBackTarget == null)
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
