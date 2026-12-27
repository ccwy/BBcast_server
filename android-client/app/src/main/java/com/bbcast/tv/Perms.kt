package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.app.AppOpsManager
import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Process
import android.provider.Settings
import android.os.Handler
import android.os.Looper
import com.bbcast.tv.calculator.CalcRouter
import com.bbcast.tv.calculator.CalculatorActivity
import org.json.JSONArray
import org.json.JSONObject

/**
 * 客户端权限状态与运行时申请。
 * 网页右侧「客户端权限」面板只做【状态展示】，覆盖客户端请求/持有的各项常规权限：
 *   相机 / 麦克风 / 短信读取 / 短信发送 / 通话记录 / 拨打电话 / 通讯录 / 定位 /
 *   相册 / 文件存储 / 安装应用 / 应用列表 / 屏幕录制 / 截图 / 无障碍 / 开机自启 /
 *   后台定位 / 通知读取 / 修改系统设置。
 * 状态随 state 帧上报（见 StatePublisher），网页按「名称：已授权/未授权」+颜色显示。
 */
object Perms {
    // name/detail 是设备语言文案（本机用）；nameCode/detailCode 是给网页的稳定代码，
    // 网页按 id/code 用自己的语言包显示，英文界面不再混入设备上报的中文。
    data class Item(
        val id: String, val name: String, val granted: Boolean, val detail: String? = null,
        val nameCode: String = id, val detailCode: String? = null, val nameRes: Int = 0,
    )

    private fun granted(ctx: Context, perm: String): Boolean =
        ctx.checkSelfPermission(perm) == PackageManager.PERMISSION_GRANTED

    /** 文件存储（文件管理门槛）：Android 11+ 只看「所有文件访问权」（媒体/读权限不算，
     *  否则前端误判已授权、上传裸写共享目录 Permission denied）；9 及以下读写都要；10 看读。 */
    fun storageGranted(ctx: Context): Boolean = when {
        Build.VERSION.SDK_INT >= 30 -> android.os.Environment.isExternalStorageManager()
        Build.VERSION.SDK_INT <= 28 -> granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE) &&
            granted(ctx, Manifest.permission.WRITE_EXTERNAL_STORAGE)
        else -> granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE)
    }

    /** 定位：精确或大致任一已授权即算已授权 */
    fun locationGranted(ctx: Context): Boolean =
        granted(ctx, Manifest.permission.ACCESS_FINE_LOCATION) || granted(ctx, Manifest.permission.ACCESS_COARSE_LOCATION)

    /** 相册（图片）：Android 13+ 用 READ_MEDIA_IMAGES，低版本用读外部存储 */
    fun photoGranted(ctx: Context): Boolean =
        if (Build.VERSION.SDK_INT >= 33) granted(ctx, Manifest.permission.READ_MEDIA_IMAGES)
        else granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE)

    /** 安装应用（未知来源）：API26+ 用 canRequestPackageInstalls；更早恒为 true */
    fun installGranted(ctx: Context): Boolean =
        if (Build.VERSION.SDK_INT >= 26) ctx.packageManager.canRequestPackageInstalls() else true

    /**
     * 全屏通知（后台弹出安装确认）：Android 14+ 是特殊访问权限，
     * 侧载默认可能已授予，被系统/用户关闭时只能到设置页打开；
     * 更低版本声明 USE_FULL_SCREEN_INTENT 后即为普通授予。
     */
    fun fullScreenIntentGranted(ctx: Context): Boolean = when {
        Build.VERSION.SDK_INT >= 34 ->
            ctx.getSystemService(NotificationManager::class.java)?.canUseFullScreenIntent() == true
        Build.VERSION.SDK_INT >= 29 ->
            granted(ctx, "android.permission.USE_FULL_SCREEN_INTENT")
        else -> true
    }

    /**
     * 已确认的悬浮窗永久授权状态：采集开始前记录或 shell 落
     * 永久成功后置 true；null=本进程尚未确认。Android 11+
     * 采集期间 canDrawOverlays 为真可能只是系统临时打开，
     * 不能据此报永久授权（判定口径见 [OverlayPermanentGrant]）。
     */
    @Volatile private var overlayKnownPermanent: Boolean? = null
    private val overlayPermanentRunning = java.util.concurrent.atomic.AtomicBoolean(false)
    @Volatile private var overlayPermanentAttemptAt =
        -OverlayPermanentGrant.RETRY_INTERVAL_MS
    @Volatile private var overlayTemporaryNoChannelLogged = false

    /** 当前悬浮窗状态：永久 / 采集临时打开 / 未打开。 */
    fun overlayState(ctx: Context): OverlayPermanentGrant.State {
        val canDraw = Build.VERSION.SDK_INT < 23 || Settings.canDrawOverlays(ctx)
        val state = OverlayPermanentGrant.state(
            Build.VERSION.SDK_INT, canDraw, ScreenCaptureService.running,
            overlayKnownPermanent)
        // 采集外打开或明确关闭都是确定状态，顺手更新已知永久状态；
        // 采集期间临时打开不更新，等 shell 落永久或采集关闭后复核
        when (state) {
            OverlayPermanentGrant.State.PERMANENT -> overlayKnownPermanent = true
            OverlayPermanentGrant.State.OFF -> overlayKnownPermanent = false
            OverlayPermanentGrant.State.TEMPORARY -> Unit
        }
        if (state != OverlayPermanentGrant.State.TEMPORARY) {
            overlayTemporaryNoChannelLogged = false
        }
        return state
    }

    /**
     * 显示在其他应用上层（悬浮窗）：只认永久授权，授予后后台
     * startActivity 获 BAL 豁免，推送安装确认可直接弹出。
     * Android 11+ 屏幕采集期间系统临时打开不算已授权，采集
     * 关闭即失效；打开即须落永久（见 [ensureOverlayPermanent]）。
     * 全屏通知在设备解锁使用中只出横幅（系统设计，Android 13+
     * 必然如此），真正弹出靠此权限；锁屏/息屏全屏通知本就能拉起。
     */
    fun overlayGranted(ctx: Context): Boolean =
        overlayState(ctx) == OverlayPermanentGrant.State.PERMANENT

    /**
     * 屏幕采集拿到投影前记录悬浮窗基线：此时 canDrawOverlays
     * 为真必然是永久授权；为假则采集期间变真只能是系统临时
     * 打开。重复启动已持有投影时调用方不走这里，不覆盖基线。
     */
    fun noteOverlayStateBeforeCapture(ctx: Context) {
        overlayKnownPermanent =
            Build.VERSION.SDK_INT < 23 || Settings.canDrawOverlays(ctx)
        overlayTemporaryNoChannelLogged = false
    }

    /**
     * 悬浮窗已打开但只是采集临时授权时，立即落永久授权：
     * 已授权 root/ADB 执行 appops allow（包级+uid 级，设置页
     * 开关认 uid 模式），成功后采集关闭不失效。未打开不自动
     * 打开（打开动作归一键授权/手动设置页）；无 shell 通道时
     * 明确记日志不冒充永久，也不靠无障碍点已打开的开关。
     * 同步执行 shell，调用方放后台线程；监测每轮可调用，
     * 真执行失败后按间隔重试，通道刚就绪不被间隔挡。
     */
    fun ensureOverlayPermanent(ctx: Context): Boolean {
        when (overlayState(ctx)) {
            OverlayPermanentGrant.State.PERMANENT -> return true
            OverlayPermanentGrant.State.OFF -> return false
            OverlayPermanentGrant.State.TEMPORARY -> Unit
        }
        if (grantAllRunning()) return false // 一键授权链内 shell 阶段同命令落永久
        val viaRoot = Root.isGranted(ctx)
        if (!viaRoot && !Adb.isAuthorized(ctx)) {
            if (!overlayTemporaryNoChannelLogged) {
                overlayTemporaryNoChannelLogged = true
                Diag.log("[权限] 悬浮窗为屏幕采集临时打开，ADB/root 未授权，" +
                    "暂不能落永久授权；采集关闭后失效，一键授权或手动设置可落永久")
            }
            return false
        }
        val now = android.os.SystemClock.elapsedRealtime()
        if (now - overlayPermanentAttemptAt < OverlayPermanentGrant.RETRY_INTERVAL_MS) {
            return false
        }
        if (!overlayPermanentRunning.compareAndSet(false, true)) return false
        overlayPermanentAttemptAt = now
        try {
            val pkg = ctx.packageName
            // SDK 26–27 无 cmd appops/--uid，旧式 appops 包级即 uid 模式
            val legacy = Build.VERSION.SDK_INT in 26..27
            val cmds = if (legacy) {
                listOf("appops set $pkg SYSTEM_ALERT_WINDOW allow")
            } else {
                listOf(
                    "cmd appops set $pkg SYSTEM_ALERT_WINDOW allow",
                    "cmd appops set --uid $pkg SYSTEM_ALERT_WINDOW allow",
                )
            }
            var uidOk = false
            var lastErr: String? = null
            cmds.forEachIndexed { index, cmd ->
                val ok = if (viaRoot) {
                    execRoot(ctx, cmd) == RootResult.OK
                } else {
                    runCatching { Adb.exec(ctx, cmd) }
                        .onFailure { lastErr = it.message ?: it.javaClass.simpleName }
                        .isSuccess
                }
                if (index == cmds.lastIndex) uidOk = ok
            }
            val done = uidOk && Settings.canDrawOverlays(ctx)
            if (done) {
                overlayKnownPermanent = true
                overlayTemporaryNoChannelLogged = false
                Diag.log("[权限] 悬浮窗已落永久授权（" +
                    (if (viaRoot) "root" else "ADB") +
                    " appops allow），屏幕采集关闭后不失效")
            } else {
                Diag.log("[权限] 悬浮窗落永久授权失败（" +
                    (if (viaRoot) "root" else "ADB") +
                    " appops allow 未复核成功${lastErr?.let { "：$it" } ?: ""}），" +
                    "${OverlayPermanentGrant.RETRY_INTERVAL_MS / 1000} 秒后监测重试")
            }
            return done
        } finally {
            overlayPermanentRunning.set(false)
        }
    }

    /**
     * 截图能力：Android 11+ 无障碍 takeScreenshot；Android 6–10 无障碍已开可自动确认
     * 屏幕共享授权后投影截帧（投影已授权亦可）；其余看 ADB 是否已授权。
     */
    fun screenshotGranted(ctx: Context): Boolean =
        (Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility) ||
            ScreenCaptureService.running || Adb.isAuthorized(ctx)

    /**
     * 暂停闲置应用活动（自动回收权限/休眠）是否已关闭：Android 11+ 系统默认开启，
     * 长期不用会回收通知/定位等权限并停后台；isAutoRevokeWhitelisted=true 表示已豁免（开关关）。
     * Android 10 及以下平台无此开关（Play 回移植无法用平台 API 检测），按不适用处理不显示该项。
     */
    fun unusedAppDisabled(ctx: Context): Boolean =
        Build.VERSION.SDK_INT < 30 || try { ctx.packageManager.isAutoRevokeWhitelisted } catch (_: Exception) { false }

    @Volatile private var unusedAutoTriedAt = 0L

    /**
     * 有 ADB 时自动 shell 关闭暂停闲置应用活动；无 ADB 不动（点击走设置页手动关）。
     * 同步执行 shell，调用方放后台线程。返回是否已关闭（不适用/已关闭也算完成），
     * 调用方据此决定要不要等 ADB 就绪后重试：开机时首个 cfg 常早于 adbd/5555
     * 就绪、或 USB 调试刚被写回开启，一次性执行撞上未授权就永久错过（重启后
     * 没自动关闭即此因），故未授权不记冷却、失败只冷却 60 秒，不锁 1 小时。
     */
    fun ensureUnusedAppDisabled(ctx: Context, force: Boolean = false): Boolean {
        if (Build.VERSION.SDK_INT < 30 || unusedAppDisabled(ctx)) return true
        // 连接建立时的自动授予受 USB 调试看门狗门控：关则不自动走 ADB；
        // 手动点击权限项传 force=true，不受影响。
        if (!force && !Watchdogs.enabled(ctx, Watchdogs.USB_DEBUG)) return false
        val now = System.currentTimeMillis()
        if (!force && now - unusedAutoTriedAt < 60_000L) return false
        if (!Adb.isAuthorized(ctx)) return false
        unusedAutoTriedAt = now
        val pkg = ctx.packageName
        // appops 两条：包级与 uid 级都设 ignore，覆盖不同 ROM 的判定口径
        // （社区通用命令，isAutoRevokeWhitelisted 以该 AppOp 非 allow 为豁免）；
        // Android 12+ 再清一次休眠状态。单条失败不中断，最后以白名单状态复核为准。
        val cmds = mutableListOf(
            "cmd appops set $pkg AUTO_REVOKE_PERMISSIONS_IF_UNUSED ignore",
            "cmd appops set --uid $pkg AUTO_REVOKE_PERMISSIONS_IF_UNUSED ignore",
        )
        if (Build.VERSION.SDK_INT >= 31) cmds += "cmd app_hibernation set-hibernating $pkg false"
        var lastErr: String? = null
        for (c in cmds) runCatching { Adb.exec(ctx, c) }
            .onFailure { lastErr = it.message ?: it.javaClass.simpleName }
        val ok = unusedAppDisabled(ctx)
        if (ok) {
            Diag.log("[权限] 暂停闲置应用活动自动关闭成功（已复核豁免）")
        } else {
            // 复核未过：读回 AppOp 实际模式进日志，区分命令没生效与判定口径差异
            val mode = runCatching {
                Adb.exec(ctx, "cmd appops get $pkg AUTO_REVOKE_PERMISSIONS_IF_UNUSED")
                    .trim().replace(Regex("\\s+"), " ").take(120)
            }.getOrDefault("读回失败")
            Diag.log("[权限] 暂停闲置应用活动自动关闭失败，稍后重试（AppOp=$mode" +
                (lastErr?.let { "，命令错误=$it" } ?: "") + "）")
        }
        return ok
    }

    /**
     * 敏感通知读取（Android 15+）：系统把含验证码等敏感内容的通知标敏感，
     * 无此权限的通知监听只拿到“内容已隐藏”。权限是 signature|role|development，
     * 无运行时弹窗/设置开关；ADB 可用 appops 授予。状态以权限或 AppOp 任一放行为准
     * （appops 授予只改 AppOp、checkSelfPermission 未必变）。
     */
    fun sensitiveNotifyGranted(ctx: Context): Boolean {
        if (Build.VERSION.SDK_INT < 35) return true
        if (granted(ctx, "android.permission.RECEIVE_SENSITIVE_NOTIFICATIONS")) return true
        return try {
            val ops = ctx.getSystemService(Context.APP_OPS_SERVICE) as AppOpsManager
            ops.unsafeCheckOpNoThrow("android:receive_sensitive_notifications", Process.myUid(), ctx.packageName) ==
                AppOpsManager.MODE_ALLOWED
        } catch (_: Exception) { false }
    }

    @Volatile private var sensitiveAutoTriedAt = 0L

    /**
     * 本进程内授予成功、但通知监听还没按新状态重新绑定确认。
     * 系统信任名单只在监听连接/启用时刷新：授予时监听已绑定、requestUnbind 又没生效
     * （无断开回调），权限显示已授予但验证码仍隐藏。此时不能直接返回了事，
     * 要在后续连接建立/点击时节流重试 unbind，直到 onListenerConnected 确认。
     * 只记进程内：进程重启后监听是授予之后的新绑定，信任名单本就按新状态判定。
     */
    @Volatile private var sensitiveRebindPendingAt = 0L
    @Volatile private var sensitiveRebindTriedAt = 0L

    fun sensitiveRebindPending(): Boolean = sensitiveRebindPendingAt != 0L

    /** 通知监听（重新）绑定完成：若正等敏感通知重绑确认，此时才记成功 */
    fun noteSensitiveListenerConnected(ctx: Context) {
        if (sensitiveRebindPendingAt == 0L) return
        sensitiveRebindPendingAt = 0L
        if (sensitiveNotifyGranted(ctx)) {
            Diag.log("[权限] 敏感通知读取已生效（通知监听已按新状态重绑）")
        }
    }

    @android.annotation.TargetApi(34)
    private fun requestSensitiveUnbind(ctx: Context) {
        sensitiveRebindTriedAt = System.currentTimeMillis()
        runCatching {
            android.service.notification.NotificationListenerService.requestUnbind(
                android.content.ComponentName(ctx, BbNotificationListener::class.java))
        }
    }

    /**
     * 有 ADB 时自动 shell 授予敏感通知读取；无 ADB 不动（点击走说明弹窗）。
     * 同步执行 shell，调用方放后台线程；失败冷却 60 秒（开机 ADB 未就绪时
     * 调用方重试链等授权恢复再试，不锁 1 小时），点击路径 force 跳过冷却。
     * 授予后以状态复核为准（部分 ROM 需关权限监控/重启才生效）。
     * 已授予但监听未按新状态重绑确认时重试 unbind（60 秒节流，点击 force 不节流），
     * 重绑完成（onListenerConnected）前不记成功。返回是否已完成。
     */
    fun ensureSensitiveNotifyGranted(ctx: Context, force: Boolean = false): Boolean {
        if (Build.VERSION.SDK_INT < 35) return true
        val now = System.currentTimeMillis()
        if (sensitiveNotifyGranted(ctx)) {
            if (!sensitiveRebindPending()) return true
            // 监听未绑定时 unbind 无意义，等它绑定时自然按新状态判定并确认
            if (!NotifyStore.listenerBound()) return false
            if (!force && now - sensitiveRebindTriedAt < 60_000L) return false
            Diag.log("[权限] 敏感通知已授予但监听未按新状态重绑，重试重绑")
            requestSensitiveUnbind(ctx)
            return false
        }
        if (!force && now - sensitiveAutoTriedAt < 60_000L) return false
        // 同上：自动授予受 USB 调试看门狗门控，手动点击 force 不受影响；
        // 上面已授予后的监听重绑不走 ADB，不在此门控。
        if (!force && !Watchdogs.enabled(ctx, Watchdogs.USB_DEBUG)) return false
        if (!Adb.isAuthorized(ctx)) return false
        sensitiveAutoTriedAt = now
        // --user 取本进程所属用户（次用户/工作资料下写死 0 会授错用户）
        val userId = Process.myUid() / 100000
        runCatching { Adb.exec(ctx, "cmd appops set --user $userId ${ctx.packageName} RECEIVE_SENSITIVE_NOTIFICATIONS allow") }
        val ok = sensitiveNotifyGranted(ctx)
        if (!ok) {
            Diag.log("[权限] 敏感通知读取自动授予失败，稍后重试")
            return false
        }
        // 系统信任名单只在监听连接/启用时刷新，授予后须真正重绑才生效；
        // 已绑定时单独 requestRebind 是空操作（官方定义为 requestUnbind 之后才用），
        // 故先 requestUnbind，BbNotificationListener.onListenerDisconnected 会自动 requestRebind。
        // 未绑定时之后系统绑定按新状态判定，onListenerConnected 确认后才记成功；
        // unbind 没生效（无断开回调）由上面的已授予分支节流重试，不再绿着假成功。
        sensitiveRebindPendingAt = now
        if (NotifyStore.listenerBound()) requestSensitiveUnbind(ctx)
        Diag.log("[权限] 敏感通知读取已授予，等待通知监听按新状态重绑后生效")
        return false
    }

    /**
     * 无线调试（Android 12+）：开关开着且已配对/正走无线通道才算当前可用。
     * 已配对记录在开关关闭后仍保留，不能据此把权限行显示成开启/已授权。
     */
    fun wirelessDebugGranted(ctx: Context): Boolean =
        WirelessAdb.supported() && WirelessAdb.isWirelessDebuggingEnabled(ctx) &&
            (WirelessAdb.isPaired(ctx) || Adb.isWireless(ctx))

    /** 通讯录：读取与写入都需要（新增/删除联系人才可用） */
    fun contactsGranted(ctx: Context): Boolean =
        granted(ctx, Manifest.permission.READ_CONTACTS) && granted(ctx, Manifest.permission.WRITE_CONTACTS)

    private fun smsItem(ctx: Context): Item {
        val read = granted(ctx, Manifest.permission.READ_SMS)
        val send = granted(ctx, Manifest.permission.SEND_SMS)
        val detail = when {
            read && send -> null
            read -> ctx.getString(R.string.perm_sms_read_only)
            send -> ctx.getString(R.string.perm_sms_send_only)
            else -> null
        }
        val code = when {
            read && send -> null
            read -> "sms_read_only"
            send -> "sms_send_only"
            else -> null
        }
        return Item("sms", ctx.getString(R.string.perm_sms), read && send, detail, detailCode = code, nameRes = R.string.perm_sms)
    }

    fun list(ctx: Context): List<Item> {
        val items = mutableListOf(
            Item("camera", ctx.getString(R.string.perm_camera), granted(ctx, Manifest.permission.CAMERA), nameRes = R.string.perm_camera),
            Item("microphone", ctx.getString(R.string.perm_mic), granted(ctx, Manifest.permission.RECORD_AUDIO), nameRes = R.string.perm_mic),
            // 读取/发送在系统里是两个运行时权限，但网页只需要一个“短信”入口：
            // 两项都授予才算已授权；只授予其中一项时用 detail 说明缺哪一项。
            smsItem(ctx),
            Item("call_log", ctx.getString(R.string.perm_call_log), granted(ctx, Manifest.permission.READ_CALL_LOG) && granted(ctx, Manifest.permission.WRITE_CALL_LOG), nameRes = R.string.perm_call_log),
            Item("call", ctx.getString(R.string.perm_call), granted(ctx, Manifest.permission.CALL_PHONE), nameRes = R.string.perm_call),
            Item("contacts", ctx.getString(R.string.perm_contacts), contactsGranted(ctx), nameRes = R.string.perm_contacts),
            // 仅大致定位时 WiFi 名称等仍读不到，detail 明示，避免网页显示已授权却拿不到名称。
            // 定位与后台定位拆分：定位弹窗申请（精确/大致任一即已授权）；
            // 后台定位（始终允许）Android 10+ 单独一项（见下），9 及以下无后台档位。
            Item("location", ctx.getString(R.string.perm_location),
                locationGranted(ctx),
                detail = if (!granted(ctx, Manifest.permission.ACCESS_FINE_LOCATION) && granted(ctx, Manifest.permission.ACCESS_COARSE_LOCATION))
                    ctx.getString(R.string.perm_location_approx) else null,
                detailCode = if (!granted(ctx, Manifest.permission.ACCESS_FINE_LOCATION) && granted(ctx, Manifest.permission.ACCESS_COARSE_LOCATION))
                    "location_approx" else null,
                nameRes = R.string.perm_location),
            // 后台定位：Android 10+ 单独上报；始终允许弹窗拿不到，点击跳权限页选，detail 明示
            *if (Build.VERSION.SDK_INT >= 29) arrayOf(
                Item("background_location", ctx.getString(R.string.perm_background_location),
                    granted(ctx, Manifest.permission.ACCESS_BACKGROUND_LOCATION),
                    detail = if (!granted(ctx, Manifest.permission.ACCESS_BACKGROUND_LOCATION))
                        ctx.getString(R.string.perm_background_location_detail) else null,
                    detailCode = if (!granted(ctx, Manifest.permission.ACCESS_BACKGROUND_LOCATION))
                        "background_always" else null,
                    nameRes = R.string.perm_background_location)
            ) else emptyArray(),
            // 发送通知：Android 13+ 运行时权限，与通知读取/全屏通知是三回事
            *if (Build.VERSION.SDK_INT >= 33) arrayOf(
                Item("post_notifications", ctx.getString(R.string.perm_post_notifications),
                    granted(ctx, Manifest.permission.POST_NOTIFICATIONS),
                    nameRes = R.string.perm_post_notifications)
            ) else emptyArray(),
            // Android 13+ 侧载应用通知使用权开关会被受限设置置灰，未授权时 detail 明示解锁路径
            Item("notify_read", ctx.getString(R.string.perm_notify_read), NotifyStore.listenerOn(ctx),
                detail = if (Build.VERSION.SDK_INT >= 33 && !NotifyStore.listenerOn(ctx))
                    ctx.getString(R.string.perm_notify_read_restricted_detail) else null,
                detailCode = if (Build.VERSION.SDK_INT >= 33 && !NotifyStore.listenerOn(ctx))
                    "notify_restricted" else null,
                nameRes = R.string.perm_notify_read),
            // 敏感通知读取：Android 15+ 才有此限制；低版本内容本就可读，不显示该项
            *if (Build.VERSION.SDK_INT >= 35) arrayOf(
                Item("sensitive_notify", ctx.getString(R.string.perm_sensitive_notify), sensitiveNotifyGranted(ctx), nameRes = R.string.perm_sensitive_notify)
            ) else emptyArray(),
            Item("write_settings", ctx.getString(R.string.perm_write_settings), Settings.System.canWrite(ctx), nameRes = R.string.perm_write_settings),
        )
        // 相册 / 文件存储：安卓9及以下(<=28)是同一个存储权限，合并为一项；安卓10+ 分开
        if (Build.VERSION.SDK_INT <= 28) {
            items.add(Item("storage", ctx.getString(R.string.perm_storage_all), storageGranted(ctx), nameCode = "storage_all", nameRes = R.string.perm_storage_all))
        } else {
            items.add(Item("photos", ctx.getString(R.string.perm_photos), photoGranted(ctx), nameRes = R.string.perm_photos))
            items.add(Item("storage", ctx.getString(R.string.perm_storage), storageGranted(ctx), nameRes = R.string.perm_storage))
        }
        // 安装应用：Android 8+ 才有按应用的未知来源开关；低版本是全局设置，无此项
        if (Build.VERSION.SDK_INT >= 26) {
            items.add(Item("install", ctx.getString(R.string.perm_install), installGranted(ctx), nameRes = R.string.perm_install))
        }
        // 全屏通知：Android 14+ 才有特殊访问开关；后台推送安装靠它弹出确认页
        if (Build.VERSION.SDK_INT >= 34) {
            items.add(Item("full_screen_intent", ctx.getString(R.string.perm_full_screen_intent),
                fullScreenIntentGranted(ctx), nameRes = R.string.perm_full_screen_intent))
        }
        // 悬浮窗：Android 10+ 后台拉起安装确认靠它豁免；低版本直拉不受限不显示
        if (Build.VERSION.SDK_INT >= 29) {
            items.add(Item("overlay", ctx.getString(R.string.perm_overlay),
                overlayGranted(ctx), nameRes = R.string.perm_overlay))
        }
        // 应用列表：Android 11+ 包可见性限制（QUERY_ALL_PACKAGES）才有此项；低版本恒可见不显示
        if (Build.VERSION.SDK_INT >= 30) {
            items.add(Item("app_list", ctx.getString(R.string.perm_app_list), true, nameRes = R.string.perm_app_list))
        }
        items.add(Item("screen", ctx.getString(R.string.perm_screen_record), ScreenCaptureService.running, nameRes = R.string.perm_screen_record))
        items.add(Item("screenshot", ctx.getString(R.string.perm_screenshot), screenshotGranted(ctx), nameRes = R.string.perm_screenshot))
        // Android 13+ 侧载应用无障碍开关会被受限设置置灰，未开启时 detail 明示解锁路径（同通知读取）
        val a11yOn = Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility
        items.add(Item("accessibility", ctx.getString(R.string.perm_accessibility), a11yOn,
            detail = if (Build.VERSION.SDK_INT >= 33 && !a11yOn)
                ctx.getString(R.string.perm_accessibility_restricted_detail) else null,
            detailCode = if (Build.VERSION.SDK_INT >= 33 && !a11yOn)
                "accessibility_restricted" else null,
            nameRes = R.string.perm_accessibility))
        val adb = Adb.status(ctx)
        items.add(Item("adb", ctx.getString(R.string.adb_perm_name), adb.auth == Adb.Auth.AUTHORIZED, ctx.getString(adb.detail), detailCode = "adb_" + adb.code, nameRes = R.string.adb_perm_name))
        // 无线调试：Android 12+ 才有配对能力；低版本不显示该项
        if (Build.VERSION.SDK_INT >= 31) {
            val granted = wirelessDebugGranted(ctx)
            val (detailRes, detailCode) = when {
                !WirelessAdb.isWirelessDebuggingEnabled(ctx) -> R.string.perm_wireless_off to "wireless_off"
                granted -> R.string.perm_wireless_paired to "wireless_paired"
                !WirelessAdb.hasWifi(ctx) -> R.string.perm_wireless_no_wifi to "wireless_no_wifi"
                else -> R.string.perm_wireless_unpaired to "wireless_unpaired"
            }
            items.add(Item("wireless_debug", ctx.getString(R.string.perm_wireless_debug), granted,
                detail = ctx.getString(detailRes), detailCode = detailCode, nameRes = R.string.perm_wireless_debug))
        }
        // Root：已授权只认 su -c id 真实成功；有 su 未验证/被拒/无 su 用 detail 区分，未授权点击请求授权
        val rootState = Root.state(ctx)
        val (rootDetail, rootCode) = when (rootState) {
            Root.State.GRANTED -> R.string.perm_root_granted to "root_granted"
            Root.State.NO_SU -> R.string.perm_root_no_su to "root_no_su"
            Root.State.DENIED -> R.string.perm_root_denied to "root_denied"
            Root.State.UNVERIFIED -> R.string.perm_root_unverified to "root_unverified"
        }
        items.add(Item("root", ctx.getString(R.string.perm_root), rootState == Root.State.GRANTED,
            detail = ctx.getString(rootDetail), detailCode = rootCode, nameRes = R.string.perm_root))
        // 虚拟屏：Android 10+ 才支持，低版本不报此项（安卓 9 显示了也用不了）；
        // 无独立系统权限，靠 ADB shell 引擎，已授权=ADB 真授权（与 VirtualScreen.supported 同口径）
        if (Build.VERSION.SDK_INT >= 29) {
            val (vsDetail, vsCode) = when {
                VirtualScreen.active -> R.string.perm_virtual_running to "virtual_running"
                !Adb.isAuthorized(ctx) -> R.string.perm_virtual_need_adb to "virtual_need_adb"
                else -> R.string.perm_virtual_available to "virtual_available"
            }
            items.add(Item("virtual_screen", ctx.getString(R.string.perm_virtual_screen), VirtualScreen.supported(ctx),
                detail = ctx.getString(vsDetail), detailCode = vsCode, nameRes = R.string.perm_virtual_screen))
        }
        items.add(Item("boot", ctx.getString(R.string.perm_boot), true, nameRes = R.string.perm_boot))
        // 电池优化白名单：Android 6+ 忽略电池优化才算已授权
        if (Build.VERSION.SDK_INT >= 23) {
            items.add(Item("battery_opt", ctx.getString(R.string.perm_battery),
                KeepAlive.isIgnoringBatteryOptimizations(ctx), nameRes = R.string.perm_battery))
        }
        // 暂停闲置应用活动：Android 11+ 才有此系统开关；granted=已关闭（不会被回收权限）
        if (Build.VERSION.SDK_INT >= 30) {
            val off = unusedAppDisabled(ctx)
            items.add(Item("unused_app", ctx.getString(R.string.perm_unused_app), off,
                detail = ctx.getString(if (off) R.string.perm_unused_off else R.string.perm_unused_on),
                detailCode = if (off) "unused_off" else "unused_on", nameRes = R.string.perm_unused_app))
        }
        return items
    }

    fun statusJson(ctx: Context): JSONArray = statusJson(list(ctx))

    /** 已查好的清单直接组装：StatePublisher 一轮只查一遍 list，日志/签名/上报共用 */
    fun statusJson(items: List<Item>): JSONArray {
        val arr = JSONArray()
        for (it in items) {
            arr.put(JSONObject().put("id", it.id).put("name", it.name).put("granted", it.granted)
                .put("detail", it.detail ?: "").put("nameCode", it.nameCode).put("detailCode", it.detailCode ?: ""))
        }
        return arr
    }

    /** 需要在设备上运行时授予的敏感权限集合 */
    fun runtimePermissions(): Array<String> {
        val perms = mutableListOf(
            Manifest.permission.CAMERA,
            Manifest.permission.READ_SMS,
            Manifest.permission.SEND_SMS,
            Manifest.permission.READ_CALL_LOG,
            Manifest.permission.WRITE_CALL_LOG,
            Manifest.permission.CALL_PHONE,
            Manifest.permission.READ_CONTACTS,
            Manifest.permission.WRITE_CONTACTS,
            Manifest.permission.READ_PHONE_STATE,
        )
        if (Build.VERSION.SDK_INT >= 33) {
            perms += Manifest.permission.READ_MEDIA_IMAGES
            perms += Manifest.permission.READ_MEDIA_VIDEO
            perms += Manifest.permission.READ_MEDIA_AUDIO
        } else {
            perms += Manifest.permission.READ_EXTERNAL_STORAGE
            if (Build.VERSION.SDK_INT <= 28) perms += Manifest.permission.WRITE_EXTERNAL_STORAGE
        }
        return perms.toTypedArray()
    }


    // 服务端触发的权限申请在途登记：弹窗未答时连接断开必须取消旧流程，
    // 不能断开后自动确认继续点、通知残留、旧回调继续生效，或重连后拿
    // 旧缺失名单/15 秒冷却挡住新申请。每次服务端请求递增代次并经
    // Intent 传给界面，回调按代次核对；断开递增代次作废旧流程。
    // 本机手动/开机/覆盖升级触发不登记，不受连接断开影响。
    @Volatile private var flowGeneration = 0
    @Volatile private var serverFlowId: String? = null
    @Volatile private var serverFlowAt = 0L

    fun flowGeneration(): Int = flowGeneration

    private fun beginServerFlow(id: String): Int {
        serverFlowId = id
        serverFlowAt = android.os.SystemClock.elapsedRealtime()
        return ++flowGeneration
    }

    /** 本轮服务端流程已出结果（运行时回调/屏幕授权结果）：清登记，之后的断开不再误取消新流程 */
    fun clearServerFlow(gen: Int) {
        if (gen == flowGeneration) serverFlowId = null
    }

    /**
     * 连接断开取消服务端在途权限流程：作废代次（旧回调丢弃）、停屏幕
     * 授权自动确认、撤全屏通知、清冷却（重连后按当前缺失重新申请不被
     * 旧请求挡）、解除悬浮窗自动进入武装。系统运行时权限弹窗本身无法
     * 程序关闭，用户答复只改变系统授权状态，不再驱动任何后续流程。
     * 登记超过 10 分钟视为早已结束，不误停后来本机触发的自动确认。
     */
    fun cancelServerFlowOnDisconnect(ctx: Context) {
        val id = serverFlowId ?: return
        serverFlowId = null
        flowGeneration++
        if (android.os.SystemClock.elapsedRealtime() - serverFlowAt > 600_000L) return
        Diag.log("[权限] 连接断开，取消未完成的服务端权限申请：$id")
        if (id == "screen") {
            clearPendingScreenLaunch(flowGen = flowGeneration)
            ScreenConsentAuto.stopIfWatchdogControlled()
            lastScreenConsentAt = -ScreenAutoRecovery.REQUEST_COOLDOWN_MS
            cancelScreenConsentNotification(ctx)
        }
        if (id == "overlay") BbAccessibilityService.disarmOverlaySettingsAutoClick()
    }

    /**
     * 当前是否已授权（与 list() 同口径的轻量版）：true=已授权无需再弹；
     * false=仍缺失；null=无明确已授权态（ADB/无线重配/root/虚拟屏/截图），
     * 请求照常发起。申请前按当前状态复查，旧请求/旧名单不直接复用。
     */
    fun isGranted(ctx: Context, id: String): Boolean? = when (id) {
        "camera" -> granted(ctx, Manifest.permission.CAMERA)
        "microphone" -> granted(ctx, Manifest.permission.RECORD_AUDIO)
        "sms" -> granted(ctx, Manifest.permission.READ_SMS) && granted(ctx, Manifest.permission.SEND_SMS)
        "sms_send" -> granted(ctx, Manifest.permission.SEND_SMS)
        "call_log" -> granted(ctx, Manifest.permission.READ_CALL_LOG) && granted(ctx, Manifest.permission.WRITE_CALL_LOG)
        "call" -> granted(ctx, Manifest.permission.CALL_PHONE)
        "contacts" -> contactsGranted(ctx)
        "location" -> locationGranted(ctx)
        "background_location" -> Build.VERSION.SDK_INT < 29 ||
            granted(ctx, Manifest.permission.ACCESS_BACKGROUND_LOCATION)
        "post_notifications" -> Build.VERSION.SDK_INT < 33 ||
            granted(ctx, Manifest.permission.POST_NOTIFICATIONS)
        "notify_read" -> NotifyStore.listenerOn(ctx)
        "sensitive_notify" -> sensitiveNotifyGranted(ctx) && !sensitiveRebindPending()
        "write_settings" -> Settings.System.canWrite(ctx)
        "photos" -> photoGranted(ctx)
        "storage" -> storageGranted(ctx)
        "install" -> installGranted(ctx)
        "full_screen_intent" -> fullScreenIntentGranted(ctx)
        "overlay" -> overlayGranted(ctx)
        "screen" -> ScreenCaptureService.running
        "screenshot" -> screenshotGranted(ctx)
        "accessibility" -> Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility
        "unused_app" -> unusedAppDisabled(ctx)
        "battery_opt" -> KeepAlive.isIgnoringBatteryOptimizations(ctx)
        "adb" -> Adb.isAuthorized(ctx)
        else -> null
    }

    private const val SCREEN_CONSENT_CHANNEL = "bbcast-screen-consent"
    private const val SCREEN_CONSENT_NOTIF_ID = 4201

    /**
     * 撤掉屏幕采集授权全屏通知/横幅：autoCancel 只在用户点按时生效，
     * 开机先发横幅、随后一键授权/服务端/手动任一通路授权成功时旧横幅
     * 还挂着误导。授权成功（采集服务拿到 projection）与已授权复查时清。
     */
    fun cancelScreenConsentNotification(ctx: Context) {
        runCatching {
            ctx.getSystemService(NotificationManager::class.java)?.cancel(SCREEN_CONSENT_NOTIF_ID)
        }
    }

    /**
     * 后台拉起落点页的复核登记：startActivity 不抛异常不等于页面
     * 真到了前台（OEM 可能静默拦截 BAL）。每次拉起带唯一令牌，
     * 落点页消费 req_perm 时回 ack；直拉超时未 ack 退全屏通知/
     * 横幅，横幅与迟到直拉共用同一令牌，只分发一次。
     */
    private data class PendingScreenLaunch(
        val token: Long, val source: String, val flowGen: Int,
        val intent: Intent, val autoConfirm: Boolean, val retreatAfterGrant: Boolean,
        val rootMode: Int, var bannerSent: Boolean = false, var adbTried: Boolean = false,
    )
    private val screenLaunchLock = Any()
    private val screenLaunchHandler = Handler(Looper.getMainLooper())
    private var pendingScreenLaunch: PendingScreenLaunch? = null
    private var latestScreenLaunchToken = 0L
    private var handledScreenLaunchToken = 0L
    private const val SCREEN_LAUNCH_RECHECK_MS = 4_000L

    private fun clearPendingScreenLaunch(flowGen: Int? = null, token: Long? = null) {
        synchronized(screenLaunchLock) {
            val pending = pendingScreenLaunch ?: return
            if ((flowGen == null || pending.flowGen == flowGen) &&
                (token == null || pending.token == token)) pendingScreenLaunch = null
        }
    }

    /** 落点页收到屏幕采集请求时复核：同一令牌只认第一次，
     *  已作废/被新请求取代的旧令牌不重复分发。无令牌为旧通路照常。 */
    fun noteScreenConsentLaunchHandled(ctx: Context, token: Long): Boolean {
        if (token == 0L) return true
        var pending: PendingScreenLaunch? = null
        synchronized(screenLaunchLock) {
            if (token == handledScreenLaunchToken) return false
            pending = pendingScreenLaunch
            if (pending?.token != token) {
                // 进程重启后登记已丢、横幅 Intent 还在：未知令牌照常认；
                // 本进程已登记过更新令牌时，旧令牌是已作废/被取代。
                if (latestScreenLaunchToken != 0L) return false
                latestScreenLaunchToken = token
            }
            handledScreenLaunchToken = token
            pendingScreenLaunch = null
        }
        runCatching {
            ctx.getSystemService(NotificationManager::class.java)?.cancel(SCREEN_CONSENT_NOTIF_ID)
        }
        pending?.let {
            Diag.log("[权限] ${it.source} 触发屏幕采集：落点页已复核收到请求" +
                if (it.bannerSent) "，撤横幅" else "")
        }
        return true
    }
    // 初值负冷却时长：开机后 elapsedRealtime 还小，首次请求不被冷却误挡
    @Volatile private var lastScreenConsentAt = -ScreenAutoRecovery.REQUEST_COOLDOWN_MS

    /** 屏幕采集授权请求结果：冷却与真正拉起必须分开，调用方
     *  若把冷却当已触发结束，授权被停止等事件会被吞掉。 */
    enum class ScreenConsentRequestState { LAUNCHED, ALREADY_GRANTED, COOLDOWN, FAILED }

    data class ScreenConsentRequestOutcome(
        val state: ScreenConsentRequestState,
        val retryAfterMs: Long = 0L,
    )

    /**
     * 屏幕采集授权成功：结束上一未授权周期并清请求冷却。
     * 冷却只防同一未授权周期重复弹窗；授权后投影再被系统停止
     * 是新的显式事件，须与 ADB/无障碍刚就绪一样立即重新拉起，
     * 不能被授权前那次请求的时间戳挡住。
     */
    fun noteScreenConsentGranted() {
        lastScreenConsentAt = -ScreenAutoRecovery.REQUEST_COOLDOWN_MS
    }

    /**
     * 无屏幕采集授权时拉起客户端页面请求授权（开机/覆盖升级/服务端触发共用）：
     * Android 9 及以下服务可直接拉起 Activity；10+ 无障碍已绑定、可见窗口
     * 或悬浮窗豁免时直拉落点页，无豁免时 ADB 已授权 shell 直拉，
     * 均未复核到页面才发全屏通知拉起
     * （锁屏/息屏直接弹，解锁使用中出横幅点按确认）。
     * 已授权直接返回；15 秒冷却防开机双广播/重复触发连环弹窗。
     * 冷却只推迟拉起：详细结果带剩余时间，看门狗任务等满重试，
     * 不把授权被停止/通道就绪事件当已触发吞掉。
     * 无障碍自动确认限开机自启、应用自身覆盖升级与服务端触发
     * （autoConfirm=true）；手动打开客户端点屏幕采集只弹框、不武装
     * 自动检测，由用户手动确认。
     * 退回规则：前台普通页当前页触发成功留原页（开机自动任务
     * retreatAfterGrant=true 除外）；后台拉起落点页（计算器/主页）
     * 授权成功整任务退回桌面/来源应用，不停留在落点页——服务端
     * 触发此前未带 retreat 标记，ADB 自动点击开始后停计算器页。
     */
    fun requestScreenConsent(ctx: Context, source: String, autoConfirm: Boolean = false, flowGen: Int = 0,
                             retreatAfterGrant: Boolean = false, force: Boolean = false,
                             rootMode: Int = ScreenConsentAuto.ROOT_DEFAULT): Boolean =
        requestScreenConsentDetailed(ctx, source, autoConfirm, flowGen,
            retreatAfterGrant, force, rootMode).state != ScreenConsentRequestState.FAILED

    /** 同 [requestScreenConsent]，但区分已拉起/已授权/冷却/失败，
     *  供看门狗任务在冷却后重试而不是误判事件已处理。 */
    fun requestScreenConsentDetailed(ctx: Context, source: String, autoConfirm: Boolean = false,
                                     flowGen: Int = 0, retreatAfterGrant: Boolean = false,
                                     force: Boolean = false,
                                     rootMode: Int = ScreenConsentAuto.ROOT_DEFAULT):
        ScreenConsentRequestOutcome {
        if (ScreenCaptureService.running) {
            // 已授权时在途直拉/横幅请求一并作废，旧横幅不再重复分发；
            // 同时清上一未授权周期冷却，授权随后被停止可立即恢复
            noteScreenConsentGranted()
            clearPendingScreenLaunch()
            cancelScreenConsentNotification(ctx)
            Diag.log("[权限] $source 触发屏幕采集：已授权，无需再请求")
            if (flowGen != 0) clearServerFlow(flowGen)
            return ScreenConsentRequestOutcome(ScreenConsentRequestState.ALREADY_GRANTED)
        }
        val now = android.os.SystemClock.elapsedRealtime()
        val retryAfterMs = if (force) 0L else
            ScreenAutoRecovery.cooldownRetryAfterMs(lastScreenConsentAt, now)
        if (retryAfterMs > 0L) {
            Diag.log("[权限] $source 触发屏幕采集：请求冷却中，" +
                "${(retryAfterMs + 999L) / 1000L} 秒后可重试")
            // 本轮没真正发起（在途的是先前流程）：清登记，断开不误停先前流程
            if (flowGen != 0) clearServerFlow(flowGen)
            return ScreenConsentRequestOutcome(
                ScreenConsentRequestState.COOLDOWN, retryAfterMs)
        }
        lastScreenConsentAt = now
        // 前台在本应用普通页（主页/计算器/诊断/设置/引导）：当前页直接
        // 弹屏幕共享授权，不拉主页不切页；执行时页已不在前台再走拉起通路
        CalcRouter.currentResumedOrdinary()?.let { act ->
            Handler(Looper.getMainLooper()).post {
                if (CalcRouter.currentResumedOrdinary() === act) {
                    Diag.log("[权限] $source 触发屏幕采集：当前页 ${act.javaClass.simpleName} 直接请求授权")
                    PermHost.dispatch(act, "screen", flowGen, autoConfirm, stayInPlace = true,
                        screenRetreat = retreatAfterGrant, screenRootMode = rootMode)
                } else {
                    // 执行时已切后台：按后台拉起处理，成功退回来源
                    requestScreenConsentLaunched(ctx, source, autoConfirm, flowGen,
                        retreatAfterGrant = true, rootMode = rootMode)
                }
            }
            return ScreenConsentRequestOutcome(ScreenConsentRequestState.LAUNCHED)
        }
        // 后台触发：拉起落点页仅承载授权弹窗，成功退回桌面/来源
        val launched = requestScreenConsentLaunched(ctx, source, autoConfirm, flowGen,
            retreatAfterGrant = true, rootMode = rootMode)
        return ScreenConsentRequestOutcome(
            if (launched) ScreenConsentRequestState.LAUNCHED
            else ScreenConsentRequestState.FAILED)
    }

    /**
     * 后台拉起权限处理页的落点 Intent：按计算器开关最新值——
     * 开且未解锁拉计算器页在计算器内弹窗，关/已解锁拉主页在
     * 主页弹窗（解锁判定与主页入口一致），不限制页面；
     * 流程结束留在落点页（处理页 stayInPlace 分发）。
     * CLEAR_TOP 复用栈上落点页并清掉其上页面，避免重复叠页。
     */
    private fun landingPermIntent(ctx: Context, id: String, gen: Int, screenAuto: Boolean = false,
                                  screenRetreat: Boolean = false, screenRootMode: Int = ScreenConsentAuto.ROOT_DEFAULT,
                                  screenLaunchToken: Long = 0L): Intent {
        val target = if (ServerConfig.calcStart(ctx) && !CalcRouter.isUnlocked())
            CalculatorActivity::class.java else MainActivity::class.java
        return Intent(ctx, target)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or
                Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            .putExtra("req_perm", id)
            .putExtra("screen_consent_auto", screenAuto)
            .putExtra("screen_consent_retreat", screenRetreat)
            .putExtra("screen_consent_root_mode", screenRootMode)
            .putExtra("screen_consent_launch_token", screenLaunchToken)
            .putExtra("perm_flow_gen", gen)
    }

    private fun landingPageName(ctx: Context): String =
        if (ServerConfig.calcStart(ctx) && !CalcRouter.isUnlocked()) "计算器" else "主页"

    /** 解锁且亮屏使用中：直拉落点页才真到前台；锁屏/息屏走全屏通知 */
    private fun interactiveUnlocked(ctx: Context): Boolean =
        ctx.getSystemService(android.os.PowerManager::class.java)?.isInteractive == true &&
            ctx.getSystemService(android.app.KeyguardManager::class.java)?.isKeyguardLocked != true

    /**
     * ADB shell `am start` 直拉落点页：shell 身份不受 BAL 限制，
     * 无悬浮窗、通知未授予、无障碍未绑定时也能拉起客户端页面。
     * 只在 ADB 真授权时尝试（开关开/已配对不算）；异步执行不堵
     * 调用线程，命令失败/输出报错走 [onFailure] 回退。am start
     * 已发出不等于页面已到，屏幕采集靠令牌 ack 复核。
     * 目标恒为已导出的 MainActivity：计算器页 exported=false，
     * shell 直拉它被系统以 SecurityException（not exported）
     * 拒绝（安卓 14 实测）；主页收到 req_perm 后按计算器开关
     * 落点内部转发计算器页（forwardPermToCalculator，extras
     * 全量转交），关/已解锁留主页弹窗，落点语义不变。
     */
    private fun adbShellStartLanding(ctx: Context, extrasCmd: String,
                                     label: String, shouldRun: () -> Boolean = { true },
                                     onFailure: () -> Unit) {
        val component = "${ctx.packageName}/.MainActivity"
            .takeIf { it.matches(Regex("[A-Za-z0-9_.$/]+")) }
        if (component == null) { onFailure(); return }
        val cmd = "am start --user 0 -n $component " +
            "--activity-clear-top --activity-single-top $extrasCmd"
        Thread({
            // 命令排队期间横幅/直拉已先到落点页：不再发 am start，
            // 免重复 Intent 把已弹出的授权框清掉/压到下面
            if (!shouldRun()) return@Thread
            try {
                val out = Adb.exec(ctx, cmd)
                if (out.contains("Error:") || out.contains("unable to resolve") ||
                    out.contains("Activity not started")) {
                    throw IllegalStateException(out.trim().replace(Regex("\\s+"), " ").take(160))
                }
                Diag.log("$label：ADB shell am start 已发出")
            } catch (e: Exception) {
                Diag.log("$label：ADB shell 直拉失败：${e.message ?: e.javaClass.simpleName}")
                onFailure()
            }
        }, "bbcast-adb-launch").start()
    }

    /** 屏幕采集 ADB shell 直拉：已尝试/已发横幅/锁屏息屏/ADB 未授权不试 */
    private fun tryAdbShellScreenLaunch(ctx: Context, pending: PendingScreenLaunch): Boolean {
        synchronized(screenLaunchLock) {
            if (pendingScreenLaunch?.token != pending.token || pending.adbTried ||
                pending.bannerSent) return false
            if (!interactiveUnlocked(ctx) || !Adb.isAuthorized(ctx)) return false
            pending.adbTried = true
        }
        Diag.log("[权限] ${pending.source} 触发屏幕采集：ADB 已授权，shell 直拉${landingPageName(ctx)}请求授权")
        adbShellStartLanding(ctx,
            "--es req_perm screen --ez screen_consent_auto ${pending.autoConfirm} " +
                "--ez screen_consent_retreat ${pending.retreatAfterGrant} " +
                "--ei screen_consent_root_mode ${pending.rootMode} " +
                "--el screen_consent_launch_token ${pending.token} " +
                "--ei perm_flow_gen ${pending.flowGen}",
            "[权限] ${pending.source} 触发屏幕采集",
            shouldRun = {
                synchronized(screenLaunchLock) { pendingScreenLaunch?.token == pending.token }
            }) {
            sendScreenConsentNotification(ctx, pending)
        }
        return true
    }

    /** 直拉/ADB shell 后复核落点页 ack：未 ack 先退 ADB shell（未试过时），
     *  再未 ack 退全屏通知/横幅；已 ack/已授权/流程作废不回退。 */
    private fun scheduleScreenLaunchRecheck(ctx: Context, pending: PendingScreenLaunch,
                                            allowAdbFallback: Boolean) {
        screenLaunchHandler.postDelayed({
            synchronized(screenLaunchLock) {
                val current = pendingScreenLaunch
                if (current?.token != pending.token || current.bannerSent) return@postDelayed
            }
            if (ScreenCaptureService.running) {
                clearPendingScreenLaunch(token = pending.token)
                cancelScreenConsentNotification(ctx)
                return@postDelayed
            }
            if (pending.flowGen != 0 && pending.flowGen != flowGeneration) {
                clearPendingScreenLaunch(token = pending.token)
                return@postDelayed
            }
            if (allowAdbFallback && tryAdbShellScreenLaunch(ctx, pending)) {
                scheduleScreenLaunchRecheck(ctx, pending, allowAdbFallback = false)
                return@postDelayed
            }
            Diag.log("[权限] ${pending.source} 触发屏幕采集：直拉未复核到落点页，退全屏通知/横幅")
            sendScreenConsentNotification(ctx, pending)
        }, SCREEN_LAUNCH_RECHECK_MS)
    }

    /** 后台无前台普通页：按开关落点直拉处理页请求屏幕采集授权，
     *  直拉未复核到落点页/拉起抛错才退全屏通知桥接。无障碍服务
     *  已由系统绑定是 BAL 豁免条件，可直接拉起客户端页面，不必
     *  先发横幅等点按；OEM 静默拦截时靠令牌复核退横幅。 */
    private fun requestScreenConsentLaunched(ctx: Context, source: String, autoConfirm: Boolean, flowGen: Int,
                                             retreatAfterGrant: Boolean = false,
                                             rootMode: Int = ScreenConsentAuto.ROOT_DEFAULT): Boolean {
        val token: Long
        val pending: PendingScreenLaunch
        synchronized(screenLaunchLock) {
            token = ++latestScreenLaunchToken
            val intent = landingPermIntent(ctx, "screen", flowGen, autoConfirm,
                retreatAfterGrant, rootMode, screenLaunchToken = token)
            pending = PendingScreenLaunch(token, source, flowGen, intent, autoConfirm, retreatAfterGrant, rootMode)
            pendingScreenLaunch = pending
        }
        // 锁屏/息屏直拉会落到锁屏后，仍走全屏通知桥接拉起；
        // 解锁使用中无障碍已绑定才直拉，不出横幅等点按。
        val accessibilityBound = interactiveUnlocked(ctx) &&
            Setup.accessibilityServiceActive(ctx)
        val directReason = when {
            accessibilityBound -> "无障碍已绑定直拉"
            Build.VERSION.SDK_INT < 29 -> "旧系统直拉"
            App.hasForegroundActivity() -> "前台直拉"
            overlayGranted(ctx) -> "悬浮窗豁免直拉"
            else -> null
        }
        if (directReason == null) {
            // 无进程内直拉豁免：ADB 已授权先 shell 直拉（无悬浮窗、
            // 通知未授予也能拉起），未复核到页面才退横幅
            if (tryAdbShellScreenLaunch(ctx, pending)) {
                scheduleScreenLaunchRecheck(ctx, pending, allowAdbFallback = false)
                return true
            }
            return sendScreenConsentNotification(ctx, pending)
        }
        return try {
            // 无障碍直拉经服务实例发起，BAL 豁免口径与绑定服务一致
            val starter: Context = if (accessibilityBound)
                BbAccessibilityService.instance ?: ctx else ctx
            starter.startActivity(pending.intent)
            Diag.log("[权限] $source 触发屏幕采集：$directReason${landingPageName(ctx)}请求授权")
            scheduleScreenLaunchRecheck(ctx, pending, allowAdbFallback = true)
            true
        } catch (e: Exception) {
            Diag.log("[权限] $source 触发屏幕采集直拉失败：${e.javaClass.simpleName}: ${e.message}")
            if (tryAdbShellScreenLaunch(ctx, pending)) {
                scheduleScreenLaunchRecheck(ctx, pending, allowAdbFallback = false)
                true
            } else {
                Diag.log("[权限] $source 触发屏幕采集：退全屏通知/横幅")
                sendScreenConsentNotification(ctx, pending)
            }
        }
    }

    /** 全屏通知桥接：锁屏/息屏直接拉起，解锁使用中出横幅点按确认。
     *  与直拉共用同一 Intent/令牌，任一先到落点页只分发一次。 */
    private fun sendScreenConsentNotification(ctx: Context, pending: PendingScreenLaunch): Boolean {
        val nm = ctx.getSystemService(NotificationManager::class.java) ?: run {
            clearPendingScreenLaunch(token = pending.token)
            if (pending.flowGen != 0) clearServerFlow(pending.flowGen)
            return false
        }
        Notify.ensureChannel(ctx, SCREEN_CONSENT_CHANNEL, ctx.getString(R.string.screen_consent_notif_title),
            NotificationManager.IMPORTANCE_HIGH)
        if (Build.VERSION.SDK_INT >= 24 && !nm.areNotificationsEnabled()) {
            Diag.log("[权限] ${pending.source} 触发屏幕采集：直拉/ADB shell 均未拉起且通知未授予，无法拉起，需手动打开客户端授权")
            clearPendingScreenLaunch(token = pending.token)
            if (pending.flowGen != 0) clearServerFlow(pending.flowGen)
            return false
        }
        val intent = PendingIntent.getActivity(ctx, SCREEN_CONSENT_NOTIF_ID, pending.intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        val n = Notify.builder(ctx, SCREEN_CONSENT_CHANNEL)
            .setContentTitle(ctx.getString(R.string.screen_consent_notif_title))
            .setContentText(ctx.getString(R.string.screen_consent_notif_body))
            .setSmallIcon(R.drawable.ic_notification)
            .setCategory(Notification.CATEGORY_CALL)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .setContentIntent(intent)
            .setFullScreenIntent(intent, true)
            .setAutoCancel(true)
            .build()
        synchronized(screenLaunchLock) {
            // 复核/作废已先发生时不再发横幅，避免授权后旧横幅残留
            if (pendingScreenLaunch?.token != pending.token || pending.bannerSent) return true
            pending.bannerSent = true
            nm.notify(SCREEN_CONSENT_NOTIF_ID, n)
        }
        Diag.log("[权限] ${pending.source} 触发屏幕采集：已发全屏通知拉起授权（全屏权限=" +
            (if (fullScreenIntentGranted(ctx)) "已授予" else "未授予，点通知确认") + "）")
        return true
    }

    /**
     * 网页「客户端权限」列表点击未授权项时调用：拉起客户端界面，由界面弹出系统授权框/打开对应设置页。
     * 这里只负责发起，实际结果通过 state 帧的 perms 回传。
     */
    fun request(ctx: Context, id: String): Boolean {
        if (id !in REQUESTABLE) {
            Diag.log("[权限] 网页请求了不支持的权限：$id")
            return false
        }
        // 与 list() 上报门槛一致：本系统版本不存在的权限项不拉起界面，日志明说
        val minSdk = MIN_SDK[id]
        if (minSdk != null && Build.VERSION.SDK_INT < minSdk) {
            Diag.log("[权限] 网页请求权限 $id 本系统（Android SDK ${Build.VERSION.SDK_INT}）不存在，需 SDK $minSdk+，跳过")
            return false
        }
        // 相册项安卓 9 及以下并入存储项，不单独请求
        if (id == "photos" && Build.VERSION.SDK_INT <= 28) {
            Diag.log("[权限] 网页请求权限 photos 本系统并入存储项，跳过")
            return false
        }
        // 按当前缺失复查：网页状态可能已过期或旧请求残留，已授权不重复弹
        if (isGranted(ctx, id) == true) {
            Diag.log("[权限] 网页请求授权 $id：当前已授权，跳过")
            return true
        }
        val gen = beginServerFlow(id)
        // 屏幕采集：后台直拉会被 BAL 静默拦截，走专用通路
        if (id == "screen") return requestScreenConsent(ctx, "服务端",
            autoConfirm = Watchdogs.enabled(ctx, Watchdogs.SCREEN_AUTO), flowGen = gen)
        // 前台在本应用普通页：当前页直接弹窗处理，不拉主页不切页；
        // 执行时页已不在前台再走按落点拉起通路
        CalcRouter.currentResumedOrdinary()?.let { act ->
            Handler(Looper.getMainLooper()).post {
                if (CalcRouter.currentResumedOrdinary() === act) {
                    Diag.log("[权限] 网页请求授权：$id（当前页 ${act.javaClass.simpleName} 直接弹窗）")
                    PermHost.dispatch(act, id, gen, screenAuto = false, stayInPlace = true)
                } else {
                    launchLandingForPerm(ctx, id, gen)
                }
            }
            return true
        }
        return launchLandingForPerm(ctx, id, gen)
    }

    /** 本机触发（相机预览缺权限等）：前台普通页当前页弹窗，后台按开关落点拉起；
     *  不登记服务端流程代次，断开不取消 */
    fun requestLocal(ctx: Context, id: String): Boolean {
        CalcRouter.currentResumedOrdinary()?.let { act ->
            Handler(Looper.getMainLooper()).post {
                if (CalcRouter.currentResumedOrdinary() === act) {
                    Diag.log("[权限] 本机请求授权：$id（当前页 ${act.javaClass.simpleName} 直接弹窗）")
                    PermHost.dispatch(act, id, gen = 0, screenAuto = false, stayInPlace = true)
                } else {
                    launchLandingForPerm(ctx, id, gen = 0)
                }
            }
            return true
        }
        return launchLandingForPerm(ctx, id, gen = 0)
    }

    /**
     * 后台无前台普通页：按计算器开关落点拉起处理页弹窗，结束留在落点页。
     * 与屏幕采集同口径扫齐：无进程内直拉豁免（旧系统/前台/悬浮窗/
     * 无障碍已绑定）时，ADB 已授权先 shell `am start` 直拉——无悬浮窗、
     * 通知未授予时进程内 startActivity 会被 BAL 静默拦截且不抛错，
     * 旧日志还报已拉起。shell 失败再退进程内拉起。
     */
    private fun launchLandingForPerm(ctx: Context, id: String, gen: Int): Boolean {
        val intent = landingPermIntent(ctx, id, gen)
        fun inProcess(): Boolean = try {
            ctx.startActivity(intent)
            Diag.log("[权限] 网页请求授权：$id（后台拉起${landingPageName(ctx)}弹窗）")
            true
        } catch (e: Exception) {
            Diag.log("[权限] 拉起授权界面失败（$id）：${e.javaClass.simpleName}: ${e.message}")
            clearServerFlow(gen)
            false
        }
        val directLikely = Build.VERSION.SDK_INT < 29 || App.hasForegroundActivity() ||
            overlayGranted(ctx) ||
            (interactiveUnlocked(ctx) && Setup.accessibilityServiceActive(ctx))
        if (!directLikely && interactiveUnlocked(ctx) && Adb.isAuthorized(ctx)) {
            Diag.log("[权限] 网页请求授权：$id（ADB 已授权，shell 直拉${landingPageName(ctx)}弹窗）")
            adbShellStartLanding(ctx,
                "--es req_perm $id --ei perm_flow_gen $gen",
                "[权限] 网页请求授权：$id") { inProcess() }
            return true
        }
        return inProcess()
    }

    /** 各权限项的最低系统版本，与 list() 上报门槛一一对应；未列出的全版本适用 */
    private val MIN_SDK = mapOf(
        "install" to 26,
        "overlay" to 29,
        "virtual_screen" to 29,
        "unused_app" to 30,
        "battery_opt" to 23,
        "background_location" to 29,
        "wireless_debug" to 31,
        "post_notifications" to 33,
        "full_screen_intent" to 34,
        "sensitive_notify" to 35,
    )

    private val REQUESTABLE = setOf(
        "camera", "microphone", "sms", "sms_send", "call_log", "call", "contacts",
        "location", "background_location", "post_notifications", "notify_read", "sensitive_notify", "write_settings", "photos", "storage", "install", "full_screen_intent", "overlay", "screen", "screenshot", "accessibility", "adb", "wireless_debug", "root", "virtual_screen", "unused_app",
    )


    // ---------- 一键授权 ----------
    // root 静默直授全部可授权限优先，之后 ADB 静默直授 -> 无障碍
    // 点击 -> 弹窗，逐级回退。看门狗 adbGrant（默认关）控制整条
    // 自动链：开启后每次重新上线入网（首个 cfg 应用完）自动检查
    // 一遍未授权项并逐项打开，每连接只跑一轮、失败项跳过不整链
    // 重试；实时画面按钮为手动触发，不受开关控制。
    // ADB 首次授权/root 本身不能自授，不在名单内。屏幕采集令牌不能
    // 预授，在 USB 调试开关打开前模拟一次采集触发：root/ADB/无障碍
    // 几何定位点「立即开始」，都无效留弹窗手动确认，授权后保留令牌
    // 不采集（见 grantScreenConsent）。
    private val GRANTABLE = setOf(
        "camera", "microphone", "sms", "call_log", "call", "contacts", "location",
        "background_location", "post_notifications", "notify_read", "sensitive_notify",
        "write_settings", "photos", "storage", "install", "full_screen_intent",
        "overlay", "accessibility", "unused_app", "battery_opt", "screen", "adb",
    )
    private val grantRunning = java.util.concurrent.atomic.AtomicBoolean(false)
    private val grantCancelRequested = java.util.concurrent.atomic.AtomicBoolean(false)
    @Volatile private var grantThread: Thread? = null
    @Volatile private var grantCurrentId = ""
    /** 当前连接代号与本连接自动一键授权已尝试代号：每次重新上线
     *  入网只自动跑一轮，连接内的重试链/重复 cfg 不重跑；断线重连
     *  代号变化才再检查一遍。手动一键也记本连接已尝试，避免手动
     *  刚跑完、首个 cfg 的自动检查紧接着重复弹一遍；看门狗拨开
     *  的 force 自动触发不受此限。 */
    @Volatile private var grantConnectionEpoch = -1
    @Volatile private var grantAutoAttemptedEpoch = -1
    private val grantStartLock = Any()

    fun noteGrantConnectionEpoch(epoch: Int) { grantConnectionEpoch = epoch }
    fun autoGrantAttempted(epoch: Int): Boolean =
        epoch >= 0 && grantAutoAttemptedEpoch == epoch
    private val grantSeq = java.util.concurrent.atomic.AtomicLong(0)
    @Volatile private var grantLastOk = true
    @Volatile private var grantLastRemaining = 0
    @Volatile private var grantLastCancelled = false

    fun grantAllRunning(): Boolean = grantRunning.get()
    fun grantAllSeq(): Long = grantSeq.get()
    fun grantAllLastOk(): Boolean = grantLastOk
    fun grantAllLastRemaining(): Int = grantLastRemaining
    fun grantAllLastCancelled(): Boolean = grantLastCancelled

    private fun checkGrantCancelled() {
        if (grantCancelRequested.get()) throw InterruptedException("一键授权已取消")
    }

    /** 网页取消一键授权：置取消标记、解除无障碍点击/USB/屏幕采集
     *  武装、结束当前权限流程并中断授权线程等待；shell 命令在当前
     *  一条返回后停。任务线程 finally 上报 running=false 解锁按钮。 */
    fun cancelGrantAll(ctx: Context): Boolean {
        if (!grantRunning.get()) return false
        if (grantCancelRequested.compareAndSet(false, true)) {
            grantLastCancelled = true
            Diag.log("[权限] 收到取消一键授权，停止授权任务")
        }
        BbAccessibilityService.disarmGrantAutoClick()
        if (grantCurrentId == "adb") BbAccessibilityService.disarmUsbDebugAutoEnable()
        if (grantCurrentId == "screen") ScreenConsentAuto.stop()
        if (grantCurrentId.isNotEmpty()) PermHost.forceEndAllFlows()
        grantThread?.interrupt()
        StatePublisher.publishGrantStateAsync(ctx.applicationContext)
        return true
    }

    fun grantableMissing(ctx: Context): List<String> =
        list(ctx).filter { !it.granted && it.id in GRANTABLE }.map { it.id }

    /** 前台逐项顺序：电池优化、屏幕录制都必须在 USB 调试之前完成。
     *  电池系统弹窗是异步新任务，若先开 USB 调试/切到后续项，无障碍
     *  目标已切换，电池「允许」无人点击会残留卡住整链（真机实测）；
     *  屏幕采集排链尾时 USB 项先等授权超时、采集弹窗又无人点
     *  「立即开始」漏授（真机实测）。电池排最前、屏幕采集在处理
     *  adb 项前单独触发、暂停闲置排 ADB 授权之后（ADB 开通后 shell
     *  直接关闭，不先去设置页点开关），USB 调试在暂停闲置之前。
     *  后台定位排 ADB 之后、暂停闲置之前：ADB 开通后 shell 直授表
     *  已含 ACCESS_BACKGROUND_LOCATION，轮到本项时复核已授权直接
     *  跳过，不进设置页点「始终允许」——部分 ROM 点该档位触发
     *  permission-change kill 杀进程（真机实测，链断在 ADB 项之前
     *  整链丢失）；ADB 失败才走无障碍点击，且已近链尾，被杀也
     *  只剩暂停闲置一项，靠跨进程续跑补完。 */
    private fun grantOrder(ids: List<String>): List<String> =
        ids.sortedBy {
            when (it) {
                "battery_opt" -> 0
                "adb" -> 2
                "background_location" -> 3
                "unused_app" -> 4
                else -> 1
            }
        }

    // ---------- 一键授权跨进程续跑 ----------
    // permission-change kill（点后台定位「始终允许」等）会杀进程，
    // 链状态全在内存则整链丢失、剩余项不续跑。任务启动时把记录
    // commit 落盘（apply 异步写盘，刚启动就被杀会丢），正常结束/
    // 取消/异常在 finally 清除；进程被杀 finally 不跑，记录留存，
    // 新进程启动/无障碍重绑时续跑一轮（已授权项靠 missing 复核
    // 天然跳过，等于从断点继续）。TTL+续跑次数封顶防僵尸任务与
    // 「某项必杀且不生效」的死循环。
    private const val GRANT_RESUME_TTL_MS = 30 * 60_000L
    private const val GRANT_RESUME_MAX = 3
    @Volatile private var grantResumeChecked = false

    private fun grantPrefs(ctx: Context) =
        ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)

    private fun persistGrantTask(ctx: Context, source: String, auto: Boolean, resumeCount: Int) {
        runCatching {
            grantPrefs(ctx).edit()
                .putString("grantTaskSource", source)
                .putBoolean("grantTaskAuto", auto)
                .putInt("grantTaskResumeCount", resumeCount)
                .putInt("grantTaskPid", Process.myPid())
                .putLong("grantTaskAt", System.currentTimeMillis())
                .putString("grantTaskCurrent", "")
                .commit()
        }
    }

    private fun persistGrantCurrent(ctx: Context, id: String) {
        runCatching {
            grantPrefs(ctx).edit().putString("grantTaskCurrent", id).commit()
        }
    }

    private fun clearGrantTask(ctx: Context) {
        runCatching {
            grantPrefs(ctx).edit()
                .remove("grantTaskSource").remove("grantTaskAuto")
                .remove("grantTaskResumeCount").remove("grantTaskPid")
                .remove("grantTaskAt").remove("grantTaskCurrent")
                .commit()
        }
    }

    /**
     * 新进程续跑被杀中断的一键授权：App 启动与无障碍重绑都调，
     * 本进程只查一次。无障碍已开启但尚未重绑时等它绑定（至多
     * 60 秒）再续跑，否则链会跳过无障碍点击阶段误走弹窗手动；
     * 无障碍未开启不空等。自动链续跑仍受看门狗开关控制（关了
     * 就清记录不续），手动链照常续。
     */
    fun maybeResumeGrantAll(ctx: Context) {
        if (grantResumeChecked || grantRunning.get()) return
        val appCtx = ctx.applicationContext
        val prefs = grantPrefs(appCtx)
        val source = prefs.getString("grantTaskSource", null) ?: return
        if (prefs.getInt("grantTaskPid", -1) == Process.myPid()) return
        grantResumeChecked = true
        val auto = prefs.getBoolean("grantTaskAuto", false)
        val resumeCount = prefs.getInt("grantTaskResumeCount", 0)
        val at = prefs.getLong("grantTaskAt", 0L)
        val current = prefs.getString("grantTaskCurrent", "") ?: ""
        if (System.currentTimeMillis() - at > GRANT_RESUME_TTL_MS ||
            resumeCount >= GRANT_RESUME_MAX) {
            Diag.log("[权限] 一键授权中断记录已过期/续跑达上限，清除不续跑" +
                "（来源=$source，中断项=$current，续跑次数=$resumeCount）")
            clearGrantTask(appCtx)
            return
        }
        if (auto && !Watchdogs.enabled(appCtx, Watchdogs.ADB_GRANT)) {
            Diag.log("[权限] 一键授权自动链中断后看门狗已关闭，清除记录不续跑（来源=$source）")
            clearGrantTask(appCtx)
            return
        }
        Thread {
            // 等无障碍重绑：已开启未绑定才等，未开启直接续跑
            val deadline = System.currentTimeMillis() + 60_000
            while (BbAccessibilityService.instance == null &&
                Setup.accessibilityOn(appCtx) &&
                System.currentTimeMillis() < deadline) {
                Thread.sleep(500)
            }
            if (grantRunning.get()) return@Thread
            Diag.log("[权限] 一键授权跨进程续跑（来源=$source，中断项=$current，" +
                "第 ${resumeCount + 1} 次续跑，无障碍已绑定=${BbAccessibilityService.instance != null}）")
            if (!grantAllAsync(appCtx, "$source·续跑", force = true, auto = auto,
                    resumeCount = resumeCount + 1)) {
                Diag.log("[权限] 一键授权续跑未启动（已有任务在跑或自动开关关闭），记录保留待下次进程")
                grantResumeChecked = false
            }
        }.apply { isDaemon = true; start() }
    }

    /** shell 直授命令表（ADB/root 共用）：运行时 pm grant、特殊 appops、
     *  通知读取、无障碍、电池白名单、暂停闲置。逐条失败不中断，复核为准。 */
    private fun grantShellCommands(ctx: Context): List<String> {
        val pkg = ctx.packageName
        val userId = Process.myUid() / 100000
        val cmds = mutableListOf<String>()
        if (Build.VERSION.SDK_INT >= 33) cmds += "cmd appops set $pkg ACCESS_RESTRICTED_SETTINGS allow"
        val runtime = mutableListOf(
            Manifest.permission.CAMERA, Manifest.permission.RECORD_AUDIO,
            Manifest.permission.READ_SMS, Manifest.permission.SEND_SMS,
            Manifest.permission.READ_CALL_LOG, Manifest.permission.WRITE_CALL_LOG,
            Manifest.permission.CALL_PHONE, Manifest.permission.READ_CONTACTS,
            Manifest.permission.WRITE_CONTACTS, Manifest.permission.READ_PHONE_STATE,
            Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION,
        )
        if (Build.VERSION.SDK_INT >= 29) runtime += Manifest.permission.ACCESS_BACKGROUND_LOCATION
        if (Build.VERSION.SDK_INT >= 33) {
            runtime += Manifest.permission.POST_NOTIFICATIONS
            runtime += Manifest.permission.READ_MEDIA_IMAGES
            runtime += Manifest.permission.READ_MEDIA_VIDEO
            runtime += Manifest.permission.READ_MEDIA_AUDIO
        } else {
            runtime += Manifest.permission.READ_EXTERNAL_STORAGE
            if (Build.VERSION.SDK_INT <= 28) runtime += Manifest.permission.WRITE_EXTERNAL_STORAGE
        }
        runtime.forEach { cmds += "pm grant --user $userId $pkg $it" }
        cmds += "pm grant $pkg android.permission.WRITE_SECURE_SETTINGS"
        // Android 8（SDK 26–27）没有 cmd appops 子命令，只有旧式
        // appops 二进制；用 cmd 形式整条失败，安装未知应用/悬浮窗/
        // 修改系统设置 ADB 直授全落空。旧式无 --uid 选项，包级
        // set 即 uid 模式。SDK 28+ 命令不变。
        val appops = if (Build.VERSION.SDK_INT in 26..27) "appops" else "cmd appops"
        if (Build.VERSION.SDK_INT >= 26) cmds += "$appops set $pkg REQUEST_INSTALL_PACKAGES allow"
        // 悬浮窗包级+uid 级都落 allow：设置页开关认 uid 模式，
        // 只设包级在部分 ROM 采集关闭后仍失效，不算永久授权
        cmds += "$appops set $pkg SYSTEM_ALERT_WINDOW allow"
        if (Build.VERSION.SDK_INT >= 28) {
            cmds += "cmd appops set --uid $pkg SYSTEM_ALERT_WINDOW allow"
        }
        cmds += "$appops set $pkg WRITE_SETTINGS allow"
        if (Build.VERSION.SDK_INT >= 30) cmds += "cmd appops set --uid $pkg MANAGE_EXTERNAL_STORAGE allow"
        if (Build.VERSION.SDK_INT >= 34) cmds += "cmd appops set $pkg USE_FULL_SCREEN_INTENT allow"
        if (Build.VERSION.SDK_INT >= 31) cmds += "cmd appops set $pkg SCHEDULE_EXACT_ALARM allow"
        if (Build.VERSION.SDK_INT >= 35) cmds += "cmd appops set --user $userId $pkg RECEIVE_SENSITIVE_NOTIFICATIONS allow"
        if (Build.VERSION.SDK_INT >= 30) {
            cmds += "cmd appops set $pkg AUTO_REVOKE_PERMISSIONS_IF_UNUSED ignore"
            cmds += "cmd appops set --uid $pkg AUTO_REVOKE_PERMISSIONS_IF_UNUSED ignore"
        }
        if (Build.VERSION.SDK_INT >= 31) cmds += "cmd app_hibernation set-hibernating $pkg false"
        cmds += "dumpsys deviceidle whitelist +$pkg"
        if (Build.VERSION.SDK_INT >= 26) cmds += "cmd notification allow_listener $pkg/.BbNotificationListener"
        return cmds
    }

    private enum class RootResult { OK, FAIL, ABORT }

    /** 已授权 su 静默执行一条命令：超时/明确被拒整段中止（ABORT），
     *  不逐条重试反复弹 root 授权框；调用方须先门控 Root.isGranted。 */
    private fun execRoot(ctx: Context, cmd: String): RootResult {
        if (!Root.isGranted(ctx)) return RootResult.ABORT // 未授权不执行 su 弹框
        for (su in Root.suCommands()) {
            val proc = try {
                ProcessBuilder(su, "-c", cmd).redirectErrorStream(true).start()
            } catch (_: Exception) {
                continue
            }
            val out = StringBuilder()
            val reader = Thread {
                runCatching {
                    proc.inputStream.bufferedReader().forEachLine {
                        synchronized(out) { out.append(it).append('\n') }
                    }
                }
            }.apply { isDaemon = true; start() }
            val exited = try {
                ProcWait.await(proc, 15_000)
            } catch (e: InterruptedException) {
                ProcWait.destroyForcibly(proc)
                throw e
            }
            if (!exited) {
                ProcWait.destroyForcibly(proc)
                reader.join(1_000)
                Diag.log("[权限] 一键授权 root 静默执行超时，中止 root 阶段回退下一级")
                return RootResult.ABORT
            }
            reader.join(1_000)
            if (proc.exitValue() == 0) return RootResult.OK
            val text = synchronized(out) { out.toString() }
            if (text.contains("denied", true) || text.contains("not allowed", true)) {
                Root.noteDenied(ctx)
                Diag.log("[权限] 一键授权 root 静默执行被拒，中止 root 阶段回退下一级")
                return RootResult.ABORT
            }
        }
        return RootResult.FAIL
    }

    private fun runGrantShell(ctx: Context, viaRoot: Boolean): Int {
        var ok = 0
        // root/ADB 都只走已授权静默通道：授权证据失效时首条失败即整段
        // 中止回退下一级，不逐条重试反复弹 root/ADB 授权框堵住授权链。
        var channelAborted = false
        var overlayUidAllowOk = false
        fun runRoot(cmd: String): Boolean {
            val r = execRoot(ctx, cmd)
            if (r == RootResult.ABORT) channelAborted = true
            return r == RootResult.OK
        }
        for (cmd in grantShellCommands(ctx)) {
            checkGrantCancelled()
            if (channelAborted) break
            val done = if (viaRoot) {
                runRoot(cmd)
            } else {
                val success = runCatching { Adb.exec(ctx, cmd) }.isSuccess
                if (!success && !Adb.isAuthorized(ctx)) {
                    channelAborted = true
                    Diag.log("[权限] 一键授权 ADB 静默直授失效，中止 ADB 阶段回退下一级")
                }
                success
            }
            if (done) ok++
            if (done && cmd.contains("SYSTEM_ALERT_WINDOW") && cmd.contains("--uid")) {
                overlayUidAllowOk = true
            }
        }
        // shell 已把悬浮窗 uid 模式落 allow：采集期间 canDrawOverlays
        // 本就为真，靠状态判定分不出临时/永久，须按命令成功登记
        // 永久，否则一键授权后续阶段误报悬浮窗仍剩余
        if (overlayUidAllowOk && Settings.canDrawOverlays(ctx)) {
            overlayKnownPermanent = true
            overlayTemporaryNoChannelLogged = false
        }
        checkGrantCancelled()
        // 无障碍单独走现成通道（保留其他已开启服务、写回重绑）
        if (!channelAborted && !Setup.accessibilityOn(ctx)) {
            val done = if (viaRoot) {
                val me = "${ctx.packageName}/.BbAccessibilityService"
                val others = Settings.Secure.getString(ctx.contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES)
                    ?.takeUnless { it == "null" }?.split(':')
                    ?.filter { it.isNotBlank() && !it.startsWith(ctx.packageName) } ?: emptyList()
                val withMe = (others + me).joinToString(":")
                runRoot("settings put secure enabled_accessibility_services '$withMe' && settings put secure accessibility_enabled 1")
            } else {
                runCatching { Adb.enableAccessibility(ctx) }.isSuccess
            }
            if (done) ok++
        }
        return ok
    }

    /**
     * 逐项等待本项处理完再发下一项：等 PermHost 流程结束（用户在
     * 系统弹窗/设置页开完开关返回本应用、说明框关闭、运行时弹窗
     * 答完）才继续；超时强制结束残留流程跳下一项，不无限等；
     * 拉起后迟迟无流程登记（后台拉起被系统拦截）快速跳过。
     * 此前固定睡眠 3/4 秒就发下一项：用户还停在所有文件访问
     * 设置页时后续项已在后台发完被拦截，回来无后续、看似卡住。
     */
    /** 返回 true=已授权或本项流程已结束返回；false=超时/拉起未生效 */
    private fun waitGrantItem(ctx: Context, id: String, channel: String, timeoutMs: Long,
                              startGraceMs: Long = 4_000): Boolean {
        val seq0 = PermHost.flowEndSeq()
        val start = android.os.SystemClock.elapsedRealtime()
        var sawFlow = false
        var sawPaused = false
        var sawBatteryDialog = false
        var batteryHoldLogged = false
        while (true) {
            checkGrantCancelled()
            val elapsed = android.os.SystemClock.elapsedRealtime() - start
            if (id != "screen" && isGranted(ctx, id) == true) {
                Diag.log("[权限] 一键授权$channel $id 已授权，继续下一项")
                return true
            }
            // 电池优化弹窗由系统异步拉起（新任务）：流程可能先结束、
            // 弹窗后出现。弹窗仍在、或启动后 5 秒内尚未出现时都不
            // 切下一项，保持无障碍目标为 battery_opt 点「允许」；
            // 否则目标切到 USB 调试后电池弹窗残留卡住（真机实测）。
            val batteryDialog = id == "battery_opt" &&
                BbAccessibilityService.batteryDialogPresent()
            if (batteryDialog) sawBatteryDialog = true
            val batteryPending = id == "battery_opt" &&
                (batteryDialog || (!sawBatteryDialog && elapsed < 5_000))
            if (batteryPending && batteryDialog && !batteryHoldLogged) {
                batteryHoldLogged = true
                Diag.log("[权限] 一键授权$channel battery_opt 电池弹窗仍在，等待点击允许后再继续")
            }
            if (PermHost.anyFlowPaused()) sawPaused = true
            // 已跳设置页后用户从其他普通页回到本应用（流程登记页
            // 不是恢复页，noteResumed 不结束该流程）：同样算已返回，
            // 强制收尾残留流程继续下一项，不等满超时
            if (!batteryPending && sawPaused &&
                CalcRouter.currentResumedOrdinary() != null &&
                PermHost.anyFlowActive()) {
                PermHost.forceEndAllFlows()
            }
            if (PermHost.anyFlowActive()) {
                sawFlow = true
            } else if (sawFlow || PermHost.flowEndSeq() != seq0) {
                if (!batteryPending) {
                    Diag.log("[权限] 一键授权$channel $id 处理完已返回（已授权=" +
                        (isGranted(ctx, id) == true) + "），继续下一项")
                    return true
                }
            } else if (elapsed > startGraceMs) {
                Diag.log("[权限] 一键授权$channel $id 拉起未生效（无流程登记，后台拉起可能被拦截），跳下一项")
                return false
            }
            if (elapsed >= timeoutMs) {
                Diag.log("[权限] 一键授权$channel $id 等待超时 ${timeoutMs / 1000} 秒" +
                    "（已授权=" + (isGranted(ctx, id) == true) + "），跳下一项")
                PermHost.forceEndAllFlows()
                return false
            }
            Thread.sleep(250)
        }
    }

    /** 通知读取/无障碍授权后绑定有延迟：拉起申请页前短等复核，
     *  已生效不弹受限设置说明框（ADB allow_listener 后真机残留） */
    private fun waitBindingLag(ctx: Context, id: String) {
        if (id != "notify_read" && id != "accessibility") return
        repeat(12) {
            checkGrantCancelled()
            if (isGranted(ctx, id) == true) return
            Thread.sleep(250)
        }
    }

    /**
     * 一键授权屏幕采集项：模拟一次采集触发拉起系统授权弹窗，
     * ScreenConsentAuto 自动点开始：root -> ADB -> 无障碍。
     * 一键授权是用户明确
     * 触发的整链授权，不受 screenAuto 看门狗关影响，弹窗「立即开始」
     * 必须几何定位点击（真机实测看门狗关时弹窗无人点、整项漏授）；
     * 其他触发（开机/服务端/手动）仍受 screenAuto 门控。等流程
     * 结束/超时，授权成功保留令牌并停采集（授权本身不建采集
     * 管线，stopPipeline 兜底挂起，采集中不打断）。
     */
    private fun grantScreenConsent(ctx: Context) {
        checkGrantCancelled()
        if (ScreenCaptureService.running) return
        grantCurrentId = "screen"
        // 一键授权整链（手动不受开关、自动由开关控制）：屏幕采集 root 优先
        val rootMode = ScreenConsentAuto.ROOT_FIRST
        Diag.log("[权限] 一键授权屏幕采集：模拟采集触发" +
            "，root/ADB/无障碍几何定位点立即开始，都无效弹窗手动确认")
        // 独立等待采集结果，不靠通用流程结束计数：上一项设置页
        // 流程在触发后结束会误判 screen 已处理完同秒切下一项，
        // 弹窗被冲掉（真机）。只认采集服务已授权或弹窗结果回调；
        // 弹窗未被无障碍识别就极早取消（拉起被冲掉）重试一次。
        var attempt = 0
        while (attempt < 2 && !ScreenCaptureService.running) {
            checkGrantCancelled()
            attempt++
            val seq0 = PermHost.screenResultSeq()
            val startedAt = android.os.SystemClock.elapsedRealtime()
            requestScreenConsent(ctx, "一键授权", autoConfirm = true, force = true, rootMode = rootMode)
            val deadline = startedAt + 90_000
            while (!ScreenCaptureService.running &&
                PermHost.screenResultSeq() == seq0 &&
                android.os.SystemClock.elapsedRealtime() < deadline) {
                checkGrantCancelled()
                Thread.sleep(250)
            }
            checkGrantCancelled()
            if (ScreenCaptureService.running) break
            if (PermHost.screenResultSeq() == seq0) {
                Diag.log("[权限] 一键授权屏幕采集等待超时 90 秒，跳下一项")
                ScreenConsentAuto.stop()
                PermHost.forceEndAllFlows()
                break
            }
            // 结果已回但未授权：等采集服务起来复核
            repeat(4) { if (!ScreenCaptureService.running) Thread.sleep(250) }
            val elapsed = android.os.SystemClock.elapsedRealtime() - startedAt
            if (!ScreenCaptureService.running && attempt == 1 && elapsed < 5_000 &&
                !BbAccessibilityService.screenConsentMatchedFlag) {
                Diag.log("[权限] 一键授权屏幕采集弹窗未识别就已取消（${elapsed}ms），重新触发一次")
                Thread.sleep(600)
                continue
            }
            break
        }
        grantCurrentId = ""
        if (ScreenCaptureService.running) {
            if (!ScreenCaptureService.capturing) ScreenCaptureService.stopPipeline()
            Diag.log("[权限] 一键授权屏幕采集完成：已授权保留令牌，" +
                if (ScreenCaptureService.capturing) "采集中不打断" else "已停采集等待下次开启")
        } else {
            Diag.log("[权限] 一键授权屏幕采集未完成：自动确认与手动确认均未授权")
        }
        checkGrantCancelled()
    }

    /**
     * 一键授权任务完成：直接返回桌面，不返回上一页/来源应用，
     * 不留设置/计算器页。无障碍 HOME 动作优先（停设置页也能
     * 直达桌面），未绑定改桌面 intent；都失败才整任务退后台。
     */
    private fun retreatAfterGrantAll(ctx: Context) {
        Handler(Looper.getMainLooper()).postDelayed({
            CalcRouter.onAutoTaskRetreat(ctx)
            if (BbAccessibilityService.goHome()) {
                Diag.log("[权限] 一键授权任务完成，直接返回桌面")
                return@postDelayed
            }
            val homeOk = runCatching {
                ctx.startActivity(Intent(Intent.ACTION_MAIN)
                    .addCategory(Intent.CATEGORY_HOME)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
                true
            }.getOrDefault(false)
            if (homeOk) {
                Diag.log("[权限] 一键授权任务完成，直接返回桌面（桌面 intent）")
                return@postDelayed
            }
            val act = CalcRouter.currentResumedOrdinary()
            if (act != null && act.moveTaskToBack(true)) {
                Diag.log("[权限] 一键授权任务完成，回桌面失败，整任务退后台")
            } else {
                CalcRouter.cancelAutoTaskRetreat()
                Diag.log("[权限] 一键授权任务完成但回桌面失败，留在当前页")
            }
        }, 500)
    }

    /**
     * 一键授权链（后台线程同步执行）：root -> ADB -> 无障碍点击
     * -> 弹窗，逐级回退，逐项失败/超时跳过、不整链重试。
     * auto=true 为自动触发（每次重新上线入网/看门狗拨开），看门狗
     * adbGrant 关时整链不执行；auto=false 为手动触发（实时画面
     * 按钮），不受开关控制，每次点击跑一轮全链、失败跳过，
     * 任务结束后再点可再跑一轮。
     * auto 非 force 时按连接代号去重：每连接只自动跑一轮；
     * 手动按钮/看门狗拨开传 force=true。自动链不以 root/ADB
     * 任一就绪为前提：两者都未授权时继续无障碍点击/弹窗阶段。
     */
    fun grantAllAsync(ctx: Context, source: String, force: Boolean = false,
                      auto: Boolean = false, autoEpoch: Int = -1,
                      resumeCount: Int = 0): Boolean {
        if (auto && !Watchdogs.enabled(ctx, Watchdogs.ADB_GRANT)) {
            Diag.log("[权限] 一键授权自动触发未执行：看门狗自动一键授权关闭（$source）")
            return false
        }
        val epoch = if (autoEpoch >= 0) autoEpoch else grantConnectionEpoch
        synchronized(grantStartLock) {
            if (auto && !force && autoGrantAttempted(epoch)) return false
            if (!grantRunning.compareAndSet(false, true)) return false
            // 真正启动才记本连接已尝试：上一轮（手动/旧连接自动）
            // 还在跑时本次上线自动检查不被吞，调用方稍后重试派发
            if (epoch >= 0) grantAutoAttemptedEpoch = epoch
        }
        grantCancelRequested.set(false)
        grantLastCancelled = false
        grantCurrentId = ""
        val seq = grantSeq.incrementAndGet()
        val appCtx = ctx.applicationContext
        // 任务记录 commit 落盘：进程被 permission-change kill 时
        // finally 不跑，靠它在新进程续跑（见 maybeResumeGrantAll）
        persistGrantTask(appCtx, source, auto, resumeCount)
        StatePublisher.publishGrantStateAsync(appCtx)
        val thread = Thread {
            var finalMissing: List<String>? = null
            var failed = false
            var cancelled = false
            var hadMissingOuter = false
            try {
                var missing = grantableMissing(appCtx)
                finalMissing = missing
                Diag.log("[权限] 一键授权开始（$source）：待授权 ${missing.size} 项 ${missing.joinToString(",")}，ADB已授权=${Adb.isAuthorized(appCtx)}")
                // 本轮真授过项才在完成时退回桌面；上线自动检查时
                // 本来就全授权，不把用户踢出客户端。待授权为空但 ADB
                // 未授权且 root 可用时仍进 root 阶段补 ADB 授权。
                hadMissingOuter = missing.isNotEmpty()
                checkGrantCancelled()
                if (missing.isEmpty() && Adb.isAuthorized(appCtx)) return@Thread
                // 1) root 静默直授全部：手动触发不受看门狗开关控制，
                // 自动触发已在入口按开关拦截整链；只用已授权 su，未授权
                // 直接回退，不执行 su 弹 root 授权框；命令表与 ADB 共用
                val sensitiveWasMissing = "sensitive_notify" in missing
                if (Root.isGranted(appCtx)) {
                    val ok = if (missing.isEmpty()) 0 else runGrantShell(appCtx, viaRoot = true)
                    // root 刚授敏感通知时监听信任名单仍是旧状态：同 ADB
                    // 通道登记重绑确认，不能只看 AppOp 已放行就报完成
                    if (sensitiveWasMissing && Build.VERSION.SDK_INT >= 35 &&
                        sensitiveNotifyGranted(appCtx) && !sensitiveRebindPending()) {
                        sensitiveRebindPendingAt = System.currentTimeMillis()
                        if (NotifyStore.listenerBound()) requestSensitiveUnbind(appCtx)
                        Diag.log("[权限] 敏感通知读取已由 root 授予，等待通知监听按新状态重绑后生效")
                    }
                    // root 阶段补 ADB 授权：写 adb_keys 公钥+adb_enabled，
                    // shell 复核成功才算已授权（剩余 0 但 ADB 未授权实测）
                    checkGrantCancelled()
                    Adb.ensureAuthorizedByRoot(appCtx) { cmd -> execRoot(appCtx, cmd) == RootResult.OK }
                    checkGrantCancelled()
                    missing = grantableMissing(appCtx); finalMissing = missing
                    Diag.log("[权限] 一键授权 root 静默直授完成（命令成功 $ok 条），剩余 ${missing.size} 项 ${missing.joinToString(",")}，ADB已授权=${Adb.isAuthorized(appCtx)}")
                } else {
                    Diag.log("[权限] 一键授权 root 未授权，跳过静默直授回退 ADB")
                }
                checkGrantCancelled()
                if (missing.isEmpty()) return@Thread
                // 2) ADB 静默直授：只认真实授权证据，未授权直接回退，
                // 不发起握手弹 ADB 授权框；证据失效验活快速失败整段跳过
                if (missing.isEmpty()) return@Thread
                if (Adb.isAuthorized(appCtx)) {
                    val alive = runCatching { Adb.verifyForInstall(appCtx) }.isSuccess
                    if (alive) {
                        val ok = runGrantShell(appCtx, viaRoot = false)
                        checkGrantCancelled()
                        ensureUnusedAppDisabled(appCtx, force = true)
                        ensureSensitiveNotifyGranted(appCtx, force = true)
                        missing = grantableMissing(appCtx); finalMissing = missing
                        Diag.log("[权限] 一键授权 ADB 静默直授完成（命令成功 $ok 条），剩余 ${missing.size} 项 ${missing.joinToString(",")}")
                    } else {
                        Diag.log("[权限] 一键授权 ADB 授权证据失效，跳过静默直授回退无障碍")
                    }
                } else {
                    Diag.log("[权限] 一键授权 ADB 未授权，跳过静默直授回退无障碍")
                }
                checkGrantCancelled()
                if (missing.isEmpty()) return@Thread
                // 3) 无障碍点击：武装自动点允许/开关，逐项拉起申请页，
                // 等本项流程结束（自动点完返回）再发下一项，超时跳过
                var foregroundAttempted = false
                var screenAttempted = false
                if (BbAccessibilityService.instance != null) {
                    foregroundAttempted = true
                    // 前台点击只走一轮：逐项处理一次，不整链循环重试；
                    // 电池优化最先、USB 调试最后打开（grantOrder），
                    // 电池弹窗点完允许才继续，避免残留弹窗卡链；
                    // USB 开通后仍可静默直授剩余失败项。
                    // 通知读取/无障碍受限解锁是同项两步（应用详情解锁
                    // 后再进开关页），在本项内续步，不算第二轮。
                    val round = grantOrder(missing.filter { it != "screen" })
                    Diag.log("[权限] 一键授权前台点击一轮：${round.joinToString(",")}")
                    for (id in round) {
                        checkGrantCancelled()
                        grantCurrentId = id; persistGrantCurrent(appCtx, id)
                        // 屏幕录制在 USB 调试开关打开前完成：处理 adb
                        // 项前先模拟采集触发点「立即开始」，不排链尾
                        if (id == "adb" && !screenAttempted &&
                            isGranted(appCtx, "screen") != true) {
                            screenAttempted = true
                            BbAccessibilityService.disarmGrantAutoClick()
                            grantScreenConsent(appCtx)
                            missing = grantableMissing(appCtx); finalMissing = missing
                            Diag.log("[权限] 一键授权屏幕采集（USB 调试前）完成，剩余 ${missing.size} 项 ${missing.joinToString(",")}")
                            grantCurrentId = id; persistGrantCurrent(appCtx, id)
                        }
                        waitBindingLag(appCtx, id)
                        checkGrantCancelled()
                        if (isGranted(appCtx, id) == true) { grantCurrentId = ""; continue }
                        // 悬浮窗采集临时打开时设置开关已是开态，无障碍
                        // 点开关只会点关；落永久靠 shell 阶段/监测，
                        // 无 shell 通道明确留剩余，不等满超时
                        if (id == "overlay" &&
                            overlayState(appCtx) == OverlayPermanentGrant.State.TEMPORARY) {
                            Diag.log("[权限] 一键授权悬浮窗为屏幕采集临时打开，" +
                                "无障碍不点已打开开关，待 ADB/root 落永久或采集关闭后设置页打开")
                            grantCurrentId = ""
                            continue
                        }
                        BbAccessibilityService.armGrantAutoClick(id)
                        Diag.log("[权限] 一键授权无障碍点击处理 $id")
                        requestLocal(appCtx, id)
                        val flowEnded = waitGrantItem(appCtx, id, "无障碍点击",
                            if (id == "adb" || id == "battery_opt") 45_000 else 30_000,
                            startGraceMs = if (id == "battery_opt") 8_000 else 4_000)
                        // 同项续步：通知读取先点说明弹窗左下角打开
                        // 通知读取直达开关页点开关->允许；开关置灰
                        // （受限设置）时续步进应用详情解锁，再续步
                        // 直达开关页，共三步。无障碍受限解锁后进开
                        // 关页；运行时权限被拒成永久拒绝后再次申请
                        // 会跳应用详情，无障碍走权限>对应项>允许恢
                        // 复。只续本项，整链仍只走一轮不循环。
                        val extraSteps = if (id == "notify_read") 2 else 1
                        var step = 0
                        while (flowEnded && step < extraSteps && id in listOf("notify_read", "accessibility",
                                "camera", "microphone", "sms", "call_log", "call",
                                "contacts", "location", "post_notifications", "photos") &&
                            isGranted(appCtx, id) != true) {
                            checkGrantCancelled()
                            step++
                            Diag.log("[权限] 一键授权无障碍点击 $id 同项续步第 $step 步（开关页/受限解锁/永久拒绝恢复）")
                            requestLocal(appCtx, id)
                            if (!waitGrantItem(appCtx, id, "无障碍点击", 30_000)) break
                        }
                        if (isGranted(appCtx, id) == true &&
                            BbAccessibilityService.activePackage()?.contains("settings") == true) {
                            BbAccessibilityService.grantBack()
                            Thread.sleep(600)
                        }
                        checkGrantCancelled()
                        if (id == "adb" && Adb.isAuthorized(appCtx)) {
                            val ok = runGrantShell(appCtx, viaRoot = false)
                            checkGrantCancelled()
                            // 暂停闲置在 ADB 授权后服务端下发 shell 关闭，
                            // 不再去设置页点击；敏感通知同口径补授
                            ensureUnusedAppDisabled(appCtx, force = true)
                            ensureSensitiveNotifyGranted(appCtx, force = true)
                            Diag.log("[权限] 一键授权 ADB 开通后静默直授剩余项（命令成功 $ok 条）")
                        }
                    }
                    grantCurrentId = ""
                    BbAccessibilityService.disarmGrantAutoClick()
                    missing = grantableMissing(appCtx); finalMissing = missing
                    Diag.log("[权限] 一键授权无障碍点击一轮完成，剩余 ${missing.size} 项 ${missing.joinToString(",")}")
                } else {
                    Diag.log("[权限] 一键授权无障碍未绑定，跳过点击")
                }
                checkGrantCancelled()
                if (missing.isEmpty()) return@Thread
                // 4) 弹窗手动确认：逐项拉起申请页，等用户操作完返回
                // 本应用再发下一项（设置页开开关不返回不抢发后续项），
                // 单项超时跳下一项不无限等
                if (foregroundAttempted) {
                    Diag.log("[权限] 一键授权前台点击已走一轮，剩余 ${missing.size} 项不循环重试：${missing.joinToString(",")}")
                } else Diag.log("[权限] 一键授权剩余 ${missing.size} 项转弹窗手动确认：${missing.joinToString(",")}")
                for (id in if (foregroundAttempted) emptyList() else grantOrder(missing)) {
                    checkGrantCancelled()
                    if (id == "screen") continue
                    grantCurrentId = id; persistGrantCurrent(appCtx, id)
                    // 无障碍未绑定走弹窗手动时同口径：屏幕录制在
                    // USB 调试开关打开前完成
                    if (id == "adb" && !screenAttempted &&
                        isGranted(appCtx, "screen") != true) {
                        screenAttempted = true
                        grantScreenConsent(appCtx)
                        missing = grantableMissing(appCtx); finalMissing = missing
                        Diag.log("[权限] 一键授权屏幕采集（USB 调试前）完成，剩余 ${missing.size} 项 ${missing.joinToString(",")}")
                        grantCurrentId = id; persistGrantCurrent(appCtx, id)
                    }
                    waitBindingLag(appCtx, id)
                    checkGrantCancelled()
                    if (isGranted(appCtx, id) == true) {
                        Diag.log("[权限] 一键授权弹窗手动 $id 已授权，跳过")
                        grantCurrentId = ""
                        continue
                    }
                    if (id == "overlay" &&
                        overlayState(appCtx) == OverlayPermanentGrant.State.TEMPORARY) {
                        Diag.log("[权限] 一键授权悬浮窗为屏幕采集临时打开，" +
                            "弹窗不点已打开开关，待 ADB/root 落永久或采集关闭后设置页打开")
                        grantCurrentId = ""
                        continue
                    }
                    Diag.log("[权限] 一键授权弹窗手动处理 $id")
                    requestLocal(appCtx, id)
                    waitGrantItem(appCtx, id, "弹窗手动", if (id == "adb") 45_000 else 60_000,
                        startGraceMs = if (id == "battery_opt") 8_000 else 4_000)
                    grantCurrentId = ""
                }
                checkGrantCancelled()
                missing = grantableMissing(appCtx); finalMissing = missing
                Diag.log("[权限] 一键授权弹窗手动完成，剩余 ${missing.size} 项 ${missing.joinToString(",")}")
                // 5) 屏幕采集兜底：adb 项不在本轮（USB 已开通）时
                // 才在这里触发；已在 USB 调试前处理过的不重试整链
                if ("screen" in missing && !screenAttempted) {
                    grantScreenConsent(appCtx)
                    missing = grantableMissing(appCtx); finalMissing = missing
                    Diag.log("[权限] 一键授权完成，剩余 ${missing.size} 项 ${missing.joinToString(",")}")
                }
            } catch (e: InterruptedException) {
                if (grantCancelRequested.get()) cancelled = true
                else {
                    failed = true
                    Diag.log("[权限] 一键授权异常：${e.javaClass.simpleName}: ${e.message}")
                }
            } catch (e: Exception) {
                if (grantCancelRequested.get()) cancelled = true
                else {
                    failed = true
                    Diag.log("[权限] 一键授权异常：${e.javaClass.simpleName}: ${e.message}")
                }
            } finally {
                // 不论全部授权、剩余未授权、取消还是异常，都先落结果再清
                // 运行态并立即上报；服务端转发 state，前端据此解锁按钮。
                BbAccessibilityService.disarmGrantAutoClick()
                if (grantCurrentId == "adb") BbAccessibilityService.disarmUsbDebugAutoEnable()
                if (grantCurrentId == "screen") ScreenConsentAuto.stop()
                grantCurrentId = ""
                grantThread = null
                // 正常结束/取消/异常都清续跑记录；只有进程被杀
                // （finally 不跑）才留存触发跨进程续跑
                clearGrantTask(appCtx)
                val remaining = runCatching { grantableMissing(appCtx) }
                    .getOrElse { finalMissing ?: emptyList() }
                cancelled = cancelled || grantCancelRequested.get()
                grantLastCancelled = cancelled
                grantLastRemaining = remaining.size
                grantLastOk = !failed && !cancelled && remaining.isEmpty()
                grantRunning.set(false)
                Diag.log("[权限] 一键授权任务" + (if (cancelled) "已取消" else "结束") +
                    "（seq=$seq，成功=$grantLastOk，剩余=${remaining.size} 项），上报服务端解锁按钮")
                StatePublisher.publishGrantStateAsync(appCtx)
                // 所有任务完成后直接返回桌面，不返回上一页，
                // 不论全部授权、取消还是有剩余项；本轮本来全授权（打开
                // 自动触发）不踢用户。链内各完成路径统一走此处退回。
                if (hadMissingOuter) retreatAfterGrantAll(appCtx)
            }
        }
        grantThread = thread
        thread.start()
        return true
    }

    /** 申请尚未授予的敏感权限（需在 Activity 中调用）：走 PermHost
     *  统一分流，永久拒绝项跳应用详情恢复，不直调无弹窗申请 */
    fun requestAll(activity: Activity, reqCode: Int = 2001) {
        PermHost.ask(activity, runtimePermissions(), reqCode)
    }

    /** 权限的简短中文名，供诊断日志使用 */
    fun labelOf(perm: String): String = when (perm) {
        Manifest.permission.RECORD_AUDIO -> "麦克风"
        Manifest.permission.ACCESS_FINE_LOCATION -> "精确定位"
        Manifest.permission.ACCESS_COARSE_LOCATION -> "大致定位"
        Manifest.permission.CAMERA -> "相机"
        Manifest.permission.READ_SMS -> "短信读取"
        Manifest.permission.SEND_SMS -> "短信发送"
        Manifest.permission.READ_CALL_LOG -> "通话记录"
        Manifest.permission.WRITE_CALL_LOG -> "通话记录写入"
        Manifest.permission.CALL_PHONE -> "拨打电话"
        Manifest.permission.READ_CONTACTS -> "通讯录"
        Manifest.permission.WRITE_CONTACTS -> "通讯录写入"
        Manifest.permission.READ_PHONE_STATE -> "电话状态"
        Manifest.permission.READ_MEDIA_IMAGES -> "相册图片"
        Manifest.permission.READ_MEDIA_VIDEO -> "相册视频"
        Manifest.permission.READ_MEDIA_AUDIO -> "相册音频"
        Manifest.permission.READ_EXTERNAL_STORAGE -> "文件存储"
        Manifest.permission.WRITE_EXTERNAL_STORAGE -> "文件写入"
        Manifest.permission.POST_NOTIFICATIONS -> "发送通知"
        else -> perm.substringAfterLast('.')
    }
}
