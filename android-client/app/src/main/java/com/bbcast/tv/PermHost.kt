package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.Intent
import android.content.pm.PackageManager
import android.media.projection.MediaProjectionConfig
import android.media.projection.MediaProjectionManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import android.widget.Toast
import com.bbcast.tv.calculator.CalcRouter
import java.util.WeakHashMap
import kotlin.concurrent.thread

/**
 * 统一权限宿主：服务端申请权限时不论当前在本应用哪个普通页
 * （主页/计算器/诊断/设置/引导），都在当前页弹窗处理，不拉主页、
 * 不切页。运行时权限、屏幕采集授权、跳设置页、说明框、无障碍/
 * 无线配对/ADB/root 全类共用这一套（原 MainActivity 实现抽出），
 * 各页只经 [PermHostActivity] 基类接结果回调，不复制第二套。
 *
 * 后台无前台页时按计算器开关落点拉起处理页（开拉计算器、关拉
 * 主页，全屏通知桥接同目标），在落点页内弹窗，stayInPlace=true
 * 流程结束留在落点页；前台任意普通页当前页处理同样 stayInPlace，
 * 流程期间计算器锁定/切出后台切页/回前台落点全部抑制，结束留在原页。
 * 服务端流程代次（断开作废）规则不变，回调按代次核对。
 */
abstract class PermHostActivity : Activity() {
    /** 权限状态变化后刷新本页（主页重绘权限区；其余页靠自身定时刷新） */
    open fun permOnChanged() {}

    /** 切到其他应用/桌面：登记切出，后台切顶页为开关落点不拉回 */
    override fun onUserLeaveHint() {
        CalcRouter.onUserLeaveHint(this)
        super.onUserLeaveHint()
    }

    /** 跳页先登记：本应用页=内部跳页不清解锁，外部系统页
     *  （设置/文件选择等）切出后台切页不打断系统流程 */
    override fun startActivity(intent: Intent) {
        if (intent.component?.packageName == packageName) CalcRouter.expectInternalNav()
        else CalcRouter.expectSystemPage()
        super.startActivity(intent)
    }

    override fun startActivity(intent: Intent, options: Bundle?) {
        if (intent.component?.packageName == packageName) CalcRouter.expectInternalNav()
        else CalcRouter.expectSystemPage()
        super.startActivity(intent, options)
    }

    override fun startActivityForResult(intent: Intent, requestCode: Int) {
        if (intent.component?.packageName == packageName) CalcRouter.expectInternalNav()
        else CalcRouter.expectSystemPage()
        super.startActivityForResult(intent, requestCode)
    }

    override fun onPause() {
        PermHost.notePaused(this)
        super.onPause()
    }

    override fun onResume() {
        super.onResume()
        PermHost.noteResumed(this)
        // 任意普通页可见都是补 FGS 类型时机（此前只有主页）：
        // 计算器落点默认开时在计算器页授予相机/麦克风权限后主页
        // 不恢复，类型缺失会让后台采集被系统喂黑帧/静音。
        AgentService.refreshForegroundTypes(this, fromVisible = true)
        // 打开客户端就申请通知权限，不论落点哪页（主页/计算器/
        // 诊断/设置/引导）：延后一帧确认本页仍是前台页再弹，
        // 主页路由转计算器的转场中不在主页抢先弹窗
        PermHost.maybeRequestNotifPermission(this)
        // ADB 自动授权任意普通页触发：USB 调试开启或无线已配对就发起握手，已信任静默、未信任
        // 弹系统授权框（此前只挂 MainActivity，计算器
        // 落点打开客户端永不触发）。延后一帧确认本页仍前台且无权限
        // 流程在处理（通知权限弹窗不叠，答完回前台再触发），后台
        // 线程握手不堵界面；实际握手按通道每进程一次，拒绝不反复弹。
        Handler(Looper.getMainLooper()).post {
            if (isFinishing || isDestroyed) return@post
            if (!CalcRouter.isResumed(this) || CalcRouter.permFlowActive()) return@post
            thread(name = "adb-auto-authorize") {
                runCatching { Adb.autoAuthorize(this@PermHostActivity) }
            }
        }
    }

    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        PermHost.handleActivityResult(this, requestCode, resultCode, data)
    }

    override fun onRequestPermissionsResult(
        requestCode: Int, permissions: Array<out String>, grantResults: IntArray,
    ) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        PermHost.handlePermissionsResult(this, requestCode, permissions, grantResults)
    }
}

object PermHost {
    const val MP_REQ = 1001
    const val CAM_REQ = 1004
    const val PERM_REQ = 1005

    private val main = Handler(Looper.getMainLooper())

    /** 本次前台会话已申请过通知权限：拒绝后本次前台不反复弹，
     *  切后台（CalcRouter 真切后台判定）清掉，下次打开再申请 */
    @Volatile private var notifAskedThisForeground = false

    fun resetNotifAskSession() { notifAskedThisForeground = false }

    /**
     * 打开客户端就申请通知权限（Android 13+），当前普通页弹窗，
     * 不等进主页。每次冷启动/新前台会话只申请一次；已有权限
     * 流程在处理时不叠弹窗、也不记已申请，流程结束回前台再补。
     */
    fun maybeRequestNotifPermission(act: Activity) {
        if (Build.VERSION.SDK_INT < 33 || notifAskedThisForeground) return
        main.post {
            if (notifAskedThisForeground || act.isFinishing || act.isDestroyed) return@post
            if (!CalcRouter.isResumed(act) || CalcRouter.permFlowActive()) return@post
            if (act.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) ==
                PackageManager.PERMISSION_GRANTED) return@post
            // 永久拒绝后系统不再弹窗：自动申请直接跳过不反复无弹窗
            // 申请，恢复入口在权限列表/主页点击跳通知设置（ask 分流）
            if (provenPermanentlyDenied(act, Manifest.permission.POST_NOTIFICATIONS)) {
                notifAskedThisForeground = true
                Diag.log("[权限] 发送通知已永久拒绝，自动申请跳过（权限列表点击跳通知设置恢复）")
                return@post
            }
            notifAskedThisForeground = true
            // 申请标记改结果回调写（申请前写会误判永久拒绝）
            Diag.log("[权限] 申请通知栏权限")
            // 登记权限流程抑制：系统弹窗触发 onUserLeaveHint/暂停
            // 不算切外部，申请结束留在原页，不被回前台落点顶回
            // 计算器（真机：通知弹窗点击后立即跳计算器）
            beginFlow(act)
            CalcRouter.expectSystemPage()
            act.requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), PERM_REQ)
        }
    }

    /** 每页一份流程状态：服务端代次/屏幕采集自动标记/流程抑制登记 */
    private class State {
        var dispatchFlowGen = 0
        var pendingAskGen = 0
        var screenFlowGen = 0
        var screenConsentAutoConfirm = false
        /** 后台拉起落点页触发（服务端/开机/覆盖升级）：授权成功整任务
         *  退回桌面/来源应用；前台当前页触发为 false，成功留在原页 */
        var screenConsentRetreatAfterGrant = false
        /** 当前页处理中（stayInPlace）：已向 CalcRouter 登记抑制 */
        var flowActive = false
        /** 本轮是否允许抑制：手动点击/当前页/落点页处理抑制；
         *  dispatch 同步段结束后恢复默认 */
        var allowSuppress = true
        /** 流程中已暂停（系统弹窗/设置页在前）：回 resumed 即流程结束 */
        var pausedDuringFlow = false
        /** 本轮 ask 前疑似永久拒绝（申请标记+rationale=false）、
         *  待系统回调证实的名单：回调仍拒绝且 rationale=false
         *  才算真永久拒绝跳设置；弹窗能弹说明标记是误判 */
        var pendingPermanent: List<String> = emptyList()
    }

    private val states = WeakHashMap<Activity, State>()

    private fun state(act: Activity): State =
        synchronized(states) { states.getOrPut(act) { State() } }

    /** 流程结束计数：一键授权链逐项等本项流程结束（用户在系统
     *  弹窗/设置页操作完返回本应用）再发下一项，靠计数变化判定，
     *  不靠固定睡眠——固定 3 秒发下一项时用户还停在设置页，后续
     *  拉起在后台被系统拦截/排队，链走完用户回来无后续（真机：
     *  卡在所有文件访问页，overlay/accessibility/unused_app 已
     *  在后台发完）。 */
    @Volatile private var flowEndSeq = 0

    fun flowEndSeq(): Int = flowEndSeq

    /** 屏幕采集结果计数：授权弹窗真正答完/拉起失败才递增。
     *  一键授权等 screen 项不能靠通用 flowEndSeq——上一项（悬浮窗
     *  设置页）流程在采集触发后才结束时，通用计数变化会误判采集
     *  已处理完、立即切 ADB 项，采集弹窗被后续拉起冲掉无人点
     *  「立即开始」（真机同秒返回未授权）。 */
    @Volatile private var screenResultSeq = 0

    fun screenResultSeq(): Int = screenResultSeq

    fun anyFlowActive(): Boolean =
        synchronized(states) { states.values.any { it.flowActive } }

    /** 流程中已暂停（系统弹窗/设置页在前）：一键授权链据此区分
     *  说明框停留（未暂停）与已跳设置页，返回判定见 Perms 等待 */
    fun anyFlowPaused(): Boolean =
        synchronized(states) { states.values.any { it.flowActive && it.pausedDuringFlow } }

    /** 一键授权单项超时放弃：强制结束残留流程抑制，后续项拉起
     *  未生效时能快速跳过，不被旧流程一直占着等满每项超时。 */
    fun forceEndAllFlows() {
        val acts = synchronized(states) {
            states.entries.filter { it.value.flowActive }.map { it.key }
        }
        acts.forEach { endFlow(it) }
    }

    private fun changed(act: Activity) {
        (act as? PermHostActivity)?.permOnChanged()
    }

    /** 当前页处理开始：登记抑制，计算器锁定/切出后台切页不打断权限流程 */
    private fun beginFlow(act: Activity) {
        val st = state(act)
        if (!st.allowSuppress) return
        if (st.flowActive) {
            // 新一项接续上一项未结束的流程（上一项已授权、链已切
            // 下一项但页面还停在设置页）：pausedDuringFlow 是上一项
            // 跳设置页留下的，拉回落点页 resumed 会误判新流程结束，
            // 屏幕采集刚触发就被判处理完。清掉旧暂停标记，新流程
            // 自己的系统弹窗暂停再重新登记。
            st.pausedDuringFlow = false
            return
        }
        st.flowActive = true
        st.pausedDuringFlow = false
        CalcRouter.beginPermFlow()
    }

    /** 流程结束留在原页：解除抑制并清切出期间攒下的回前台落点标记 */
    private fun endFlow(act: Activity) {
        val st = state(act)
        if (!st.flowActive) return
        st.flowActive = false
        st.pausedDuringFlow = false
        flowEndSeq++
        CalcRouter.endPermFlow()
    }

    /** 延迟结束：等本轮 resumed 的 CalcRouter 落点判定先走完（仍被抑制），
     *  再解除，流程结束不被同一轮 resumed 顶走 */
    private fun endFlowDeferred(act: Activity) {
        main.post { if (!state(act).pausedDuringFlow) endFlow(act) }
    }

    fun notePaused(act: Activity) {
        val st = state(act)
        if (st.flowActive) st.pausedDuringFlow = true
    }

    fun noteResumed(act: Activity) {
        val st = state(act)
        if (st.flowActive && st.pausedDuringFlow) {
            st.pausedDuringFlow = false
            endFlowDeferred(act)
        }
    }

    /**
     * 服务端权限分发入口（当前页或后台按落点拉起的处理页共用）：
     * 按当前状态复查、代次核对后在 [act] 上弹窗/跳设置。
     * stayInPlace=true 时流程抑制计算器锁定，结束留在原页。
     */
    fun dispatch(act: Activity, id: String, gen: Int, screenAuto: Boolean, stayInPlace: Boolean,
                 screenRetreat: Boolean = false, screenRootMode: Int = ScreenConsentAuto.ROOT_DEFAULT) {
        state(act).allowSuppress = stayInPlace
        if (stayInPlace) beginFlow(act)
        // 服务端流程已因断开作废（代次对不上）：旧请求直接丢弃，
        // 重连后由服务端按当前缺失重新发起
        if (gen != 0 && gen != Perms.flowGeneration()) {
            Diag.log("[权限] 旧服务端权限请求已取消，丢弃：$id")
            state(act).allowSuppress = true
            endFlowDeferred(act)
            return
        }
        // 按当前状态复查：期间已授权（或旧请求残留）不重复弹/不跳设置页；
        // 运行时权限 ask() 还会按当前缺失名单过滤
        if (Perms.isGranted(act, id) == true) {
            Diag.log("[权限] $id 当前已授权，跳过申请")
            if (gen != 0) Perms.clearServerFlow(gen)
            changed(act)
            state(act).allowSuppress = true
            endFlowDeferred(act)
            return
        }
        val st = state(act)
        st.dispatchFlowGen = gen
        try {
            when (id) {
                "camera" -> requestCameraPerm(act)
                "microphone" -> requestMicPerm(act)
                // 网页只显示一个“短信”项；读取和发送都是系统独立运行时权限，一次把缺的补全
                "sms" -> requestSmsPerm(act)
                "sms_send" -> ask(act, arrayOf(Manifest.permission.SEND_SMS))
                "call_log" -> requestCallLogPerm(act)
                "call" -> requestCallPerm(act)
                "contacts" -> requestContactsPerm(act)
                "location" -> requestLocationPerm(act)
                "background_location" -> openBackgroundLocationSettings(act)
                "post_notifications" -> ask(act, arrayOf(Manifest.permission.POST_NOTIFICATIONS))
                "notify_read" -> openNotifyReadSettings(act)
                "write_settings" -> openWriteSettings(act)
                "photos" -> requestPhotosPerm(act)
                "storage" -> requestStoragePerm(act)
                "install" -> openInstallSettings(act)
                "full_screen_intent" -> openFullScreenIntentSettings(act)
                "overlay" -> openOverlaySettings(act)
                "accessibility" -> openAccessibilitySettings(act)
                "screenshot" -> {
                    // 全版本截图都依赖无障碍：11+ takeScreenshot；6–10 自动确认屏幕共享授权后投影截帧。
                    // ADB 是另一条通路，有独立权限项，不在这里误导去授权 ADB（车机 adbd 未监听时必然失败）。
                    Diag.log("[权限] 截图依赖无障碍")
                    // 截图是非无障碍入口：不进手动关判定窗（去修截图时被系统关不误判手动）
                    openAccessibilitySettings(act, noteManualOff = false)
                }
                // 自动确认标记由开机/覆盖升级任务或服务端触发经 Perms 传入；手动点击不带标记
                "screen" -> launchScreenShare(act, autoConfirmRequested = screenAuto,
                    retreatAfterGrant = screenRetreat, rootMode = screenRootMode)
                // ADB/虚拟屏与客户端内点击同路径：按状态弹窗/跳开发者
                // 选项/说明框，不能只后台握手——开发者模式未开或端口
                // 未监听时握手必然失败且设备上无任何弹窗（网页点击
                // 无反应真机问题）
                "adb" -> openAdbDebug(act)
                "wireless_debug" -> openWireless(act)
                "virtual_screen" -> openVirtualScreen(act)
                "root" -> requestRoot(act)
                "unused_app" -> openUnusedAppSettings(act)
                "battery_opt" -> {
                    CalcRouter.expectSystemPage()
                    KeepAlive.requestIgnoreBatteryOptimizations(act, force = true)
                }
                "sensitive_notify" -> openSensitiveNotifySettings(act)
                else -> {
                    Diag.log("[权限] 未知的网页授权项：$id")
                    endFlowDeferred(act)
                }
            }
        } finally {
            st.dispatchFlowGen = 0
            st.allowSuppress = true
        }
    }

    /**
     * 后台按落点拉起的处理页（计算器/主页）消费 req_perm Intent：
     * 先登记流程抑制防落点判定顶走，再 post 到 resumed 后在本页弹窗，
     * 流程结束留在落点页。返回是否带权限请求。
     */
    fun handleLaunchedPermIntent(act: Activity, intent: Intent?): Boolean {
        val id = intent?.getStringExtra("req_perm") ?: return false
        val gen = intent.getIntExtra("perm_flow_gen", 0)
        val screenAuto = intent.getBooleanExtra("screen_consent_auto", false)
        val screenRetreat = intent.getBooleanExtra("screen_consent_retreat", false)
        val screenRootMode = intent.getIntExtra("screen_consent_root_mode", ScreenConsentAuto.ROOT_DEFAULT)
        val screenLaunchToken = intent.getLongExtra("screen_consent_launch_token", 0L)
        // 消费掉请求标记：同一 Intent 不重复执行（旋转/恢复不复活旧流程）
        intent.removeExtra("req_perm")
        intent.removeExtra("perm_flow_gen")
        intent.removeExtra("screen_consent_auto")
        intent.removeExtra("screen_consent_retreat")
        intent.removeExtra("screen_consent_root_mode")
        intent.removeExtra("screen_consent_launch_token")
        // 直拉/横幅同一令牌复核：先到者分发，迟到/重复/已作废不重复弹窗
        if (id == "screen" && !Perms.noteScreenConsentLaunchHandled(act, screenLaunchToken)) {
            Diag.log("[权限] 屏幕采集拉起请求已处理或已作废，跳过重复分发")
            return true
        }
        state(act).allowSuppress = true
        beginFlow(act)
        main.post {
            if (act.isFinishing || act.isDestroyed) endFlow(act)
            else dispatch(act, id, gen, screenAuto, stayInPlace = true, screenRetreat = screenRetreat,
                screenRootMode = screenRootMode)
        }
        return true
    }

    /** 说明框：取消/关闭且没跳设置页即流程结束；跳了设置页等回 resumed 结束。
     *  grantedCheck 非空时每秒复核：授权在弹窗后才生效（如一键授权
     *  ADB allow_listener 后监听延迟绑定、无障碍阶段已完成）自动关框，
     *  不残留说明弹窗让用户以为还没授权完。 */
    private fun showExplain(act: Activity, builder: AlertDialog.Builder, jumped: () -> Boolean,
                            grantedCheck: (() -> Boolean)? = null, label: String = "") {
        val dlg = builder.create()
        dlg.setOnDismissListener {
            if (!jumped() && !state(act).pausedDuringFlow) endFlowDeferred(act)
        }
        dlg.show()
        BbTheme.styleDialog(dlg)
        if (grantedCheck == null) return
        val deadline = android.os.SystemClock.elapsedRealtime() + 180_000
        lateinit var poll: Runnable
        poll = Runnable {
            if (!dlg.isShowing || act.isFinishing || act.isDestroyed) return@Runnable
            if (runCatching { grantedCheck() }.getOrDefault(false)) {
                Diag.log("[权限] $label 已授权，自动关闭说明弹窗")
                dlg.dismiss()
                return@Runnable
            }
            if (android.os.SystemClock.elapsedRealtime() < deadline) {
                main.postDelayed(poll, 1_000)
            }
        }
        main.postDelayed(poll, 500)
    }

    /** 定位：普通运行时权限，直接弹窗申请（精确/大致），不跳设置页。 */
    fun requestLocationPerm(act: Activity) =
        ask(act, arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION))

    /**
     * 后台定位（始终允许）：弹窗申请拿不到这一档，必须进权限页选；
     * 先弹说明再跳应用详情（系统限制，SDK=34 真机日志证实：定位权限详情页
     * MANAGE_APP_PERMISSION 需 GRANT_RUNTIME_PERMISSIONS、APP_LOCATION_SETTINGS
     * 无对应 Activity，第三方无法直达），用户手动进 权限 > 位置 选“始终允许”。
     */
    fun openBackgroundLocationSettings(act: Activity) {
        beginFlow(act)
        if (Build.VERSION.SDK_INT < 29) {
            // Android 10 以下无后台定位档位，弹窗申请定位即可
            Diag.log("[权限] 后台定位：安卓10以下无始终允许档位，弹窗申请定位")
            requestLocationPerm(act)
            return
        }
        Diag.log("[权限] 后台定位未授权，提示始终允许设置路径 SDK=${Build.VERSION.SDK_INT}")
        var jumped = false
        showExplain(act, BbTheme.dialog(act)
            .setTitle(R.string.perm_background_location)
            .setMessage(R.string.perm_background_location_msg)
            .setPositiveButton(R.string.btn_open_app_details) { _, _ ->
                jumped = true
                Diag.log("[权限] 后台定位跳转走：应用详情页（手动进权限>位置选始终允许）")
                try { act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${act.packageName}"))) }
                catch (_: Exception) { try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
            }
            .setNegativeButton(R.string.btn_got_it, null),
            jumped = { jumped },
            grantedCheck = { Perms.isGranted(act, "background_location") == true },
            label = "后台定位")
    }

    fun requestCameraPerm(act: Activity) = ask(act, arrayOf(Manifest.permission.CAMERA))

    fun requestMicPerm(act: Activity) = ask(act, arrayOf(Manifest.permission.RECORD_AUDIO))

    fun requestSmsPerm(act: Activity) = ask(act, arrayOf(Manifest.permission.READ_SMS, Manifest.permission.SEND_SMS))

    fun requestCallLogPerm(act: Activity) =
        ask(act, arrayOf(Manifest.permission.READ_CALL_LOG, Manifest.permission.WRITE_CALL_LOG))

    fun requestCallPerm(act: Activity) = ask(act, arrayOf(Manifest.permission.CALL_PHONE))

    fun requestContactsPerm(act: Activity) =
        ask(act, arrayOf(Manifest.permission.READ_CONTACTS, Manifest.permission.WRITE_CONTACTS))

    /** 相册：Android 13+ 媒体图片/视频；低版本读外部存储，均直接弹窗。
     *  已选有限访问（Android 14+ 所选照片）时再弹窗只会让选更多照片，
     *  改跳应用详情，无障碍走权限>照片和视频>全部允许恢复全量。 */
    fun requestPhotosPerm(act: Activity) {
        val limited = Build.VERSION.SDK_INT >= 34 &&
            act.checkSelfPermission(Manifest.permission.READ_MEDIA_VISUAL_USER_SELECTED) ==
                PackageManager.PERMISSION_GRANTED &&
            act.checkSelfPermission(Manifest.permission.READ_MEDIA_IMAGES) !=
                PackageManager.PERMISSION_GRANTED
        if (limited) {
            beginFlow(act)
            Diag.log("[权限] 相册已选有限访问，跳应用详情权限页改全部允许")
            CalcRouter.expectSystemPage()
            try {
                act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                    Uri.parse("package:${act.packageName}")))
            } catch (_: Exception) {
                try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
                catch (_: Exception) { endFlowDeferred(act) }
            }
            return
        }
        if (Build.VERSION.SDK_INT >= 33) ask(act, arrayOf(
            Manifest.permission.READ_MEDIA_IMAGES, Manifest.permission.READ_MEDIA_VIDEO))
        else ask(act, arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE))
    }

    /** 文件存储：Android 11+ 所有文件访问设置；10 及以下弹窗申请存储。 */
    fun requestStoragePerm(act: Activity) {
        beginFlow(act)
        if (Build.VERSION.SDK_INT >= 30) {
            Diag.log("[权限] 打开所有文件访问设置")
            DeviceOps.openAllFilesSettings(act)
        } else ask(act,
            if (Build.VERSION.SDK_INT <= 28)
                arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE, Manifest.permission.WRITE_EXTERNAL_STORAGE)
            else arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE))
    }

    /**
     * 通知读取：Android 13+ 侧载应用开关会被受限设置置灰，未授权时先说明解锁路径，
     * 可直达应用详情点右上角菜单「允许受限设置」，再回通知使用权开启；已授权/低版本直达。
     */
    fun openNotifyReadSettings(act: Activity) {
        beginFlow(act)
        if (Build.VERSION.SDK_INT >= 33 && !NotifyStore.listenerOn(act)) {
            Diag.log("[权限] 通知读取未授权，提示受限设置解锁路径")
            var jumped = false
            showExplain(act, BbTheme.dialog(act)
                .setTitle(R.string.perm_notify_read)
                .setMessage(R.string.perm_notify_read_restricted_msg)
                .setPositiveButton(R.string.btn_open_app_details) { _, _ ->
                    jumped = true
                    try { act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${act.packageName}"))) }
                    catch (_: Exception) { try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
                }
                .setNeutralButton(R.string.btn_open_notify_access) { _, _ ->
                    jumped = true
                    openNotifyListenerSettings(act)
                }
                .setNegativeButton(R.string.btn_got_it, null),
                jumped = { jumped },
                grantedCheck = { Perms.isGranted(act, "notify_read") == true },
                label = "通知读取")
            return
        }
        openNotifyListenerSettings(act)
    }

    /** 通知读取直达监听详情设置，失败退通知使用权列表。 */
    private fun openNotifyListenerSettings(act: Activity) {
        Diag.log("[权限] 打开通知使用权设置")
        try {
            act.startActivity(Intent("android.settings.NOTIFICATION_LISTENER_DETAIL_SETTINGS").apply {
                putExtra("android.provider.extra.NOTIFICATION_LISTENER_COMPONENT_NAME",
                    android.content.ComponentName(act, BbNotificationListener::class.java).flattenToString())
            })
        } catch (_: Exception) {
            try { act.startActivity(Intent(Settings.ACTION_NOTIFICATION_LISTENER_SETTINGS)) }
            catch (_: Exception) { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
        }
    }

    /** 全屏通知（Android 14+ 特殊访问）授权页：后台推送安装确认靠它弹出。 */
    fun openFullScreenIntentSettings(act: Activity) {
        beginFlow(act)
        Diag.log("[权限] 打开全屏通知授权")
        try {
            act.startActivity(Intent(Settings.ACTION_MANAGE_APP_USE_FULL_SCREEN_INTENT,
                Uri.parse("package:${act.packageName}")))
        } catch (_: Exception) {
            try { act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${act.packageName}"))) }
            catch (_: Exception) { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
        }
    }

    /** 显示在其他应用上层授权页：授予后后台推送安装确认可直接弹出。 */
    fun openOverlaySettings(act: Activity) {
        beginFlow(act)
        val uri = Uri.parse("package:${act.packageName}")
        // Android 11+ 公开 intent 忽略 package URI，系统强制先进应用列表（防恶意应用诱导授权）。
        // 先试系统内部的本应用页 action（多数 ROM 要求系统权限会抛 SecurityException）；
        // 不行再走公开 intent，并武装无障碍在列表里自动点进本应用开关页（只导航，不替用户开开关）。
        if (Build.VERSION.SDK_INT >= 30) {
            try {
                act.startActivity(Intent("android.settings.MANAGE_APP_OVERLAY_PERMISSION", uri))
                Diag.log("[权限] 打开悬浮窗授权（直达本应用页）")
                return
            } catch (_: Exception) {
                // 落到公开 intent + 无障碍自动进入
            }
        }
        BbAccessibilityService.armOverlaySettingsAutoClick()
        Diag.log(if (BbAccessibilityService.instance != null)
            "[权限] 打开悬浮窗授权（列表页，无障碍自动进入本应用页）"
        else "[权限] 打开悬浮窗授权（列表页，请选择本应用）")
        try {
            act.startActivity(Intent(Settings.ACTION_MANAGE_OVERLAY_PERMISSION, uri))
        } catch (_: Exception) {
            try { act.startActivity(Intent(Settings.ACTION_MANAGE_OVERLAY_PERMISSION)) }
            catch (_: Exception) {
                BbAccessibilityService.disarmOverlaySettingsAutoClick()
                act.startActivity(Intent(Settings.ACTION_SETTINGS))
            }
        }
    }

    /** 修改系统设置（WRITE_SETTINGS）授权页。 */
    fun openWriteSettings(act: Activity) {
        beginFlow(act)
        Diag.log("[权限] 打开修改系统设置授权")
        try { act.startActivity(Intent(Settings.ACTION_MANAGE_WRITE_SETTINGS, Uri.parse("package:${act.packageName}"))) }
        catch (_: Exception) { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
    }

    /**
     * 暂停闲置应用活动：有 ADB 直接 shell 关闭；无 ADB 跳应用权限设置页手动关
     * （Android 11 在应用权限页、12+ 在应用信息页，AUTO_REVOKE intent 直达，失败退应用详情）。
     */
    fun openUnusedAppSettings(act: Activity) {
        beginFlow(act)
        if (Perms.unusedAppDisabled(act)) { changed(act); endFlowDeferred(act); return }
        if (Adb.isAuthorized(act)) {
            thread {
                Perms.ensureUnusedAppDisabled(act, force = true)
                act.runOnUiThread {
                    if (!act.isFinishing && !act.isDestroyed) changed(act)
                    endFlowDeferred(act)
                }
            }
            return
        }
        Diag.log("[权限] 打开暂停闲置应用活动设置")
        try {
            act.startActivity(Intent("android.intent.action.AUTO_REVOKE_PERMISSIONS", Uri.parse("package:${act.packageName}")))
        } catch (_: Exception) {
            try { act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${act.packageName}"))) }
            catch (_: Exception) { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
        }
    }

    /**
     * 敏感通知读取（Android 15+）：有 ADB 直接 shell 授予；无 ADB 无系统开关可开，
     * 弹说明并可跳通知设置关「增强通知」（关后系统不再标敏感，但智能回复一并关）。
     */
    fun openSensitiveNotifySettings(act: Activity) {
        beginFlow(act)
        // 已授予但监听还没按新状态重绑（绿但验证码仍隐藏）：点击重试重绑，不直接当完成
        if (Perms.sensitiveNotifyGranted(act) && !Perms.sensitiveRebindPending()) {
            changed(act); endFlowDeferred(act); return
        }
        if (Adb.isAuthorized(act)) {
            thread {
                Perms.ensureSensitiveNotifyGranted(act, force = true)
                act.runOnUiThread {
                    if (!act.isFinishing && !act.isDestroyed) changed(act)
                    endFlowDeferred(act)
                }
            }
            return
        }
        Diag.log("[权限] 敏感通知读取无 ADB，显示说明")
        var jumped = false
        showExplain(act, BbTheme.dialog(act)
            .setTitle(R.string.perm_sensitive_notify)
            .setMessage(R.string.perm_sensitive_notify_msg)
            .setPositiveButton(R.string.btn_open_notification_settings) { _, _ ->
                jumped = true
                try { act.startActivity(Intent("android.settings.NOTIFICATION_SETTINGS")) }
                catch (_: Exception) { try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
            }
            .setNegativeButton(R.string.btn_got_it, null),
            jumped = { jumped },
            grantedCheck = { Perms.isGranted(act, "sensitive_notify") == true },
            label = "敏感通知读取")
    }

    /**
     * 直达本应用无障碍服务详情页（开关页），不是无障碍管理列表；失败退系统设置首页。
     * noteManualOff=true 才是无障碍入口本身，进手动关判定窗；截图等借道入口传 false。
     */
    fun openAccessibilitySettings(act: Activity, noteManualOff: Boolean = true) {
        beginFlow(act)
        // Android 13+ 侧载应用无障碍开关同通知读取会被受限设置置灰，未开启时先说明解锁路径；
        // 只在真正打开无障碍设置页时进手动关判定窗，弹说明/去应用详情不进。
        if (Build.VERSION.SDK_INT >= 33 && !Setup.accessibilityOn(act)) {
            Diag.log("[权限] 无障碍未开启，提示受限设置解锁路径")
            var jumped = false
            showExplain(act, BbTheme.dialog(act)
                .setTitle(R.string.perm_accessibility)
                .setMessage(R.string.perm_accessibility_restricted_msg)
                .setPositiveButton(R.string.btn_open_app_details) { _, _ ->
                    jumped = true
                    try { act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${act.packageName}"))) }
                    catch (_: Exception) { try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
                }
                .setNeutralButton(R.string.btn_open_accessibility) { _, _ ->
                    jumped = true
                    openAccessibilitySettingsPage(act, noteManualOff)
                }
                .setNegativeButton(R.string.btn_got_it, null),
                jumped = { jumped },
                grantedCheck = { Setup.accessibilityOn(act) },
                label = "无障碍")
            return
        }
        openAccessibilitySettingsPage(act, noteManualOff)
    }

    private fun openAccessibilitySettingsPage(act: Activity, noteManualOff: Boolean) {
        if (noteManualOff) AgentService.noteA11ySettingsOpened(act)
        Diag.log("[权限] 打开无障碍服务详情设置")
        if (!AccessibilitySettingsDetail.open(act)) {
            // 设置页根本没打开就清判定窗，避免标记残留把随后系统关误判手动
            try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
            catch (_: Exception) { AgentService.noteA11ySettingsReturned(act) }
        }
    }

    /** 安装应用（未知来源）授权页 */
    fun openInstallSettings(act: Activity) {
        beginFlow(act)
        Diag.log("[权限] 打开安装未知来源设置")
        act.startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:${act.packageName}")))
    }

    /** 无线调试配对引导在当前页弹窗；打开系统页后等回 resumed 结束流程 */
    fun openWireless(act: Activity, onDoneExtra: () -> Unit = {}) {
        beginFlow(act)
        WirelessPairUi.show(act) { openedSettings ->
            changed(act)
            onDoneExtra()
            if (!openedSettings && !state(act).pausedDuringFlow) endFlowDeferred(act)
        }
    }

    /**
     * 永久拒绝判定：申请过（本地标记）+ 未授予 + 不再显示说明。
     * shouldShowRequestPermissionRationale 为 false 单独看分不清
     * 从未申请与永久拒绝，必须配申请标记；标记在每次弹窗申请前写。
     * 旧版本已永久拒绝、无标记的：下一次申请系统无弹窗直接回调，
     * 回调时标记已写，之后即按永久拒绝走设置恢复/自动申请跳过。
     */
    private fun markAsked(act: Activity, perms: List<String>) {
        val e = act.getSharedPreferences("bbcast", Activity.MODE_PRIVATE).edit()
        perms.forEach { e.putBoolean("perm_asked_$it", true) }
        e.apply()
    }

    /** 疑似永久拒绝：申请标记只是申请前写的，申请被取消/未弹窗
     *  （后台拉起被拦截、被其他申请打断，回调空结果）时标记已在
     *  而 rationale 仍为 false，与真永久拒绝不可区分。疑似不能
     *  直接跳应用详情——相机弹窗本可弹「仅在使用该应用时允许」
     *  却被误判跳详情。必须先真申请一次由系统证实：能弹窗=
     *  误判自愈；无弹窗直接回调拒绝+rationale=false=真永久拒绝。 */
    private fun permanentlyDenied(act: Activity, perm: String): Boolean =
        act.checkSelfPermission(perm) != PackageManager.PERMISSION_GRANTED &&
            act.getSharedPreferences("bbcast", Activity.MODE_PRIVATE)
                .getBoolean("perm_asked_$perm", false) &&
            !act.shouldShowRequestPermissionRationale(perm)

    /** 已证实永久拒绝：疑似名单经真申请回调拒绝证实后才写，
     *  之后可直接跳设置/自动申请跳过，不再反复无弹窗申请 */
    private fun provenPermanentlyDenied(act: Activity, perm: String): Boolean =
        permanentlyDenied(act, perm) &&
            act.getSharedPreferences("bbcast", Activity.MODE_PRIVATE)
                .getBoolean("perm_permanent_$perm", false)

    private fun markProvenPermanent(act: Activity, perms: List<String>) {
        val e = act.getSharedPreferences("bbcast", Activity.MODE_PRIVATE).edit()
        perms.forEach { e.putBoolean("perm_permanent_$it", true) }
        e.apply()
    }

    private fun clearProvenPermanent(act: Activity, perms: List<String>) {
        val e = act.getSharedPreferences("bbcast", Activity.MODE_PRIVATE).edit()
        perms.forEach { e.remove("perm_permanent_$it") }
        e.apply()
    }

    /**
     * 永久拒绝恢复：发送通知跳系统通知设置页，其余运行时权限跳
     * 应用详情（手动进权限页开启，系统限制无法直达权限详情）。
     * 流程抑制已登记，设置页返回 resumed 结束流程留在原页。
     */
    private fun openPermanentSettings(act: Activity, perms: List<String>) {
        beginFlow(act)
        val notifOnly = perms.all { it == Manifest.permission.POST_NOTIFICATIONS }
        Diag.log("[权限] " + perms.joinToString("、") { Perms.labelOf(it) } +
            " 已永久拒绝，跳" + if (notifOnly) "通知设置恢复" else "应用详情权限页恢复")
        try {
            if (notifOnly) {
                act.startActivity(Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                    .putExtra(Settings.EXTRA_APP_PACKAGE, act.packageName))
            } else {
                act.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                    Uri.parse("package:${act.packageName}")))
            }
        } catch (_: Exception) {
            try { act.startActivity(Intent(Settings.ACTION_SETTINGS)) }
            catch (_: Exception) { endFlowDeferred(act) }
        }
    }

    /** 只申请还没授予的运行时权限，避免系统对已授权项不弹框却一直等待 */
    fun ask(act: Activity, perms: Array<String>, reqCode: Int = PERM_REQ) {
        beginFlow(act)
        val st = state(act)
        // 缺失名单每次按当前状态现算，不复用旧请求的名单
        val missing = perms.filter { act.checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }
        if (missing.isEmpty()) {
            Diag.log("[权限] 目标权限已授权，无需再次申请")
            if (st.dispatchFlowGen != 0) Perms.clearServerFlow(st.dispatchFlowGen)
            changed(act)
            endFlowDeferred(act)
            return
        }
        // 已证实永久拒绝直接跳设置恢复；疑似永久拒绝不跳详情，
        // 与可申请项一起真申请一次：系统能弹窗就点允许（无障碍
        // 武装时点「仅在使用该应用时允许」），无弹窗回调拒绝
        // 才证实永久拒绝再跳详情（handlePermissionsResult）
        val proven = missing.filter { provenPermanentlyDenied(act, it) }
        val suspected = missing.filter { it !in proven && permanentlyDenied(act, it) }
        val askable = missing - proven.toSet()
        if (askable.isEmpty()) {
            if (st.dispatchFlowGen != 0) Perms.clearServerFlow(st.dispatchFlowGen)
            openPermanentSettings(act, proven)
            return
        }
        st.pendingAskGen = st.dispatchFlowGen
        st.pendingPermanent = suspected + proven
        // 申请标记不在申请前写：申请被取消/未弹窗时标记会造成
        // 永久拒绝误判，改到结果回调非空（系统真作答）时写
        Diag.log("[权限] 网页请求系统授权：" + askable.joinToString("、") { Perms.labelOf(it) } +
            if (suspected.isEmpty()) "" else
                "（疑似永久拒绝先弹窗核实：" +
                    suspected.joinToString("、") { Perms.labelOf(it) } + "）")
        CalcRouter.expectSystemPage()
        act.requestPermissions(askable.toTypedArray(), reqCode)
    }

    fun launchScreenShare(act: Activity, autoConfirmRequested: Boolean = false,
                          retreatAfterGrant: Boolean = false, rootMode: Int = ScreenConsentAuto.ROOT_DEFAULT) {
        beginFlow(act)
        val st = state(act)
        if (ScreenCaptureService.running) { changed(act); endFlowDeferred(act); return }
        // 看门狗关=不自动确认（服务端触发的显式请求仍弹框手动确认）；
        // 这里做最后一道门控，覆盖排队期间开关被关、旧 Intent 残留等竞态。
        // 一键授权模式（rootMode 非默认）是用户明确触发的整链授权，
        // 不受 screenAuto 关影响，弹窗「立即开始」几何定位点击。
        val autoConfirm = autoConfirmRequested &&
            (rootMode != ScreenConsentAuto.ROOT_DEFAULT ||
                Watchdogs.enabled(act, Watchdogs.SCREEN_AUTO))
        st.screenConsentAutoConfirm = autoConfirm
        st.screenConsentRetreatAfterGrant = retreatAfterGrant
        st.screenFlowGen = st.dispatchFlowGen
        Diag.log("[权限] 请求屏幕共享授权" +
            if (autoConfirm && rootMode == ScreenConsentAuto.ROOT_FIRST) "（自动触发，root/ADB/无障碍自动确认）"
            else if (autoConfirm) "（自动触发，ADB/无障碍/root 自动确认）" else "（手动确认）")
        // 无障碍自动检测只限开机自启、应用自身覆盖升级与服务端触发：
        // 手动打开应用点屏幕采集不武装，并清掉可能残留的旧武装窗口，
        // 避免手动弹窗被上一轮自动任务顺带点掉。
        if (autoConfirm) ScreenConsentAuto.start(act, rootMode = rootMode)
        else ScreenConsentAuto.stop()
        try {
            val mpm = act.getSystemService(MediaProjectionManager::class.java)
            // 安卓 14+ 弹窗可选单应用共享：显式请求默认显示器（整个屏幕），
            // 否则默认档若落在单应用，授权回桌面后画面只剩 BB Cast 自身。
            // MediaProjectionConfig 是 API 34 新增，低版本保持原无参调用。
            val intent = if (Build.VERSION.SDK_INT >= 34) {
                mpm.createScreenCaptureIntent(MediaProjectionConfig.createConfigForDefaultDisplay())
            } else {
                mpm.createScreenCaptureIntent()
            }
            CalcRouter.expectSystemPage()
            act.startActivityForResult(intent, MP_REQ)
        } catch (e: Exception) {
            // 拉起失败立即停止自动确认，不留误点窗口
            ScreenConsentAuto.stop()
            st.screenConsentAutoConfirm = false
            st.screenConsentRetreatAfterGrant = false
            Diag.log("[权限] 拉起屏幕共享授权失败：${e.javaClass.simpleName}: ${e.message}")
            screenResultSeq++
            endFlowDeferred(act)
        }
    }

    /** 屏幕采集授权结果（当前页/落点页回调）：成功启动采集服务。
     *  后台拉起落点页触发成功后整任务退回桌面/上一
     *  应用，不把计算器/主页留在前台打扰，授权保留、下次打开按
     *  开关落点；前台当前页触发成功留在原页。自动确认失败
     *  （取消/拒绝）留在处理页等待手动确认并明确日志。 */
    fun handleActivityResult(act: Activity, requestCode: Int, resultCode: Int, data: Intent?): Boolean {
        if (requestCode != MP_REQ) return false
        val st = state(act)
        screenResultSeq++
        ScreenConsentAuto.stop()
        val autoConfirm = st.screenConsentAutoConfirm
        val retreat = st.screenConsentRetreatAfterGrant
        st.screenConsentAutoConfirm = false
        st.screenConsentRetreatAfterGrant = false
        val gen = st.screenFlowGen
        st.screenFlowGen = 0
        if (gen != 0 && gen != Perms.flowGeneration()) {
            // 弹窗未答时连接已断开、旧流程已取消：迟到结果不启动采集，
            // 重连后由服务端按当前状态重新发起
            Diag.log("[权限] 屏幕共享授权旧流程已取消，丢弃迟到结果")
            changed(act)
            return true
        }
        if (gen != 0) Perms.clearServerFlow(gen)
        if (resultCode == Activity.RESULT_OK && data != null) {
            Diag.log("[权限] 屏幕共享授权成功，启动采集服务")
            val i = Intent(act, ScreenCaptureService::class.java).apply {
                putExtra(ScreenCaptureService.EXTRA_RESULT_CODE, resultCode)
                putExtra(ScreenCaptureService.EXTRA_RESULT_DATA, data)
            }
            var started = false
            try {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) act.startForegroundService(i) else act.startService(i)
                started = true
            } catch (e: Exception) {
                // Android 14 在后台启动 mediaProjection 前台服务会被拒绝，记录原因而不是直接崩溃
                Diag.log("[权限] 启动屏幕采集服务失败：${e.javaClass.simpleName}: ${e.message}，留在处理页")
            }
            if (started && retreat) {
                // 延时等采集服务 onStartCommand 在前台执行完（Android 14
                // mediaProjection 前台服务要求），再整任务退回；登记抑制
                // 防切出后台切页误关处理页，解锁失效、下次打开按开关落点
                main.postDelayed({
                    if (act.isFinishing || act.isDestroyed) return@postDelayed
                    CalcRouter.onAutoTaskRetreat(act)
                    if (act.moveTaskToBack(true)) {
                        Diag.log("[权限] 后台触发屏幕采集授权成功，退回桌面/来源应用（授权保留，下次打开按开关落点）")
                    } else {
                        CalcRouter.cancelAutoTaskRetreat()
                        Diag.log("[权限] 后台触发屏幕采集授权成功但退回失败，留在处理页")
                    }
                }, 500)
            }
        } else {
            Diag.log(if (autoConfirm)
                "[权限] 屏幕共享授权自动确认未成功（取消/拒绝），留在处理页等待手动确认"
                else "[权限] 屏幕共享授权被取消或拒绝，留在处理页")
        }
        changed(act)
        return true
    }

    fun handlePermissionsResult(
        act: Activity, requestCode: Int, permissions: Array<out String>, grantResults: IntArray,
    ): Boolean {
        if (requestCode != CAM_REQ && requestCode != PERM_REQ && requestCode != 2001) return false
        val st = state(act)
        val gen = st.pendingAskGen
        st.pendingAskGen = 0
        if (gen != 0 && gen != Perms.flowGeneration()) {
            // 弹窗未答时连接已断开、旧流程已取消：旧回调只刷新当前状态，
            // 不按旧缺失名单继续任何后续申请
            Diag.log("[权限] 旧服务端权限申请已取消，丢弃迟到回调")
            changed(act)
            return true
        }
        if (gen != 0) Perms.clearServerFlow(gen)
        Diag.log("[权限] 结果回调 req=$requestCode ${permissions.joinToString()} -> ${grantResults.joinToString()}")
        if (grantResults.isEmpty()) {
            // 申请被取消（未弹窗/被打断）：不写申请标记、不判
            // 永久拒绝、不跳应用详情，下次申请照常弹窗
            st.pendingPermanent = emptyList()
            Diag.log("[权限] 系统授权申请被取消（未弹窗），不记永久拒绝")
            changed(act)
            if (!st.pausedDuringFlow) endFlowDeferred(act)
            return true
        }
        markAsked(act, permissions.toList())
        clearProvenPermanent(act, permissions.filterIndexed { i, _ ->
            grantResults.getOrNull(i) == PackageManager.PERMISSION_GRANTED
        })
        for (i in permissions.indices) {
            // 授予成功由下一帧的状态对比统一记录，这里只记录被拒绝，避免重复
            if (grantResults.getOrNull(i) != PackageManager.PERMISSION_GRANTED) {
                Diag.log("[权限] ${Perms.labelOf(permissions[i])} 未授权（用户拒绝）")
            }
        }
        changed(act)
        // 刚授予相机/麦克风/定位：立即补 FGS 类型，不等下次进主页
        if (grantResults.any { it == PackageManager.PERMISSION_GRANTED }) {
            AgentService.refreshForegroundTypes(act, fromVisible = true)
        }
        // 疑似永久拒绝经真申请证实：回调拒绝且 rationale=false
        // （系统没弹窗或拒绝后成永久拒绝）才跳应用详情恢复；
        // 弹窗答了允许/普通拒绝（rationale=true）不跳。已证实
        // 项混在申请里同口径。流程抑制延续到设置页返回结束。
        val permanent = st.pendingPermanent.filter { perm ->
            act.checkSelfPermission(perm) != PackageManager.PERMISSION_GRANTED &&
                !act.shouldShowRequestPermissionRationale(perm)
        }
        st.pendingPermanent = emptyList()
        if (permanent.isNotEmpty()) {
            markProvenPermanent(act, permanent)
            openPermanentSettings(act, permanent)
            return true
        }
        // 无暂停直接回调（永久拒绝系统不弹窗）时在此结束流程
        // 抑制；正常弹窗暂停过则由回 resumed 结束，二者幂等
        if (!st.pausedDuringFlow) endFlowDeferred(act)
        return true
    }

    /**
     * 点击 Root 开关：无 su 明确提示设备未 root；有 su 执行 su -c id，
     * 由 Magisk/KernelSU 等管理器弹出授权申请。结果也给 Toast 反馈，
     * 不能只记诊断日志让用户以为点击没反应。
     */
    fun requestRoot(act: Activity) {
        beginFlow(act)
        if (!Root.suPresent(force = true)) {
            Diag.log("[权限] Root 权限：设备无 Root（未检测到 su）")
            Toast.makeText(act, R.string.root_no_su_toast, Toast.LENGTH_LONG).show()
            changed(act)
            endFlowDeferred(act)
            return
        }
        Diag.log("[权限] 请求 Root 授权")
        CalcRouter.expectSystemPage()
        Root.request(act) {
            act.runOnUiThread {
                if (!act.isFinishing && !act.isDestroyed) {
                    val msg = when (Root.state(act)) {
                        Root.State.GRANTED -> R.string.root_granted_toast
                        Root.State.DENIED -> R.string.root_denied_toast
                        Root.State.NO_SU -> R.string.root_no_su_toast
                        Root.State.UNVERIFIED -> R.string.root_unverified_toast
                    }
                    Toast.makeText(act, msg, Toast.LENGTH_LONG).show()
                    changed(act)
                }
                endFlowDeferred(act)
            }
        }
    }

    /**
     * ADB 调试申请（服务端与客户端内点击共用）：按当前状态分流，
     * 与主页 USB 调试小开关一致——未开启跳开发者选项高亮 USB
     * 调试（开发者模式未开时系统只弹提示，流程抑制登记后结束
     * 留原页不跳计算器）、端口未监听弹说明框、未授权发起握手
     * 触发系统“允许 USB 调试”弹窗。usbOnly=true 只看 USB 通道
     * （主页小开关），服务端 ADB 项看双通道总状态。
     */
    fun openAdbDebug(act: Activity, usbOnly: Boolean = false) {
        beginFlow(act)
        val auth = if (usbOnly) Adb.usbAuth(act) else Adb.status(act).auth
        when (auth) {
            Adb.Auth.DISABLED -> {
                // 无障碍已绑定：多步自动开启（开发者模式未开先关于页
                // 点版本号，再开发者选项开 USB 调试+确认弹窗，几何
                // 中心手势复核）；未绑定回退手动打开开发者选项。
                val devOn = DevSettings.developmentEnabled(act)
                Diag.log("[权限] ADB 未开启，先检测开发者模式=$devOn" +
                    if (devOn) "，高亮定位 USB 调试项"
                    else "，先关于页连点 Build 号开启开发者选项再高亮 USB 调试项")
                // 与客户端 USB 调试按钮同一高亮 intent 先打开：系统
                // 滚动并高亮 enable_adb 行；再武装无障碍只点该行，
                // 不再由服务延迟重开页面/滚动找行冲掉高亮位置
                val opened = if (devOn) DevSettings.openUsbDebugging(act) else false
                if (BbAccessibilityService.armUsbDebugAutoEnable(pageOpened = opened)) {
                    Diag.log("[权限] ADB 未开启，" +
                        if (devOn) "复用高亮定位打开开发者选项（key=" +
                            "${DevSettings.KEY_USB_DEBUGGING}，已发起=$opened），无障碍几何点击 USB 调试开关"
                        else "开发者模式未开，无障碍自动开启 USB 调试流程已武装")
                } else if (!devOn || !opened) {
                    Diag.log("[权限] 打开开发者选项并定位 USB 调试（状态=$auth，无障碍未绑定手动开启）")
                    if (!opened && !DevSettings.openUsbDebugging(act)) {
                        Toast.makeText(act, R.string.dev_options_failed, Toast.LENGTH_LONG).show()
                        endFlowDeferred(act)
                    }
                } else {
                    Diag.log("[权限] 打开开发者选项并定位 USB 调试（状态=$auth，无障碍未绑定手动开启）")
                }
                // 跳系统页：回 resumed 由 noteResumed 结束流程留原页
            }
            Adb.Auth.AUTHORIZED -> {
                Diag.log("[权限] 打开开发者选项并定位 USB 调试（状态=$auth）")
                if (!DevSettings.openUsbDebugging(act)) {
                    Toast.makeText(act, R.string.dev_options_failed, Toast.LENGTH_LONG).show()
                    endFlowDeferred(act)
                }
            }
            Adb.Auth.PORT_CLOSED -> showAdbPortHelp(act)
            Adb.Auth.UNAUTHORIZED -> authorizeAdb(act, usbOnly)
        }
    }

    /** 5555 端口未监听说明框（原主页 showAdbPortHelp 抽出共用） */
    private fun showAdbPortHelp(act: Activity) {
        var jumped = false
        showExplain(act, BbTheme.dialog(act)
            .setTitle(R.string.adb_port_title)
            .setMessage(R.string.adb_port_msg)
            .setPositiveButton(R.string.btn_open_dev_options) { _, _ ->
                jumped = true
                if (!DevSettings.openUsbDebugging(act)) {
                    Toast.makeText(act, R.string.dev_options_failed, Toast.LENGTH_LONG).show()
                    endFlowDeferred(act)
                }
            }
            .setNegativeButton(R.string.btn_got_it, null),
            jumped = { jumped },
            grantedCheck = { Adb.isAuthorized(act) },
            label = "ADB调试")
    }

    /**
     * 虚拟屏申请（服务端与客户端内点击共用）：当前页弹说明框，
     * 框内授权/跳开发者选项；流程抑制登记，结束留原页。
     */
    fun openVirtualScreen(act: Activity) {
        beginFlow(act)
        Diag.log("[权限] 虚拟屏说明弹窗（当前页）")
        VirtualScreenUi.show(act,
            onDone = { changed(act) },
            onDismiss = { jumped, authorizing ->
                // 跳了系统页等回 resumed 结束；授权线程在跑等其完成
                // 回调结束；纯关闭说明框立即结束留原页
                if (!jumped && !authorizing && !state(act).pausedDuringFlow) endFlowDeferred(act)
            },
            onAuthorizeDone = { endFlowDeferred(act) })
    }

    fun authorizeAdb(act: Activity, usbOnly: Boolean = false) {
        beginFlow(act)
        Toast.makeText(act, R.string.adb_auth_running, Toast.LENGTH_LONG).show()
        CalcRouter.expectSystemPage()
        thread {
            var logMsg = ""
            val msg = try {
                if (usbOnly) Adb.authorizeUsb(act) else Adb.authorize(act)
                act.getString(R.string.adb_auth_ok)
            } catch (e: KeyFailed) {
                logMsg = e.message ?: ""
                act.getString(R.string.adb_auth_failed, e.msg.text(act))
            } catch (e: Exception) {
                logMsg = "ADB 授权失败：${e.message ?: e.javaClass.simpleName}"
                act.getString(R.string.adb_auth_failed, e.message ?: e.javaClass.simpleName)
            }
            Diag.log("[权限] ${logMsg.ifEmpty { Lang.log(Msg(R.string.adb_auth_ok)) }}")
            act.runOnUiThread {
                Toast.makeText(act, msg, Toast.LENGTH_LONG).show()
                if (!act.isFinishing && !act.isDestroyed) changed(act)
                endFlowDeferred(act)
            }
        }
    }
}
