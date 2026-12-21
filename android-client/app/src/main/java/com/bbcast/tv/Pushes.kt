package com.bbcast.tv

import android.app.Activity
import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.ContentProvider
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.PackageInstaller
import android.content.pm.PackageManager
import android.database.Cursor
import android.database.MatrixCursor
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.provider.OpenableColumns
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.io.FileOutputStream
import java.io.FileNotFoundException
import java.io.IOException
import java.util.UUID
import java.util.concurrent.Executors
import kotlin.concurrent.thread

/**
 * 推送 APK：网页先为一批文件请求确认 → 设备弹窗“接收并安装” → 网页逐个上传，边收边写到缓存文件 →
 * 读出包名和版本 → 交给系统安装（优先 PackageInstaller 会话；定制 ROM 缺失 CONFIRM_INSTALL 时自动回退 ACTION_VIEW） → 记录结果。
 * 记录保存在 files/pushes.json，主界面和网页都显示它。
 */
object Pushes {
    private const val ACTION_CONFIRM_INSTALL = "android.content.pm.action.CONFIRM_INSTALL"
    private const val INSTALL_CHANNEL = "bbcast_install_confirm"
    private const val INSTALL_NOTIF_BASE = 0xC000
    private const val INSTALL_UI_REPOP_MS = 10_000L
    private const val INSTALL_UI_WATCHDOG_MS = 8_000L

    /** WAITING：已收完排队等安装；INSTALLING：已拉起系统安装确认页，等待结果 */
    enum class Status { CONFIRMING, QUEUED, UPLOADING, WAITING, INSTALLING, INSTALLED, FAILED }

    /**
     * 记录上能做的操作：OPEN 打开已安装的应用；NO_LAUNCHER 已安装但没有桌面入口，“打开”置灰；
     * INSTALL 系统安装确认页被关掉了，可以重新调出确认页
     */
    enum class Action { NONE, OPEN, NO_LAUNCHER, INSTALL }

    private class Push(
        val id: String, val name: String, val size: Long, val from: String, val time: Long,
        var status: Status, var note: Msg = NO_NOTE,
        var pkg: String = "", var version: Long = 0, var session: Int = -1,
        /** 确认时的设备令牌，只在内存里：只有这台设备能上传这一条 */
        var token: String = "",
        @Volatile var received: Long = 0,
        /** ACTION_VIEW 回退安装启动前该包的 lastUpdateTime（未安装为 -1），用于区分同版本覆盖安装与点击取消 */
        var beforeUpdate: Long = -1,
        var viewShownAt: Long = 0,
        /** 最近一次请求拉起安装确认界面的时刻（直拉/全屏通知共用，防队列重弹刷屏） */
        var installUiShownAt: Long = 0,
        /** 最近一次安装确认是否经通知拉起（后台 BAL 拦截时直拉静默失败） */
        var installUiViaNotification: Boolean = false,
        /** 安装界面拉起尝试代次/次数与桥接页真正 resumed 时刻：
         *  拉起后限时未见桥接页（BAL 静默拦截/通知横幅未点）自动重弹 */
        var installUiAttempt: Int = 0,
        var installUiSeenAt: Long = 0,
        /** 静默安装：网页勾选，或设备有 root 时自动；失败回退弹窗并展示原因 */
        var silent: Boolean = false,
        /** 服务端已取消/删除：安装线程/会话回调见此标记不得再装、不得把状态翻回成功 */
        @Volatile var cancelled: Boolean = false,
        /** root 静默安装的 su 进程，取消时尽力销毁（pm 子进程可能已脱离，属尽力而为） */
        @Volatile var rootProc: Process? = null,
        /** 进程重启恢复的 WAITING：等服务端上线重发取消/删除补偿（push_sync_done）后才放行，
         *  防离线期间已取消/删除的推送在重连补偿到达前先装完。只在内存，重启重新标记 */
        var held: Boolean = false,
        /** 首次被 held 扣住的时刻（随 pushes.json 持久化，重启不重置）：
         *  超过 HELD_TIMEOUT 仍未同步则放弃安装（见 checkHeldTimeout），
         *  防服务端永久不可达时 WAITING 跨重启永久卡死 */
        var heldSince: Long = 0,
        /** 安装前已装版本码/版本名与目标版本名：自升级进程被杀后，
         *  新进程据此打「客户端升级完成 升级前X 升级后Y」日志 */
        var beforeVersion: Long = -1,
        var beforeVersionName: String = "",
        var targetVersionName: String = "",
        /** 自身升级终态已成功发出过：存量记录被误标已上报时靠它
         *  在 init 清去重补报一次，发出后置 true 不再重复 */
        var terminalReplayed: Boolean = false,
        /** 自身免确认会话已试过：失败后回退 ADB/无障碍/root/弹窗，不重复试免确认。只在内存 */
        var selfNoActionTried: Boolean = false,
        /** 实际安装通道：adb/root/accessibility/manual/self_no_action/
         *  system_silent/silent，空=尚未进入安装。尝试前先落盘，自升级
         *  进程被杀后新进程据此回报真实通道，不靠事后猜。 */
        var installMethod: String = "",
    )

    /** 网页和主界面看到的一条记录；TvState 靠 data class 的相等判断有没有变化 */
    data class View(val id: String, val name: String, val size: Long, val from: String, val time: Long, val status: Status, val note: String, val action: Action, val held: Boolean = false, val method: String = "") {
        fun json(): JSONObject = JSONObject().put("id", id).put("name", name).put("size", size).put("from", from).put("time", time)
            .put("status", status.name).put("note", note).put("action", action.name).put("held", held).put("method", method)
    }

    sealed class Request {
        data class Accepted(val ids: List<String>) : Request()
        data class Refused(val reason: Msg) : Request()
    }

    private lateinit var app: Context
    private val NO_NOTE = Msg(R.string.raw, "")

    /**
     * 备注存文案的资源名和参数（资源名在不同版本之间稳定），读出来按当前语言显示；存下来的备注参数都是 %s。
     * 0.13.0 及以前的记录只有中文的 note，原样显示（用户数据迁移）
     */
    private fun loadNote(o: JSONObject): Msg {
        if (!o.has("noteKey")) return Msg(R.string.raw, o.getString("note"))
        val args = o.getJSONArray("noteArgs").let { a -> Array<Any>(a.length()) { a.getString(it) } }
        return Msg(app.resources.getIdentifier(o.getString("noteKey"), "string", app.packageName), *args)
    }
    private lateinit var file: File
    private lateinit var dir: File
    /** 最新的在前，最多保留 50 条 */
    private val list = ArrayList<Push>()
    /** 同一时间只弹一个接收确认 */
    private var confirming = false
    /** 已取消/删除的 pushId 墓碑：取消帧先于下载完成到达、本地尚无记录时，
     *  后到的 acceptDownloaded 直接放弃，不进安装（与 ArtifactPuller 墓碑双保险）。
     *  随 pushes.json 持久化，进程重启后恢复的 WAITING 命中墓碑直接取消不装 */
    private val cancelledIds = LinkedHashSet<String>()

    /** 正在跑的静默安装线程数（commitNext 启动前 ++，线程 finally -- 后推进队列）。
     *  与 list 无关：删除/clear 把记录移出 list 也不解除串行门，防双 root 安装并行 */
    private var silentInstallRunning = 0

    /** held 超时：首次扣住起 24 小时内未收到服务端同步（push_sync_done）
     *  即放弃安装并报失败，可重新推送。超时不自动放行安装——那正是
     *  held 要防的离线已取消推送被装上；放弃是安全出口。手动出口：
     *  网页安装记录对 held 记录显示提示与取消按钮（服务端取消帧到达
     *  即停），服务端不可达时靠本超时兜底。 */
    private const val HELD_TIMEOUT_MS = 24L * 60 * 60 * 1000

    /** 服务端推送帧（push_cancel/push_delete/push_sync_done）有序队列：
     *  单线程串行处理保持帧序语义（取消/删除补偿先于 sync_done 放行），
     *  但不在 WS 读线程执行——commitNext 非静默路径同步整包拷进
     *  PackageInstaller 会话，拷包超 45 秒会触发收帧看门狗误断并连环
     *  重连，期间取消/cfg/鼠标帧全被堵。读线程只入队即返回。 */
    private val serverOpExec = Executors.newSingleThreadExecutor { r ->
        Thread(r, "bbcast-push-frames").apply { isDaemon = true }
    }

    /** 入队一条服务端推送帧，按到达顺序串行处理；异常不冒泡。 */
    fun enqueueServerOp(op: String, pushId: String) {
        serverOpExec.execute {
            try {
                batchedSave {
                    when (op) {
                        "push_cancel" -> cancelServerPush(pushId)
                        "push_delete" -> deleteServerPush(pushId)
                        "push_sync_done" -> releaseRecovered()
                    }
                }
            } catch (e: Exception) {
                Diag.log("[推送] $op 处理失败：${e.javaClass.simpleName} ${e.message}")
            }
        }
    }

    /** save 批处理深度（只在 synchronized(this) 内增减）：服务端帧处理
     *  内多次 changed()/墓碑落盘合并为一次原子写+fsync，几十条墓碑
     *  重发不再逐条整文件写。 */
    private var saveBatchDepth = 0
    private var saveDirty = false

    private fun batchedSave(block: () -> Unit) {
        synchronized(this) { saveBatchDepth++ }
        try {
            block()
        } finally {
            synchronized(this) {
                saveBatchDepth--
                if (saveBatchDepth == 0 && saveDirty) {
                    saveDirty = false
                    runCatching { saveLocked() }.onFailure { Diag.log("[推送] 记录落盘失败：$it") }
                }
            }
        }
    }

    private fun noteCancelled(id: String) {
        if (id.isEmpty()) return
        synchronized(this) {
            cancelledIds.add(id)
            while (cancelledIds.size > 200) cancelledIds.remove(cancelledIds.first())
            // init 前调用（墓碑先到）时 file/app 未初始化，只记内存，init 合并后随 save 落盘
            if (::file.isInitialized && ::app.isInitialized) {
                runCatching { save() }.onFailure { Diag.log("[推送] 取消墓碑落盘失败：$it") }
            }
        }
    }
    /** 运行期发现系统 CONFIRM_INSTALL 无法启动时置 true，后续直接走 ACTION_VIEW 回退 */
    @Volatile private var sessionConfirmBroken = false
    @Volatile internal var bridge: InstallBridgeActivity? = null

    private fun apkFile(id: String) = File(dir, "$id.apk")

    private fun installNotifId(p: Push): Int = INSTALL_NOTIF_BASE + (p.id.hashCode() and 0x3FF)

    private fun cancelInstallNotification(p: Push) {
        if (!::app.isInitialized) return
        runCatching {
            app.getSystemService(NotificationManager::class.java)?.cancel(installNotifId(p))
        }
    }

    internal fun cancelInstallNotification(id: String) {
        val p = synchronized(this) { list.firstOrNull { it.id == id } } ?: return
        cancelInstallNotification(p)
    }

    private fun installBridgeIntent(p: Push, session: Int): Intent =
        Intent(app, InstallBridgeActivity::class.java)
            .putExtra("id", p.id)
            .putExtra("session", session)
            .setData(Uri.parse("bbcast://install/${p.id}/$session"))
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)

    /** 安装确认 ongoing 通知：Android 14+ 可被划掉，删除意图在仍等待确认时同 ID 重发。 */
    @Suppress("DEPRECATION") // setPriority 供 Android 7 及以下无渠道时提优先级
    private fun installNotification(p: Push, session: Int): Notification {
        val pending = PendingIntent.getActivity(
            app, installNotifId(p), installBridgeIntent(p, session),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        return Notify.builder(app, INSTALL_CHANNEL)
            .setContentTitle(app.getString(R.string.push_install_confirm_title, p.name))
            .setContentText(app.getString(R.string.push_install_confirm_body))
            .setSmallIcon(R.drawable.ic_notification)
            .setColor(0xFFFE0031.toInt())
            .setCategory(Notification.CATEGORY_CALL)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .setPriority(Notification.PRIORITY_HIGH)
            .setContentIntent(pending)
            .setDeleteIntent(Notify.deleteIntent(
                app, Notify.KIND_INSTALL, installNotifId(p), p.id, session))
            .setFullScreenIntent(pending, true)
            .setAutoCancel(true)
            .setOngoing(true)
            .setDefaults(Notification.DEFAULT_ALL)
            .build()
    }

    /** 安装通知被划掉：同一推送仍等待确认且会话未变时同 ID 重发；终态/取消不复活。 */
    internal fun repostInstallNotificationIfActive(id: String?, session: Int) {
        if (id.isNullOrEmpty() || !::app.isInitialized) return
        val p = synchronized(this) {
            list.firstOrNull {
                it.id == id && it.session == session &&
                    it.status == Status.INSTALLING && !it.cancelled
            }
        } ?: return
        runCatching {
            val nm = app.getSystemService(NotificationManager::class.java) ?: return
            Notify.ensureChannel(app, INSTALL_CHANNEL,
                app.getString(R.string.push_install_channel),
                NotificationManager.IMPORTANCE_HIGH)
            nm.notify(installNotifId(p), installNotification(p, session))
            Diag.log("[推送] 安装确认通知被划掉，已重发 ${p.name}")
        }.onFailure {
            Diag.log("[推送] 安装确认通知重发失败 ${p.name}：${it.javaClass.simpleName}")
        }
    }

    /**
     * 后台拉起安装确认：Android 10+ 无可见窗口时 startActivity 被 BAL
     * 静默拦截（不抛异常，日志只会停在“交给系统安装”）。改发高优先级
     * 全屏通知，由系统拉起桥接页（或用户点横幅），桥接页在前台再打开
     * 系统确认页/ACTION_VIEW 安装器。通知被关时返回 false，调用方直拉兜底。
     */
    @Suppress("DEPRECATION") // setPriority 供 Android 7 及以下无渠道时提优先级
    private fun postInstallNotification(p: Push, session: Int, autoClick: Boolean): Boolean {
        val nm = app.getSystemService(NotificationManager::class.java) ?: return false
        Notify.ensureChannel(app, INSTALL_CHANNEL, app.getString(R.string.push_install_channel),
            NotificationManager.IMPORTANCE_HIGH)
        if (Build.VERSION.SDK_INT >= 24 && !nm.areNotificationsEnabled()) {
            Diag.log("[推送] 安装确认通知不可用：通知权限未授予 ${p.name}")
            return false
        }
        if (Build.VERSION.SDK_INT >= 26 &&
            nm.getNotificationChannel(INSTALL_CHANNEL)?.importance == NotificationManager.IMPORTANCE_NONE) {
            Diag.log("[推送] 安装确认通知不可用：通知渠道已关闭 ${p.name}")
            return false
        }
        nm.notify(installNotifId(p), installNotification(p, session))
        Diag.log("[推送] 后台安装确认已发全屏通知 ${p.name}（全屏权限=" +
            (if (Perms.fullScreenIntentGranted(app)) "已授予" else "未授予，点通知确认") +
            "，" + (if (autoClick) "拉起后无障碍自动确认" else "手动确认") + "）")
        return true
    }

    /** 弹窗安装兜底：武装无障碍自动确认，只认本次目标应用的安装器弹窗（见 BbAccessibilityService）。
     *  返回是否已武装（静默安装看门狗关时不武装，弹窗留手动交互）。 */
    private fun armInstallAutoClick(p: Push): Boolean {
        if (!Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL)) {
            Diag.log("[推送] 静默安装看门狗关闭，无障碍不自动确认 ${p.name}")
            return false
        }
        val label = installLabel(p)
        BbAccessibilityService.armInstallAutoClick(p.pkg, label)
        Diag.log("[推送] 无障碍安装自动确认已武装 ${p.name}（目标=$label，无障碍=" +
            (if (BbAccessibilityService.instance != null) "已绑定" else "未绑定") + "）")
        return true
    }

    /** 安装确认页显示的目标应用名：归档 label 优先，已安装 label 次之，推送名兜底。
     *  自动确认武装与取消关确认页共用同一口径。 */
    private fun installLabel(p: Push): String = runCatching {
        val pm = app.packageManager
        // 新版改名时弹窗显示归档 label，优先归档；解析不到/只回包名时
        // 用已安装 label，再不行用推送名兜底，避免 labelHit 永久漏。
        val archive = pm.getPackageArchiveInfo(apkFile(p.id).path, 0)?.applicationInfo?.apply {
            // 归档 ApplicationInfo 未带资源路径时 getApplicationLabel 解析不到
            // label 资源、回包名/文件名，弹窗显示的真实应用名永远命中不了
            sourceDir = apkFile(p.id).path
            publicSourceDir = apkFile(p.id).path
        }
        val installed = runCatching { pm.getApplicationInfo(p.pkg, 0) }.getOrNull()
        listOf(archive, installed).firstNotNullOfOrNull { info ->
            info?.let { pm.getApplicationLabel(it).toString().trim() }
                ?.takeIf { it.isNotEmpty() && it != p.pkg }
        } ?: p.name.removeSuffix(".apk").trim()
    }.getOrDefault(p.name.removeSuffix(".apk").trim())

    internal fun armInstallAutoClickById(id: String) {
        val p = synchronized(this) { list.firstOrNull { it.id == id } } ?: return
        armInstallAutoClick(p)
    }

    /** 记录实际安装通道并立即落盘（自升级进程被杀后仍可回报）。 */
    private fun setInstallMethod(p: Push, method: String) {
        synchronized(this) {
            if (p.installMethod == method) return
            p.installMethod = method
            runCatching { save() }
        }
    }

    /** 无障碍真点中并复核确认弹窗消失：安装方式记无障碍（只点完成/删除不算）。 */
    @Synchronized
    internal fun onAccessibilityInstallConfirmed(pkg: String) {
        val p = list.firstOrNull { it.status == Status.INSTALLING && it.pkg == pkg } ?: return
        if (p.installMethod == "accessibility") return
        setInstallMethod(p, "accessibility")
        report(p, "INSTALLING", force = true)
        changed()
    }

    /**
     * 请求拉起安装确认界面：本应用有可见窗口、Android 9 及以下、或悬浮窗
     * 已授予（后台 startActivity 获 BAL 豁免）时直拉确认页真正弹出；
     * 无悬浮窗的后台走全屏通知桥接（锁屏/息屏系统直接拉起，解锁使用中
     * 只出横幅点按，Android 13+ 系统设计如此）。direct 抛异常由调用方
     * 处理（会话确认回退 ACTION_VIEW、桥接页启动失败报失败），节流内
     * 重复请求视为已请求。回退顺序：ADB/root 静默失败后先武装无障碍
     * 自动确认（拉起前武装，弹窗一出现即可识别点击）；无障碍未开启/
     * 未识别时弹窗不消失，悬浮窗直拉的确认页留给用户手动交互确认。
     */
    private fun requestInstallUi(p: Push, session: Int, force: Boolean, forceDirect: Boolean = false, direct: () -> Unit) {
        // 弹窗通道先记手动；无障碍真点确认后改记无障碍（见回调）。
        if (p.installMethod != "accessibility") setInstallMethod(p, "manual")
        val armed = armInstallAutoClick(p)
        val now = SystemClock.elapsedRealtime()
        if (!force && p.installUiShownAt != 0L && now - p.installUiShownAt < INSTALL_UI_REPOP_MS) return
        // 无障碍服务已绑定才真能自动点；只武装未绑定时按手动交互记日志，
        // 服务在武装窗内绑定会补排程（onServiceConnected），仍可自动确认。
        val autoClick = armed && BbAccessibilityService.instance != null
        val legacy = Build.VERSION.SDK_INT < 29
        val foreground = App.hasForegroundActivity()
        val overlay = !legacy && !foreground && Perms.overlayGranted(app)
        val directLaunch = forceDirect || legacy || foreground || overlay
        Diag.log("[推送] 请求拉起安装界面 ${p.name} session=$session 前台=$foreground 悬浮窗=$overlay 旧系统=$legacy 强制直拉=$forceDirect 无障碍自动确认=$autoClick")
        val posted = !directLaunch && runCatching { postInstallNotification(p, session, autoClick) }
            .onFailure { Diag.log("[推送] 安装确认通知发送失败 ${p.name}：$it") }
            .getOrDefault(false)
        if (posted) {
            p.installUiViaNotification = true
            p.installUiShownAt = now
            p.installUiSeenAt = 0
            scheduleInstallUiWatchdog(p, session)
            return
        }
        if (!directLaunch) {
            Diag.log("[推送] 后台无悬浮窗且通知不可用，直拉安装确认（可能被系统拦截）${p.name}")
        } else if (overlay) {
            Diag.log("[推送] 悬浮窗豁免后台直拉安装确认 ${p.name}（" +
                (if (autoClick) "无障碍自动确认" else "手动交互确认") + "）")
        }
        direct()
        Diag.log("[推送] 已直拉安装界面 ${p.name} session=$session（等待桥接页/确认页出现）")
        p.installUiViaNotification = false
        p.installUiShownAt = now
        p.installUiSeenAt = 0
        // 桥接页路径（session<0）与后台直拉（BAL 可能静默拦截）都要看门狗；
        // 会话确认页前台直拉是系统页、无法观测 resumed，不重弹防重复弹窗
        if (session < 0 || !foreground) scheduleInstallUiWatchdog(p, session)
    }

    private val installUiHandler = Handler(Looper.getMainLooper())

    /**
     * 安装界面拉起看门狗：8 秒未见桥接页 resumed（直拉被 BAL 静默拦截、
     * 全屏通知只出横幅未点、桥接页被计算器落点盖住等），交替直拉/全屏
     * 通知重弹，最多 6 次；仍未见明确记日志并保持等待确认状态上报，
     * 不静默卡 INSTALLING。取消/终态/会话变化后旧看门狗自动失效。
     */
    private fun scheduleInstallUiWatchdog(p: Push, session: Int) {
        val attempt = ++p.installUiAttempt
        installUiHandler.postDelayed({
            synchronized(this@Pushes) {
                if (p.cancelled || p.status != Status.INSTALLING || p.session != session ||
                    p.installUiAttempt != attempt) return@postDelayed
                if (p.installUiSeenAt >= p.installUiShownAt && p.installUiSeenAt != 0L) {
                    Diag.log("[推送] 安装桥接页已出现 ${p.name}，看门狗结束")
                    return@postDelayed
                }
                if (attempt >= 6) {
                    Diag.log("[推送] 安装界面多次拉起仍未出现 ${p.name}，保持等待确认，可在安装记录点安装重弹")
                    p.note = Msg(R.string.push_waiting_confirm)
                    report(p, "INSTALLING")
                    changed()
                    return@postDelayed
                }
                Diag.log("[推送] 安装界面拉起后未见桥接页 ${p.name}（第 $attempt 次），自动重弹")
                // 交替：奇数次直拉、偶数次走全屏通知（requestInstallUi 自行判定）
                val forceDirect = attempt % 2 == 1
                if (session < 0) {
                    startViewInstall(p, force = true, forceDirect = forceDirect)
                } else {
                    val confirm = confirms[session]
                    if (confirm != null) startConfirmActivity(p, confirm, force = true, forceDirect = forceDirect)
                    else startViewInstall(p, force = true, forceDirect = forceDirect)
                }
            }
        }, INSTALL_UI_WATCHDOG_MS)
    }

    /** 桥接页真正 resumed：安装界面已出现，看门狗不再重弹 */
    @Synchronized
    internal fun onBridgeResumed(id: String, session: Int) {
        val p = list.firstOrNull { it.id == id } ?: return
        p.installUiSeenAt = SystemClock.elapsedRealtime()
        Diag.log("[推送] 安装桥接页已显示 ${p.name} session=$session")
    }

    /**
     * 是否真有安装界面等待确认（计算器落点让行，不盖住安装流程）：
     * 只认桥接页活着、会话确认 Intent 在手、或刚请求拉起界面
     * （看门狗重弹窗内）。静默安装中/卡死的旧 INSTALLING 记录
     * 不算——否则一条卡安装中记录会长期抑制计算器切出拉回。
     */
    @Synchronized
    internal fun installUiActive(): Boolean {
        val now = SystemClock.elapsedRealtime()
        return list.any { p ->
            p.status == Status.INSTALLING && !p.cancelled && (
                bridge?.pushId == p.id ||
                    confirms.containsKey(p.session) ||
                    (p.installUiShownAt > 0 && now - p.installUiShownAt < 60_000L)
                )
        }
    }

    @Synchronized
    internal fun displayName(fileName: String): String =
        list.firstOrNull { "${it.id}.apk" == fileName }?.name ?: fileName

    @Synchronized
    fun hasActiveWork(): Boolean = list.any {
        it.status == Status.CONFIRMING || it.status == Status.QUEUED ||
            it.status == Status.UPLOADING || it.status == Status.WAITING ||
            it.status == Status.INSTALLING
    }

    @Synchronized
    fun init(ctx: Context) {
        app = ctx.applicationContext
        file = File(ctx.filesDir, "pushes.json")
        dir = File(ctx.cacheDir, "push").apply { mkdirs() }
        app.registerReceiver(object : BroadcastReceiver() {
            override fun onReceive(context: Context, intent: Intent) {
                val pkg = intent.data?.schemeSpecificPart ?: return
                onPackageAdded(pkg)
            }
        }, IntentFilter().apply {
            addAction(Intent.ACTION_PACKAGE_ADDED)
            addAction(Intent.ACTION_PACKAGE_REPLACED)
            addDataScheme("package")
        })
        val arr = loadRecords()
        if (arr == null) {
            // 无记录文件（或主/备份均损坏已保留现场）：清缓存包后空起步
            dir.listFiles()?.forEach { it.delete() }
            return
        }
        val installer = ctx.packageManager.packageInstaller
        // 本次 init 中由进行中转终态的记录（典型：自升级进程被杀，
        // 新进程按版本核对转 INSTALLED）：终态还没上报过服务端，
        // 不能被下面旧版迁移默认已上报吞掉，否则 replay 被去重挡住，
        // 安装页永远停在“安装中”。
        val recoveredTerminal = HashSet<String>()
        for (i in 0 until arr.length()) {
            val o = arr.getJSONObject(i)
            val p = Push(o.getString("id"), o.getString("name"), o.getLong("size"), o.getString("from"), o.getLong("time"),
                Status.valueOf(o.getString("status")), loadNote(o), o.getString("pkg"), o.getLong("version"), o.getInt("session"),
                silent = o.optBoolean("silent", false),
                cancelled = o.optBoolean("cancelled", false) || o.getString("id") in cancelledIds,
                heldSince = o.optLong("heldSince", 0),
                beforeVersion = o.optLong("beforeVersion", -1),
                beforeUpdate = o.optLong("beforeUpdate", -1),
                beforeVersionName = o.optString("beforeVersionName", ""),
                targetVersionName = o.optString("targetVersionName", ""),
                terminalReplayed = o.optBoolean("terminalReplayed", false),
                installMethod = o.optString("method", ""))
            when {
                // 已取消/删除（墓碑或记录标记）：未装完的直接取消，不进安装、不等同步
                p.cancelled && p.status != Status.INSTALLED && p.status != Status.FAILED -> {
                    if (p.session >= 0) runCatching { installer.abandonSession(p.session) }
                    p.session = -1
                    fail(p, Msg(R.string.push_cancelled))
                    Diag.log("[推送] 恢复记录已取消，不安装 ${p.name} push=${p.id}")
                }
                p.status == Status.CONFIRMING || p.status == Status.QUEUED || p.status == Status.UPLOADING ->
                    fail(p, Msg(R.string.push_interrupted))
                // 安装 BB Cast 自己时，进程会在安装过程中被结束；重新启动后按已安装的版本和更新时间判断结果
                p.status == Status.WAITING || p.status == Status.INSTALLING -> try {
                    val sessionAlive = p.session >= 0 && installer.getSessionInfo(p.session) != null
                    when {
                        !sessionAlive && p.status == Status.INSTALLING ->
                            if (installedSince(p)) succeed(p, "进程重启后核对更新时间") else fail(p, Msg(R.string.push_install_unfinished))
                        !sessionAlive && !apkFile(p.id).exists() ->
                            if (installedSince(p)) succeed(p, "进程重启后核对更新时间") else fail(p, Msg(R.string.push_install_unfinished))
                        // 已提交、用户还没在系统安装确认页上选择：确认页的 Intent 随进程丢了，没法再弹出，放弃这次安装，否则后面的都排不上
                        p.status == Status.INSTALLING -> {
                            installer.abandonSession(p.session)
                            fail(p, Msg(R.string.push_install_unfinished))
                        }
                    }
                } catch (e: Exception) {
                    Diag.log("清理残留安装会话 ${p.name} 失败：$e")
                    fail(p, Msg(R.string.push_install_unfinished))
                }
                else -> {}
            }
            if ((p.status == Status.INSTALLED || p.status == Status.FAILED) &&
                o.getString("status") != Status.INSTALLED.name &&
                o.getString("status") != Status.FAILED.name) {
                recoveredTerminal.add(p.id)
            }
            list.add(p)
        }
        // 存量自愈：自身升级记录已是 INSTALLED 但终态从未成功发出
        // （旧迁移误标已上报），清去重让上线 replay 补报一次。
        for (p in list) {
            if (p.pkg == ctx.packageName && p.status == Status.INSTALLED && !p.terminalReplayed) {
                recoveredTerminal.add(p.id)
            }
        }
        if (recoveredTerminal.isNotEmpty()) {
            synchronized(reported) { recoveredTerminal.forEach { reported.remove(it) } }
        }
        if (!reportedPersisted) {
            // 旧版本无已上报落盘：历史终态记录默认已上报过，升级打开
            // 不再把全部安装记录重报一遍、日志时间也不再刷成当前秒。
            // 本次 init 刚转终态的（自升级恢复）不在此列，见 recoveredTerminal。
            synchronized(reported) {
                for (p in list) if ((p.status == Status.INSTALLED || p.status == Status.FAILED) &&
                    p.id !in recoveredTerminal) {
                    reported[p.id] = p.status.name
                }
            }
        }
        val keep = list.filter { it.status == Status.WAITING }.mapTo(HashSet()) { "${it.id}.apk" }
        val orphans = dir.listFiles()?.filter { it.name !in keep }.orEmpty()
        orphans.forEach { it.delete() }
        if (orphans.isNotEmpty()) Diag.log("[推送] 启动清理 ${orphans.size} 个无待装记录的缓存安装包")
        // 恢复的 WAITING 先扣住：离线期间服务端取消/删除的补偿要等上线重发，
        // 收到 push_sync_done 才放行，防 root 静默在补偿到达前装完。
        // 判定看 baseUrl 是否配置，不看 deviceId：连续连接失败会清
        // deviceId 转入网，若据此判未配置直接放行，正是 held 要防的
        // 离线已取消推送先装。真未配置地址（无内置未保存）没有补偿
        // 来源，直接放行。
        val waiting = list.filter { it.status == Status.WAITING }
        if (waiting.isNotEmpty()) {
            if (ServerConfig.baseUrl(ctx).isNotEmpty()) {
                val now = System.currentTimeMillis()
                waiting.forEach {
                    it.held = true
                    if (it.heldSince <= 0) it.heldSince = now
                }
                Diag.log("[推送] 恢复 ${waiting.size} 条等待安装，等待服务端同步取消/删除补偿后继续")
            } else {
                waiting.forEach { it.heldSince = 0 }
                Diag.log("[推送] 恢复 ${waiting.size} 条等待安装，未配置服务端地址，直接继续安装")
            }
        }
        save()
        // 已超时的 held 当场放弃（heldSince 持久化，重启不重置计时）；
        // 未超时的排定时检查，进程存活期间到期同样放弃。
        checkHeldTimeout()
        scheduleHeldTimeoutCheck()
        if (list.any { it.status == Status.WAITING }) commitNext()
    }

    /** 读 pushes.json：主文件解析失败回退备份（pushes.json.bak，上一次
     *  成功保存的版本）；主/备份都坏则把损坏文件改名保留现场、空起步，
     *  不用近空 list 覆盖损坏文件把墓碑/历史一并抹掉。无文件返回 null。 */
    private fun loadRecords(): JSONArray? {
        val bak = File(file.parentFile, file.name + ".bak")
        for (f in listOf(file, bak)) {
            if (!f.exists()) continue
            try {
                val text = f.readText()
                if (text.isBlank()) throw IllegalStateException("空文件")
                // 新格式 {"pushes":[...],"cancelled":[...]}；旧格式是裸 JSONArray，无墓碑
                val arr: JSONArray
                if (text.trimStart().startsWith("{")) {
                    val root = JSONObject(text)
                    arr = root.optJSONArray("pushes") ?: JSONArray()
                    val tomb = root.optJSONArray("cancelled")
                    if (tomb != null) for (i in 0 until tomb.length()) {
                        val id = tomb.optString(i)
                        if (id.isNotEmpty()) cancelledIds.add(id)
                    }
                    while (cancelledIds.size > 200) cancelledIds.remove(cancelledIds.first())
                    val rep = root.optJSONObject("reported")
                    if (rep != null) {
                        reportedPersisted = true
                        synchronized(reported) {
                            rep.keys().forEach { id -> reported[id] = rep.optString(id) }
                            while (reported.size > 200) reported.remove(reported.keys.first())
                        }
                    }
                } else {
                    arr = JSONArray(text)
                }
                if (f == bak) {
                    Diag.log("[推送] pushes.json 损坏，已从备份恢复 ${arr.length()} 条记录")
                    // 删损坏主文件：init 末尾 save 会把主文件复制成备份，
                    // 不删会用损坏内容覆盖刚恢复的好备份
                    if (file.exists()) file.delete()
                }
                return arr
            } catch (e: Exception) {
                Diag.log("[推送] 读取 ${f.name} 失败：$e")
            }
        }
        if (file.exists() || bak.exists()) {
            val stamp = System.currentTimeMillis()
            listOf(file, bak).forEach { f ->
                if (f.exists()) runCatching { f.renameTo(File(f.parentFile, f.name + ".corrupt-" + stamp)) }
            }
            Diag.log("[推送] pushes.json 与备份均损坏，已改名保留现场，记录空起步")
        }
        return null
    }

    private val heldHandler = Handler(Looper.getMainLooper())
    private val heldTimeoutRunnable = Runnable {
        checkHeldTimeout()
        scheduleHeldTimeoutCheck()
    }

    /** 按最近一条 held 的到期时间排下一次检查（最长 1 小时一查，
     *  防系统时钟跳变让定时器睡过头；无 held 不排）。 */
    @Synchronized
    private fun scheduleHeldTimeoutCheck() {
        heldHandler.removeCallbacks(heldTimeoutRunnable)
        val next = list.filter { it.held && it.status == Status.WAITING && it.heldSince > 0 }
            .minOfOrNull { it.heldSince + HELD_TIMEOUT_MS } ?: return
        val delay = (next - System.currentTimeMillis()).coerceIn(1000L, 60L * 60 * 1000)
        heldHandler.postDelayed(heldTimeoutRunnable, delay)
    }

    /** held 超时放弃：超过 HELD_TIMEOUT 未同步的恢复 WAITING 判失败
     *  （不自动放行安装），删缓存包并推进队列；上线后状态补报服务端。 */
    @Synchronized
    private fun checkHeldTimeout() {
        val now = System.currentTimeMillis()
        val expired = list.filter {
            it.held && it.status == Status.WAITING && it.heldSince > 0 && now - it.heldSince >= HELD_TIMEOUT_MS
        }
        if (expired.isEmpty()) return
        expired.forEach {
            it.held = false
            it.heldSince = 0
            fail(it, Msg(R.string.push_held_timeout))
            Diag.log("[推送] 等待服务端同步超时，已放弃安装 ${it.name} push=${it.id}，可重新推送")
        }
        changed()
        commitNext()
    }

    /** 服务端上线补偿发完（push_sync_done）：释放 init 扣住的恢复 WAITING 并推进队列 */
    @Synchronized
    fun releaseRecovered() {
        val released = list.count { it.held && it.status == Status.WAITING }
        list.forEach { it.held = false; it.heldSince = 0 }
        if (released > 0) {
            Diag.log("[推送] 服务端推送同步完成，释放 $released 条恢复的等待安装")
            commitNext()
        }
    }

    /** 最新的 20 条，附带“能否打开”；备注按 ctx 的语言 */
    @Synchronized
    fun views(ctx: Context): List<View> = list.take(20).map { p ->
        var note = p.note
        var action = Action.NONE
        when (p.status) {
            Status.WAITING -> if (p.held) note = Msg(R.string.push_held_waiting_sync)
            Status.UPLOADING -> note = Msg(R.string.push_uploading, (p.received * 100 / p.size).toInt())
            Status.INSTALLING -> if (p.session in confirms || (p.session < 0 && apkFile(p.id).exists())) action = Action.INSTALL
            Status.INSTALLED -> when {
                installedVersion(p.pkg) == null -> note = Msg(R.string.push_uninstalled)
                launchIntent(p.pkg) == null -> { action = Action.NO_LAUNCHER; note = Msg(R.string.push_no_launcher) }
                else -> action = Action.OPEN
            }
            else -> {}
        }
        View(p.id, p.name, p.size, p.from, p.time, p.status, note.text(ctx), action, p.held && p.status == Status.WAITING, p.installMethod)
    }

    /** 为一批文件请求设备确认，最多等 60 秒（倒计时在弹窗里）。files：文件名 → 大小 */
    suspend fun request(files: List<Pair<String, Long>>, device: Auth.Device): Request {
        val total = files.sumOf { it.second }
        // 先写到缓存，再复制进安装会话，最多同时占两份空间
        val free = dir.usableSpace
        if (free < total * 2) return Request.Refused(Msg(R.string.push_no_space, Ui.mb(total * 2), Ui.mb(free)))
        val a11y: BbAccessibilityService
        val batch: List<Push>
        synchronized(this) {
            // 推送前要在设备上确认，弹不出确认就不接收
            a11y = BbAccessibilityService.instance ?: return Request.Refused(Msg(R.string.push_paused_a11y))
            if (confirming) return Request.Refused(Msg(R.string.push_busy))
            confirming = true
            val now = System.currentTimeMillis()
            batch = files.map { (name, size) -> Push(UUID.randomUUID().toString(), name, size, device.name, now, Status.CONFIRMING, Msg(R.string.push_waiting_tv), token = device.token) }
            list.addAll(0, batch.reversed())
            changed()
        }
        var accepted: Boolean? = null
        try {
            val ctx = Lang.ctx(app, Lang.app(app))
            val title = if (files.size == 1) ctx.getString(R.string.push_prompt_one, files[0].first) else ctx.getString(R.string.push_prompt_many, files.size)
            accepted = a11y.prompt(R.drawable.ic_pkg, Ui.INDIGO, title, ctx.getString(R.string.push_prompt_sub, Ui.mb(total), device.name),
                ctx.getString(R.string.push_prompt_accept))
        } finally {
            synchronized(this) {
                confirming = false
                if (accepted == null) {
                    for (p in batch) fail(p, Msg(R.string.push_interrupted))
                    changed()
                }
            }
        }
        if (accepted == null) return Request.Refused(Msg(R.string.push_paused_a11y))
        synchronized(this) {
            for (p in batch) { if (accepted) { p.status = Status.QUEUED; p.note = Msg(R.string.push_queued) } else fail(p, Msg(R.string.push_refused)) }
            changed()
        }
        Diag.log("推送 ${files.size} 个文件（${device.name}）：${if (accepted) "设备已接收" else "设备已拒绝"}")
        return if (accepted) Request.Accepted(batch.map { it.id }) else Request.Refused(Msg(R.string.push_refused))
    }

    /** 接收已下载并校验过 sha256 的文件并交给系统安装；返回 null 表示已提交安装，否则是失败原因 */
    fun receiveFile(id: String, token: String, src: File): Msg? {
        val p = synchronized(this) {
            val p = list.firstOrNull { it.id == id && it.token == token && it.status == Status.QUEUED } ?: return Msg(R.string.push_not_confirmed)
            p.status = Status.UPLOADING
            changed()
            p
        }
        val f = apkFile(id)
        try {
            src.copyTo(f, overwrite = true)
            p.received = f.length()
            if (p.received != p.size) throw IOException("只收到 ${p.received} / ${p.size} 字节")
        } catch (e: IOException) {
            f.delete()
            Diag.log("接收 ${p.name} 失败：$e")
            return finish(p, Msg(if (e.message.orEmpty().contains("ENOSPC")) R.string.push_storage_full else R.string.push_interrupted))
        }
        val info = app.packageManager.getPackageArchiveInfo(f.path, 0) ?: run {
            f.delete()
            return finish(p, Msg(R.string.push_not_apk))
        }
        synchronized(this) {
            if (p.cancelled || p.status == Status.FAILED) {
                f.delete()
                return p.note
            }
            p.pkg = info.packageName
            p.version = if (Build.VERSION.SDK_INT >= 28) info.longVersionCode else info.versionCode.toLong()
            p.beforeVersion = installedVersion(p.pkg) ?: -1
            p.beforeUpdate = installedUpdateTime(p.pkg) ?: -1L
            p.beforeVersionName = installedVersionName(p.pkg) ?: ""
            p.targetVersionName = info.versionName ?: ""
            p.status = Status.WAITING
            p.note = Msg(R.string.push_waiting_install_queue)
            report(p, "WAITING")
            commitNext()
            if (p.status == Status.FAILED) return p.note
        }
        val cur = installedVersion(p.pkg)
        val target = if (Build.VERSION.SDK_INT >= 28) info.longVersionCode else info.versionCode.toLong()
        if (cur != null && cur == target) {
            // 同版本码不等于本次已安装：必须真走安装通道重装，以真实结果为准，
            // 不能拿已装同版本冒充本次成功（ADB 未授权时曾误报 ADB 成功）
            Diag.log("[推送] 已接收 ${p.name}（${p.pkg} ${info.versionName}，已是目标版本码 $target，本次同版本重装，以真实安装结果为准）")
        } else {
            Diag.log("[推送] 已接收 ${p.name}（${p.pkg} ${info.versionName}，已装版本码 ${cur ?: "无"} -> $target），交给系统安装")
        }
        if (p.pkg == app.packageName) {
            Diag.log(if (cur != null && cur == target)
                "[推送] 这是客户端自身同版本重装，真安装完成后进程会被系统重启，新版本启动后继续上报"
            else "[推送] 这是客户端自身升级，安装完成后进程会被系统重启，新版本启动后继续上报")
        }
        return null
    }

    /** 中心化模式：ArtifactPuller 下载并校验完一个制品后调用，建记录并安装 */
    fun acceptDownloaded(id: String, name: String, from: String, src: File, silent: Boolean = false): Msg? {
        val p = Push(id, name, src.length(), from, System.currentTimeMillis(), Status.QUEUED, Msg(R.string.push_queued), token = "", silent = silent)
        synchronized(this) {
            // 取消帧在下载完成与建记录之间到达：墓碑命中直接放弃，不进安装
            if (id in cancelledIds) {
                Diag.log("[推送] 已被取消，下载完成也不进安装 $name push=$id")
                return Msg(R.string.push_cancelled)
            }
            list.add(0, p)
            changed()
        }
        Diag.log("[推送] 已接收安装包 $name（${src.length() / 1024}KB），开始安装 push=$id")
        return receiveFile(id, "", src)
    }

    /** 服务重连或进程重启后，把本机仍处于进行中的状态补报给服务端，避免网页一直停在“排队中”。 */
    @Synchronized
    internal fun replayStatuses() {
        for (p in list) {
            when (p.status) {
                Status.WAITING -> report(p, "WAITING")
                Status.INSTALLING -> report(p, "INSTALLING")
                Status.INSTALLED -> report(p, "INSTALLED")
                Status.FAILED -> report(p, "FAILED", Lang.log(p.note))
                else -> {}
            }
        }
    }

    private fun finish(p: Push, reason: Msg): Msg {
        Diag.log("推送 ${p.name} 失败：${Lang.log(reason)}")
        synchronized(this) {
            // 网页先点了“取消”，保留“已取消”
            if (p.status != Status.FAILED) fail(p, reason)
            changed()
        }
        return reason
    }

    /** 部分定制 ROM（如小米设备 Android 14）阉割了 PackageInstaller 的 CONFIRM_INSTALL Activity，需回退 ACTION_VIEW */
    private fun canConfirmSession(): Boolean =
        !sessionConfirmBroken && app.packageManager.resolveActivity(Intent(ACTION_CONFIRM_INSTALL), 0) != null

    /**
     * 同一时间只让系统确认一个安装：两个会话同时提交时，系统安装确认页只弹出一个，另一个一直等不到结果（模拟器实测）。
     * 上一个有了结果再提交下一个。
     */
    @Synchronized
    private fun commitNext() {
        // 静默安装线程还没结束（哪怕记录已被删除/clear 移出 list）：等它 finally 收尾再推进，不并行双 root
        if (silentInstallRunning > 0) { changed(); return }
        var installing = list.firstOrNull { it.status == Status.INSTALLING }
        while (installing == null) {
            // held 是重启恢复、等服务端同步补偿的 WAITING，不启动；新到的非 held 不受其阻塞
            val next = list.lastOrNull { it.status == Status.WAITING && !it.held } ?: break
            if (next.cancelled) { fail(next, Msg(R.string.push_cancelled)); continue }
            if (next.silent || Root.isGranted(app) || canSelfUpdateWithoutUserAction(next) || (Build.VERSION.SDK_INT >= 24 && Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL) && Adb.isAuthorized(app))) {
                // 静默安装：网页勾选，或 root/ADB 已授权时自动静默（有静默能力还弹窗不合理）；
                // 后台执行，不再走系统安装确认页。静默实际不可用时 runSilentInstall 回退弹窗
                // 并武装无障碍自动确认兜底。
                next.status = Status.INSTALLING
                next.note = Msg(R.string.push_silent_installing)
                report(next, "INSTALLING")
                installing = next
                // 线程启动前先占串行门：runSilentInstall 内部的 commitNext 被门挡住，
                // 由 finally 减计数后再 commitNext 推进，不丢推进也不并行。
                // startSilentSession 提交会话后记录仍 INSTALLING，finally 的 commitNext
                // 见 INSTALLING 不重复启动，等会话回调推进。
                silentInstallRunning++
                try {
                    thread {
                        try { runSilentInstall(next) } finally {
                            synchronized(this@Pushes) { silentInstallRunning-- }
                            commitNext()
                        }
                    }
                } catch (e: Exception) {
                    silentInstallRunning--
                    installing = null
                    Diag.log("[推送] 静默安装线程启动失败 ${next.name}：$e")
                    fail(next, Msg(R.string.push_install_failed, "${e.message}"))
                    continue
                }
                break
            }
            try {
                if (canConfirmSession()) {
                    val installer = app.packageManager.packageInstaller
                    if (next.session < 0) {
                        val f = apkFile(next.id)
                        val params = PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL).apply {
                            setAppPackageName(next.pkg)
                            setSize(f.length())
                        }
                        val sid = installer.createSession(params)
                        next.session = sid
                        installer.openSession(sid).use { s -> s.openWrite("base.apk", 0, f.length()).use { out -> f.inputStream().use { it.copyTo(out) } } }
                    }
                    // 写包期间被取消：会话已 abandon，不得再 commit 拉起确认页
                    if (next.cancelled) {
                        runCatching { installer.abandonSession(next.session) }
                        next.session = -1
                        fail(next, Msg(R.string.push_cancelled))
                        continue
                    }
                    val pending = PendingIntent.getBroadcast(app, next.session, Intent(app, InstallReceiver::class.java), PendingIntent.FLAG_MUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
                    installer.openSession(next.session).use { it.commit(pending.intentSender) }
                    next.status = Status.INSTALLING
                    next.note = Msg(R.string.push_waiting_confirm)
                    report(next, "INSTALLING")
                    installing = next
                } else {
                    Diag.log("系统无 CONFIRM_INSTALL 处理者，改走兼容安装入口：${next.name}")
                    if (startViewInstall(next)) installing = next
                }
            } catch (e: Exception) {
                Diag.log("提交等待中的安装 ${next.name} 失败：$e")
                if (next.session >= 0) try { app.packageManager.packageInstaller.abandonSession(next.session) } catch (_: Exception) {}
                next.session = -1
                val msg = if (e.message.orEmpty().contains("ENOSPC")) Msg(R.string.push_storage_full) else Msg(R.string.push_install_failed, "${e.message}")
                fail(next, msg)
            }
        }
        // 用户在安装确认页按了主页键：系统不会回传结果，后面的一直排着（模拟器实测）。有新的排上来时把那个确认页再弹出来
        // held 的恢复 WAITING 还没放行，不算排队中，不触发重弹
        val hasWaiting = list.any { it.status == Status.WAITING && !it.held }
        if (hasWaiting && installing != null && BbAccessibilityService.instance != null &&
            BbAccessibilityService.instance?.foregroundPackage?.contains("installer", ignoreCase = true) != true) {
            val confirm = confirms[installing.session]
            if (confirm != null) {
                Diag.log("${installing.name} 的安装确认页已被关掉，重新弹出")
                startConfirmActivity(installing, confirm)
            } else if (installing.session < 0 && apkFile(installing.id).exists() && SystemClock.elapsedRealtime() - installing.viewShownAt > 2000L) {
                Diag.log("${installing.name} 的兼容安装确认页已被关掉，重新弹出")
                startViewInstall(installing)
            }
        }
        changed()
    }

    /** 单通道尝试结果：reason=null 成功；attempted=false 表示通道未真正执行
     *  （未授权/看门狗关/无 su），此时绝不能用已装版本判定本次成功。 */
    private class ChannelResult(val reason: String?, val attempted: Boolean)

    /** 本次尝试期间目标版本真装上：版本对上且 lastUpdateTime 比尝试前推进。
     *  同版本重装靠更新时间区分；尝试前就已装同版本不算本次成功。 */
    private fun installedDuring(p: Push, sinceUpdate: Long): Boolean =
        installedVersion(p.pkg) == p.version && (installedUpdateTime(p.pkg) ?: 0L) > sinceUpdate

    /** 静默安装：自身免确认（12+）→ ADB → 无障碍自动确认弹窗 → root →
     *  系统 INSTALL_PACKAGES 权限 → 手动弹窗。未授权通道明确跳过记真实
     *  原因；成功只认通道真实结果（pm Success/会话回调/本次更新时间推进），
     *  已装同版本码不冒充本次安装成功。各通道等待期间打阶段心跳，
     *  卡住能从诊断日志看出卡在哪个通道、哪个阶段。 */
    private fun runSilentInstall(p: Push) {
        val f = apkFile(p.id)
        if (p.cancelled) { commitNext(); return }
        val startUpdate = installedUpdateTime(p.pkg) ?: -1L
        try {
            if (!f.exists()) throw IOException("安装包不存在")
            Diag.log("[推送] 静默安装链开始 ${p.name}（包=${p.pkg}，目标版本=${p.version}，" +
                "大小=${f.length()} 字节，顺序=自身免确认→ADB→无障碍→root→弹窗，" +
                "看门狗=${if (Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL)) "开" else "关"}，" +
                "ADB=${if (Adb.isAuthorized(app)) "已授权" else "未授权"}，" +
                "无障碍=${if (BbAccessibilityService.instance != null) "已绑定" else "未绑定"}，" +
                "root=${if (Root.isGranted(app)) "已授权" else "未授权"}）")
            if (canSelfUpdateWithoutUserAction(p) && !p.selfNoActionTried) {
                p.selfNoActionTried = true
                setInstallMethod(p, "self_no_action")
                Diag.log("[推送] 静默安装阶段：提交自身免确认会话 ${p.name}，等待系统会话回调")
                startSilentSession(p); return
            }
            if (Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL) && Adb.isAuthorized(app)) {
                setInstallMethod(p, "adb")
            }
            val adb = tryAdbInstall(p, f, startUpdate)
            if (p.cancelled) { commitNext(); return }
            if (adb.reason != null && !adb.attempted) {
                Diag.log("[推送] ${adb.reason}，跳过 ADB 静默安装，改走无障碍/root/系统安装 ${p.name}")
            }
            // ADB 真尝试后断开可能已装上（自身升级进程被杀、连接先断）：
            // 只认本次尝试期间更新时间推进，同版本预装不算
            if (adb.reason != null && adb.attempted && installedDuring(p, startUpdate)) {
                Diag.log("[推送] ADB 静默安装结果不明，但目标版本已在本次尝试期间装上（更新时间已变化） ${p.name}")
                succeed(p, "ADB", "adb"); commitNext(); return
            }
            if (adb.reason == null) {
                if (installedVersion(p.pkg) == p.version) {
                    succeed(p, "ADB", "adb"); commitNext(); return
                }
                throw IOException("ADB pm install 未安装目标版本（期望 ${p.version}，实际 ${installedVersion(p.pkg)}）")
            }
            // 无障碍阶段：已绑定且看门狗开时先拉弹窗自动确认。root 已授权
            // 时同步等待无障碍结果（武装到期未确认才退 root，不能无障碍
            // 点不到就永远跳过 root）；root 未授权时保持原异步弹窗兜底，
            // 不占静默队列等手动确认。
            if (BbAccessibilityService.instance != null &&
                Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL) && Root.isGranted(app)) {
                Diag.log("[推送] 静默安装阶段：ADB 未成功，进入无障碍自动确认 ${p.name}（未确认到期后退 root）")
                if (waitAccessibilityInstall(p, startUpdate)) { commitNext(); return }
                if (p.cancelled) { commitNext(); return }
                Diag.log("[推送] 静默安装阶段：无障碍未确认安装，退 root 静默 ${p.name}")
            }
            val root = if (BbAccessibilityService.instance != null &&
                Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL) && !Root.isGranted(app)) {
                ChannelResult("无障碍自动确认优先于 root（root 未授权）", attempted = false)
            } else {
                if (Root.isGranted(app)) setInstallMethod(p, "root")
                tryRootInstall(p, f, startUpdate)
            }
            if (p.cancelled) { commitNext(); return }
            if (root.reason != null && !root.attempted) {
                Diag.log("[推送] ${root.reason}，跳过 root 静默安装，改走系统安装 ${p.name}")
            }
            if (root.reason != null && root.attempted && installedDuring(p, startUpdate)) {
                Diag.log("[推送] root 静默安装结果不明，但目标版本已在本次尝试期间装上（更新时间已变化） ${p.name}")
                succeed(p, "root", "root"); commitNext(); return
            }
            if (root.reason == null) {
                if (installedVersion(p.pkg) == p.version) {
                    succeed(p, "root", "root"); commitNext(); return
                }
                throw IOException("root pm install 未安装目标版本（期望 ${p.version}，实际 ${installedVersion(p.pkg)}）")
            }
            if (app.checkSelfPermission(android.Manifest.permission.INSTALL_PACKAGES) == PackageManager.PERMISSION_GRANTED) {
                setInstallMethod(p, "system_silent")
                Diag.log("[推送] 静默安装阶段：提交系统静默会话 ${p.name}，等待系统会话回调")
                startSilentSession(p)
                return
            }
            // 各通道报真实原因，不能把未授权/未 root 误导成已尝试失败
            throw IOException(listOfNotNull(adb.reason, root.reason).joinToString("；"))
        } catch (e: Exception) {
            if (p.cancelled) { commitNext(); return }
            if (installedDuring(p, startUpdate)) {
                Diag.log("[推送] 静默安装异常，但目标版本已在本次尝试期间装上（更新时间已变化） ${p.name}")
                if (p.installMethod.isEmpty()) setInstallMethod(p, "silent")
                succeed(p, "静默通道"); commitNext(); return
            }
            val reason = e.message ?: "未知错误"
            Diag.log("[推送] 静默安装未成功 ${p.name}：$reason，回退系统安装（无障碍自动确认，再不行悬浮窗交互手动确认）")
            // 静默不可用时不能直接失败结束，回退到系统安装确认页，并把原因展示给用户
            if (startViewInstall(p, force = true)) {
                p.note = Msg(R.string.push_silent_fallback, reason)
                report(p, "INSTALLING")
            }
            commitNext()
        }
    }

    /**
     * 无障碍自动确认阶段（root 已授权时同步等待）：拉起安装弹窗并武装，
     * 每 2 秒检测实际装上/终态，每 15 秒打阶段心跳（是否识别弹窗、
     * 是否已确认、前台包、最近未命中摘要）。返回 true=已装上或已终态
     * （不再走 root）；false=武装到期仍未确认，调用方关弹窗退 root。
     * 已确认后只等实际装上/终态，不退 root 与系统安装并发抢 pm。
     */
    private fun waitAccessibilityInstall(p: Push, startUpdate: Long): Boolean {
        if (!startViewInstall(p, force = true)) return true
        val startedAt = System.currentTimeMillis()
        var lastHeartbeatAt = startedAt
        var confirmedSeen = false
        while (!p.cancelled) {
            if (installedDuring(p, startUpdate)) {
                val via = if (p.installMethod == "accessibility") "无障碍自动确认" else "弹窗手动确认"
                Diag.log("[推送] 无障碍阶段已检测到目标版本装上 ${p.name}（方式=$via）")
                succeed(p, via)
                return true
            }
            synchronized(this) {
                if (p.status == Status.INSTALLED || p.status == Status.FAILED) return true
            }
            val state = BbAccessibilityService.installArmState(p.pkg)
            if (state?.confirmed == true) confirmedSeen = true
            if (state == null || !state.armed) {
                if (confirmedSeen) {
                    // 已确认但武装已解除（完成页监听到期）：继续等实际
                    // 装上/终态，心跳会说明，不与系统安装并发退 root。
                } else {
                    Diag.log("[推送] 无障碍阶段结束：武装到期未确认 ${p.name}" +
                        "（已识别弹窗=${state?.matched == true}，前台=" +
                        (BbAccessibilityService.instance?.foregroundPackage?.ifEmpty { "未知" } ?: "无障碍未绑定") +
                        (state?.missSummary?.takeIf { it.isNotEmpty() }?.let { "，最近扫描=$it" } ?: "") + "）")
                    BbAccessibilityService.disarmInstallAutoClick(p.pkg)
                    val label = installLabel(p)
                    if (BbAccessibilityService.dismissInstallConfirm(label, p.pkg)) {
                        Diag.log("[推送] 无障碍阶段已关闭未确认的安装弹窗，准备退 root ${p.name}")
                    } else {
                        Diag.log("[推送] 无障碍阶段未关掉安装弹窗（可能未出现/不在前台），仍退 root ${p.name}")
                    }
                    return false
                }
            }
            val now = System.currentTimeMillis()
            if (now - lastHeartbeatAt >= 15_000L) {
                lastHeartbeatAt = now
                Diag.log("[推送] 无障碍自动确认进行中 ${p.name}：阶段=" +
                    when {
                        confirmedSeen -> "已点确认，等待系统安装结果"
                        state?.matched == true -> "已识别安装弹窗，等待点中确认"
                        else -> "等待安装弹窗出现/识别"
                    } +
                    "，前台=" + (BbAccessibilityService.instance?.foregroundPackage?.ifEmpty { "未知" } ?: "无障碍未绑定") +
                    "，已等待 ${(now - startedAt) / 1000} 秒" +
                    (state?.missSummary?.takeIf { it.isNotEmpty() }?.let { "，最近扫描=$it" } ?: ""))
            }
            try { Thread.sleep(2_000) } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
                return true
            }
        }
        return true
    }

    /** root 静默只认已授权：未授权不执行 su 弹授权框（手动 Root 项才弹） */
    internal fun rootGranted(ctx: Context = app): Boolean = Root.isGranted(ctx)

    /**
     * root 静默安装，成功返回 null，失败返回真实原因（供回退文案展示，
     * 不能把 pm 失败误报成「设备未 root」）。
     *
     * 首选 stdin 流式喂 pm（pm install -r -S <size>）：系统安装服务自己建
     * staging 文件、上下文正确。旧做法 su 落 /data/local/tmp 再 pm install <path>，
     * 临时文件带 root 域（如 Magisk）SELinux 上下文，安装服务 rename 进
     * /data/app 后 restorecon 被拒，报 INSTALL_FAILED_MEDIA_UNAVAILABLE:
     * Failed to restorecon——root 明明已授权也装不上。
     * 老 ROM 的 pm 不认 stdin 形式时回退临时文件，并先 restorecon/chcon 成
     * shell_data_file、chown shell，与 adb push 的文件同口径再 pm install。
     */
    /**
     * root 静默升级自身时，pm install 会杀掉本进程，MY_PACKAGE_REPLACED
     * 广播拉起前台服务又可能被 Android 12+ 后台启动限制拦下，升级完
     * 客户端不回来。安装前先以 root 脱离进程组起一个延迟拉起助手：
     * 每 5 秒以 root `am start-foreground-service` 拉 AgentService 共
     * 3 分钟（已在跑时重复 start 无害），进程被杀/广播被拦都能回来。
     * 保活看门狗关时不拉（与 BootReceiver 同口径，用户手动打开仍正常）。
     * 助手 stdin 接 /dev/null，不吞喂给 pm 的 APK 流。
     */
    private fun withSelfRestart(p: Push, script: String): String {
        val helper = selfRestartHelper(p, "root") ?: return script
        return "(setsid sh -c '$helper' >/dev/null 2>&1 </dev/null || " +
            "nohup sh -c '$helper' >/dev/null 2>&1 </dev/null) & $script"
    }

    /** 自升级延迟拉起助手脚本；非自身升级/保活关返回 null（保活关明说日志）。 */
    private fun selfRestartHelper(p: Push, via: String): String? {
        if (p.pkg != app.packageName) return null
        if (!Watchdogs.enabled(app, Watchdogs.KEEP_ALIVE)) {
            // 保活关=真关的既定语义，但必须明说，否则升级完不回来
            // 看起来像拉起机制坏了，诊断日志里无从区分。
            Diag.log("[推送] $via 静默升级自身，但保活看门狗已关闭，不安排自动拉起")
            return null
        }
        val component = "${app.packageName}/.AgentService"
        // 界面兜底恒拉已导出的主页：计算器页 exported=false，
        // ADB shell 助手直拉它被 SecurityException（not exported）
        // 拒绝；主页收到 req_perm 后按计算器开关落点内部转发
        // 计算器页内弹采集授权，关/已解锁留主页，落点语义不变
        val activity = "${app.packageName}/.MainActivity"
        // 每 5 秒拉一次共 3 分钟：49MB 包 pm 安装+进程替换可能超过
        // 原 1 分钟窗口，窗口内装完才拉得回来。FGS 拉起失败（ROM 拦
        // 后台 FGS/非导出服务）时兜底拉一次落点页（主页启动即拉
        // AgentService，计算器页内弹授权），只拉一次避免界面反复跳前台。
        // 带覆盖升级标记：MY_PACKAGE_REPLACED 广播被拦时，助手拉起的 Agent
        // 仍能排屏幕采集自动授权任务（自身升级是允许自动确认的来源之一）。
        // 界面兜底同理带 req_perm+自动标记，直接弹授权并自动确认。
        // 失败阻止采集：助手先只拉 Agent 不带覆盖升级标记；查到目标版本
        // 真正装上后才带标记触发采集。pm 失败/取消版本不变，永不弹采集框；
        // 同版本重装无法靠版本区分，靠 MY_PACKAGE_REPLACED 广播触发。
        val target = p.version
        val before = p.beforeVersion
        val helper = "i=0; act=0; sent=0; while [ \$i -lt 36 ]; do sleep 5; " +
            "cur=\$(dumpsys package ${app.packageName} 2>/dev/null | grep -m1 versionCode= | sed 's/.*versionCode=\\([0-9]*\\).*/\\1/'); " +
            "if [ \$sent -eq 0 ] && [ \"$target\" != \"$before\" ] && [ \"\$cur\" = \"$target\" ]; then " +
            "am start-foreground-service --user 0 -n $component " +
            "--es ${AgentService.EXTRA_SCREEN_CONSENT_SOURCE} 覆盖升级 >/dev/null 2>&1 || " +
            "am startservice --user 0 -n $component " +
            "--es ${AgentService.EXTRA_SCREEN_CONSENT_SOURCE} 覆盖升级 >/dev/null 2>&1 || " +
            "{ [ \$act -eq 0 ] && am start --user 0 -n $activity " +
            "--es req_perm screen --ez screen_consent_auto true --ez screen_consent_retreat true >/dev/null 2>&1; act=1; }; sent=1; " +
            "else am start-foreground-service --user 0 -n $component >/dev/null 2>&1 || " +
            "am startservice --user 0 -n $component >/dev/null 2>&1; fi; " +
            "i=\$((i+1)); done"
        Diag.log("[推送] $via 静默升级自身，已安排升级后自动拉起 Agent")
        return helper
    }

    /**
     * ADB 静默安装，成功返回 null，失败返回真实原因。只在 ADB 真授权时
     * 尝试（开关开/已配对不算）：未授权连接会弹授权框堵队列，直接跳过
     * 交 root/弹窗。自升级先经 shell 脱离进程组起拉起助手（pm install
     * 杀本进程后助手仍在），再流式喂包。
     */
    private fun tryAdbInstall(p: Push, f: File, startUpdate: Long): ChannelResult {
        // pm install -S 流式喂包 Android 7+ 才有；低版本跳过走 root/弹窗无障碍兜底
        if (Build.VERSION.SDK_INT < 24) return ChannelResult("Android 7 以下不支持 ADB 流式静默安装", attempted = false)
        if (!Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL)) return ChannelResult("ADB/无障碍静默安装看门狗已关闭", attempted = false)
        if (!Adb.isAuthorized(app)) return ChannelResult("ADB 未授权", attempted = false)
        return try {
            // 授权证据可能已过期（系统侧撤销）：先短超时验活，失败快速回退，
            // 不让授权弹窗堵安装队列 30/180 秒；验活成功后握手必快。
            Adb.verifyForInstall(app)
            if (p.cancelled) return ChannelResult("已取消", attempted = false)
            selfRestartHelper(p, "ADB")?.let { helper ->
                Adb.exec(app, "(setsid sh -c '$helper' >/dev/null 2>&1 </dev/null || " +
                    "nohup sh -c '$helper' >/dev/null 2>&1 </dev/null) & echo ok")
            }
            // 断连重试前先判本次是否已装上（更新时间推进），已装不重复装
            val r = Adb.installApk(app, f, { p.cancelled }) { installedDuring(p, startUpdate) }
            Diag.log("[推送] ADB 静默安装输出：${r.output.trim().take(500)}")
            if (r.exitCode == 0 && r.output.contains("Success", ignoreCase = true)) ChannelResult(null, attempted = true)
            else ChannelResult(r.output.lineSequence().map { it.trim() }
                .firstOrNull { it.contains("Failure", ignoreCase = true) }
                ?.let { "ADB 静默安装失败：$it" }
                ?: "ADB 静默安装失败：${r.output.trim().take(200).ifEmpty { "无输出" }}", attempted = true)
        } catch (e: Exception) {
            Diag.log("[推送] ADB 静默安装不可用：${e.message}")
            ChannelResult("ADB 静默安装不可用：${e.message ?: "连接失败"}", attempted = true)
        }
    }

    private fun tryRootInstall(p: Push, f: File, startUpdate: Long): ChannelResult {
        if (!Root.isGranted(app)) return ChannelResult(
            if (Root.suPresent()) "Root 未授权，跳过静默安装（不弹授权框）"
            else "设备未 root（未检测到 su）且无系统安装权限", attempted = false)
        Diag.log("[推送] root 静默安装开始 ${p.name}（stdin 流式 pm install -S，${f.length()} 字节）")
        var result = runRootInstallScript(p, f, withSelfRestart(p, "pm install -r -S ${f.length()}"), startUpdate, "stdin")
        if (result.ok) return ChannelResult(null, attempted = true)
        val out = result.out
        val stdinUnsupported = result.finished && !p.cancelled && listOf(
            "restorecon", "MEDIA_UNAVAILABLE", "unknown option", "must specify",
            "usage:", "invalid option", "stdin",
        ).any { out.contains(it, ignoreCase = true) }
        if (stdinUnsupported) {
            Diag.log("[推送] root stdin 安装不被接受，回退临时文件方式 ${p.name}")
            val safe = f.nameWithoutExtension.replace(Regex("[^A-Za-z0-9._-]"), "_")
            val tmp = "/data/local/tmp/bbcast-push-$safe.apk"
            val script = "cat > $tmp && chmod 644 $tmp && chown 2000:2000 $tmp; " +
                "restorecon $tmp 2>/dev/null; chcon u:object_r:shell_data_file:s0 $tmp 2>/dev/null; " +
                "pm install -r $tmp; rc=\$?; rm -f $tmp; exit \$rc"
            result = runRootInstallScript(p, f, withSelfRestart(p, script), startUpdate, "临时文件")
            if (result.ok) return ChannelResult(null, attempted = true)
        }
        return ChannelResult(result.reason, attempted = true)
    }

    private class RootInstallResult(val ok: Boolean, val finished: Boolean, val out: String, val reason: String)

    /**
     * 跑一条 su 安装脚本：APK 经 stdin 喂入（pm -S 直读，或 cat 落临时文件）。
     * 不按时间判定：等待期间每 500ms 检测实际装上（版本+更新时间推进）
     * 记成功证据并等 pm 自然退出释放安装锁（不强杀），每 15 秒打阶段心跳（已喂/总字节、输出字节、已等待与
     * 无进展秒数），卡在 su 未消费、pm 慢安装还是无输出能直接看出；
     * 原 180 秒强杀会在大包慢装时误杀回退弹窗。取消靠销毁进程打断。
     */
    private fun runRootInstallScript(
        p: Push,
        f: File,
        script: String,
        startUpdate: Long,
        mode: String,
    ): RootInstallResult = try {
        // su 候选逐个启动：残桩/不可执行的 su 起不来时回退下一候选（含 PATH su），
        // 不能让一个坏路径挡住可用 su。进程一旦起来就不再换候选，避免重复喂包/弹窗。
        var started: Process? = null
        var startError: Exception? = null
        for (cmd in Root.suCommands()) {
            try {
                started = ProcessBuilder(cmd, "-c", script).redirectErrorStream(true).start()
                Diag.log("[推送] root 静默安装阶段：su 已启动（$cmd，方式=$mode）${p.name}")
                break
            } catch (e: Exception) {
                startError = e
                Diag.log("[推送] root su 启动失败（$cmd）：${e.message}，尝试下一候选")
            }
        }
        val proc = started ?: throw (startError ?: IOException("su 不可用"))
        p.rootProc = proc
        if (p.cancelled) proc.destroy()
        val total = f.length()
        val fed = java.util.concurrent.atomic.AtomicLong(0)
        val outBytes = java.util.concurrent.atomic.AtomicLong(0)
        val startedAt = System.currentTimeMillis()
        val lastProgressAt = java.util.concurrent.atomic.AtomicLong(startedAt)
        val writerDone = java.util.concurrent.atomic.AtomicBoolean(false)
        val writer = thread {
            try {
                proc.outputStream.use { out ->
                    f.inputStream().use { input ->
                        val buf = ByteArray(32 * 1024)
                        while (true) {
                            val n = input.read(buf)
                            if (n < 0) break
                            if (n == 0) continue
                            out.write(buf, 0, n)
                            out.flush()
                            fed.addAndGet(n.toLong())
                            lastProgressAt.set(System.currentTimeMillis())
                        }
                    }
                }
            } catch (_: Exception) {
                // su 被拒/进程被销毁时 stdin 已关闭，失败原因看输出
            } finally {
                writerDone.set(true)
            }
        }
        val outBuf = StringBuilder()
        val reader = thread {
            try {
                proc.inputStream.bufferedReader().forEachLine { line ->
                    synchronized(outBuf) { outBuf.appendLine(line) }
                    outBytes.addAndGet(line.length.toLong() + 1)
                    lastProgressAt.set(System.currentTimeMillis())
                }
            } catch (_: Exception) {}
        }
        var finished = false
        var detected = false
        var lastHeartbeatAt = startedAt
        while (!finished) {
            finished = ProcWait.await(proc, 500)
            if (finished) break
            if (p.cancelled) {
                Diag.log("[推送] root 静默安装已取消（方式=$mode，已喂 ${fed.get()}/$total 字节、" +
                    "输出 ${outBytes.get()} 字节），销毁 su 进程 ${p.name}")
                ProcWait.destroyForcibly(proc)
                finished = ProcWait.await(proc, 2_000)
                break
            }
            // 检测到装上只记成功证据，不强杀 su/pm：安卓 9 包可见时
            // dexopt/PMS 安装锁可能未释放，杀 pm 后立刻装下一包会让
            // 下一包排安装锁喂完无输出。等 pm 自然退出再收尾。
            if (!detected && installedDuring(p, startUpdate)) {
                detected = true
                Diag.log("[推送] root 静默安装已检测到目标版本装上（更新时间已变化，方式=$mode，" +
                    "已喂 ${fed.get()}/$total 字节、输出 ${outBytes.get()} 字节），" +
                    "等待 su/pm 自然退出释放安装锁，不强杀 ${p.name}")
            }
            val now = System.currentTimeMillis()
            if (now - lastHeartbeatAt >= 15_000L) {
                lastHeartbeatAt = now
                val phase = when {
                    detected -> "目标版本已装上，等待 su/pm 退出释放安装锁"
                    fed.get() >= total && outBytes.get() == 0L -> "已喂完，等待 su/pm 安装结果（无输出）"
                    fed.get() >= total -> "已喂完，已收到输出，等待 su/pm 退出"
                    fed.get() == 0L -> "等待 su 开始消费 stdin（可能卡授权/启动）"
                    else -> "喂包中，等待 su/pm 消费 stdin"
                }
                Diag.log("[推送] root 静默安装进行中 ${p.name}：方式=$mode，阶段=$phase，" +
                    "已喂 ${fed.get()}/$total 字节、输出 ${outBytes.get()} 字节，" +
                    "已等待 ${(now - startedAt) / 1000} 秒、无进展 ${(now - lastProgressAt.get()) / 1000} 秒")
            }
        }
        reader.join(2000)
        writer.join(2000)
        val out = synchronized(outBuf) { outBuf.toString() }
        val exitOk = finished && runCatching { proc.exitValue() == 0 }.getOrDefault(false)
        val ok = detected || (exitOk && out.contains("Success", ignoreCase = true))
        p.rootProc = null
        // pm Failure 说明 su 已通；但输出同时含 denied/not allowed 时是 pm 层拒绝，
        // 不能先记 granted 再被下面 denied 覆盖成拒绝、关掉自动 root 安装。
        val deniedEvidence = listOf("denied", "not allowed").any { out.contains(it, ignoreCase = true) }
        if (ok || (out.contains("Failure", ignoreCase = true) && !deniedEvidence)) Root.noteGranted(app)
        Diag.log("[推送] root 静默安装输出：${out.trim().take(500).ifEmpty { "无输出" }}" +
            "（方式=$mode，已喂 ${fed.get()}/$total 字节、喂包完成=${writerDone.get()}，" +
            "进程结束=$finished，检测装上=$detected，耗时 ${(System.currentTimeMillis() - startedAt) / 1000} 秒）")
        // denied 只认明确拒绝证据（输出含 denied/not allowed）。慢装、
        // 磁盘满、脚本错误、静默无输出都不是拒绝，记 denied 会永久关掉
        // 自动 root 安装，只能手动点 Root 行恢复，代价不对等。取消不记。
        if (!ok && !p.cancelled && deniedEvidence) {
            Root.noteDenied(app)
        }
        val reason = when {
            ok -> ""
            p.cancelled -> "已取消"
            deniedEvidence -> "root 授权被拒绝"
            else -> out.lineSequence().map { it.trim() }
                .firstOrNull { it.contains("Failure", ignoreCase = true) }
                ?.let { "root 静默安装失败：$it" }
                ?: "root 静默安装失败：${out.trim().take(200).ifEmpty { "无输出" }}"
        }
        RootInstallResult(ok, finished, out, reason)
    } catch (e: Exception) {
        Diag.log("[推送] root 静默安装不可用：${e.message}")
        RootInstallResult(false, true, "", "root 静默安装不可用：${e.message ?: "su 不可用"}")
    }

    /** Android 12+ 自身覆盖升级可请求免用户确认；静默看门狗关时不启用，仍走手动确认。
     *  系统仍可能因安装来源非自身等条件回 STATUS_PENDING_USER_ACTION，届时现有确认页/
     *  无障碍自动确认兜底照常工作。 */
    private fun canSelfUpdateWithoutUserAction(p: Push): Boolean =
        Build.VERSION.SDK_INT >= 31 && p.pkg == app.packageName &&
            Watchdogs.enabled(app, Watchdogs.SILENT_INSTALL)

    /** 系统签名/预装应用持有 INSTALL_PACKAGES 时，PackageInstaller 会话不会弹确认页；
     *  Android 12+ 自身覆盖升级带 USER_ACTION_NOT_REQUIRED 同样免确认。 */
    private fun startSilentSession(p: Push) {
        val f = apkFile(p.id)
        val installer = app.packageManager.packageInstaller
        val params = PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL).apply {
            setAppPackageName(p.pkg)
            setSize(f.length())
            if (canSelfUpdateWithoutUserAction(p)) {
                setRequireUserAction(PackageInstaller.SessionParams.USER_ACTION_NOT_REQUIRED)
            }
        }
        val sid = installer.createSession(params)
        p.session = sid
        installer.openSession(sid).use { s ->
            s.openWrite("base.apk", 0, f.length()).use { out -> f.inputStream().use { it.copyTo(out) } }
        }
        if (p.cancelled) {
            runCatching { installer.abandonSession(sid) }
            p.session = -1
            commitNext()
            return
        }
        val pending = PendingIntent.getBroadcast(app, sid, Intent(app, InstallReceiver::class.java), PendingIntent.FLAG_MUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        installer.openSession(sid).use { it.commit(pending.intentSender) }
        // 提交与取消并发：取消可能在 commit 前已放弃会话（commit 抛错由
        // 调用方按已取消收尾），也可能在 commit 后才到（stopInstalling
        // 放弃）；两种顺序之外再复核一次，防取消恰落在放弃与 commit 之间
        // 时已提交会话无人放弃、确认页迟到点击仍能装。
        val cancelledAfterCommit = synchronized(this) {
            if (!p.cancelled) false else {
                if (p.session == sid) p.session = -1
                true
            }
        }
        if (cancelledAfterCommit) {
            runCatching { installer.abandonSession(sid) }
            Diag.log("[推送] 静默安装提交后已被取消，已放弃会话 ${p.name} session=$sid")
            commitNext()
            return
        }
        Diag.log(if (canSelfUpdateWithoutUserAction(p)) "[推送] 已提交自身免确认升级 ${p.name}（USER_ACTION_NOT_REQUIRED）" else "[推送] 已提交系统静默安装 ${p.name}")
    }

    @Synchronized
    private fun startViewInstall(p: Push, force: Boolean = false, forceDirect: Boolean = false): Boolean {
        if (p.cancelled) return false
        val f = apkFile(p.id)
        if (!f.exists()) {
            fail(p, Msg(R.string.push_confirm_expired))
            return false
        }
        p.status = Status.INSTALLING
        p.note = Msg(R.string.push_waiting_confirm)
        report(p, "INSTALLING")
        if (p.viewShownAt == 0L) p.beforeUpdate = installedUpdateTime(p.pkg) ?: -1L
        p.viewShownAt = SystemClock.elapsedRealtime()
        return try {
            requestInstallUi(p, -1, force, forceDirect) {
                app.startActivity(installBridgeIntent(p, -1))
            }
            true
        } catch (e: Exception) {
            Diag.log("启动兼容安装桥接页失败 ${p.name}：$e")
            fail(p, Msg(R.string.push_install_failed, "${e.message}"))
            false
        }
    }

    private fun startConfirmActivity(p: Push, intent: Intent, force: Boolean = false, forceDirect: Boolean = false): Boolean {
        if (p.cancelled) {
            confirms.remove(p.session)
            if (p.session >= 0) runCatching { app.packageManager.packageInstaller.abandonSession(p.session) }
            p.session = -1
            commitNext()
            return false
        }
        // 先存确认 Intent：后台走全屏通知时桥接页靠它在前台打开确认页；
        // APK 也保留到终态，确认页启动失败时还能回退 ACTION_VIEW。
        confirms[p.session] = intent
        return try {
            requestInstallUi(p, p.session, force, forceDirect) { app.startActivity(intent) }
            true
        } catch (e: Exception) {
            handleConfirmLaunchFailure(p, e)
        }
    }

    /** 系统会话确认页启动抛异常（如定制 ROM 缺 CONFIRM_INSTALL）：放弃会话，回退 ACTION_VIEW。 */
    private fun handleConfirmLaunchFailure(p: Push, e: Exception): Boolean {
        Diag.log("启动系统会话安装确认失败（${p.name}）：$e")
        confirms.remove(p.session)
        sessionConfirmBroken = true
        if (p.session >= 0) try { app.packageManager.packageInstaller.abandonSession(p.session) } catch (_: Exception) {}
        p.session = -1
        return if (apkFile(p.id).exists()) {
            Diag.log("回退传统 ACTION_VIEW 安装入口：${p.name}")
            val ok = startViewInstall(p, force = true)
            changed()
            if (!ok) commitNext()
            ok
        } else {
            fail(p, Msg(R.string.push_install_failed, "${e.message}"))
            changed()
            commitNext()
            false
        }
    }

    /**
     * 全屏通知拉起的桥接页在前台打开系统会话确认页。
     * 返回 true 表示桥接页可 finish；回退 ACTION_VIEW 复用桥接页时返回 false。
     */
    @Synchronized
    internal fun onBridgeConfirm(activity: Activity, id: String, session: Int): Boolean {
        val p = list.firstOrNull { it.id == id }
        if (p != null) cancelInstallNotification(p)
        if (p == null || p.cancelled || p.status != Status.INSTALLING || p.session != session) {
            Diag.log("[推送] 安装确认桥接页已失效 id=$id session=$session")
            return true
        }
        val confirm = confirms[session]
        if (confirm == null) {
            Diag.log("[推送] 安装确认 Intent 已失效 ${p.name}")
            return true
        }
        return try {
            // 横幅可能晚于 60 秒武装窗才点：桥接拉起确认页前重新武装
            armInstallAutoClick(p)
            activity.startActivity(confirm)
            p.installUiViaNotification = false
            p.installUiShownAt = SystemClock.elapsedRealtime()
            Diag.log("[推送] 桥接页已拉起系统安装确认 ${p.name}")
            true
        } catch (e: Exception) {
            !handleConfirmLaunchFailure(p, e)
        }
    }

    /** 记录上的“安装”：把被关掉的系统安装确认页再弹出来 */
    @Synchronized
    fun install(id: String): Msg {
        val p = list.firstOrNull { it.id == id && it.status == Status.INSTALLING } ?: return Msg(R.string.push_not_waiting)
        val confirm = confirms[p.session]
        if (confirm != null) {
            return if (startConfirmActivity(p, confirm, force = true)) {
                Diag.log("重新弹出 ${p.name} 的安装确认页")
                if (p.installUiViaNotification) Msg(R.string.push_waiting_confirm)
                else Msg(R.string.push_confirm_shown)
            } else p.note
        }
        if (p.session < 0 && apkFile(p.id).exists()) {
            return if (startViewInstall(p, force = true)) {
                Diag.log("重新弹出 ${p.name} 的兼容安装确认页")
                if (p.installUiViaNotification) Msg(R.string.push_waiting_confirm)
                else Msg(R.string.push_confirm_shown)
            } else {
                changed()
                commitNext()
                p.note
            }
        }
        return Msg(R.string.push_confirm_expired)
    }

    /** 系统安装确认页的 Intent，按会话保存，被关掉时可以再弹出来 */
    private val confirms = HashMap<Int, Intent>()

    @Synchronized
    fun confirm(session: Int, intent: Intent) {
        intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        val p = list.firstOrNull { it.session == session }
        if (p == null || p.cancelled || p.status == Status.FAILED || p.status == Status.INSTALLED) {
            // 已取消/已终态：确认页不再拉起，会话放弃并推进队列
            try { app.packageManager.packageInstaller.abandonSession(session) } catch (_: Exception) {}
            if (p != null) commitNext()
            return
        }
        // 自身免确认回待确认：按顺序先退回 ADB→无障碍→root→弹窗，不直接弹确认页
        if (p.selfNoActionTried && p.pkg == app.packageName) {
            Diag.log("[推送] 自身免确认升级需用户确认 ${p.name}，回退 ADB/无障碍/root/弹窗")
            try { app.packageManager.packageInstaller.abandonSession(session) } catch (_: Exception) {}
            p.session = -1
            p.status = Status.WAITING
            p.silent = true
            setInstallMethod(p, "")
            changed()
            commitNext()
            return
        }
        // 系统真要求用户确认：先记弹窗手动，无障碍点中后改记无障碍。
        if (p.installMethod != "accessibility") setInstallMethod(p, "manual")
        startConfirmActivity(p, intent)
    }

    @Synchronized
    internal fun installUiViaNotification(session: Int): Boolean =
        list.firstOrNull { it.session == session }?.installUiViaNotification == true

    /** 桥接页 ACTION_VIEW 前复核记录仍在等待安装，防进程重启后点旧通知重复安装 */
    @Synchronized
    internal fun canLaunchViewInstall(id: String): Boolean {
        val p = list.firstOrNull { it.id == id } ?: return false
        return !p.cancelled && p.status == Status.INSTALLING && p.session < 0 && apkFile(p.id).exists()
    }

    /** ACTION_VIEW 弹窗模式下，收到系统包安装广播时立即更新成功状态
     *  （无需等用户退出“已完成/打开”页）。ADB/root 静默同为 session<0，
     *  不能让包广播抢先误报系统安装器、删缓存并与 pm 返回重复记成功；
     *  静默通道靠 pm Success/检测装上收尾，只认弹窗通道的广播。 */
    @Synchronized
    private fun onPackageAdded(pkg: String) {
        val p = list.firstOrNull {
            it.status == Status.INSTALLING && it.session < 0 && it.pkg == pkg &&
                it.installMethod in setOf("manual", "accessibility")
        } ?: return
        if (installedVersion(pkg) != p.version) return
        // 包广播是本次安装的真实事件；同版本重装再核对更新时间已推进，防旧广播误报
        if (p.beforeUpdate >= 0L && (installedUpdateTime(pkg) ?: 0L) <= p.beforeUpdate) return
        succeed(p, if (p.installMethod == "accessibility") "无障碍自动确认" else "弹窗手动确认")
        if (bridge?.pushId == p.id) {
            bridge?.finish()
            bridge = null
        }
        commitNext()
    }

    /** ACTION_VIEW 兼容模式下，系统安装器关闭返回桥接页时兜底核对安装结果并推进队列 */
    @Synchronized
    internal fun onViewFinished(id: String, error: Exception?) {
        val p = list.firstOrNull { it.id == id && it.status == Status.INSTALLING && it.session < 0 } ?: return
        if (error != null) {
            Diag.log("调起系统安装器失败 ${p.name}：$error")
            fail(p, Msg(R.string.push_install_failed, "${error.message}"))
        } else {
            val ver = installedVersion(p.pkg)
            val upd = installedUpdateTime(p.pkg) ?: 0L
            if (ver == p.version && upd > p.beforeUpdate) {
                succeed(p, if (p.installMethod == "accessibility") "无障碍自动确认" else "弹窗手动确认")
            } else {
                fail(p, Msg(R.string.push_install_unfinished))
                Diag.log("安装结果 ${p.name}：安装未完成（兼容模式）")
            }
        }
        commitNext()
    }

    /** 系统安装器回传的结果 */
    @Synchronized
    fun onResult(session: Int, status: Int, message: String?) {
        confirms.remove(session)
        val p = list.firstOrNull { it.session == session } ?: return
        if (p.cancelled || p.status == Status.FAILED || p.status == Status.INSTALLED) {
            // 取消后迟到的会话结果（可能已装完）不翻转状态，只推进队列
            Diag.log("安装结果 ${p.name}：" + when {
                status == PackageInstaller.STATUS_SUCCESS -> "已安装"
                p.cancelled -> "已取消"
                p.status == Status.INSTALLED -> "已安装"
                else -> "已失败"
            } + "（迟到回调 status=$status）")
            commitNext()
            return
        }
        val m = message.orEmpty()
        // 自身免确认会话失败（非取消/签名/降级等真失败）：不终态，回退 ADB→无障碍→root→弹窗
        if (status != PackageInstaller.STATUS_SUCCESS && p.selfNoActionTried && p.pkg == app.packageName &&
            status != PackageInstaller.STATUS_FAILURE_ABORTED &&
            "DOWNGRADE" !in m && "SIGNATURE" !in m && "UPDATE_INCOMPATIBLE" !in m &&
            "INSUFFICIENT_STORAGE" !in m && status != PackageInstaller.STATUS_FAILURE_STORAGE) {
            Diag.log("[推送] 自身免确认升级失败 ${p.name}（$message），回退 ADB/无障碍/root/弹窗")
            p.session = -1
            p.status = Status.WAITING
            p.silent = true
            setInstallMethod(p, "")
            changed()
            commitNext()
            return
        }
        // 先按原始信息判断：版本更旧时 Android 13 返回的是 STATUS_FAILURE_INVALID（模拟器实测）
        if (status == PackageInstaller.STATUS_SUCCESS) {
            // 无确认回调直接成功=系统静默会话；已记手动/无障碍/自身免确认不覆盖。
            if (p.installMethod.isEmpty()) setInstallMethod(p, "system_silent")
            succeed(p, when (p.installMethod) {
                "self_no_action" -> "自身免确认"
                "accessibility" -> "无障碍自动确认"
                "manual" -> "弹窗手动确认"
                else -> "系统静默"
            })
        }
        else fail(p, when {
            "DOWNGRADE" in m -> Msg(R.string.push_downgrade)
            // BB Cast 重启后放弃了没确认的安装（见 init），不是用户取消的
            "abandoned" in m -> Msg(R.string.push_install_unfinished)
            "UPDATE_INCOMPATIBLE" in m || "SIGNATURE" in m -> Msg(R.string.push_signature)
            "INSUFFICIENT_STORAGE" in m || status == PackageInstaller.STATUS_FAILURE_STORAGE -> Msg(R.string.push_storage_full)
            // Play 保护机制拒绝时系统给的也是 STATUS_FAILURE_ABORTED，不认出来就会显示成“已取消安装”（模拟器实测推送 BB Cast 自己）
            "VERIFICATION_FAILURE" in m -> Msg(R.string.push_play_protect)
            status == PackageInstaller.STATUS_FAILURE_ABORTED -> Msg(R.string.push_cancelled_install)
            status == PackageInstaller.STATUS_FAILURE_BLOCKED -> Msg(R.string.push_blocked)
            status == PackageInstaller.STATUS_FAILURE_CONFLICT -> Msg(R.string.push_conflict)
            status == PackageInstaller.STATUS_FAILURE_INCOMPATIBLE -> Msg(R.string.push_incompatible)
            status == PackageInstaller.STATUS_FAILURE_INVALID -> Msg(R.string.push_invalid)
            else -> Msg(R.string.push_install_failed, "$message")
        })
        Diag.log("安装结果 ${p.name}：${if (p.status == Status.INSTALLED) "已安装" else Lang.log(p.note)}（$message）")
        commitNext()
    }

    /** 网页取消：排队/传输/等待/安装中都停掉（安装中放弃会话、关确认页，
     *  与服务端取消同口径）；正在传的由网页断开连接，receive 里会保留“已取消” */
    @Synchronized
    fun cancel(id: String, token: String) {
        val p = list.firstOrNull { it.id == id && it.token == token } ?: return
        if (p.status == Status.QUEUED || p.status == Status.UPLOADING ||
            p.status == Status.WAITING || p.status == Status.INSTALLING ||
            p.note == Msg(R.string.push_interrupted)) {
            noteCancelled(id)
            stopInstalling(p)
            fail(p, Msg(R.string.push_cancelled))
            changed()
            commitNext()
        }
    }

    /** 服务端取消推送（push_cancel，含上线重发补偿）：未装完的停掉，已安装/已失败不动 */
    @Synchronized
    fun cancelServerPush(id: String) {
        noteCancelled(id)
        val p = list.firstOrNull { it.id == id } ?: return
        if (p.status == Status.INSTALLED) return
        // 自然失败后迟到的取消帧不改写失败原因（已取消的重发除外，幂等）
        if (p.status == Status.FAILED && !p.cancelled) return
        stopInstalling(p)
        fail(p, Msg(R.string.push_cancelled))
        changed()
        Diag.log("[推送] 服务端取消，已停止 ${p.name} push=$id")
        // 取消的正是 INSTALLING 时必须推进 WAITING 队列，否则后续永久停滞
        commitNext()
    }

    /** 停掉已进安装阶段的推送：标记取消、放弃已提交会话、撤销 ACTION_VIEW
     *  的 URI 读授权并删缓存包、关已打开的系统确认页与确认桥接页、销毁
     *  root 进程。放弃会话使迟到的确认点击装不上（会话已失效）；ACTION_VIEW
     *  无会话可放弃，靠撤销授权+删包让安装器确认时读不到包，再由无障碍
     *  关掉确认页。pm install 已在执行的可能无法撤销，靠 cancelled 标记
     *  保证状态不翻转。 */
    private fun stopInstalling(p: Push) {
        val uiShown = p.status == Status.INSTALLING &&
            (p.installUiShownAt > 0 || p.viewShownAt > 0 || confirms.containsKey(p.session))
        val label = if (uiShown) installLabel(p) else ""
        p.cancelled = true
        p.installUiAttempt++
        BbAccessibilityService.disarmInstallAutoClick(p.pkg)
        if (p.status == Status.INSTALLING) Adb.cancelInstall()
        cancelInstallNotification(p)
        if (p.session >= 0) {
            confirms.remove(p.session)
            runCatching { app.packageManager.packageInstaller.abandonSession(p.session) }
                .onFailure { Diag.log("[推送] 取消时放弃安装会话失败 ${p.name} session=${p.session}：$it") }
            p.session = -1
        }
        runCatching {
            app.revokeUriPermission(
                Uri.Builder().scheme("content").authority("${app.packageName}.apk")
                    .appendPath("${p.id}.apk").build(),
                Intent.FLAG_GRANT_READ_URI_PERMISSION)
        }
        apkFile(p.id).delete()
        runCatching { p.rootProc?.destroy() }
        if (uiShown && BbAccessibilityService.dismissInstallConfirm(label, p.pkg)) {
            Diag.log("[推送] 已取消并关闭安装确认页 ${p.name}")
        }
        val b = bridge
        if (b != null && b.pushId == p.id) {
            Handler(Looper.getMainLooper()).post { if (bridge === b) { b.finish(); bridge = null } }
        }
    }

    /** 服务端删除推送（push_delete，含上线墓碑重发）：删本地记录。
     *  已安装/已失败只删记录（应用本身不动，也不记取消下载）；
     *  未装完的先停掉再删。记录已不存在（墓碑重发）不记日志防刷屏。 */
    @Synchronized
    fun deleteServerPush(id: String) {
        noteCancelled(id)
        val p = list.firstOrNull { it.id == id } ?: return
        val terminal = p.status == Status.INSTALLED || p.status == Status.FAILED
        if (!terminal) stopInstalling(p)
        apkFile(p.id).delete()
        list.remove(p)
        changed()
        Diag.log(if (terminal) "[推送] 已删除安装记录 ${p.name} push=$id"
                 else "[推送] 服务端删除，已停止并清理 ${p.name} push=$id")
        if (!terminal) commitNext()
    }

    /** 清除已结束的推送记录；正在确认、传输、安装的保留，安装包本来就不留 */
    @Synchronized
    fun clear() {
        list.removeAll { it.status == Status.INSTALLED || it.status == Status.FAILED }
        Diag.log("已清除推送记录，剩 ${list.size} 条进行中")
        changed()
    }

    /** 某台设备的页面全部关闭后，它还没开始传的文件不会再来了 */
    @Synchronized
    fun deviceGone(token: String) {
        val left = list.filter { it.token == token && it.status == Status.QUEUED }
        if (left.isEmpty()) return
        left.forEach { fail(it, Msg(R.string.push_page_closed)) }
        changed()
    }

    /** 打开推送记录里已安装的应用；返回结果文字 */
    fun open(id: String): Msg {
        val pkg = synchronized(this) { list.firstOrNull { it.id == id && it.status == Status.INSTALLED }?.pkg } ?: return Msg(R.string.push_no_record)
        val intent = launchIntent(pkg) ?: return Msg(R.string.push_no_launcher)
        // Android 10+ 对后台启动 Activity 有系统限制，startActivity 可能静默失败。
        // ADB 已授权时优先用 am start/monkey；失败再回退到进程内启动。
        if (Adb.isAuthorized(app)) {
            try {
                Adb.launchApp(app, pkg, intent.component?.flattenToShortString())
                Diag.log("已通过 ADB 打开 $pkg")
                return Msg(R.string.push_opened)
            } catch (e: Exception) {
                Diag.log("ADB 打开 $pkg 失败，回退 startActivity：${e.message ?: e.javaClass.simpleName}")
            }
        }
        return try {
            app.startActivity(intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_RESET_TASK_IF_NEEDED))
            Diag.log("已打开 $pkg")
            Msg(R.string.push_opened)
        } catch (e: Exception) {
            Diag.log("打开 $pkg 失败：${e.message ?: e.javaClass.simpleName}")
            Msg(R.string.push_open_failed, e.message ?: e.javaClass.simpleName)
        }
    }

    private fun launchIntent(pkg: String): Intent? =
        app.packageManager.getLeanbackLaunchIntentForPackage(pkg) ?: app.packageManager.getLaunchIntentForPackage(pkg)

    private fun installedVersion(pkg: String): Long? = try {
        app.packageManager.getPackageInfo(pkg, 0).let { if (Build.VERSION.SDK_INT >= 28) it.longVersionCode else it.versionCode.toLong() }
    } catch (e: PackageManager.NameNotFoundException) {
        null
    }

    private fun installedVersionName(pkg: String): String? = try {
        app.packageManager.getPackageInfo(pkg, 0).versionName
    } catch (e: PackageManager.NameNotFoundException) {
        null
    }

    private fun installedUpdateTime(pkg: String): Long? = try {
        app.packageManager.getPackageInfo(pkg, 0).lastUpdateTime
    } catch (e: PackageManager.NameNotFoundException) {
        null
    }

    /** 进程重启恢复核对：目标版本且更新时间比安装前推进才算本次装上。
     *  同版本预装（更新时间未变）不冒充成功；旧记录无 beforeUpdate 时
     *  同版本一律不认（宁报未完成不假成功），异版本靠推送后更新时间。 */
    private fun installedSince(p: Push): Boolean {
        if (installedVersion(p.pkg) != p.version) return false
        val upd = installedUpdateTime(p.pkg) ?: 0L
        return if (p.beforeUpdate >= 0L) upd > p.beforeUpdate
        else p.beforeVersion != p.version && upd >= p.time - 2000
    }

    /** 安装结果回报给服务端（push_status），由 AgentService 注入；id 就是服务端推送记录 id。 */
    @Volatile internal var reporter: ((id: String, status: String, reason: String?, method: String) -> Boolean)? = null

    /** 已上报状态去重表，落盘 pushes.json：进程重启/升级后 replayStatuses
     *  不再把历史记录全部重报（旧实现只存内存，打开即全量重报且日志
     *  时间刷成当前秒）。封顶 200（list 只留 50 条，被挤出的 id 不会再补报）。 */
    private val reported = LinkedHashMap<String, String>()
    private var reportedPersisted = false

    private fun report(p: Push, status: String, reason: String? = null, force: Boolean = false) {
        // reporter 未注入时（init 阶段判定自升级结果）不能记为已报，
        // 否则重连 replayStatuses 被去重挡住，服务端永远停在“安装中”
        val send = reporter ?: return
        synchronized(reported) {
            if (!force && reported[p.id] == status) return
        }
        // 发送成功才记已报并写日志：离线时不记，重连 replay 再发；
        // 旧实现先记后发，帧丢了也永不补报。
        val sent = try { send(p.id, status, reason, p.installMethod) } catch (_: Exception) { false }
        if (!sent) return
        synchronized(reported) {
            reported.remove(p.id) // 状态变化刷新顺序，防活跃记录被封顶挤出
            reported[p.id] = status
            while (reported.size > 200) reported.remove(reported.keys.first())
        }
        if (status == "INSTALLED" && p.pkg == app.packageName) p.terminalReplayed = true
        Diag.log("[推送] ${p.name} -> $status" + if (reason.isNullOrBlank()) "" else "（$reason）")
        synchronized(this) { runCatching { save() } }
    }

    @Synchronized
    private fun succeed(p: Push, via: String, method: String = "") {
        // 已取消/已失败不被迟到的成功回调翻转；已成功不重复记日志/回报
        // （包广播与 pm 返回、检测装上与通道返回可能先后到达）
        if (p.cancelled || p.status == Status.FAILED || p.status == Status.INSTALLED) return
        if (method.isNotEmpty()) setInstallMethod(p, method)
        p.status = Status.INSTALLED
        p.note = NO_NOTE
        // 不解除武装：低版本/OEM 安装成功页还要无障碍点完成。长安装中
        // arm 可能已到期，成功即补/续武装等完成页（只点完成不点确认），
        // 否则已 INSTALLED 而完成/打开页停留没人点
        if (p.installMethod in setOf("manual", "accessibility") || via.contains("进程重启")) {
            BbAccessibilityService.renewInstallArmForDone(p.pkg, installLabel(p))
        }
        cancelInstallNotification(p)
        if (apkFile(p.id).delete()) Diag.log("[推送] 真安装成功，已清理缓存安装包 ${p.name}")
        Diag.log("[推送] 安装成功（$via）${p.name}")
        if (p.pkg == app.packageName) {
            val before = p.beforeVersionName.ifEmpty {
                if (p.beforeVersion >= 0) p.beforeVersion.toString() else "未知"
            }
            val after = p.targetVersionName.ifEmpty {
                installedVersionName(p.pkg) ?: p.version.toString()
            }
            if (p.beforeVersion >= 0 && p.beforeVersion == p.version) {
                Diag.log("[推送] 客户端同版本重装完成，版本 $after（$via）")
            } else {
                Diag.log("[推送] 客户端升级完成，升级前版本 $before，升级后版本 $after（$via）")
            }
        }
        report(p, "INSTALLED")
    }

    @Synchronized
    private fun fail(p: Push, reason: Msg) {
        if (p.status == Status.INSTALLED) return
        // 只解除本条安装的武装：排队记录失败不能误 disarm 正在安装那条
        if (p.status == Status.INSTALLING) BbAccessibilityService.disarmInstallAutoClick(p.pkg)
        p.status = Status.FAILED
        p.note = reason
        cancelInstallNotification(p)
        if (apkFile(p.id).delete()) Diag.log("[推送] 安装终态失败，已清理缓存安装包 ${p.name}（${Lang.log(reason)}）")
        report(p, "FAILED", Lang.log(reason))
    }

    /** 保存（状态变化靠独立 push_status 帧实时报，记录列表随按需状态帧刷新） */
    private fun changed() {
        save()
        Clients.broadcast()
    }

    /** 落盘入口：批处理内只记脏、批末合并写一次（见 batchedSave）；
     *  其余路径立即写。调用方均已持 synchronized(this) 或单线程。 */
    private fun save() {
        if (saveBatchDepth > 0) {
            saveDirty = true
            return
        }
        saveLocked()
    }

    /** 原子写 pushes.json：先写临时文件并 fsync，再把旧主文件复制为
     *  备份（.bak）、临时文件 rename 覆盖主文件、fsync 目录。断电/进程
     *  被杀最多丢最后一次保存，不再截断重写把整文件撕裂；主文件损坏
     *  时 init 回退备份（见 loadRecords）。 */
    private fun saveLocked() {
        while (list.size > 50) list.removeAt(list.size - 1)
        // {"pushes":[...],"cancelled":[墓碑]}；init 兼容旧裸 JSONArray 读取
        val text = JSONObject()
            .put("pushes", JSONArray(list.map {
                JSONObject().put("id", it.id).put("name", it.name).put("size", it.size).put("from", it.from).put("time", it.time)
                    .put("status", it.status.name).put("noteKey", app.resources.getResourceEntryName(it.note.id))
                    .put("silent", it.silent).put("cancelled", it.cancelled).put("heldSince", it.heldSince)
                    .put("beforeVersion", it.beforeVersion).put("beforeUpdate", it.beforeUpdate).put("beforeVersionName", it.beforeVersionName)
                    .put("targetVersionName", it.targetVersionName)
                    .put("terminalReplayed", it.terminalReplayed).put("method", it.installMethod)
                    .put("noteArgs", JSONArray(it.note.args.map { a -> a.toString() })).put("pkg", it.pkg).put("version", it.version).put("session", it.session)
            }))
            .put("cancelled", JSONArray(cancelledIds.toList()))
            .put("reported", JSONObject(synchronized(reported) { LinkedHashMap(reported) }))
            .toString()
        val parent = file.parentFile
        val tmp = File(parent, file.name + ".tmp")
        FileOutputStream(tmp).use { out ->
            out.write(text.toByteArray(Charsets.UTF_8))
            out.flush()
            out.fd.sync()
        }
        if (file.exists()) {
            val bakTmp = File(parent, file.name + ".bak.tmp")
            file.inputStream().use { input ->
                FileOutputStream(bakTmp).use { out ->
                    input.copyTo(out)
                    out.flush()
                    out.fd.sync()
                }
            }
            if (!bakTmp.renameTo(File(parent, file.name + ".bak"))) bakTmp.delete()
        }
        if (!tmp.renameTo(file)) {
            // rename 失败（极少见）：不退回截断重写，保留 tmp 并报错，
            // 主文件仍是上一版完整内容。
            throw IOException("pushes.json 原子替换失败")
        }
        // fsync 目录让 rename 本身落盘（尽力而为，部分文件系统不支持）
        runCatching {
            val fd = android.system.Os.open(parent.absolutePath, android.system.OsConstants.O_RDONLY, 0)
            try { android.system.Os.fsync(fd) } finally { android.system.Os.close(fd) }
        }
    }
}

class InstallReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        try {
            val session = intent.getIntExtra(PackageInstaller.EXTRA_SESSION_ID, -1)
            val status = intent.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE)
            if (status != PackageInstaller.STATUS_PENDING_USER_ACTION) {
                Pushes.onResult(session, status, intent.getStringExtra(PackageInstaller.EXTRA_STATUS_MESSAGE))
                return
            }
            @Suppress("DEPRECATION")
            val confirm = intent.getParcelableExtra<Intent>(Intent.EXTRA_INTENT)
            if (confirm == null) {
                Pushes.onResult(session, PackageInstaller.STATUS_FAILURE, "Missing EXTRA_INTENT")
                return
            }
            Pushes.confirm(session, confirm)
            // 2 秒后看一眼前台便于排查；后台经全屏通知拉起时前台未知属正常，
            // 以“已发全屏通知/桥接页已拉起”日志为准，不再只报前台未知。
            Handler(Looper.getMainLooper()).postDelayed({
                val fg = BbAccessibilityService.instance?.foregroundPackage ?: "未知（无障碍未开启）"
                if (Pushes.installUiViaNotification(session)) {
                    Diag.log("安装确认页：已发全屏通知等待拉起/点按，前台 $fg")
                } else {
                    Diag.log("安装确认页：前台 $fg")
                }
            }, 2000)
        } catch (e: Exception) {
            Diag.log("InstallReceiver 处理安装回调异常：$e")
        }
    }
}

/** 透明无界面桥接页：为缺失 CONFIRM_INSTALL 的定制 ROM 拉起 ACTION_VIEW 安装器并在关闭返回后回收状态 */
class InstallBridgeActivity : Activity() {
    internal var pushId = ""
    private var session = -1
    private var launched = false
    private var left = false

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (Build.VERSION.SDK_INT >= 27) {
            setShowWhenLocked(true)
            setTurnScreenOn(true)
        }
        pushId = intent.getStringExtra("id") ?: run { finish(); return }
        session = intent.getIntExtra("session", -1)
        Pushes.bridge = this
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        pushId = intent.getStringExtra("id") ?: run { finish(); return }
        session = intent.getIntExtra("session", -1)
        launched = false
        left = false
    }

    override fun onResume() {
        super.onResume()
        Pushes.onBridgeResumed(pushId, session)
        if (!launched) {
            launched = true
            if (session >= 0) {
                // 全屏通知拉起的桥接页：本页已在前台，再打开系统会话确认页，
                // 不受后台 BAL 拦截。回退 ACTION_VIEW 复用本页时不 finish。
                if (Pushes.onBridgeConfirm(this, pushId, session)) finish()
                return
            }
            Pushes.cancelInstallNotification(pushId)
            Pushes.armInstallAutoClickById(pushId)
            if (!Pushes.canLaunchViewInstall(pushId)) {
                Diag.log("[推送] 兼容安装桥接页已失效 id=$pushId")
                finish()
                return
            }
            val uri = Uri.Builder().scheme("content").authority("$packageName.apk").appendPath("$pushId.apk").build()
            val view = Intent(Intent.ACTION_VIEW)
                .setDataAndType(uri, "application/vnd.android.package-archive")
                .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            try {
                Diag.log("[推送] 桥接页拉起 ACTION_VIEW 系统安装器 id=$pushId")
                startActivity(view)
            } catch (e: Exception) {
                Diag.log("[推送] 桥接页拉起系统安装器失败 id=$pushId：$e")
                Pushes.onViewFinished(pushId, e)
                finish()
            }
            return
        }
        if (left) {
            Pushes.onViewFinished(pushId, null)
            finish()
        }
    }

    override fun onPause() {
        if (launched) left = true
        super.onPause()
    }

    override fun onDestroy() {
        if (Pushes.bridge === this) Pushes.bridge = null
        super.onDestroy()
    }
}

/** 零依赖只读 ContentProvider：仅将 cache/push/<id>.apk 暴露给通过 URI 临时授权的系统安装器 */
class ApkProvider : ContentProvider() {
    override fun onCreate() = true

    private fun resolve(uri: Uri): File {
        val name = uri.lastPathSegment ?: throw FileNotFoundException("$uri")
        if (!name.matches(Regex("[A-Za-z0-9-]+\\.apk"))) throw FileNotFoundException(name)
        val root = File(context!!.cacheDir, "push").canonicalFile
        val f = File(root, name).canonicalFile
        if (f.parentFile != root || !f.isFile) throw FileNotFoundException(name)
        return f
    }

    override fun getType(uri: Uri) = "application/vnd.android.package-archive"

    override fun openFile(uri: Uri, mode: String): ParcelFileDescriptor {
        if (mode != "r") throw SecurityException("Read-only provider")
        return ParcelFileDescriptor.open(resolve(uri), ParcelFileDescriptor.MODE_READ_ONLY)
    }

    override fun query(uri: Uri, projection: Array<out String>?, selection: String?, selectionArgs: Array<out String>?, sortOrder: String?): Cursor {
        val f = resolve(uri)
        val cols = projection ?: arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE)
        val row = Array<Any?>(cols.size) { i ->
            when (cols[i]) {
                OpenableColumns.DISPLAY_NAME -> Pushes.displayName(f.name)
                OpenableColumns.SIZE -> f.length()
                else -> null
            }
        }
        return MatrixCursor(cols, 1).apply { addRow(row) }
    }

    override fun insert(uri: Uri, values: ContentValues?): Uri = throw UnsupportedOperationException()
    override fun update(uri: Uri, values: ContentValues?, selection: String?, selectionArgs: Array<out String>?): Int = throw UnsupportedOperationException()
    override fun delete(uri: Uri, selection: String?, selectionArgs: Array<out String>?): Int = throw UnsupportedOperationException()
}
