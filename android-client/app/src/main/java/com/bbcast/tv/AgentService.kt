package com.bbcast.tv

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.Network
import android.os.Build
import android.os.IBinder
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import org.json.JSONObject
import com.bbcast.tv.calculator.CalcRouter
import com.bbcast.tv.rtc.RtcSession
import kotlinx.coroutines.withContext
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody

/**
 * 前台服务：持有到中心服务端的出站 WebSocket。
 * 负责指数退避重连、心跳、网络变化重连；开机由 BootReceiver 拉起。
 */
class AgentService : Service() {
    // 后台协程异常只记录不闪退：崩溃堆栈进诊断日志，下次启动摘要上报
    private val scope = CoroutineScope(
        SupervisorJob() + Dispatchers.Default + kotlinx.coroutines.CoroutineExceptionHandler { _, e ->
            Diag.log("[崩溃] 后台任务异常（已拦截不闪退）：${e.javaClass.name}: ${e.message}")
            Diag.log("[崩溃] 异常堆栈：\n" + android.util.Log.getStackTraceString(e).lineSequence().take(12).joinToString("\n"))
        },
    )
    // 流式触控 down/move/up 必须按帧序执行：scope 多线程 launch 会乱序，
    // 单线程队列串行处理 touch（WS 与 RTC ctl 两路共用）
    private val touchScope = CoroutineScope(
        SupervisorJob() + Dispatchers.IO.limitedParallelism(1) +
            kotlinx.coroutines.CoroutineExceptionHandler { _, e ->
                Diag.log("[触控] 异常（已拦截）：${e.javaClass.name}: ${e.message}")
            },
    )
    private var client: AgentClient? = null
    private var screenConsentJob: Job? = null
    // 初值负 5 分钟：开机后 elapsedRealtime 还小，首次排队不被去重误挡
    @Volatile private var screenConsentScheduledAt = -5 * 60_000L
    /** 重复触发跳过日志只记一次：root 自升级助手每 5 秒拉一次 Agent 带同一标记，
     *  逐次记日志会刷屏；新任务排队时重置。 */
    private var screenConsentDupLogged = false
    /** 屏幕采集自动授权任务排队锁：事件触发与持续监测并发时
     *  只排一个任务，弹窗/等待通道期间不重复拉起。 */
    private val screenConsentLock = Any()
    /** screenAuto 持续监测任务：开关开时每 2 秒跟踪授权状态，
     *  同时把采集临时打开的悬浮窗落永久。 */
    private var screenAutoMonitorJob: Job? = null
    /** 自动拉起失败/取消/超时后的监测退避截止（elapsedRealtime）。 */
    @Volatile private var screenAutoNextRetryAt = 0L
    private var screenAutoMonitorCapLogged = false
    private var screenAutoMonitorErrLoggedAt = -600_000L
    private var heartbeat: Job? = null
    private var reconnect: Job? = null
    /** 握手看门狗：connect 后 15 秒未收到 welcome 验签成功即判失败重连，防 connecting 守卫永久卡死 */
    private var handshakeWatchdog: Job? = null
    /** 首次断线时间：10 分钟内每 10 秒重连，超过 10 分钟改为每 30 秒。 */
    @Volatile private var downSince = 0L
    /** 连续连接失败次数：服务端重建/数据重置后旧 deviceId 会一直握手失败，需要重新入网 */
    @Volatile private var closeCount = 0
    /** 入网重试任务与首次失败时间：按失败时长分档间隔，一直重试到入网成功 */
    private var enrollJob: Job? = null
    @Volatile private var enrollSince = 0L
    /** 连接代号：每次 connect() 自增；旧连接的迟到回调按代号丢弃，避免重复重连 */
    @Volatile private var connEpoch = 0
    /** 网络恢复回调，onDestroy 注销；重复 registerNetwork 不叠加 */
    private var networkCallback: ConnectivityManager.NetworkCallback? = null
    /** 最近一次网络可用时刻（elapsedRealtime）：开机首连常在网络/DNS 就绪前发出，
     *  onAvailable 在连接尝试进行中触发会被 connecting 守卫吞掉，失败后若再按
     *  统一分档等满 10 秒、且不会再有新的网络恢复事件来提前。初值负数防开机
     *  elapsedRealtime 还小时误判为刚恢复。 */
    @Volatile private var networkAvailableAt = -120_000L
    /**
     * 待首个 cfg 到达后才跑的自动 ADB 动作所属连接代号（-1 无）。
     * 设备离线期间服务端可能已把 USB 看门狗改关，本地仍是旧值：onOpen 立刻
     * 自动授予会抢在 cfg 纠正前走 ADB。等本连接首个 cfg 应用完（看门狗以
     * 数据库下发值为准）再跑；cfg 一直不来则本连接不自动授予，手动不受影响。
     */
    @Volatile private var autoAdbPendingEpoch = -1
    /** USB 调试 30 秒重试：同一 Runnable 去重排队，防每次重连多一条永久重试链 */
    private val usbRetryHandler = android.os.Handler(android.os.Looper.getMainLooper())
    private val usbRetry = Runnable { ensureUsbDebuggingDirect() }
    /**
     * USB 调试开关监听：手动在系统设置里打开 USB 调试时立即自动
     * 发起 ADB 授权握手。此前无人监听 ADB_ENABLED，手动开启只在
     * 状态轮询里记一条 adb_unauthorized，要等回客户端页面/下次
     * 连接才握手（安卓 9 实测）。只认关→开跃迁，注册时以当前值
     * 建基线（已开着不触发，连接/onResume 路径照常补握手）；
     * 看门狗写回/无障碍开启/root 写入同样跃迁，由 Adb 侧统一
     * 运行门与 root 让路去重，不双握手。拒绝不反复由 autoAuthorize
     * 每进程每通道一次门控保证。
     */
    private var usbDebugObserver: android.database.ContentObserver? = null
    @Volatile private var lastUsbDebugOn = false

    private fun usbDebugOnNow(): Boolean = runCatching {
        android.provider.Settings.Global.getInt(
            contentResolver, android.provider.Settings.Global.ADB_ENABLED, 0) == 1
    }.getOrDefault(false)

    private fun registerUsbDebugObserver() {
        if (usbDebugObserver != null) return
        lastUsbDebugOn = usbDebugOnNow()
        // 基线同步：注册时开关关着则清除上次开启认领，下次关→开
        // 重新认领重试；已开着不冒充本次开启，连接/onResume 补握手。
        if (!lastUsbDebugOn) Adb.onUsbDebuggingTurnedOff()
        val observer = object : android.database.ContentObserver(usbRetryHandler) {
            override fun onChange(selfChange: Boolean) {
                val on = usbDebugOnNow()
                if (on == lastUsbDebugOn) return
                lastUsbDebugOn = on
                if (on) Adb.onUsbDebuggingTurnedOn(this@AgentService)
                else Adb.onUsbDebuggingTurnedOff()
            }
        }
        try {
            // 条目 URI 与父 URI 都注册：不同系统版本/ROM 对 Global
            // 设置变更的通知粒度不同，有的只通知父 URI；重复回调由
            // 上面的开关跃迁判定去重，不双触发。
            contentResolver.registerContentObserver(
                android.provider.Settings.Global.getUriFor(
                    android.provider.Settings.Global.ADB_ENABLED),
                false, observer)
            contentResolver.registerContentObserver(
                android.provider.Settings.Global.CONTENT_URI, true, observer)
            usbDebugObserver = observer
        } catch (e: Exception) {
            Diag.log("[ADB] 注册 USB 调试开关监听失败：${e.javaClass.simpleName}，手动开启后需回客户端页面触发授权")
        }
    }

    private fun unregisterUsbDebugObserver() {
        usbDebugObserver?.let {
            runCatching { contentResolver.unregisterContentObserver(it) }
        }
        usbDebugObserver = null
    }

    /**
     * 自动 ADB 动作重试链（暂停闲置关闭/敏感通知授予）：开机首个 cfg 常早于
     * adbd/5555 就绪、USB 调试刚被写回开启时授权还没恢复，一次性执行撞上
     * 未授权就永久错过（安卓14重启后暂停闲置没自动关闭即此因）。未完成时
     * 30 秒一轮重试，至多 20 轮（约 10 分钟）等授权恢复；同一 Runnable
     * 去重，等待日志只记首轮，不刷屏。看门狗关/全部完成即停链。
     */
    @Volatile private var autoAdbAttempts = 0
    @Volatile private var autoAdbRunning = false
    private val autoAdbRetry = Runnable { runAutoAdbActions() }
    /** 上线自动一键授权派发重试：上一轮一键授权（手动/旧连接）还
     *  在跑时本连接自动检查先等它结束再派发，不被运行中守卫吞掉；
     *  代号变化/开关关闭即停。派发成功后由 Perms 按代号去重，
     *  本连接只跑一轮、失败项在链内跳过不整链重试。 */
    @Volatile private var autoGrantEpoch = -1
    private val autoGrantRetry = Runnable { dispatchAutoGrant(autoGrantEpoch) }

    private fun dispatchAutoGrant(epoch: Int) {
        if (epoch < 0 || epoch != connEpoch || !connected) return
        if (!Watchdogs.enabled(this, Watchdogs.ADB_GRANT)) return
        if (Perms.autoGrantAttempted(epoch)) return
        // 整链触发不以 root/ADB 任一就绪为前提：都未授权时链内
        // 逐级回退无障碍点击/弹窗，逐项失败跳过
        if (Perms.grantAllAsync(this, "上线自动", auto = true, autoEpoch = epoch)) return
        autoGrantEpoch = epoch
        usbRetryHandler.removeCallbacks(autoGrantRetry)
        usbRetryHandler.postDelayed(autoGrantRetry, 5_000)
    }

    private fun scheduleAutoAdbActions() {
        if (!Watchdogs.enabled(this, Watchdogs.USB_DEBUG) &&
            !Watchdogs.enabled(this, Watchdogs.ADB_GRANT)) return
        // 暂停闲置/敏感通知都完成也不能早退：USB 调试开启或无线已配对但 ADB
        // 未授权时，连接后仍要发起一次自动握手（首次弹系统框）。
        if (!Watchdogs.enabled(this, Watchdogs.ADB_GRANT) && Perms.unusedAppDisabled(this) &&
            (android.os.Build.VERSION.SDK_INT < 35 || Perms.sensitiveNotifyGranted(this)) &&
            !Perms.sensitiveRebindPending() &&
            !(Adb.anyChannelOn(this) && !Adb.isAuthorized(this))) return
        usbRetryHandler.removeCallbacks(autoAdbRetry)
        usbRetryHandler.post(autoAdbRetry)
    }

    private fun runAutoAdbActions() {
        if (autoAdbRunning) return
        if (!Watchdogs.enabled(this, Watchdogs.USB_DEBUG) &&
            !Watchdogs.enabled(this, Watchdogs.ADB_GRANT)) return
        autoAdbRunning = true
        Thread {
            try {
                // 连接后自动 ADB 握手：USB 调试开启或无线已配对就发起，已信任静默、未信任弹系统
                // 授权框；实际握手按通道每进程一次，拒绝后重试
                // 链只等手动授权，不反复弹。权限流程处理中不叠弹窗，
                // 答完回前台由任意普通页 onResume 触发。
                // 自动一键授权开关开着且本连接自动检查还没跑完时，
                // 单独的自动 ADB 握手/暂停闲置/敏感通知动作先让路：
                // 授权链本身含 ADB 开通握手与这两项，叠加会抢弹窗；
                // 链结束（成功/失败/取消）后重试链再补单独动作。
                if (Watchdogs.enabled(this@AgentService, Watchdogs.ADB_GRANT) &&
                    (Perms.grantAllRunning() || !Perms.autoGrantAttempted(connEpoch))) {
                    usbRetryHandler.removeCallbacks(autoAdbRetry)
                    usbRetryHandler.postDelayed(autoAdbRetry, 30_000)
                    return@Thread
                }
                if (!CalcRouter.permFlowActive()) Adb.autoAuthorize(this@AgentService)
                val unusedDone = Perms.ensureUnusedAppDisabled(this@AgentService)
                val sensitiveDone = Perms.ensureSensitiveNotifyGranted(this@AgentService)
                if (unusedDone && sensitiveDone) {
                    autoAdbAttempts = 0
                    return@Thread
                }
                autoAdbAttempts++
                if (autoAdbAttempts == 1) {
                    Diag.log("[权限] 自动 ADB 动作未完成（暂停闲置" +
                        (if (unusedDone) "已关闭" else "待关闭") +
                        "，ADB已授权=" + Adb.isAuthorized(this@AgentService) +
                        "），等 ADB 就绪后重试")
                }
                if (autoAdbAttempts < 20 &&
                    (Watchdogs.enabled(this@AgentService, Watchdogs.USB_DEBUG) ||
                        Watchdogs.enabled(this@AgentService, Watchdogs.ADB_GRANT))) {
                    usbRetryHandler.removeCallbacks(autoAdbRetry)
                    usbRetryHandler.postDelayed(autoAdbRetry, 30_000)
                } else if (autoAdbAttempts >= 20) {
                    Diag.log("[权限] 自动 ADB 动作重试 20 轮仍未完成，待下次连接/手动处理")
                    autoAdbAttempts = 0
                }
            } finally {
                autoAdbRunning = false
            }
        }.start()
    }

    override fun onBind(intent: Intent?): IBinder? = null

    private var lastLocaleTag: String? = null

    /** 系统语言切换：Activity 由系统重建，服务不重建，手动刷新前台通知与渠道名跟随新语言 */
    override fun onConfigurationChanged(newConfig: android.content.res.Configuration) {
        super.onConfigurationChanged(newConfig)
        val tag = Lang.systemLocale(newConfig).toLanguageTag()
        if (lastLocaleTag != null && lastLocaleTag != tag) startForegroundWithTypes()
        lastLocaleTag = tag
    }

    /** 已成功进入前台：之后不得在后台反复 startForeground（见 startForegroundWithTypes） */
    @Volatile private var foregroundActive = false

    /**
     * 后台补完整类型已被系统拒绝过的期望类型（camera/microphone 是
     * while-in-use，权限已授予但进程不在前台资格状态时 Android 14+
     * 必抛 SecurityException）。记住后 onStartCommand 不再反复重试刷
     * 报错；界面可见（fromVisible）或显式开相机（forceRetry）才再试，
     * 期望类型变化（新授予权限）也会重新试。
     */
    @Volatile private var fgsTypeUpgradeBlockedFor = 0

    override fun onCreate() {
        super.onCreate()
        instance = this
        // startForegroundService 后必须在约 5 秒内 startForeground，
        // 否则系统以 ForegroundServiceDidNotStartInTimeException 杀进程：
        // 先进前台，再做其它初始化。
        if (!startForegroundWithTypes()) {
            KeepAlive.scheduleWatchdog(this)
            stopSelf()
            return
        }
        running = true
        // 已成功拉起：撤销待触发快速拉回闹钟（周期看门狗在下方重新布防）
        KeepAlive.clearRevive(this)
        val pi = packageManager.getPackageInfo(packageName, 0)
        val vc = if (android.os.Build.VERSION.SDK_INT >= 28) pi.longVersionCode else pi.versionCode.toLong()
        Diag.logVersionOnce("${pi.versionName ?: "?"} ($vc)")
        Diag.log("Agent 服务启动")
        scope.launch {
            if (ServerConfig.isConfigured(this@AgentService)) {
                withContext(Dispatchers.Main) { connect() }
            } else {
                startEnrollRetry()
            }
        }
        StatePublisher.start(this, { client }, scope)
        registerUsbDebugObserver()
        // 安装真实结果（成功/失败）回写服务端，避免网页安装记录一直停在“排队中”
        Pushes.reporter = { id, status, reason, method -> client?.sendPushStatus(id, status, reason, method) ?: false }
        NotifyStore.onClosed = { id -> client?.sendNotifyClosed(id) }
        registerNetwork()
        AudioPlayer.setWatchdogEnabled(Watchdogs.enabled(this, Watchdogs.AUDIO))
        restoreAccessibility()
        // screenAuto 开时持续跟踪屏幕采集授权：事件触发即时排任务，
        // 监测每 2 秒兜底未授权状态；开关关监测只维护悬浮窗永久
        // 授权，不拉采集授权。开机类来源仍只认显式标记与开机窗口，
        // 监测是看门狗开启后的持续职责，不按距开机时长猜测。
        monitorScreenAutoAndOverlay()
        // 保活（跨 Android 6~17）：部署周期看门狗+持久化 Job。
        // 电池优化白名单改在 MainActivity 前台申请，后台 startActivity 会被拦截。
        // 手动打开 App 启动 Agent 不受保活开关拦；但开关关时不布防、并撤销旧残留 Job，
        // 进程再被杀/开机就不再被自动拉回。
        KeepAlive.scheduleWatchdog(this)
        if (Watchdogs.enabled(this, Watchdogs.KEEP_ALIVE)) BootJobService.schedule(this)
        else BootJobService.cancel(this)
    }

    /** Agent 常驻通知：Android 14+ 可被划掉，删除意图在服务仍运行时同 ID 重发。 */
    private fun agentNotification(): Notification {
        Notify.ensureChannel(this, CHANNEL, "BB Cast Agent")
        return Notify.builder(this, CHANNEL)
            .setContentTitle(getString(R.string.notif_running))
            .setContentIntent(Notify.openAppIntent(this, 1))
            .setDeleteIntent(Notify.deleteIntent(this, Notify.KIND_AGENT, 1))
            .setOngoing(true)
            .setSmallIcon(R.drawable.ic_notification)
            .setColor(0xFFFE0031.toInt())
            .build()
    }

    /**
     * 按当前已授予权限刷新前台服务类型。
     * Android 11+ 后台使用相机/麦克风必须带对应 FGS 类型；服务启动后才授予的权限
     * 必须重新 startForeground 补上类型，否则相机能“打开”但拿不到画面（偶发失败主因）。
     */
    /**
     * 返回是否成功进入前台。首次进入带类型失败时逐级降级
     * （完整类型 -> specialUse -> 无类型），全部失败返回 false，调用方立即
     * stopSelf 并靠看门狗重试：裸奔等待只会被系统以
     * ForegroundServiceDidNotStartInTimeException 杀掉闪退。
     *
     * 已在前台时绝不降级重调：camera/mic/location 是 while-in-use 类型，
     * Android 14+ 后台重调 startForeground 带这些类型直接 SecurityException，
     * 降级成 specialUse 又把 camera 类型剥掉；更早版本后台重调也会让系统
     * 按当前进程状态重算 while-in-use 资格（AOSP mAllowWhileInUsePermissionInFgs），
     * 原本前台启动时拿到的相机资格被重置，相机能打开但被喂黑帧。
     * 早期版本只在权限刷新时调、失败保留旧类型，所以能拿到画面；
     * 每次 onStartCommand 都重调+降级后才黑屏。已前台且类型齐全只刷新
     * 通知文案；需新增类型时试一次，失败保留旧类型等下次界面可见时再补。
     *
     * 版本分档（FGS 类型各版本才逐步引入，不能一刀切）：
     * - Android 9 及以下（SDK<=28）：没有 FGS 类型概念，后台相机靠 FGS
     *   本身放行。恢复旧行为每次都真调 startForeground 重新确立前台状态
     *   （打开相机前的 refresh 尤其关键）；套用新逻辑「已前台只刷通知」
     *   后安卓 9 相机拿不到画面（4edaa20 实测回归）。
     * - Android 10（SDK 29）：只有 location 等首批类型，camera/microphone
     *   类型 Android 11（SDK 30）才有，带无效位必抛，故 29 只带 location。
     * - Android 11+（SDK>=30）：camera/microphone 类型生效，走不重调逻辑；
     *   specialUse Android 14（SDK 34）才有，34 以下不带。
     */
    private fun startForegroundWithTypes(
        fromVisible: Boolean = false,
        forceRetry: Boolean = false,
        mustCallStartForeground: Boolean = false,
    ): Boolean {
        val n = agentNotification()
        if (Build.VERSION.SDK_INT < 29) {
            return try {
                startForeground(1, n)
                foregroundActive = true
                activeFgsType = 0 // 无类型系统，0 不是降级
                true
            } catch (e: Exception) {
                Diag.log("startForeground 失败：${e.javaClass.simpleName}: ${e.message}")
                false
            }
        }
        var fgsType = if (Build.VERSION.SDK_INT >= 34) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
        } else 0
        if (Build.VERSION.SDK_INT >= 30 &&
            checkSelfPermission(Manifest.permission.CAMERA) == PackageManager.PERMISSION_GRANTED) {
            fgsType = fgsType or ServiceInfo.FOREGROUND_SERVICE_TYPE_CAMERA
        }
        if (Build.VERSION.SDK_INT >= 30 &&
            checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED) {
            fgsType = fgsType or ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE
        }
        // 定位采集在 Agent 进程内跑（LocationCapture），锁屏轨迹需要 location FGS 类型保活
        if (checkSelfPermission(Manifest.permission.ACCESS_FINE_LOCATION) == PackageManager.PERMISSION_GRANTED ||
            checkSelfPermission(Manifest.permission.ACCESS_COARSE_LOCATION) == PackageManager.PERMISSION_GRANTED) {
            fgsType = fgsType or ServiceInfo.FOREGROUND_SERVICE_TYPE_LOCATION
        }
        if (foregroundActive) {
            val typesComplete = fgsType and activeFgsType == fgsType
            if (mustCallStartForeground) {
                // 本次由 startForegroundService 拉起：已在前台也必须真调
                // startForeground，只 notify 刷通知不算，超时系统以
                // ForegroundServiceDidNotStartInTimeException 杀进程
                // （安卓14真机：持久化任务周期拉已运行 Agent 后崩）。
                // 优先带当前实际生效类型重调，不剥 camera/mic；
                // 界面可见/显式重试/有新类型未被拒时带期望类型补齐。
                val target = if (fromVisible || forceRetry ||
                    (!typesComplete && fgsTypeUpgradeBlockedFor != fgsType)) fgsType
                    else activeFgsType
                val withoutCameraMic = target and
                    (ServiceInfo.FOREGROUND_SERVICE_TYPE_CAMERA or
                        ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE).inv()
                val attempts: List<Int?> = (if (Build.VERSION.SDK_INT >= 34) {
                    listOf(target, activeFgsType, withoutCameraMic,
                        ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE, null)
                } else {
                    listOf(target, activeFgsType, withoutCameraMic, null)
                }).filter { it == null || it != 0 }.distinct()
                var lastErr: Exception? = null
                for (type in attempts) {
                    try {
                        if (type != null) startForeground(1, n, type) else startForeground(1, n)
                        activeFgsType = type ?: manifestFgsType()
                        if (fgsType and activeFgsType == fgsType) {
                            fgsTypeUpgradeBlockedFor = 0
                        } else {
                            fgsTypeUpgradeBlockedFor = fgsType
                            // 带实际类型重调成功只是维持现状不算新降级，不刷日志
                            if (lastErr != null) Diag.log("startForeground 重调完整类型不可用（${lastErr.javaClass.simpleName}），" +
                                "已降级实际生效 $activeFgsType（期望 $fgsType），打开界面时补齐")
                        }
                        return true
                    } catch (e: Exception) {
                        lastErr = e
                    }
                }
                Diag.log("startForeground 重调全部降级仍失败：${lastErr?.javaClass?.simpleName}")
                return false
            }
            if (!fromVisible && (typesComplete ||
                    (!forceRetry && fgsTypeUpgradeBlockedFor == fgsType))) {
                // 类型齐全：只刷通知，不重调 startForeground 重置 while-in-use 资格。
                // 后台补类型已被拒过同样只刷通知：升级/开机后台拉起后每次
                // onStartCommand 都重试完整类型必再抛 SecurityException 刷屏，
                // 等界面可见或显式使用相机时再补。
                try {
                    getSystemService(NotificationManager::class.java)?.notify(1, n)
                } catch (_: Exception) {}
                return true
            }
            // 有新授予权限要补类型，或界面可见时恢复 while-in-use 资格
            // （服务后台启动时类型齐全也拿不到相机）：试完整类型，
            // 失败保留旧类型，绝不降级剥离
            return try {
                startForeground(1, n, fgsType) // 此处 SDK>=29
                activeFgsType = fgsType
                fgsTypeUpgradeBlockedFor = 0
                true
            } catch (e: Exception) {
                // 只记简短原因一次：系统异常原文数百字，逐次全量打日志刷屏
                if (fgsTypeUpgradeBlockedFor != fgsType) {
                    Diag.log("startForeground 补类型失败（${e.javaClass.simpleName}），" +
                        "保留已生效类型 $activeFgsType，打开界面时再补")
                }
                fgsTypeUpgradeBlockedFor = fgsType
                true
            }
        }
        // 覆盖升级/开机后台拉起时进程无 while-in-use 资格，完整类型
        // （含 camera/microphone，权限已授予也一样）必被拒：逐级去掉
        // 相机/麦克风位，尽量保留 location（有后台定位资格时可生效），
        // 最后才 specialUse/无类型。降级只记一行简短日志，不打系统
        // 异常原文；记住被拒的期望类型，后续 onStartCommand 不再重试。
        val withoutCameraMic = fgsType and
            (ServiceInfo.FOREGROUND_SERVICE_TYPE_CAMERA or
                ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE).inv()
        val attempts: List<Int?> = if (Build.VERSION.SDK_INT >= 34) {
            listOf(
                fgsType,
                withoutCameraMic,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE,
                null,
            )
        } else {
            listOf(fgsType, withoutCameraMic, null) // SDK 29-33
        }.filter { it == null || it != 0 }.distinct()
        var lastErr: Exception? = null
        for (type in attempts) {
            try {
                if (type != null) startForeground(1, n, type) else startForeground(1, n)
                foregroundActive = true
                // 无类型调用实际生效的是 manifest 声明类型，不是 0
                activeFgsType = type ?: manifestFgsType()
                if (activeFgsType != fgsType) {
                    fgsTypeUpgradeBlockedFor = fgsType
                    Diag.log("startForeground 后台完整类型不可用（${lastErr?.javaClass?.simpleName}），" +
                        "已降级实际生效 $activeFgsType（期望 $fgsType），打开界面时补齐")
                } else {
                    fgsTypeUpgradeBlockedFor = 0
                }
                return true
            } catch (e: Exception) {
                lastErr = e
            }
        }
        Diag.log("startForeground 全部降级仍失败：${lastErr?.javaClass?.simpleName}")
        return false
    }

    /** Manifest 声明类型在本版本实际生效的位（camera/microphone 30+、specialUse 34+） */
    private fun manifestFgsType(): Int {
        var t = ServiceInfo.FOREGROUND_SERVICE_TYPE_LOCATION
        if (Build.VERSION.SDK_INT >= 30) {
            t = t or ServiceInfo.FOREGROUND_SERVICE_TYPE_CAMERA or
                ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE
        }
        if (Build.VERSION.SDK_INT >= 34) t = t or ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
        return t
    }

    /** 断网重连/入网重试统一间隔：前 10 分钟每 10 秒，10–30 分钟每 20 秒，30 分钟后每 30 秒。 */
    private fun reconnectDelayMs(elapsedMs: Long): Long = when {
        elapsedMs < 10 * 60_000L -> 10_000L
        elapsedMs < 30 * 60_000L -> 20_000L
        else -> 30_000L
    }

    /**
     * DNS 解析失败是否走 1 秒快速重试：只限网络刚恢复 10 秒内、或开机 90 秒内
     * （链路已通但 DHCP/DNS 还没就绪的窗口）。窗口外恢复统一分档，域名真写错
     * 不会长期高频重试。连接与入网两条路径共用。
     */
    private fun dnsFastRetry(reason: Msg?): Boolean {
        // 入网失败把 exceptionMsg 包在 err_enroll_failed 的参数里，递归看嵌套 Msg
        fun isDns(m: Msg?): Boolean =
            m != null && (m.id == R.string.exc_dns || m.args.any { it is Msg && isDns(it) })
        if (!isDns(reason)) return false
        val now = android.os.SystemClock.elapsedRealtime()
        return now - networkAvailableAt < 10_000L || now < 90_000L
    }

    /**
     * 入网重试循环：入网失败后按分档间隔持续重试，直到成功后连接服务端。
     * 此前失败只调一次 connect() 就返回、没有任何重试调度，网络变化最多再触发一次，
     * 表现为“重试两次就停了”。
     */
    private fun startEnrollRetry() {
        if (enrollJob?.isActive == true) return
        if (enrollSince == 0L) enrollSince = System.currentTimeMillis()
        enrollJob = scope.launch {
            while (isActive && !ServerConfig.isConfigured(this@AgentService)) {
                if (autoEnroll()) break
                val elapsed = System.currentTimeMillis() - enrollSince
                val wait = if (dnsFastRetry(startError)) 1_000L else reconnectDelayMs(elapsed)
                Diag.log("入网失败，${wait / 1000} 秒后重试（已失败 ${elapsed / 1000}s）")
                delay(wait)
            }
            if (ServerConfig.isConfigured(this@AgentService)) {
                enrollSince = 0L
                withContext(Dispatchers.Main) { connect() }
            }
        }
    }

    /** 直接入网：用内置域名 + 固定公钥(TLS) 向服务端登记本机 Ed25519 公钥，无需入网码。返回是否入网成功。 */
    private suspend fun autoEnroll(): Boolean {
        val base = ServerConfig.baseUrl(this)
        if (base.isEmpty()) {
            startError = Msg(R.string.err_no_server_domain)
            // 入网失败：把诊断入口显示出来，用户可以直接在设备上导出日志排查
            Diag.onEnrollFailure()
            return false
        }
        try {
            val payload = JSONObject()
                .put("pubKey", AgentKey.rawPublicBase64(this))
                .put("name", TvState.tvName(this))
                .put("brand", (Build.BRAND ?: "").ifBlank { Build.MANUFACTURER ?: "" })
                .put("model", Build.MODEL)
                .put("system", "Android ${Build.VERSION.RELEASE} · SDK ${Build.VERSION.SDK_INT}")
                .put("arch", Build.SUPPORTED_ABIS.firstOrNull() ?: "")
                .put("sdk", Build.VERSION.SDK_INT)
                .put("appVer", DevStatus.appVersion(this))
                .put("watchdogs", Watchdogs.all(this))
                .put("certFingerprint", Tls.currentCertFingerprint(this))
            val req = Request.Builder()
                .url("$base/api/enroll")
                .post(payload.toString().toRequestBody("application/json".toMediaType()))
                .build()
            val (code, txt) = withContext(Dispatchers.IO) {
                Tls.client(this@AgentService).newCall(req).execute().use {
                    it.code to it.body?.string().orEmpty()
                }
            }
            if (code !in 200..299) {
                startError = Msg(R.string.err_enroll_failed, HttpErr.messageMsg(code, txt))
                Diag.result("后台服务", Lang.log(startError!!))
                Diag.onEnrollFailure()
                return false
            }
            val did = try { JSONObject(txt).optString("deviceId", "") } catch (e: Exception) { "" }
            if (did.isEmpty()) {
                // 反向代理返回 200 的 HTML 错误页时，不要把整页内容展示出来。
                startError = Msg(R.string.err_enroll_failed, HttpErr.messageMsg(code, txt))
                Diag.result("后台服务", Lang.log(startError!!))
                Diag.onEnrollFailure()
            } else {
                ServerConfig.save(this, base, did)
                startError = null
                Diag.result("后台服务", "自动入网成功 deviceId=$did")
                // 顺利入网：按诊断窗口规则自动隐藏（服务端长期开启时保持）
                Diag.onEnrollSuccess()
                return true
            }
            return false
        } catch (e: Exception) {
            startError = Msg(R.string.err_enroll_failed, HttpErr.exceptionMsg(e))
            Diag.result("后台服务", Lang.log(startError!!))
            Diag.onEnrollFailure()
            return false
        }
    }

    @Volatile private var connecting = false
    private val connLock = Any()
    private fun connect() {
        val epoch: Int
        synchronized(connLock) {
            if (connecting || client?.isConnected() == true) return
            connecting = true
            epoch = ++connEpoch
        }
        if (!ServerConfig.isConfigured(this)) {
            if (startError == null) startError = Msg(R.string.err_not_enrolled)
            connected = false
            Diag.result("后台服务", Lang.log(startError!!))
            startEnrollRetry()
            connecting = false
            return
        }
        Diag.log("[连接] 正在连接中心服务端 ${ServerConfig.baseUrl(this)}（WSS/TLS，device=${ServerConfig.deviceId(this)}）")
        val c = AgentClient(
            applicationContext,
            { ServerConfig.baseUrl(this) },
            { ServerConfig.deviceId(this) },
            object : AgentClient.Listener {
                override fun onOpen() {
                    synchronized(connLock) {
                        if (epoch != connEpoch) return // 旧连接迟到回调不能清新连接的 connecting 守卫
                        connecting = false
                    }
                    handshakeWatchdog?.cancel()
                    downSince = 0L
                    closeCount = 0
                    startError = null
                    connected = true
                    Perms.noteGrantConnectionEpoch(epoch)
                    Diag.onConnectSuccess()
                    Diag.result("后台服务", "已连接中心服务端（WSS/TLS）")
                    Diag.log("[连接] 链路已建立：设备 -> 服务端 WebSocket（WSS/TLS）")
                    // 上线立即上报一帧（含完整诊断日志）；
                    // 放后台协程，不堵 WS 读线程收 cfg/ping。
                    scope.launch { StatePublisher.publishNow(this@AgentService, client) }
                    // 自动 ADB 动作（USB 看门狗补授权、暂停闲置/敏感通知自动授予）
                    // 不在 onOpen 跑：等本连接首个 cfg 应用完再跑，防离线期间服务端
                    // 改关看门狗、本地旧值抢先自动走 ADB（见 autoAdbPendingEpoch）。
                    autoAdbPendingEpoch = epoch
                    // 把本机仍进行中的安装状态补报给服务端，修复重连后网页一直显示“排队中”
                    Pushes.replayStatuses()
                    // WebRTC 信令复用这条已鉴权的 Agent WebSocket；RTC 媒体则走 DataChannel。
                    // 服务端 RTC 全局关闭时不 attach（本地记着上次下发状态，cfg 到达后还会再纠正）。
                    attachRtc()
                }

                override fun onCommand(op: String, args: JSONObject, reqId: String) {
                    // 推送取消/删除/同步完成必须按帧序处理：上线补偿先重发
                    // push_cancel/push_delete 墓碑、再发 push_sync_done 放行恢复的
                    // WAITING，launch 协程乱序会让放行跑到取消前面。改入
                    // Pushes 单线程有序队列串行处理（帧序不变），但不在 WS
                    // 读线程执行：commitNext 非静默路径同步整包拷进安装会话，
                    // 拷包超 45 秒会触发收帧看门狗误断连环重连。下载取消
                    // （记墓碑+断 Call，快速）仍立即执行，不等队列。
                    if (op == "push_cancel" || op == "push_delete" || op == "push_sync_done") {
                        if (op != "push_sync_done") ArtifactPuller.cancel(args.optString("pushId"), deleted = op == "push_delete")
                        Pushes.enqueueServerOp(op, args.optString("pushId"))
                        if (reqId.isNotEmpty()) client?.sendResult(reqId, true, JSONObject())
                        return
                    }
                    // RTC 切 WS 时序：route 与 keyframe 必须按帧序执行。
                    // scope 是多线程 Default，两条 launch 并发时 keyframe
                    // 可能先催出 IDR 被 RTC 路由吞掉，route 后再催又被
                    // 编码器合并/忽略，新浏览器首帧等到下一 GOP。两项都
                    // 是非阻塞小操作，读线程内同步执行保序。
                    if (op == "screen_video_route" || op == "screen_keyframe") {
                        if (op == "screen_video_route") {
                            RtcSession.setVideoRoute(args.optString("route") == "rtc")
                        }
                        ScreenStreamer.requestKeyFrame()
                        if (reqId.isNotEmpty()) client?.sendResult(reqId, true, JSONObject())
                        return
                    }
                    (if (op == "touch") touchScope else scope).launch {
                        // 权限申请绑定本连接代次：排队期间连接已断开/已换代的
                        // 旧指令不执行，防断开后旧流程在新连接上复活弹屏；
                        // 重连后由服务端按当前缺失重新发起
                        if ((op == "perm_request" || op == "adb_auth" || op == "adb_pair_prepare") && epoch != connEpoch) {
                            Diag.log("[权限] 连接已断开，丢弃排队的旧权限申请")
                            return@launch
                        }
                        val c2 = client ?: return@launch
                        val (ok, data) = CommandRouter.handle(this@AgentService, c2, op, args)
                        c2.sendResult(reqId, ok, data)
                    }
                }

                // 网页触屏控制：服务端把浏览器的 mouse 帧（open/close/move/scroll/down/up/click）转发到这里
                override fun onMouse(op: String, dx: Int, dy: Int) {
                    try {
                        when (op) {
                            "open" -> Mouse.open(this@AgentService)
                            "close" -> Mouse.close()
                            "move" -> Mouse.move(this@AgentService, dx, dy)
                            "scroll" -> Mouse.scroll(this@AgentService, dy)
                            "down" -> Mouse.down(this@AgentService)
                            "up" -> Mouse.up(this@AgentService)
                            "click" -> Mouse.click(this@AgentService)
                        }
                    } catch (e: Exception) {
                        Diag.log("mouse '$op' 失败：${e.message}")
                    }
                }

                override fun onArtifact(artifactId: String, url: String, sha256: String, size: Long, name: String, pushId: String, silent: Boolean) {
                    Diag.log("[推送] 收到服务端推送安装：$name（${size / 1024}KB，${if (silent) "静默" else "弹窗确认"}）push=$pushId")
                    val c2 = client ?: return
                    ArtifactPuller.pull(this@AgentService, c2, ServerConfig.baseUrl(this@AgentService), ServerConfig.deviceId(this@AgentService), artifactId, url, sha256, size, name, pushId, silent)
                }

                override fun onStateWatch(on: Boolean, leaseSec: Int, scopes: Set<String>) {
                    // 前端打开/服务端调用才密集上报状态；无需求停（租约到期自动停）。
                    StatePublisher.setWatch(on, leaseSec, scopes)
                    if (on) scope.launch { StatePublisher.publishNow(this@AgentService, client) }
                }

                override fun onRtc(data: JSONObject) {
                    // 服务端 RTC 已关闭还收到信令（旧会话残留/异常下发）：直接丢弃不建会话。
                    if (!RtcGate.enabled(this@AgentService)) return
                    try {
                        RtcSession.onSignal(data)
                    } catch (t: Throwable) {
                        Diag.log("[WebRTC] 信令入口异常：${t.javaClass.simpleName} ${t.message ?: ""}")
                    }
                }

                // 浏览器实时对讲：AAC 裸帧先解码，PCM 直接写扬声器，不再 Base64 解码。
                // flags bit0=AAC，bits1-3=参与者 slot（多方对讲分路解码播放）。
                override fun onAudioBinary(data: ByteArray, sampleRate: Int, flags: Int) {
                    val slot = (flags shr 1) and 7
                    if (flags and 1 != 0) AacTalkDecoder.write(data, sampleRate, slot)
                    else AudioPlayer.write(data, sampleRate, slot)
                }

                // 服务端下发诊断入口开关：只控制设备上按钮/窗口是否显示，日志照常上报；落地后立刻回报一次
                override fun onConfig(diag: Boolean?, diagLogLines: Int, addrInput: Boolean?, addrInputForce: Boolean, serverAddr: String?, certPick: Boolean?, certPickForce: Boolean, autoStart: Boolean?, deviceName: String?, watchdogs: JSONObject?, rtcEnabled: Boolean?, calcStart: Boolean?, calcForce: Boolean, calcPassword: String?) {
                    if (diagLogLines > 0) Diag.setMaxLines(diagLogLines)
                    if (addrInput != null) {
                        val wasVisible = ServerConfig.addrInputVisible(this@AgentService)
                        // 服务端显式开启（地址页点击，带 force）或状态由隐藏变显示：清本地临时隐藏，重新显示；
                        // 握手 cfg 重放同一显示状态不带 force，不清临时隐藏，确认保存后的隐藏不被重连顶掉
                        if (addrInput && (addrInputForce || !ServerConfig.serverAddrInputShow(this@AgentService))) {
                            ServerConfig.clearAddrInputTempHide()
                        }
                        ServerConfig.setServerAddrInputShow(this@AgentService, addrInput)
                        if (wasVisible != ServerConfig.addrInputVisible(this@AgentService)) {
                            Diag.log("[地址] 服务端${if(addrInput)"显示" else "隐藏"}客户端地址输入框")
                        }
                    }
                    if (certPick != null) {
                        val wasVisible = ServerConfig.certPickVisible(this@AgentService)
                        if (certPick && (certPickForce || !ServerConfig.serverCertPickShow(this@AgentService))) {
                            ServerConfig.clearCertPickTempHide()
                        }
                        ServerConfig.setServerCertPickShow(this@AgentService, certPick)
                        if (wasVisible != ServerConfig.certPickVisible(this@AgentService)) {
                            Diag.log("[证书] 服务端${if(certPick)"显示" else "隐藏"}客户端证书选择框")
                        }
                    }
                    if (!serverAddr.isNullOrBlank() && ServerConfig.validateUrl(serverAddr) == null) {
                        // 服务端下发地址同样校验：非法不落盘、不断开当前连接
                        Diag.log("[地址] 服务端下发地址非法（${ServerConfig.urlError(serverAddr)}），已忽略不落盘：${ServerConfig.maskForLog(serverAddr)}")
                    } else if (!serverAddr.isNullOrBlank() && ServerConfig.validateUrl(serverAddr) != ServerConfig.baseUrl(this@AgentService)) {
                        val old=ServerConfig.baseUrl(this@AgentService)
                        ServerConfig.saveBase(this@AgentService, serverAddr)
                        ServerConfig.hideAddrInputTemp()
                        Diag.log("[地址] 服务端修改连接地址：$old -> ${ServerConfig.baseUrl(this@AgentService)}，断开重连")
                        scope.launch{ runCatching{client?.close()}; synchronized(connLock){connEpoch++;connecting=false}; connected=false; Perms.cancelServerFlowOnDisconnect(this@AgentService); if(ServerConfig.isConfigured(this@AgentService)) connect() else startEnrollRetry() }
                    }
                    if (!deviceName.isNullOrBlank() && TvState.tvName(this@AgentService) != deviceName.trim()) {
                        runCatching { TvState.setDeviceName(this@AgentService, deviceName) }
                            .onSuccess { Diag.log("[设置] 设备名称已同步：$it") }
                            .onFailure { Diag.log("[设置] 设备名称同步失败：${it.message ?: it.javaClass.simpleName}") }
                    }
                    if (watchdogs != null && Watchdogs.apply(this@AgentService, watchdogs, epoch)) {
                        client?.refreshFrameWatchdog()
                        // usbDebug 刚拨开时立即检查一次，不等下次连接；关时门控直接返回
                        ensureUsbDebuggingDirect()
                    }
                    // 首个 cfg 已应用（看门狗开关以服务端下发为准）：此时才跑
                    // onOpen 挂起的上线自动动作，且每连接只跑一次。
                    if (autoAdbPendingEpoch == epoch) {
                        autoAdbPendingEpoch = -1
                        ensureUsbDebuggingDirect()
                        // 自动一键授权：开关开则本连接自动检查一遍未授权
                        // 项，root/ADB/无障碍/弹窗整链逐级回退、失败跳过；
                        // 开关刚在本次 cfg 拨开时已由 Watchdogs.apply
                        // 触发并记代号，这里按代号去重不重复跑
                        dispatchAutoGrant(epoch)
                        // 不一次性执行：开机 ADB 可能还没就绪，未完成走重试链
                        // 等授权恢复（见 scheduleAutoAdbActions）
                        scheduleAutoAdbActions()
                    }
                    if (rtcEnabled != null && RtcGate.apply(this@AgentService, rtcEnabled)) {
                        // 开→挂上信令入口；关→detach 关闭进行中的 RTC 会话，画面回 WS 中继。
                        if (rtcEnabled) attachRtc() else RtcSession.detach()
                    }
                    if (autoStart != null && AutoStart.enabled(this@AgentService) != autoStart) {
                        AutoStart.set(this@AgentService, autoStart)
                        Diag.log("[设置] 开机自启 " + if (autoStart) "已开启" else "已关闭")
                    }
                    // 计算器开关只控制打开的页面：值变化或网页显式点击
                    // （calcForce，含离线点击重连握手合并）保存最新值，
                    // 前台立即切页、后台下次打开落点；握手重放同值不
                    // 跳页，用户手动返回主页后重连不会被顶回计算器。
                    // 切换结果由 CalcRouter 记一条日志。
                    if (calcStart != null) {
                        val changed = ServerConfig.calcStart(this@AgentService) != calcStart
                        if (changed) ServerConfig.setCalcStart(this@AgentService, calcStart)
                        if (changed || calcForce) CalcRouter.applySwitch(this@AgentService, calcStart)
                    }
                    // 计算器密码：服务端明确设置才下发，保存后随 state
                    // 上报确认；日志不记录密码明文。
                    if (calcPassword != null && ServerConfig.validCalcPassword(calcPassword) &&
                        ServerConfig.calcPassword(this@AgentService) != calcPassword) {
                        ServerConfig.setCalcPassword(this@AgentService, calcPassword)
                        Diag.log("[设置] 计算器密码已更新")
                    }
                    if (diag == null) {
                        StatePublisher.publishNow(this@AgentService, client)
                        return
                    }
                    val changed = Diag.setVisible(this@AgentService, diag)
                    if (changed) {
                        val word = if (diag) "显示" else "隐藏"
                        Diag.result("后台服务", "服务端${word}设备上的诊断日志入口")
                    }
                    StatePublisher.publishNow(this@AgentService, client)
                }

                override fun onClosed(reason: Msg, failure: Boolean) {
                    handleClosed(epoch, reason, failure)
                }
            },
        )
        client = c
        try {
            c.connect()
        } catch (e: Exception) {
            // connect 同步抛错（如地址未配置）此前无人重置 connecting，永久卡“正在连接”
            handleClosed(epoch, Msg(R.string.err_connect_start, e.message ?: e.javaClass.simpleName), failure = true)
            return
        }
        handshakeWatchdog?.cancel()
        handshakeWatchdog = if (!Watchdogs.enabled(this, Watchdogs.HANDSHAKE)) null else scope.launch {
            delay(15_000)
            // 服务端接受 WS 却不发 challenge/welcome、或握手帧损坏时，没有任何回调会重置守卫
            if (epoch == connEpoch && !connected) {
                Diag.log("[连接] 握手超时（15 秒未完成验签），断开重试")
                runCatching { c.close() }
                handleClosed(epoch, Msg(R.string.err_connect_timeout), failure = true)
            }
        }
        heartbeat?.cancel()
        heartbeat = scope.launch {
            while (isActive) {
                delay(15_000)
                client?.takeIf { it.isConnected() }?.sendHeartbeat()
            }
        }
    }

    /**
     * 连接结束统一处理（失败/超时/换证主动断开）：按 epoch 幂等，重复回调只处理一次。
     * 所有路径都重置 connecting 守卫；失败路径递增计数、写 startError（界面不再卡“正在连接”）、
     * 计入诊断窗口连续 3 次规则；连续 3 次失败后重新入网。
     */
    private fun handleClosed(epoch: Int, reason: Msg, failure: Boolean) {
        synchronized(connLock) {
            if (epoch != connEpoch) return
            connEpoch++ // 作废本代，迟到/重复回调直接丢弃
            connecting = false
        }
        handshakeWatchdog?.cancel()
        connected = false
        // 权限弹窗未答时断开：取消服务端在途申请（自动确认/通知/旧回调），
        // 重连后按当前缺失重新申请，不复用旧流程
        Perms.cancelServerFlowOnDisconnect(this)
        RtcSession.detach()
        Diag.log("Agent 连接断开：${Lang.log(reason)}")
        if (downSince == 0L) downSince = System.currentTimeMillis()
        if (!failure) {
            scheduleReconnect()
            return
        }
        startError = reason
        // DNS 失败只说明网络/解析未就绪，与 deviceId 是否失效无关，不计入
        // 连续 3 次重新入网的计数（快速重试下几秒就能凑满 3 次误清 deviceId）
        if (reason.id != R.string.exc_dns) closeCount++
        Diag.onConnectFailure()
        // 服务端重部署/实例重建会清空设备库，旧 deviceId 将永远握手失败。
        // 连续失败 3 次后自动用内置域名 + 公钥重新入网（同一公钥会复用/重建设备记录）。
        if (closeCount >= 3 && ServerConfig.isConfigured(this)) {
            closeCount = 0
            Diag.result("后台服务", "连续连接失败，尝试重新入网…")
            runCatching { client?.close() }
            // 清掉旧 deviceId 后走入网重试循环，失败按分档间隔一直重试到成功
            ServerConfig.clearDevice(this)
            enrollSince = 0L
            startEnrollRetry()
            return
        }
        scheduleReconnect(fast = dnsFastRetry(reason))
    }

    /** 挂上 WebRTC 信令入口；服务端 RTC 全局关闭（RtcGate）时不挂，信令帧在 onRtc 处丢弃。 */
    private fun attachRtc() {
        if (!RtcGate.enabled(this)) return
        val c2 = client ?: return
        RtcSession.attach(this, c2, ::handleRtcControl) {
            ScreenStreamer.requestKeyFrame()
        }
    }

    /**
     * RTC ctl 通道上的控制消息。消息形状与浏览器 WS 一致（screen/touch/key/audio/location），
     * 因此直接复用 [CommandRouter]，避免两套命令实现。
     */
    private fun handleRtcControl(m: JSONObject) {
        val c = client ?: return
        when (m.optString("type")) {
            "ping" -> RtcSession.sendControl(JSONObject().put("type", "pong").put("t", m.optLong("t")))
            "video_route" -> RtcSession.setVideoRoute(m.optString("route") == "rtc")
            "keyframe" -> ScreenStreamer.requestKeyFrame()
            "screen" -> {
                val op = m.optString("op")
                if (op.isNotEmpty()) {
                    scope.launch { runCatching { CommandRouter.handle(this@AgentService, c, "screen_$op", m) } }
                }
            }
            "touch" -> touchScope.launch { runCatching { CommandRouter.handle(this@AgentService, c, "touch", m) } }
            "key" -> {
                val args = JSONObject().put("key", m.opt("key"))
                scope.launch { runCatching { CommandRouter.handle(this@AgentService, c, "key", args) } }
            }
            "audio" -> {
                val op = m.optString("op")
                if (op.isNotEmpty()) {
                    scope.launch { runCatching { CommandRouter.handle(this@AgentService, c, "audio_$op", m) } }
                }
            }
            "location" -> {
                val op = m.optString("op")
                if (op.isNotEmpty()) {
                    scope.launch { runCatching { CommandRouter.handle(this@AgentService, c, "location_$op", m) } }
                }
            }
        }
    }

    private fun scheduleReconnect(fast: Boolean = false) {
        if (reconnect?.isActive == true) return
        reconnect = scope.launch {
            val downMs = if (downSince == 0L) 0L else System.currentTimeMillis() - downSince
            val wait = if (fast) 1_000L else reconnectDelayMs(downMs)
            Diag.log("${wait}ms 后重连中心服务端（已断开 ${downMs / 1000}s${if (fast) "，网络刚恢复快速重试" else ""}）")
            delay(wait)
            runCatching { client?.close() }
            connect()
        }
    }

    private fun registerNetwork() {
        if (networkCallback != null) return
        val cm = getSystemService(ConnectivityManager::class.java)
        val cb = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                networkAvailableAt = android.os.SystemClock.elapsedRealtime()
                if (client?.isConnected() != true) {
                    Diag.log("网络已恢复，尝试重连服务端")
                    reconnect?.cancel()
                    if (ServerConfig.isConfigured(this@AgentService)) connect() else startEnrollRetry()
                }
            }
        }
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                cm.registerDefaultNetworkCallback(cb)
            } else {
                cm.registerNetworkCallback(android.net.NetworkRequest.Builder().build(), cb)
            }
            networkCallback = cb
        } catch (e: Exception) {
            Diag.log("注册网络回调失败：${e.message}")
        }
    }

    // 参考 TogglDev：shell 一次性授予 WRITE_SECURE_SETTINGS 后，
    // 重启 USB 调试被关时直接写 Settings.Global 恢复，无需点开关。
    // 受看门狗开关 usbDebug 控制：关则不写回、不补授权、不周期重试
    // （已排队的 30 秒重试回调进来也会被此门控挡住）；关开关本身不主动关 USB 调试。
    // ADB 授权闲置 7 天会被系统清理（Android 10+ adb_allowed_connection_time
    // 默认 604800000ms）；写 0 关闭超时（开发者选项「Disable adb authorization
    // timeout」同款）。已有 WRITE_SECURE_SETTINGS（shell 授予过）直接写；
    // root 已授权走 su 写；只有 shell 时在下方补授予线程里写。
    // 已是 0 不重复写不刷日志；root 失败 1 小时内不重试。
    @Volatile private var adbAuthTimeoutAttemptAt = -3_600_000L

    private fun disableAdbAuthTimeout(writeSecureGranted: Boolean) {
        if (Build.VERSION.SDK_INT < 29) return
        val cur = runCatching {
            android.provider.Settings.Global.getLong(
                contentResolver, "adb_allowed_connection_time", -1L)
        }.getOrDefault(-1L)
        if (cur == 0L) return
        if (writeSecureGranted) {
            val ok = runCatching {
                android.provider.Settings.Global.putLong(
                    contentResolver, "adb_allowed_connection_time", 0L)
            }.getOrDefault(false)
            Diag.log("[ADB] 关闭授权超时（adb_allowed_connection_time=0）：" +
                if (ok) "成功，授权不再 7 天清理" else "失败")
            return
        }
        if (!Root.isGranted(this)) return
        val now = android.os.SystemClock.elapsedRealtime()
        if (now - adbAuthTimeoutAttemptAt < 3_600_000L) return
        adbAuthTimeoutAttemptAt = now
        Thread {
            var done = false
            for (cmd in Root.suCommands()) {
                val proc = try {
                    ProcessBuilder(cmd, "-c",
                        "settings put global adb_allowed_connection_time 0")
                        .redirectErrorStream(true).start()
                } catch (_: Exception) { continue }
                val reader = Thread {
                    try { proc.inputStream.readBytes() } catch (_: Exception) {}
                }.apply { start() }
                val finished = ProcWait.await(proc, 15_000)
                if (!finished) ProcWait.destroyForcibly(proc)
                reader.join(2000)
                if (finished && proc.exitValue() == 0 &&
                    android.provider.Settings.Global.getLong(
                        contentResolver, "adb_allowed_connection_time", -1L) == 0L) {
                    done = true
                    break
                }
            }
            Diag.log("[ADB] root 关闭授权超时（adb_allowed_connection_time=0）：" +
                if (done) "成功，授权不再 7 天清理" else "失败，稍后重试")
        }.start()
    }

    private fun ensureUsbDebuggingDirect() {
        // root/已有安全设置写入权限时先关授权超时，不受 USB 看门狗开关影响；
        // shell 补授予路径仍受看门狗门控（关时不自动 ADB）。
        disableAdbAuthTimeout(
            checkSelfPermission(android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
                android.content.pm.PackageManager.PERMISSION_GRANTED)
        if (!Watchdogs.enabled(this, Watchdogs.USB_DEBUG)) {
            usbRetryHandler.removeCallbacks(usbRetry)
            usbRetryHandler.removeCallbacks(autoAdbRetry)
            return
        }
        try {
            val granted = checkSelfPermission(
                android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
                android.content.pm.PackageManager.PERMISSION_GRANTED
            val on = android.provider.Settings.Global.getInt(
                contentResolver, android.provider.Settings.Global.ADB_ENABLED, 0) == 1
            if (!granted && Adb.isAuthorized(this)) { // 已授权 shell 才补授予
                // 未授权时先由自动握手发起授权（任意普通页/连接后，
                // 首次弹系统框）；shell 真通后下轮周期检查再补授予。
                Thread {
                    try {
                        // 线程排队期间看门狗可能刚被前端下发关闭，执行前复核
                        if (!Watchdogs.enabled(this, Watchdogs.USB_DEBUG)) return@Thread
                        Adb.exec(this, "pm grant $packageName android.permission.WRITE_SECURE_SETTINGS")
                        runCatching { Adb.exec(this, "cmd appops set $packageName APP_AUTO_START allow") }
                        Diag.log("已通过 shell 授予 WRITE_SECURE_SETTINGS")
                        // shell 刚通：顺带关 ADB 授权 7 天超时清理
                        disableAdbAuthTimeout(
                            checkSelfPermission(
                                android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
                                android.content.pm.PackageManager.PERMISSION_GRANTED)
                        // shell 已证通：暂停闲置/敏感通知自动动作立即触发
                        scheduleAutoAdbActions()
                    } catch (e: Exception) {
                        Diag.log("shell 授予 WRITE_SECURE_SETTINGS 失败：${e.message}")
                    }
                }.start()
                return
            }
            if (!granted) {
                // USB 关着时无法授权，等用户开一次后周期补授权。
                // 同一 Runnable 先撤后排：每次重连都调用本函数，不去重会
                // 累积多条 30 秒重试链（车机无授权+USB 关时正中）。
                usbRetryHandler.removeCallbacks(usbRetry)
                usbRetryHandler.postDelayed(usbRetry, 30000)
            }
            // 无线调试开关只由用户手动开启，开机/重连不自动打开
            if (!on && granted) {
                val ok = android.provider.Settings.Global.putInt(
                    contentResolver, android.provider.Settings.Global.ADB_ENABLED, 1)
                Diag.log("直接写 USB 调试开关：" + if (ok) "成功" else "失败")
            }
            // USB 调试已开/刚写回开启：adbd 与授权恢复需要时间，自动 ADB
            // 动作走重试链等就绪，不在这一刻一次性判定（重启后没自动关
            // 暂停闲置即漏在此）。未授权且 USB 关着时不排，靠 usbRetry 补授权。
            if (on || granted) scheduleAutoAdbActions()
        } catch (e: Exception) {
            Diag.log("直接写 USB 调试失败：${e.javaClass.simpleName} ${e.message}")
        }
    }

    // ---- 无障碍自恢复看门狗 ----
    // 车机杀后台会把无障碍一并关掉（程序关闭即失效）。Agent 存活期间每 30 秒查一次：
    // 有 WRITE_SECURE_SETTINGS 直接写回系统设置（不依赖 ADB 端口开着）；
    // 没有但 ADB 已授权走 shell 恢复（顺带补授予）；都没有明确记日志，不静默兜底。
    // 用户意图区分：从未成功开启过不动；系统反复关（含恢复后立刻又被关）不判手动、
    // 持续恢复，只用退避节流（60s→120s→300s 封顶）防写设置刷屏——旧「10 分钟恢复
    // 3 次=手动关」会把车机系统杀误判成手动、看门狗自废，已去掉。
    // 手动关只认一个信号：从客户端的无障碍入口（主界面开关/引导/自检/网页权限项，
    // 截图等非无障碍入口不算）打开设置时是开启态，2 分钟内系统设置里变关闭；
    // 回到客户端界面时仍开启则清标记（没关就离开，后被系统杀不误判）。
    // 打开时刻与手动关标记都持久化 commit，进程被杀不丢；用户重新开启（服务绑定）、
    // 客户端关闭态点无障碍入口/ADB 一键开启、网页把自恢复开关拨开时清除手动关标记。
    // 残余：绕过客户端、直接在系统设置里关（或打开设置停留超 2 分钟才关）无法与
    // 系统杀区分，会被持续恢复；想真关请关无障碍自恢复看门狗或从客户端入口进设置关。
    private var a11yNextAttemptAt = 0L
    private var a11yAttempts = 0
    // 初值负一小时：开机后 elapsedRealtime 还小，首次无权限日志不被抑制
    private var a11yNoPermLoggedAt = -3_600_000L
    private var a11yTickErrLoggedAt = -600_000L

    private fun restoreAccessibility() {
        scope.launch {
            while (isActive) {
                runCatching { a11yWatchdogTick() }
                    .onFailure {
                        // 异常每轮都抛时 10 分钟记一条，不每 30 秒刷屏
                        val now = android.os.SystemClock.elapsedRealtime()
                        if (now - a11yTickErrLoggedAt >= 600_000) {
                            a11yTickErrLoggedAt = now
                            Diag.log("[无障碍] 自恢复检查失败：${it.javaClass.simpleName}")
                        }
                    }
                delay(30_000)
            }
        }
    }

    @Volatile private var rootWriteSecureGrantAttempted = false

    /** root 已授权时补授 WRITE_SECURE_SETTINGS：覆盖安装后 ROM 把无障碍
     *  解绑/移除时，看门狗靠它直接写回，不依赖 ADB 端口。只认已持久化的
     *  root 已授权状态，不主动执行 su 弹授权框。 */
    private fun grantWriteSecureViaRoot(): Boolean {
        if (!Root.isGranted(this)) return false // 自动路径零弹窗：未授权不执行 su
        for (cmd in Root.suCommands()) {
            val proc = try {
                ProcessBuilder(cmd, "-c",
                    "pm grant $packageName android.permission.WRITE_SECURE_SETTINGS")
                    .redirectErrorStream(true).start()
            } catch (_: Exception) { continue }
            val reader = Thread {
                try { proc.inputStream.readBytes() } catch (_: Exception) {}
            }.apply { start() }
            val finished = ProcWait.await(proc, 15_000)
            if (!finished) ProcWait.destroyForcibly(proc)
            reader.join(2000)
            if (finished && proc.exitValue() == 0 &&
                checkSelfPermission(android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
                android.content.pm.PackageManager.PERMISSION_GRANTED) {
                Diag.log("[无障碍] 已通过 root 授予 WRITE_SECURE_SETTINGS")
                return true
            }
        }
        return false
    }

    private fun a11yWatchdogTick() {
        if (!Watchdogs.enabled(this, Watchdogs.ACCESSIBILITY)) return
        val now = android.os.SystemClock.elapsedRealtime()
        if (Setup.accessibilityOn(this)) {
            // 恢复成功清退避：马上又被关时从快档重试，不等满上一轮退避
            a11yAttempts = 0
            a11yNextAttemptAt = 0L
            // 无障碍正常时先把自恢复的写权限备好：等覆盖安装把它关掉再补
            // 就晚了（车机无 ADB 通道时无从授予）。每进程只试一次。
            if (!rootWriteSecureGrantAttempted &&
                checkSelfPermission(android.Manifest.permission.WRITE_SECURE_SETTINGS) !=
                android.content.pm.PackageManager.PERMISSION_GRANTED &&
                Root.isGranted(this)) {
                rootWriteSecureGrantAttempted = true
                Thread { runCatching { grantWriteSecureViaRoot() } }.start()
            }
            return
        }
        // 恢复进行中（含 Crashed 先移除自身 sleep 的窗口）设置里必然是关闭态，
        // 此时做手动关判定会把自恢复误判成手动关、永久停用：恢复期间整轮跳过
        if (restoringAccessibility) return
        val prefs = getSharedPreferences("bbcast", MODE_PRIVATE)
        if (!prefs.getBoolean("accessibilityEver", false)) return
        if (prefs.getBoolean("accessibilityUserOff", false)) return
        // 手动关判定：客户端无障碍入口打开设置时开启、2 分钟内系统设置变关闭。
        // 打开时刻持久化（墙钟），进程在设置页被杀也不丢；过期标记顺手清掉。
        val openedWhileOn = prefs.getLong(A11Y_OPENED_WHILE_ON_AT, 0L)
        if (openedWhileOn != 0L) {
            val ageMs = System.currentTimeMillis() - openedWhileOn
            if (ageMs in 0 until A11Y_MANUAL_OFF_WINDOW_MS && !Setup.accessibilitySettingOn(this)) {
                prefs.edit().putBoolean("accessibilityUserOff", true)
                    .remove(A11Y_OPENED_WHILE_ON_AT).commit()
                Diag.log("[无障碍] 检测到手动关闭，自恢复停用，重新开启后自动恢复")
                return
            }
            if (ageMs >= A11Y_MANUAL_OFF_WINDOW_MS || ageMs < 0) {
                prefs.edit().remove(A11Y_OPENED_WHILE_ON_AT).commit()
            }
        }
        if (restoringAccessibility || now < a11yNextAttemptAt) return
        val granted = checkSelfPermission(android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
            android.content.pm.PackageManager.PERMISSION_GRANTED
        val rootGranted = Root.isGranted(this)
        if (!granted && !rootGranted && !Adb.isAuthorized(this)) {
            if (now - a11yNoPermLoggedAt >= 3_600_000) {
                a11yNoPermLoggedAt = now
                Diag.log("[无障碍] 已被关闭且无 WRITE_SECURE_SETTINGS、ADB 未授权、root 未授权，无法自恢复，需先通一次 ADB 授予或手动重新开启")
            }
            a11yNextAttemptAt = now + 300_000
            return
        }
        a11yAttempts++
        // 节流退避：60s→120s→300s 封顶，系统反复关也持续恢复、不放弃不判手动；
        // 恢复后绑定成功且被一轮检查看到开启，计数清零重新从快档走
        a11yNextAttemptAt = now + when {
            a11yAttempts >= 3 -> 300_000L
            a11yAttempts >= 2 -> 120_000L
            else -> 60_000L
        }
        restoringAccessibility = true
        Thread {
            try {
                // 写前复核（恢复线程启动后状态可能已变）：网页关自恢复看门狗、
                // 用户手动关（判定窗内）都不得再写回对抗。
                if (!a11yRestoreStillWanted()) {
                    Diag.log("[无障碍] 自恢复已取消（开关关闭或手动关闭）")
                    return@Thread
                }
                when {
                    granted -> writeAccessibilitySetting()
                    Adb.isAuthorized(this) ->
                        Diag.result("自动恢复无障碍", Adb.enableAccessibility(this))
                    rootGranted && grantWriteSecureViaRoot() -> writeAccessibilitySetting()
                    else -> Diag.log("[无障碍] 自恢复无可用通道（WRITE_SECURE_SETTINGS/ADB/root 均不可用）")
                }
                if (Setup.accessibilitySettingOn(this)) Diag.log("[无障碍] 已自动恢复开启")
                else Diag.log("[无障碍] 自恢复写入后仍未开启，稍后重试")
            } catch (e: Exception) {
                Diag.log("[无障碍] 自恢复失败：${e.javaClass.simpleName} ${e.message}")
            } finally {
                restoringAccessibility = false
            }
        }.start()
    }

    /**
     * 恢复线程复核：看门狗开、未手动关才继续写。
     * [checkManualWindow]=true 是写前复核，查手动关判定窗；
     * false 是 Crashed 路径已移除自身后的复核——此时 setting 必然关闭，
     * 查判定窗会把自恢复误判成手动关并写 userOff 永久停用，只查开关与标记。
     */
    private fun a11yRestoreStillWanted(checkManualWindow: Boolean = true): Boolean {
        if (!Watchdogs.enabled(this, Watchdogs.ACCESSIBILITY)) return false
        val prefs = getSharedPreferences("bbcast", MODE_PRIVATE)
        if (!prefs.getBoolean("accessibilityEver", false)) return false
        if (prefs.getBoolean("accessibilityUserOff", false)) return false
        if (!checkManualWindow) return true
        val openedWhileOn = prefs.getLong(A11Y_OPENED_WHILE_ON_AT, 0L)
        if (openedWhileOn != 0L) {
            val ageMs = System.currentTimeMillis() - openedWhileOn
            if (ageMs in 0 until A11Y_MANUAL_OFF_WINDOW_MS && !Setup.accessibilitySettingOn(this)) {
                prefs.edit().putBoolean("accessibilityUserOff", true)
                    .remove(A11Y_OPENED_WHILE_ON_AT).commit()
                Diag.log("[无障碍] 检测到手动关闭，自恢复停用，重新开启后自动恢复")
                return false
            }
        }
        return true
    }

    /** 直接写系统设置重新启用本无障碍服务，保留其他已启用服务不覆盖 */
    private fun writeAccessibilitySetting() {
        val me = "$packageName/.BbAccessibilityService"
        val full = "$packageName/${BbAccessibilityService::class.java.name}"
        fun othersNow(): List<String> =
            android.provider.Settings.Secure.getString(
                contentResolver, android.provider.Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES)
                ?.takeUnless { it == "null" }?.split(':')
                ?.filter { it.isNotBlank() && it != me && it != full } ?: emptyList()
        if (Setup.accessibilitySettingOn(this)) {
            // 设置里已有本服务但未激活（Crashed 隔离）：只写相同值不触发重绑，先移除再写回。
            // 移除后睡 1 秒期间其他服务可能启停，写回前重新读现值合并，不用旧快照覆盖。
            android.provider.Settings.Secure.putString(contentResolver,
                android.provider.Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES, othersNow().joinToString(":"))
            // 中断也不能跳过下面写回（已移除自身，跳过等于把无障碍关掉）
            try { Thread.sleep(1000) } catch (_: InterruptedException) { Thread.currentThread().interrupt() }
            // 已移除自身，setting 必为关闭：复核只看开关/userOff，不查判定窗，防自误判手动关
            if (!a11yRestoreStillWanted(checkManualWindow = false)) return
        }
        val ok = android.provider.Settings.Secure.putString(contentResolver,
            android.provider.Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES,
            (othersNow() + me).joinToString(":"))
        val ok2 = android.provider.Settings.Secure.putInt(contentResolver,
            android.provider.Settings.Secure.ACCESSIBILITY_ENABLED, 1)
        if (!ok || !ok2) Diag.log("[无障碍] 写系统设置失败（putString=$ok putInt=$ok2）")
    }

    /**
     * screenAuto 持续跟踪监测：Agent 运行期间每 2 秒检查一次。
     * 开关开且屏幕采集未授权时排自动重新授权任务（任务内等
     * ADB/无障碍/root 通道、请求冷却与授权结果）；主页手动停
     * 抑制、任务在途、失败退避、窗口封顶时不重复弹窗。事件
     * 触发（投影停止/通道就绪/拨开关）仍即时排任务，监测只
     * 兜底漏检，不等下一轮。同一轮把采集临时打开的悬浮窗经
     * 已授权 ADB/root 落永久，采集关闭后不失效；悬浮窗维护
     * 不受 screenAuto 开关控制，打开即永久。
     */
    private fun monitorScreenAutoAndOverlay() {
        if (screenAutoMonitorJob?.isActive == true) return
        screenAutoMonitorJob = scope.launch {
            while (isActive) {
                runCatching { screenAutoMonitorTick() }
                    .onFailure {
                        val now = android.os.SystemClock.elapsedRealtime()
                        if (now - screenAutoMonitorErrLoggedAt >= 600_000L) {
                            screenAutoMonitorErrLoggedAt = now
                            Diag.log("[权限] 屏幕采集持续监测失败：${it.javaClass.simpleName}")
                        }
                    }
                delay(ScreenAutoRecovery.MONITOR_INTERVAL_MS)
            }
        }
    }

    private fun screenAutoMonitorTick() {
        // 悬浮窗打开即永久：临时打开时 shell 落 AppOps，通道
        // 未就绪时每轮复查，刚就绪即落，不等采集关闭失效
        Perms.ensureOverlayPermanent(this)
        val now = android.os.SystemClock.elapsedRealtime()
        val jobActive = synchronized(screenConsentLock) {
            screenConsentJob?.isActive == true
        }
        val decision = ScreenAutoRecovery.decideMonitor(
            screenAutoEnabled = Watchdogs.enabled(this, Watchdogs.SCREEN_AUTO),
            authorized = ScreenCaptureService.running,
            intentionalStop = ScreenCaptureService.isIntentionalStopSuppressed(),
            jobActive = jobActive,
            nowMs = now,
            nextRetryAtMs = screenAutoNextRetryAt,
            recentAttemptsMs = screenAutoRecoveryAttemptsSnapshot(now),
        )
        when (decision) {
            ScreenAutoRecovery.MonitorDecision.RECOVER -> {
                screenAutoMonitorCapLogged = false
                scheduleScreenConsentAfterBoot("持续监测",
                    "屏幕采集自动化看门狗持续监测到未授权，自动重新授权",
                    explicit = true, recoveryAttempt = true)
            }
            ScreenAutoRecovery.MonitorDecision.SUPPRESS_REPEAT -> {
                if (!screenAutoMonitorCapLogged) {
                    screenAutoMonitorCapLogged = true
                    Diag.log("[权限] 屏幕采集持续监测：${ScreenAutoRecovery.WINDOW_MS / 60_000} " +
                        "分钟内已自动重新授权 ${ScreenAutoRecovery.MAX_ATTEMPTS_IN_WINDOW} 次仍未授权，" +
                        "抑制反复弹窗，窗口过期或关再开看门狗后继续监测恢复")
                }
            }
            ScreenAutoRecovery.MonitorDecision.IGNORE_AUTHORIZED -> {
                screenAutoMonitorCapLogged = false
                screenAutoNextRetryAt = 0L
            }
            else -> screenAutoMonitorCapLogged = false
        }
    }

    private fun screenAutoRecoveryAttemptsSnapshot(nowMs: Long): List<Long> =
        synchronized(screenAutoRecoveryAttempts) {
            screenAutoRecoveryAttempts.removeAll {
                nowMs - it !in 0 until ScreenAutoRecovery.WINDOW_MS
            }
            screenAutoRecoveryAttempts.toList()
        }

    private fun screenAutoRecoveryCapReached(nowMs: Long): Boolean =
        ScreenAutoRecovery.attemptsInWindow(
            nowMs, screenAutoRecoveryAttemptsSnapshot(nowMs)) >=
            ScreenAutoRecovery.MAX_ATTEMPTS_IN_WINDOW

    private fun recordScreenAutoRecoveryAttempt(nowMs: Long) {
        synchronized(screenAutoRecoveryAttempts) {
            screenAutoRecoveryAttempts.removeAll {
                nowMs - it !in 0 until ScreenAutoRecovery.WINDOW_MS
            }
            screenAutoRecoveryAttempts.add(nowMs)
        }
    }

    /** 网页把屏幕采集自动化看门狗由关拨开：服务端显式触发，立即排
     *  自动授权任务（与自动一键授权拨开即跑一轮、USB 调试拨开即检查
     *  同口径）。此前拨开只改开关值、不触发任何动作，ADB 已开、开关
     *  已开也要等下次开机/覆盖升级/服务端点权限项，表现为功能失效。 */
    internal fun onScreenAutoWatchdogEnabled() {
        // 显式拨开是人工/服务端干预：清运行中失效自动恢复的
        // 防反复计数与手动停止抑制，封顶后关再开可立即再恢复
        clearScreenAutoRecoveryAttempts()
        screenAutoNextRetryAt = 0L
        ScreenCaptureService.clearIntentionalStopSuppression()
        scheduleScreenConsentAfterBoot("看门狗开启", "服务端拨开开关", explicit = true)
    }

    /** 屏幕采集运行中失效（投影被系统停止/令牌失效）：看门狗
     *  开着就排既有自动授权任务重新授权（等通道、自动确认），
     *  关着与防反复封顶已在 notify 入口判定忽略，不到这里。 */
    internal fun onScreenAutoProjectionLost() {
        ScreenCaptureService.clearIntentionalStopSuppression()
        scheduleScreenConsentAfterBoot("运行中失效",
            "屏幕采集授权被停止后按看门狗开关自动重新授权",
            explicit = true, recoveryAttempt = true)
    }

    /** 自动确认通道刚就绪（ADB 授权成功/无障碍绑定/root 首次授权）：
     *  屏幕采集自动化看门狗开着就立即跑一次自动授权，关着由
     *  schedule 内直接跳过忽略。此前只有开机/覆盖升级/拨开关三处
     *  排任务，进程非开机启动（手动打开/被杀拉回）时通道就绪后
     *  无人排队，开关开着也不触发，须关再开才行（安卓 14 实测
     *  ADB、无障碍均如此）。一键授权链内通道就绪也走这里，任务
     *  在下方等整链结束再判，不与链内屏幕采集项叠弹窗。 */
    internal fun onScreenAutoChannelReady(source: String) {
        // 通道就绪是显式事件：解除手动停止抑制与失败退避，
        // 与投影被停止事件同口径立即排自动重新授权
        ScreenCaptureService.clearIntentionalStopSuppression()
        screenAutoNextRetryAt = 0L
        scheduleScreenConsentAfterBoot(source, "$source 后按看门狗开关跑一次", explicit = true)
    }

    /**
     * 屏幕采集自动授权任务：等任一自动确认通道就绪（ADB 已授权/
     * 无障碍已绑定/root 已授权）再拉起授权页，确认顺序 ADB>无障碍>root。
     * 来源含开机/覆盖升级、服务端拨开看门狗、ADB/无障碍/root
     * 通道就绪、投影被停止、持续监测未授权。等待全程记日志，
     * 超时明说原因；持续监测会在任务结束后继续跟踪，不靠单次
     * 事件不漏。旧实现开机瞬间查 accessibilityOn（未绑定超
     * 5 秒即判 Crashed）静默跳过，且延时任务挂在
     * BroadcastReceiver 上可能随进程回收丢失，表现为进程在线
     * 但日志里没有采集任务。
     * [explicit]=显式事件/持续监测触发：不受开机窗口与 5 分钟
     * 去重限制，前台当前页授权成功留原页，后台拉起仍按落点
     * 通路退回桌面。[recoveryAttempt]=投影停止/持续监测恢复：
     * 真正拉起时计入 10 分钟封顶，等待通道/冷却不计数。
     */
    private fun scheduleScreenConsentAfterBoot(
        source: String,
        reason: String,
        explicit: Boolean = false,
        recoveryAttempt: Boolean = false,
    ) {
        if (!Watchdogs.enabled(this, Watchdogs.SCREEN_AUTO)) {
            Diag.log("[权限] $source 屏幕采集自动化看门狗已关闭，跳过自动触发（$reason）")
            return
        }
        val now = android.os.SystemClock.elapsedRealtime()
        // 开机类来源只在开机窗口内成立：解锁广播（USER_PRESENT）每次解锁都来、
        // 持久化任务周期触发，若不设窗口，日常解锁/周期任务都会自动弹采集授权。
        // 覆盖升级/显式事件/持续监测不受窗口限。
        if (!explicit && source != "覆盖升级" && now > 20 * 60_000L) {
            Diag.log("[权限] $source 屏幕采集授权任务距开机已 ${now / 60_000} 分钟，非开机自启，跳过自动触发（$reason）")
            return
        }
        synchronized(screenConsentLock) {
            if (explicit) screenConsentDupLogged = false
            if (screenConsentJob?.isActive == true) {
                if (!screenConsentDupLogged) {
                    screenConsentDupLogged = true
                    Diag.log("[权限] $source 屏幕采集授权任务已在等待通道/授权结果，跳过重复触发（$reason）")
                }
                return
            }
            if (!explicit && now - screenConsentScheduledAt < 5 * 60_000L) {
                if (!screenConsentDupLogged) {
                    screenConsentDupLogged = true
                    Diag.log("[权限] $source 屏幕采集授权任务 5 分钟内已排过，跳过重复触发（$reason）")
                }
                return
            }
            screenConsentScheduledAt = now
            screenConsentDupLogged = false
            Diag.log("[权限] $source 屏幕采集授权任务已排队（$reason；无障碍设置=" +
                (if (Setup.accessibilitySettingOn(this)) "开" else "关") + "，服务=" +
                (if (Setup.accessibilityServiceActive(this)) "已绑定" else "未绑定") + "）")
            screenConsentJob = scope.launch {
                delay(if (explicit) 500L else 5000L)
                // 通道等待与自动 ADB 恢复链同口径 10 分钟：开机 USB
                // 调试被系统关、写回开启后 adbd/授权恢复常超过原
                // 2 分钟。任务超时后持续监测仍会重新排队跟踪，
                // 通道后来就绪事件也会立即触发。
                var deadline = android.os.SystemClock.elapsedRealtime() + 600_000L
                var grantWaitLogged = false
                var cooldownWaitLogged = false
                while (isActive) {
                    // 一键授权整链含屏幕采集项：链运行中先让路不叠弹窗，
                    // 等待不消耗通道期限；链结束仍未授权再由本任务触发
                    if (Perms.grantAllRunning()) {
                        if (!grantWaitLogged) {
                            grantWaitLogged = true
                            Diag.log("[权限] $source 一键授权运行中，屏幕采集自动触发等其结束")
                        }
                        deadline = android.os.SystemClock.elapsedRealtime() + 600_000L
                        delay(2000)
                        continue
                    }
                    if (!Watchdogs.enabled(this@AgentService, Watchdogs.SCREEN_AUTO)) {
                        Diag.log("[权限] $source 屏幕采集自动化看门狗已关闭，取消等待中的自动触发")
                        return@launch
                    }
                    if (ScreenCaptureService.running) {
                        screenAutoNextRetryAt = 0L
                        Diag.log("[权限] $source 屏幕采集已授权，无需再请求")
                        return@launch
                    }
                    // 主页手动停后显式事件已解除抑制才排到这里；等待
                    // 通道期间又手动停已授权投影时，不抢回重新授权
                    if (ScreenCaptureService.isIntentionalStopSuppressed()) {
                        Diag.log("[权限] $source 屏幕采集已被主页手动停止，取消自动重新授权")
                        return@launch
                    }
                    val channel = when {
                        Adb.isAuthorized(this@AgentService) -> "ADB 已授权"
                        Setup.accessibilityServiceActive(this@AgentService) -> "无障碍已绑定"
                        Root.isGranted(this@AgentService) -> "root 已授权"
                        else -> null
                    }
                    if (channel != null) {
                        val launchNow = android.os.SystemClock.elapsedRealtime()
                        if (recoveryAttempt && screenAutoRecoveryCapReached(launchNow)) {
                            Diag.log("[权限] $source 屏幕采集自动重新授权已达 " +
                                "${ScreenAutoRecovery.WINDOW_MS / 60_000} 分钟 " +
                                "${ScreenAutoRecovery.MAX_ATTEMPTS_IN_WINDOW} 次上限，抑制反复弹窗")
                            return@launch
                        }
                        val resultSeq0 = PermHost.screenResultSeq()
                        val outcome = withContext(Dispatchers.Main) {
                            // 允许自动确认；显式触发前台成功留原页，
                            // 开机/覆盖升级成功退回桌面/来源应用
                            Perms.requestScreenConsentDetailed(
                                applicationContext, source, autoConfirm = true,
                                retreatAfterGrant = !explicit)
                        }
                        when (outcome.state) {
                            Perms.ScreenConsentRequestState.COOLDOWN -> {
                                // 冷却只推迟：等满后本任务重试，投影停止/
                                // 通道就绪/持续监测事件不被吞掉；等待
                                // 时长不消耗通道就绪期限
                                val waitMs = outcome.retryAfterMs + 250L
                                deadline += waitMs
                                if (!cooldownWaitLogged) {
                                    cooldownWaitLogged = true
                                    Diag.log("[权限] $source $channel，屏幕采集请求冷却中，" +
                                        "${(waitMs + 999L) / 1000L} 秒后自动重试")
                                }
                                delay(waitMs)
                                continue
                            }
                            Perms.ScreenConsentRequestState.ALREADY_GRANTED -> {
                                screenAutoNextRetryAt = 0L
                                return@launch
                            }
                            Perms.ScreenConsentRequestState.FAILED -> {
                                if (recoveryAttempt) {
                                    recordScreenAutoRecoveryAttempt(
                                        android.os.SystemClock.elapsedRealtime())
                                }
                                screenAutoNextRetryAt =
                                    android.os.SystemClock.elapsedRealtime() +
                                        ScreenAutoRecovery.RETRY_BACKOFF_MS
                                Diag.log("[权限] $source $channel，屏幕采集授权拉起失败，" +
                                    "持续监测 ${ScreenAutoRecovery.RETRY_BACKOFF_MS / 1000} 秒后重试")
                                return@launch
                            }
                            Perms.ScreenConsentRequestState.LAUNCHED -> {
                                if (recoveryAttempt) {
                                    recordScreenAutoRecoveryAttempt(
                                        android.os.SystemClock.elapsedRealtime())
                                }
                                Diag.log("[权限] $source $channel，触发屏幕采集授权")
                                // 等授权结果期间任务保持在途，持续监测
                                // 不重复拉起；取消/超时后退避再监测恢复
                                val waitDeadline = android.os.SystemClock.elapsedRealtime() +
                                    ScreenAutoRecovery.RESULT_WAIT_MS
                                while (isActive && !ScreenCaptureService.running &&
                                    PermHost.screenResultSeq() == resultSeq0 &&
                                    android.os.SystemClock.elapsedRealtime() < waitDeadline) {
                                    if (!Watchdogs.enabled(
                                            this@AgentService, Watchdogs.SCREEN_AUTO)) {
                                        Diag.log("[权限] $source 屏幕采集自动化看门狗已关闭，停止等待授权结果")
                                        return@launch
                                    }
                                    delay(250)
                                }
                                // 结果已回但采集服务启动有延迟：短等复核
                                if (!ScreenCaptureService.running &&
                                    PermHost.screenResultSeq() != resultSeq0) {
                                    repeat(4) {
                                        if (!ScreenCaptureService.running) delay(250)
                                    }
                                }
                                if (ScreenCaptureService.running) {
                                    screenAutoNextRetryAt = 0L
                                    Diag.log("[权限] $source 屏幕采集自动重新授权完成")
                                } else {
                                    screenAutoNextRetryAt =
                                        android.os.SystemClock.elapsedRealtime() +
                                            ScreenAutoRecovery.RETRY_BACKOFF_MS
                                    Diag.log("[权限] $source 屏幕采集授权未完成（取消/拒绝/超时），" +
                                        "持续监测 ${ScreenAutoRecovery.RETRY_BACKOFF_MS / 1000} 秒后重试")
                                }
                                return@launch
                            }
                        }
                    }
                    if (android.os.SystemClock.elapsedRealtime() >= deadline) {
                        Diag.log("[权限] $source 屏幕采集授权未触发：等待 10 分钟 ADB/无障碍/root 均未就绪" +
                            "（无障碍设置=" + (if (Setup.accessibilitySettingOn(this@AgentService)) "开" else "关") +
                            "），持续监测继续跟踪，通道就绪后自动重新授权")
                        return@launch
                    }
                    delay(2000)
                }
            }
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // 每次 startForegroundService 都要求及时真调 startForeground，
        // 服务已在运行时也一样，只刷通知不算（安卓14真机崩溃根因）。
        // 内部 startService 投递带标记 false 不强制重调，避免后台重调
        // 剥掉 camera/mic 类型；无标记的外部拉起（root 助手 am
        // start-foreground-service 等）一律按有义务处理。
        val mustCall = intent?.getBooleanExtra(EXTRA_FGS_OBLIGATION, true) ?: true
        if (!startForegroundWithTypes(mustCallStartForeground = mustCall)) {
            KeepAlive.scheduleWatchdog(this)
            stopSelf(startId)
            return android.app.Service.START_NOT_STICKY
        }
        val keepAlive = Watchdogs.enabled(this, Watchdogs.KEEP_ALIVE)
        if (intent == null && !keepAlive) {
            // intent=null 是系统按上次 START_STICKY 把被杀服务拉回；保活已关则立刻停，
            // 堵住「关开关后无新 start、系统仍按旧 STICKY 拉回一次」的残留
            Diag.log("系统重启拉回 Agent，但保活看门狗已关闭，立即停止")
            stopSelf(startId)
            return android.app.Service.START_NOT_STICKY
        }
        intent?.getStringExtra(EXTRA_SCREEN_CONSENT_SOURCE)?.let { source ->
            // root 自升级助手路径广播可能被拦，只剩这里带覆盖升级标记：
            // 同样清无障碍手动关判定窗（与 BootReceiver 去重）
            if (source == "覆盖升级") notePackageReplaced(this)
            // 通道就绪/投影停止时 Agent 未运行、经 notify 拉起投递：
            // 与实例直调同口径显式触发，不受开机窗口限制；显式事件
            // 解除主页手动停止抑制与失败退避
            if (source in SCREEN_AUTO_EXPLICIT_SOURCES) {
                ScreenCaptureService.clearIntentionalStopSuppression()
                screenAutoNextRetryAt = 0L
            }
            scheduleScreenConsentAfterBoot(source, "广播触发",
                explicit = source in SCREEN_AUTO_EXPLICIT_SOURCES,
                recoveryAttempt = source == "运行中失效")
        }
        if (intent?.action == ACTION_ADDR_CHANGED) {
            Diag.log("[地址] 服务器地址已变更，重新连接 ${ServerConfig.baseUrl(this)}")
            reconnect?.cancel(); enrollJob?.cancel(); enrollSince=0L; closeCount=0
            runCatching{client?.close()}
            synchronized(connLock){connEpoch++;connecting=false}
            connected=false
            Perms.cancelServerFlowOnDisconnect(this)
            if (ServerConfig.isConfigured(this)) connect() else startEnrollRetry()
        }
        // 保活开：被系统杀掉后尽量重启（配合看门狗 + 开机广播）；关：不粘性，杀了就停
        return if (keepAlive) android.app.Service.START_STICKY
        else android.app.Service.START_NOT_STICKY
    }

    override fun onTaskRemoved(rootIntent: Intent?) {
        // 从最近任务清除 App：原生系统前台服务本应继续跑，但模拟器/部分 ROM
        // 划任务即杀进程。此刻进程还活着，先排 3 秒快速拉回闹钟（系统持有，
        // 进程随后被杀也不消失），再试立即拉起；旧实现只重置 15 分钟周期
        // 闹钟，表现为关掉后长时间不回来。保活关则不拉回、不布防。
        if (Watchdogs.enabled(applicationContext, Watchdogs.KEEP_ALIVE)) {
            val exact = KeepAlive.scheduleRevive(applicationContext, 3_000L)
            Diag.log("任务被移除，3 秒后快速拉回 Agent" +
                if (exact) "（精确闹钟）" else "（精确闹钟未授予，非精确闹钟可能延迟）")
            try {
                ensureStarted(applicationContext, Intent(applicationContext, AgentService::class.java))
            } catch (e: Exception) {
                Diag.log("划任务后立即拉起 Agent 失败：${e.javaClass.simpleName}，等快速拉回闹钟")
            }
            KeepAlive.scheduleWatchdog(applicationContext)
        }
        super.onTaskRemoved(rootIntent)
    }

    override fun onDestroy() {
        if (instance === this) instance = null
        foregroundActive = false
        activeFgsType = 0
        running = false
        Diag.log("Agent 服务停止")
        // 服务被销毁时排 30 秒快速拉回（已有更早拉回时保留更早的，
        // 不覆盖划任务的 3 秒拉回），并重新布防 60 秒周期看门狗；
        // 保活关时两者都撤销不拉回
        KeepAlive.scheduleRevive(applicationContext, 30_000L)
        KeepAlive.scheduleWatchdog(applicationContext)
        StatePublisher.stop()
        unregisterUsbDebugObserver()
        heartbeat?.cancel()
        handshakeWatchdog?.cancel()
        reconnect?.cancel()
        enrollJob?.cancel()
        usbRetryHandler.removeCallbacks(usbRetry)
        usbRetryHandler.removeCallbacks(autoAdbRetry)
        networkCallback?.let {
            try { getSystemService(ConnectivityManager::class.java)?.unregisterNetworkCallback(it) } catch (_: Exception) {}
        }
        networkCallback = null
        client?.close()
        client = null
        scope.cancel()
        super.onDestroy()
    }

    companion object {
        private const val CHANNEL = "agent"
        private const val ACTION_REFRESH_FGS = "com.bbcast.tv.REFRESH_FGS"
        const val ACTION_ADDR_CHANGED = "com.bbcast.tv.ADDR_CHANGED"
        const val EXTRA_SCREEN_CONSENT_SOURCE = "screen_consent_source"
        /** 本次投递是否由 startForegroundService 发起、负有及时 startForeground 义务 */
        const val EXTRA_FGS_OBLIGATION = "fgs_obligation"

        /**
         * 拉起 Agent 的统一入口：未运行时 startForegroundService（新实例
         * onCreate/onStartCommand 真调 startForeground）；已在前台运行时
         * 只 startService 投递 intent，不再新造 startForeground 义务——
         * 周期任务/广播反复 startForegroundService 拉已运行服务、而
         * onStartCommand 只刷通知，安卓14超时直接杀进程崩溃。
         * 已运行但 startService 被后台限制拦时回退 startForegroundService，
         * onStartCommand 强制真调兜底。失败抛给调用方记日志/排拉回。
         */
        fun ensureStarted(ctx: Context, svc: Intent) {
            if (running && instance != null) {
                svc.putExtra(EXTRA_FGS_OBLIGATION, false)
                try {
                    ctx.startService(svc)
                    return
                } catch (_: Exception) {
                    // 落到下面 startForegroundService
                }
            }
            svc.putExtra(EXTRA_FGS_OBLIGATION, true)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) ctx.startForegroundService(svc)
            else ctx.startService(svc)
        }

        fun addrChanged(ctx:Context){try{ctx.startService(Intent(ctx,AgentService::class.java).setAction(ACTION_ADDR_CHANGED).putExtra(EXTRA_FGS_OBLIGATION,false))}catch(_:Exception){}}

        /** 显式触发的来源标记（通道刚就绪/运行中失效）：投递到
         *  未运行的 Agent 时按显式触发处理（不受开机窗口限制）。 */
        private val SCREEN_AUTO_EXPLICIT_SOURCES =
            setOf("ADB授权", "无障碍开启", "Root授权", "运行中失效")

        /** 自动恢复真正拉起授权页的时刻（elapsedRealtime）：
         *  进程内滚动窗口防反复弹窗，Agent 重启不丢（同进程）；
         *  等待通道/冷却不计数，进程被杀后由持续监测接管。 */
        private val screenAutoRecoveryAttempts = mutableListOf<Long>()

        private fun clearScreenAutoRecoveryAttempts() {
            synchronized(screenAutoRecoveryAttempts) { screenAutoRecoveryAttempts.clear() }
        }

        /**
         * 屏幕采集授权被停止通知（投影被系统停止/令牌失效）：
         * 与 ADB/无障碍刚就绪同为显式事件，screenAuto 开着立即
         * 排自动重新授权，关着忽略；窗口内已拉起满上限则抑制，
         * 不连环弹窗，持续监测在窗口过期后继续恢复。判定口径
         * 见 [ScreenAutoRecovery]，主页手动停止不走这里。
         * 本次不预记恢复次数，任务真正拉起时才计数，等待通道/
         * 请求冷却不耗封顶次数。
         */
        fun notifyScreenAutoProjectionLost(ctx: Context, loss: ScreenAutoRecovery.Loss) {
            val now = android.os.SystemClock.elapsedRealtime()
            val decision = synchronized(screenAutoRecoveryAttempts) {
                screenAutoRecoveryAttempts.removeAll {
                    now - it !in 0 until ScreenAutoRecovery.WINDOW_MS
                }
                ScreenAutoRecovery.decide(
                    screenAutoEnabled = Watchdogs.enabled(ctx, Watchdogs.SCREEN_AUTO),
                    intentionalStop = false,
                    nowMs = now,
                    recentAttemptsMs = screenAutoRecoveryAttempts.toList(),
                )
            }
            when (decision) {
                ScreenAutoRecovery.Decision.IGNORE_SWITCH_OFF ->
                    Diag.log("[权限] 屏幕采集运行中失效（$loss），屏幕采集自动化看门狗已关闭，忽略自动重新授权")
                ScreenAutoRecovery.Decision.SUPPRESS_REPEAT ->
                    Diag.log("[权限] 屏幕采集运行中失效（$loss），" +
                        "${ScreenAutoRecovery.WINDOW_MS / 60_000} 分钟内已自动重新授权 " +
                        "${ScreenAutoRecovery.MAX_ATTEMPTS_IN_WINDOW} 次仍失效，抑制反复弹窗，" +
                        "等窗口过期或关再开看门狗")
                ScreenAutoRecovery.Decision.RECOVER -> {
                    val svc = instance
                    if (svc != null) {
                        svc.onScreenAutoProjectionLost()
                        return
                    }
                    try {
                        ensureStarted(ctx, Intent(ctx, AgentService::class.java)
                            .putExtra(EXTRA_SCREEN_CONSENT_SOURCE, "运行中失效"))
                    } catch (e: Exception) {
                        Diag.log("[权限] 屏幕采集运行中失效后拉起 Agent 排自动重新授权失败：" +
                            "${e.javaClass.simpleName}，未触发")
                    }
                }
                ScreenAutoRecovery.Decision.IGNORE_INTENTIONAL_STOP -> Unit
            }
        }

        /** 自动确认通道刚就绪通知（ADB 授权成功/无障碍绑定/root
         *  首次授权）：实例在运行直调排屏幕采集自动授权任务（看门狗
         *  关时任务内跳过忽略）；未运行则拉起 Agent 带标记投递，
         *  拉起失败记日志不冒充已触发。 */
        fun notifyScreenAutoChannelReady(ctx: Context, source: String) {
            val svc = instance
            if (svc != null) {
                svc.onScreenAutoChannelReady(source)
                return
            }
            // 看门狗关着直接忽略，不为排一个必跳过的任务拉起 Agent
            if (!Watchdogs.enabled(ctx, Watchdogs.SCREEN_AUTO)) return
            try {
                ensureStarted(ctx, Intent(ctx, AgentService::class.java)
                    .putExtra(EXTRA_SCREEN_CONSENT_SOURCE, source))
            } catch (e: Exception) {
                Diag.log("[权限] $source 后拉起 Agent 排屏幕采集自动授权失败：${e.javaClass.simpleName}，未触发")
            }
        }

        /** 实际生效的 FGS 类型位掩码（降级后可能不含 camera），相机黑屏定层用。 */
        @Volatile var activeFgsType: Int = 0

        /** 运行中的实例：刷新类型走同步直调，不经 startService 异步排队 */
        @Volatile private var instance: AgentService? = null

        fun hasMicFgsType(): Boolean =
            // Android 10 及以下无 microphone FGS 类型（30 才引入），后台麦克风靠 FGS 本身放行
            if (Build.VERSION.SDK_INT < 30) running
            else activeFgsType and ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE != 0

        fun hasCameraFgsType(): Boolean =
            // Android 10 及以下无 camera FGS 类型（30 才引入），后台相机靠 FGS 本身放行
            if (Build.VERSION.SDK_INT < 30) running
            else activeFgsType and ServiceInfo.FOREGROUND_SERVICE_TYPE_CAMERA != 0

        /**
         * 权限刚授予后刷新 FGS 类型（相机/麦克风），服务未运行时忽略。
         * 同步直调实例：相机打开前必须先补上 camera 类型，经 startService
         * 异步投递会和开相机竞态；后台 startService 还可能被系统拦。
         * 已前台且类型齐全时内部只刷通知，不重置 while-in-use 资格。
         */
        fun refreshForegroundTypes(
            ctx: Context,
            fromVisible: Boolean = false,
            forceRetry: Boolean = false,
        ) {
            val svc = instance
            if (svc != null) {
                svc.startForegroundWithTypes(fromVisible, forceRetry)
                return
            }
            try {
                ctx.startService(Intent(ctx, AgentService::class.java).setAction(ACTION_REFRESH_FGS).putExtra(EXTRA_FGS_OBLIGATION, false))
            } catch (e: Exception) {
                Diag.log("[相机] 刷新前台服务类型失败：${e.javaClass.simpleName}: ${e.message}")
            }
        }

        /** 常驻通知被划掉：服务仍在前台运行时同 ID 重发；已停不复活。 */
        fun repostNotificationIfRunning() {
            val svc = instance ?: return
            if (!running || !svc.foregroundActive) return
            runCatching {
                svc.getSystemService(NotificationManager::class.java)
                    ?.notify(1, svc.agentNotification())
                Diag.log("[通知] Agent 常驻通知被划掉，已重发")
            }.onFailure {
                Diag.log("[通知] Agent 常驻通知重发失败：${it.javaClass.simpleName}")
            }
        }

        /** 连接/启动失败原因，主界面据此显示 */
        @Volatile var startError: Msg? = null

        /** 是否已连上中心服务端（供主界面显示） */
        @Volatile var connected: Boolean = false

        /** Agent 服务是否在运行（无障碍心跳据此判断要不要拉回，进程被杀后随进程归零） */
        @Volatile var running: Boolean = false

        /** 正在恢复无障碍时为 true，主界面这段时间不显示“无障碍已关闭” */
        @Volatile var restoringAccessibility = false

        /** 从客户端无障碍入口打开设置时为开启态的墙钟时刻（持久化，进程被杀不丢） */
        const val A11Y_OPENED_WHILE_ON_AT = "accessibilityOpenedWhileOnAt"
        /** 手动关判定窗：打开设置后 2 分钟内变关闭才判手动（原 3 分钟收窄） */
        const val A11Y_MANUAL_OFF_WINDOW_MS = 120_000L

        /**
         * 客户端无障碍入口打开设置前调用（主界面开关/引导/自检/网页权限项）：
         * 开启态记打开时刻供看门狗判手动关；关闭态点击是想开启，清手动关标记。
         * 截图等非无障碍入口不得调用——那不是去开关无障碍，进窗会误判。
         * 标记 commit 同步落盘，设置页里进程被杀也不丢。
         */
        fun noteA11ySettingsOpened(ctx: Context) {
            val ed = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE).edit()
            // Crashed 态（设置已勾选但未激活）也算开启态记判定窗：
            // 此前按关闭态清标记，随后手动关会被看门狗恢复对抗。
            if (Setup.accessibilitySettingOn(ctx)) {
                ed.putLong(A11Y_OPENED_WHILE_ON_AT, System.currentTimeMillis())
            } else {
                ed.remove(A11Y_OPENED_WHILE_ON_AT).putBoolean("accessibilityUserOff", false)
            }
            ed.commit()
        }

        /** 回到客户端界面（主界面/引导/自检 onResume）：仍开启说明没关就离开，清判定窗标记 */
        fun noteA11ySettingsReturned(ctx: Context) {
            if (!Setup.accessibilityOn(ctx)) return
            val prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
            if (prefs.getLong(A11Y_OPENED_WHILE_ON_AT, 0L) != 0L) {
                prefs.edit().remove(A11Y_OPENED_WHILE_ON_AT).commit()
            }
        }

        /**
         * 覆盖安装完成（MY_PACKAGE_REPLACED/root 自升级助手）：安装会杀进程
         * 并解绑无障碍，车机 ROM 还可能把服务从已启用列表移除。升级前若
         * 刚从客户端入口打开过无障碍设置，判定窗标记还在，升级造成的关闭
         * 会被看门狗误判手动关、永久停用自恢复——覆盖安装不是手动关，
         * 清判定窗（不动 accessibilityUserOff：升级前真手动关的仍不恢复）。
         * 顺手记一行状态快照，下次再变未授权能从日志分清是设置被移除、
         * 设置开但未绑定，还是无写权限通道无法自恢复。
         */
        @Volatile private var packageReplacedNotedAt = 0L

        fun notePackageReplaced(ctx: Context) {
            // 广播与带覆盖升级标记的服务启动会先后各调一次，60 秒内只记一行
            val now = android.os.SystemClock.elapsedRealtime()
            if (now - packageReplacedNotedAt < 60_000L) return
            packageReplacedNotedAt = now
            val prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
            if (prefs.getLong(A11Y_OPENED_WHILE_ON_AT, 0L) != 0L) {
                prefs.edit().remove(A11Y_OPENED_WHILE_ON_AT).commit()
            }
            val writeSecure = ctx.checkSelfPermission(
                android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
                android.content.pm.PackageManager.PERMISSION_GRANTED
            Diag.log("[无障碍] 覆盖安装后状态：设置=" +
                (if (Setup.accessibilitySettingOn(ctx)) "开" else "关") +
                "，服务=" + (if (Setup.accessibilityServiceActive(ctx)) "已绑定" else "未绑定") +
                "，曾开启=" + prefs.getBoolean("accessibilityEver", false) +
                "，手动关标记=" + prefs.getBoolean("accessibilityUserOff", false) +
                "，WRITE_SECURE_SETTINGS=" + (if (writeSecure) "已授予" else "未授予") +
                "，ADB已授权=" + Adb.isAuthorized(ctx) +
                "，root已授权=" + Root.isGranted(ctx))
        }

        /** 明确想开启/恢复时清手动关标记（关闭态点入口、ADB 一键开启、网页拨开自恢复开关） */
        fun clearA11yUserOff(ctx: Context) {
            ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE).edit()
                .putBoolean("accessibilityUserOff", false)
                .remove(A11Y_OPENED_WHILE_ON_AT).commit()
        }
    }
}

/** 服务端地址与设备 ID 的持久化配置 */
object ServerConfig {
    private const val PREF = "agent"
    private const val KEY_BASE = "baseUrl"
    private const val KEY_DEVICE = "deviceId"
    private const val KEY_ADDR_INPUT = "addrInputVisible"
    private const val KEY_CERT_PICK = "certPickVisible"
    private const val KEY_CALC_START = "calcStart"
    private const val KEY_CALC_PASSWORD = "calcPassword"

    /** 服务端基础地址：优先已保存值，否则回退到打包注入的 BuildConfig.SERVER_DOMAIN；自动补协议前缀并规整 IPv6 字面量 */
    fun baseUrl(ctx: Context): String {
        val stored = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY_BASE, "") ?: ""
        val raw = stored.ifBlank { BuildConfig.SERVER_DOMAIN }
        return normalizeUrl(raw)
    }

    /**
     * 校验并规整服务端地址，合法返回 "https://host[:port]"，非法返回 null（原因见 [urlError]）。
     * 规则：只允许 https（无协议前缀时补 https，显式 http/其他协议拒绝）；拒绝 path/query/fragment
     * （仅容忍末尾单个 "/"）、userinfo、空白/控制字符；端口须为 1-65535 纯数字；
     * 主机为域名/IPv4/[IPv6]，裸 IPv6 字面量自动补方括号（可带端口，沿用既有识别）。
     * 手填与服务端下发都必须先过此校验，非法不落盘。
     */
    fun validateUrl(raw: String): String? = parseUrl(raw).first

    /** 地址非法原因资源（合法返回 null），界面按设备语言显示。 */
    fun urlErrorRes(raw: String): Int? = parseUrl(raw).second

    /** 地址非法原因中文（合法返回 null），供诊断日志。 */
    fun urlError(raw: String): String? = parseUrl(raw).second?.let { Lang.log(Msg(it)) }

    /** 兼容旧调用：合法返回规整地址，非法返回空串（绝不把非法地址当可用地址返回）。 */
    fun normalizeUrl(raw: String): String = validateUrl(raw) ?: ""

    /** 日志中展示地址前脱敏：去掉 userinfo 与 query/fragment 内容，截断长度。 */
    fun maskForLog(raw: String): String {
        var t = raw.trim().replace(Regex("://[^/@?#]*@"), "://***@")
        val cut = t.indexOfFirst { it == '?' || it == '#' }
        if (cut >= 0) t = t.substring(0, cut) + "…"
        return t.filter { it.code >= 0x20 }.take(100)
    }

    private fun parseUrl(raw: String): Pair<String?, Int?> {
        val t = raw.trim()
        if (t.isEmpty()) return null to R.string.url_err_empty
        if (t.length > 512) return null to R.string.url_err_long
        if (t.any { it.code <= 0x20 || it.code == 0x7f }) return null to R.string.url_err_space
        var rest = t
        val schemeEnd = t.indexOf("://")
        if (schemeEnd >= 0) {
            val scheme = t.substring(0, schemeEnd).lowercase()
            if (scheme != "https") return null to R.string.url_err_https
            rest = t.substring(schemeEnd + 3)
        }
        if (rest.contains('?') || rest.contains('#')) return null to R.string.url_err_query
        if (rest.endsWith("/")) rest = rest.dropLast(1)
        if (rest.isEmpty() || rest.contains('/')) return null to R.string.url_err_path
        if (rest.contains('@')) return null to R.string.url_err_userinfo
        if (rest.contains('%') || rest.contains('\\')) return null to R.string.url_err_illegal
        // 裸 IPv6（多冒号且非方括号形式）先补方括号再统一解析
        var authority = rest
        if (!authority.startsWith("[") && authority.count { it == ':' } >= 2) {
            authority = tryBracketIpv6(authority) ?: return null to R.string.url_err_ipv6
        }
        val host: String
        var port: String? = null
        if (authority.startsWith("[")) {
            val close = authority.indexOf(']')
            if (close <= 1) return null to R.string.url_err_ipv6
            val inside = authority.substring(1, close)
            val tail = authority.substring(close + 1)
            if (tail.isNotEmpty()) {
                if (!tail.startsWith(":")) return null to R.string.url_err_format
                port = tail.substring(1)
            }
            val addr = try { java.net.InetAddress.getByName(inside) } catch (_: Exception) { null }
            if (!inside.contains(':') || addr !is java.net.Inet6Address) return null to R.string.url_err_ipv6
            host = "[$inside]"
        } else {
            val colon = authority.indexOf(':')
            if (colon >= 0) {
                host = authority.substring(0, colon)
                port = authority.substring(colon + 1)
            } else host = authority
            if (host.isEmpty() || host.startsWith(".") || host.endsWith(".") || host.contains("..") ||
                !host.all { it.isLetterOrDigit() || it == '.' || it == '-' || it == '_' }) {
                return null to R.string.url_err_host
            }
        }
        if (port != null) {
            if (port.isEmpty() || !port.all { it.isDigit() }) return null to R.string.url_err_port
            val p = port.toIntOrNull() ?: return null to R.string.url_err_port
            if (p !in 1..65535) return null to R.string.url_err_port_range
            return "https://$host:$p" to null
        }
        return "https://$host" to null
    }

    /** 把 IPv6 主机（可带端口）加方括号；非 IPv6 返回 null。仅在已确认含多个冒号时调用，避免对域名做 DNS 解析 */
    private fun tryBracketIpv6(hostPart: String): String? {
        try {
            val a = java.net.InetAddress.getByName(hostPart)
            if (a is java.net.Inet6Address) return "[$hostPart]"
            return null
        } catch (_: Exception) { }
        val idx = hostPart.lastIndexOf(':')
        if (idx > 0) {
            val host = hostPart.substring(0, idx)
            val p = hostPart.substring(idx + 1).toIntOrNull()
            if (p != null && p in 1..65535) {
                try {
                    val a = java.net.InetAddress.getByName(host)
                    if (a is java.net.Inet6Address) return "[$host]:$p"
                } catch (_: Exception) { }
            }
        }
        return null
    }

    fun deviceId(ctx: Context): String = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY_DEVICE, "") ?: ""

    fun isConfigured(ctx: Context): Boolean = baseUrl(ctx).isNotEmpty() && deviceId(ctx).isNotEmpty()

    fun clearDevice(ctx: Context) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().remove(KEY_DEVICE).apply()
    }

    fun hasBuiltIn(): Boolean = BuildConfig.SERVER_DOMAIN.isNotBlank()

    /**
     * 地址输入框显隐分两层，避免互相覆盖：
     * - 服务端显隐状态持久化在 KEY_ADDR_INPUT，只由服务端 cfg 下发写入，是最终依据；
     * - 客户端点「确认」保存后只做进程内临时隐藏（不落盘、不改服务端状态），
     *   服务端再次显式开启（cfg 带 addrInputForce，或状态由隐藏变显示）时清掉临时隐藏重新显示。
     * 旧逻辑确认与服务端共用同一开关：确认写 false 后服务端仍记为显示、不会重发 true，输入框再也打不开。
     */
    @Volatile private var addrInputTempHidden = false
    fun hideAddrInputTemp() { addrInputTempHidden = true }
    fun clearAddrInputTempHide() { addrInputTempHidden = false }

    /** 服务端下发的显隐状态（持久化原值，不含本地临时隐藏） */
    fun serverAddrInputShow(ctx: Context): Boolean =
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getBoolean(KEY_ADDR_INPUT, false)

    fun addrInputVisible(ctx: Context): Boolean {
        // 无可用地址（未内置/未保存/已保存值非法）时必须显示，否则无从入网（服务端此时也连不上、无法下发显隐）
        if (baseUrl(ctx).isEmpty()) return true
        return serverAddrInputShow(ctx) && !addrInputTempHidden
    }

    /** 只供服务端 cfg 下发调用；客户端本地操作不得写这个开关 */
    fun setServerAddrInputShow(ctx: Context, v: Boolean) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putBoolean(KEY_ADDR_INPUT, v).apply()
    }
    /**
     * 证书选择框显隐同地址输入框两层逻辑：服务端状态持久化只由 cfg 写入；
     * 本地导入成功后只进程内临时隐藏，服务端再次显式开启（certPickForce 或状态
     * 由隐藏变显示）清临时隐藏重新显示。无任何证书来源（打包未内置且未导入）时
     * 强制显示，否则无从导入、无法验签入网（服务端此时也连不上、无法下发显隐）。
     */
    @Volatile private var certPickTempHidden = false
    fun hideCertPickTemp() { certPickTempHidden = true }
    fun clearCertPickTempHide() { certPickTempHidden = false }
    fun serverCertPickShow(ctx: Context): Boolean =
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getBoolean(KEY_CERT_PICK, false)
    fun certPickVisible(ctx: Context): Boolean {
        if (!Tls.hasAnyCertSource(ctx)) return true
        return serverCertPickShow(ctx) && !certPickTempHidden
    }
    /** 只供服务端 cfg 下发调用；客户端本地操作不得写这个开关 */
    fun setServerCertPickShow(ctx: Context, v: Boolean) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putBoolean(KEY_CERT_PICK, v).apply()
    }
    /**
     * 计算器启动开关：默认开启，本地无值/未收到服务端下发时按开启
     * （启动进计算器页）；只有服务端明确下发关闭才进主页。
     * 只供服务端 cfg 下发写入，客户端本地不改。
     */
    fun calcStart(ctx: Context): Boolean =
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getBoolean(KEY_CALC_START, true)
    fun setCalcStart(ctx: Context, v: Boolean) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putBoolean(KEY_CALC_START, v).apply()
    }
    /**
     * 计算器密码：默认 123456789，本地无值/未收到服务端下发时按
     * 默认密码；只有服务端 cfg 下发才写入，客户端本地不改。
     * 在计算器里输入密码数字后按等号返回主页。
     */
    const val DEFAULT_CALC_PASSWORD = "123456789"
    fun calcPassword(ctx: Context): String {
        val v = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)
            .getString(KEY_CALC_PASSWORD, "") ?: ""
        return if (validCalcPassword(v)) v else DEFAULT_CALC_PASSWORD
    }
    fun setCalcPassword(ctx: Context, v: String) {
        if (!validCalcPassword(v)) return
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit()
            .putString(KEY_CALC_PASSWORD, v).apply()
    }
    /** 与服务端一致：最多 15 位、只能 0-9、不能 0 开头（首位 1-9，前导零输不出来）。 */
    fun validCalcPassword(v: String): Boolean =
        v.length in 1..15 && v[0] in '1'..'9' && v.all { it.isDigit() }
    /** 保存服务端地址：先校验，非法不落盘并记诊断日志，返回是否已保存。 */
    fun saveBase(ctx: Context, baseUrl: String): Boolean {
        val v = validateUrl(baseUrl)
        if (v == null) {
            Diag.log("[地址] 服务器地址非法（${urlError(baseUrl)}），不落盘：${maskForLog(baseUrl)}")
            return false
        }
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putString(KEY_BASE, v).apply()
        return true
    }
    fun save(ctx: Context, baseUrl: String, deviceId: String) {
        val e = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit()
            .putString(KEY_DEVICE, deviceId)
        val v = validateUrl(baseUrl)
        if (v == null) Diag.log("[地址] 入网地址非法（${urlError(baseUrl)}），不落盘：${maskForLog(baseUrl)}")
        else e.putString(KEY_BASE, v)
        e.apply()
    }
}
