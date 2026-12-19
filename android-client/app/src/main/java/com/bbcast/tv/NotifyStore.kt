package com.bbcast.tv

import android.app.AlertDialog
import android.app.Notification
import android.app.NotificationManager
import android.content.ComponentName
import android.content.Context
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.ConcurrentLinkedDeque

/**
 * 通知中心（内存，不落盘）：
 * - 设备通知栏消息由 BbNotificationListener 写入 [items]，网页 notify_list 实时读取，notify_clear 清理。
 * - 服务端下发的通知 notify_show：可选弹窗（AlertDialog）+ 通知栏 Notification；
 *   主页/计算器页不在前台时弹窗先入待弹队列，进入客户端（onResume）时补弹，
 *   不丢弃；计算器页前台时弹窗照常挂在计算器页之上，关闭后停计算器；
 *   弹窗关闭即消失，notify_close 按 id 关弹窗并撤通知栏。
 * - 弹窗允许复制/允许关闭是实时设置：保存在客户端 SharedPreferences（默认开），随 state 上报；
 *   服务端 notify_settings 修改后下发保存，已显示弹窗立即按新设置重建（抑制关闭上报）。
 */
object NotifyStore {
    data class Item(val id: String, val pkg: String, val app: String, val title: String, val body: String, val time: Long)

    private const val MAX = 200
    private const val MAX_CLEARED = 500
    private val items = ConcurrentLinkedDeque<Item>()
    private val lock = Any()
    /**
     * 已清理通知的 key。清理会先经监听服务取消系统通知栏通知
     * （cancelNotification/cancelAllNotifications，见 clearList）；
     * 系统保留的不可清通知（持续/前台服务等）仍在通知栏，
     * 其内容更新或监听重连灌入会再次回调，不记住已清理 key 就会在
     * 下一次轮询“复活”。系统真正移除该通知后解除抑制，
     * 同 id 的新通知仍可正常显示。
     */
    private val clearedKeys = LinkedHashSet<String>()
    @Volatile private var listener: BbNotificationListener? = null

    fun setListener(l: BbNotificationListener) { listener = l }
    fun clearListener(l: BbNotificationListener) { if (listener === l) listener = null }
    /** 监听服务当前是否已绑定连接（区别于 listenerOn 的系统授权状态） */
    fun listenerBound(): Boolean = listener != null
    fun clearedCount(): Int = synchronized(lock) { clearedKeys.size }
    fun size(): Int = synchronized(lock) { items.size }

    /** 返回 true=已加入列表，false=已清理过被抑制 */
    fun add(item: Item): Boolean = synchronized(lock) {
        if (item.id in clearedKeys) return@synchronized false
        // 同一通知更新（进度条等）按 id 去重，只留最新
        items.removeAll { it.id == item.id }
        items.addFirst(item)
        while (items.size > MAX) items.pollLast()
        true
    }

    /** 系统通知栏真正移除：删列表并解除已清理抑制 */
    fun remove(id: String) {
        synchronized(lock) {
            items.removeAll { it.id == id }
            clearedKeys.remove(id)
        }
    }

    fun list(limit: Int): JSONArray {
        val snapshot = synchronized(lock) { items.take(limit.coerceIn(1, MAX)) }
        val arr = JSONArray()
        for (it in snapshot) {
            arr.put(JSONObject()
                .put("id", it.id).put("pkg", it.pkg).put("app", it.app)
                .put("title", it.title).put("body", it.body).put("time", it.time))
        }
        return arr
    }

    /**
     * 监听重连时对账：已清理 key 不在当前活动通知里，说明断开期间已被系统移除，
     * 解除抑制，避免同 id 新通知被误抑制。返回解除数量。
     */
    fun reconcileCleared(activeKeys: Set<String>): Int = synchronized(lock) {
        val before = clearedKeys.size
        clearedKeys.retainAll(activeKeys)
        before - clearedKeys.size
    }

    private fun rememberCleared(keys: Collection<String>) {
        // 调用方须持有 lock
        clearedKeys.addAll(keys)
        while (clearedKeys.size > MAX_CLEARED) {
            val it = clearedKeys.iterator()
            it.next(); it.remove()
        }
    }

    private fun activeNotifications() = try {
        // 未绑定（onListenerConnected 前/断开后）时系统返回 null，取消调用也会被静默忽略，
        // 必须以此判连接，不能只看 listener 引用是否非空。
        listener?.activeNotifications?.toList()
    } catch (_: Exception) { null }

    /** 暂缓通知 API 26+ 才有；低版本无此概念返回空。暂缓的不在活动列表里，全部清理靠 cancelAll 一并取消。 */
    private fun snoozedNotifications() = try {
        if (Build.VERSION.SDK_INT >= 26) listener?.snoozedNotifications?.toList().orEmpty()
        else emptyList()
    } catch (_: Exception) { emptyList() }

    /**
     * 清理通知（key 空=全部）：真正取消设备系统通知栏通知，并清已读列表。
     * 各 SDK 差异（minSdk 23）：
     * - cancelNotification(key)/cancelNotifications(keys)/cancelAllNotifications 均 API 21+，
     *   全部版本统一用 key 版（旧 pkg/tag/id 版 API 21 起已失效，不用）。
     * - 须 onListenerConnected 后调用，未绑定时系统静默忽略；以 activeNotifications 非空判绑定。
     *   未绑定但已授权时 API 24+ requestRebind 请求重绑（API 23 无此 API），本次明确回传未连接。
     * - 持续/不可清（FLAG_ONGOING_EVENT/FLAG_NO_CLEAR）、前台服务、气泡（API 30+）通知
     *   系统保留（含安卓 13+ 前台服务可滑动关闭也只是 SystemUI 行为，监听取消仍被系统拒绝），
     *   这类只清列表并抑制复活，数量回传前端明示，不冒充已清理。
     * - 暂缓通知 API 26+：不在活动列表，全部清理时 cancelAll 一并取消，计数与复查包含暂缓。
     * - 分组：清摘要连带子通知，清最后一个子通知连带摘要，避免摘要残留/子通知残留列表。
     * - API 31+ 监听类型过滤：清单不写 default_filter_types 即允许全部类型，不主动收窄。
     * 系统取消是异步投递的，请求后短轮询活动+暂缓通知确认结果；一条中文诊断日志定位。
     * 只删本进程内存列表不会动系统通知栏——此前实现正是如此，安卓 9 上表现为清理无效。
     */
    fun clearList(ctx: Context, key: String): JSONObject {
        val svc = listener
        val activeBefore = activeNotifications()
        val bound = svc != null && activeBefore != null
        val snoozedBefore = if (bound) snoozedNotifications() else emptyList()
        val all = (activeBefore.orEmpty() + snoozedBefore).distinctBy { it.key }
        // 单条展开分组：摘要->全部子通知；最后一个子通知->摘要
        val targets = when {
            key.isEmpty() -> all
            else -> {
                val t = all.firstOrNull { it.key == key }
                when {
                    t == null -> emptyList()
                    (t.notification.flags and Notification.FLAG_GROUP_SUMMARY) != 0 ->
                        all.filter { it.groupKey == t.groupKey }
                    Build.VERSION.SDK_INT >= 24 && t.isGroup -> {
                        val siblings = all.filter {
                            it.groupKey == t.groupKey && it.key != t.key &&
                                (it.notification.flags and Notification.FLAG_GROUP_SUMMARY) == 0
                        }
                        if (siblings.isEmpty()) all.filter { it.groupKey == t.groupKey } else listOf(t)
                    }
                    else -> listOf(t)
                }
            }
        }
        fun dismissable(sbn: android.service.notification.StatusBarNotification): Boolean {
            val f = sbn.notification.flags
            return sbn.isClearable &&
                (f and Notification.FLAG_FOREGROUND_SERVICE) == 0 &&
                (Build.VERSION.SDK_INT < 30 || (f and Notification.FLAG_BUBBLE) == 0)
        }
        val dismissKeys = targets.filter(::dismissable).map { it.key }
        var kept = targets.size - dismissKeys.size

        val before: Int
        val cleared: Int
        val remaining: Int
        val suppressed: Int
        synchronized(lock) {
            before = items.size
            val keys = if (key.isEmpty()) items.map { it.id }.toSet() + targets.map { it.key }
                       else targets.map { it.key }.toSet() + key
            rememberCleared(keys)
            cleared = items.count { it.id in keys }
            items.removeAll { it.id in keys }
            remaining = items.size
            suppressed = clearedKeys.size
        }

        var requested = 0
        var rebindRequested = false
        if (bound && dismissKeys.isNotEmpty()) {
            try {
                if (key.isEmpty()) svc!!.cancelAllNotifications()
                else svc!!.cancelNotifications(dismissKeys.toTypedArray())
                requested = dismissKeys.size
            } catch (_: Exception) { /* 复查活动通知判结果，不靠异常 */ }
        } else if (!bound && Build.VERSION.SDK_INT >= 24 && listenerOn(ctx)) {
            // 已授权但未绑定（系统回收/OEM 杀进程后未重绑）：请求重绑，下次清理可用
            rebindRequested = try {
                android.service.notification.NotificationListenerService.requestRebind(
                    ComponentName(ctx, BbNotificationListener::class.java))
                true
            } catch (_: Exception) { false }
        }
        // 系统取消异步执行：短轮询确认（调用方在 IO 线程），最多约 1 秒
        var activeAfter = if (bound) activeNotifications() else null
        var stillThere = 0
        if (requested > 0) {
            val deadline = System.currentTimeMillis() + 1000
            while (true) {
                val nowKeys = (activeAfter.orEmpty() + snoozedNotifications()).map { it.key }.toSet()
                stillThere = dismissKeys.count { it in nowKeys }
                if (stillThere == 0 || System.currentTimeMillis() >= deadline) break
                try { Thread.sleep(50) } catch (_: InterruptedException) { break }
                activeAfter = activeNotifications()
            }
            kept += stillThere
        }
        val dismissed = requested - stillThere
        Diag.log("[通知] 清理通知栏：范围=${if (key.isEmpty()) "全部" else "单条"} " +
            "列表清理前=$before 清理=$cleared 清理后=$remaining " +
            "系统活动=${activeBefore?.size?.toString() ?: "未知"} 暂缓=${snoozedBefore.size} " +
            "请求取消=$requested 已取消=$dismissed 系统保留=$kept 抑制已清理=$suppressed " +
            "监听=${if (bound) "已连接" else "未连接"}${if (rebindRequested) " 已请求重绑" else ""} " +
            "SDK=${Build.VERSION.SDK_INT}")
        return JSONObject()
            .put("cleared", cleared).put("remaining", remaining)
            .put("suppressed", suppressed).put("listenerConnected", bound)
            .put("rebindRequested", rebindRequested)
            .put("systemRequested", requested).put("systemDismissed", dismissed)
            .put("systemKept", kept)
            .put("activeBefore", activeBefore?.size ?: -1)
            .put("activeAfter", activeAfter?.size ?: -1)
    }

    /** 通知监听是否已授权（系统“通知使用权”里开启本服务） */
    fun listenerOn(ctx: Context): Boolean {
        val flat = Settings.Secure.getString(ctx.contentResolver, "enabled_notification_listeners") ?: return false
        val mine = ComponentName(ctx, BbNotificationListener::class.java).flattenToString()
        return flat.split(':').any { it.equals(mine, ignoreCase = true) }
    }

    // ---- 服务端下发通知：弹窗 + 通知栏，按 id 可远程关闭 ----
    // 不设同时弹窗数量上限：超限关最早弹窗是功能截断（离线待发上线
    // 只剩最近若干个弹窗），不是内存释放。泄漏靠 onActivityDestroyed
    // 清理与关闭时移除表项解决。
    private val dialogs = LinkedHashMap<String, AlertDialog>()
    /** 已显示弹窗内容（id -> title/body），设置变更时按新设置重建 */
    private val popupContents = LinkedHashMap<String, Pair<String, String>>()
    /**
     * 待弹弹窗（id -> title/body）：通知到达时主页/计算器页不在前台，
     * 或宿主界面销毁时弹窗未被用户关闭，先存这里，进入客户端
     * （onResume）时补弹。只存内存，进程被杀后靠通知栏通知本身，
     * 不再补弹（与弹窗不落盘口径一致）。
     */
    private val pendingPopups = LinkedHashMap<String, Pair<String, String>>()
    /** 当前前台主页/计算器页（onResume/onPause 维护，主线程读写） */
    private var foregroundActivity: android.app.Activity? = null
    /** 用户关闭弹窗时上报服务端（AgentService 注入 WS 发送）；服务端远程关闭/同 id 替换不重复上报。 */
    @Volatile var onClosed: ((String) -> Unit)? = null
    private val suppressClosedReport = LinkedHashSet<String>()

    /**
     * 标记关闭不上报；正常在 dismiss 回调里移除。
     * 回调未触发时集合封顶防无界增长：丢最早标记的最坏后果只是
     * 那次关闭被当用户关闭多上报一次，无功能截断，故保留封顶。
     */
    private fun suppressReport(id: String) {
        suppressClosedReport.add(id)
        while (suppressClosedReport.size > 80) {
            val it = suppressClosedReport.iterator()
            it.next(); it.remove()
        }
    }

    /**
     * 主页/计算器页进入前台：补弹待弹弹窗（点通知栏进入客户端即走
     * 这里），并把挂在另一页上的已显示弹窗迁移到当前页——主页补弹
     * 后按开关路由到计算器、或计算器密码回主页时，弹窗都跟到
     * 落点页之上，不被下层页挡住。迁移抑制关闭上报、不撤通知栏。
     */
    fun onActivityResumed(act: android.app.Activity) {
        foregroundActivity = act
        val migrate = popupContents.filter { (id, _) -> dialogs[id]?.context !== act }
        for ((id, content) in migrate) {
            dialogs.remove(id)?.let { suppressReport(id); it.dismiss() }
            showPopup(act, id, content.first, content.second)
        }
        if (migrate.isNotEmpty()) Diag.log("[通知] 弹窗迁移到当前页 ${migrate.size} 个")
        if (pendingPopups.isEmpty()) return
        val pending = LinkedHashMap(pendingPopups)
        pendingPopups.clear()
        for ((id, content) in pending) {
            dialogs.remove(id)?.let { suppressReport(id); it.dismiss() }
            showPopup(act, id, content.first, content.second)
        }
        Diag.log("[通知] 进入客户端，补弹弹窗 ${pending.size} 个")
    }

    fun onActivityPaused(act: android.app.Activity) {
        if (foregroundActivity === act) foregroundActivity = null
    }

    /**
     * 宿主 Activity 销毁：关掉挂在它上面的弹窗并清静态表，
     * 否则 AlertDialog 持有已销毁 Activity 泄漏、窗口残留。
     * 不是用户关闭，不上报服务端，通知栏通知保留；弹窗内容转入
     * 待弹队列，下次进入客户端补弹，不因界面销毁丢消息。
     */
    fun onActivityDestroyed(act: android.app.Activity) {
        if (foregroundActivity === act) foregroundActivity = null
        val stale = dialogs.entries.filter { it.value.context === act }.map { it.key }
        if (stale.isEmpty()) return
        for (id in stale) {
            popupContents.remove(id)?.let { pendingPopups[id] = it }
            dialogs.remove(id)?.let { suppressReport(id); it.dismiss() }
        }
        Diag.log("[通知] 界面销毁，弹窗转待弹 ${stale.size} 个")
    }
    private const val CHANNEL = "bbcast_msg_v2" // v2: IMPORTANCE_DEFAULT 带声音（旧渠道 MIN 无声且不可改）
    private const val NOTIF_BASE = 0xBB00

    private fun notifId(id: String): Int = NOTIF_BASE + (id.hashCode() and 0x3FF)

    // ---- 弹窗实时设置：允许复制 / 允许关闭，客户端保存、state 上报 ----
    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
    fun allowCopy(ctx: Context): Boolean = prefs(ctx).getBoolean("notify_allow_copy", true)
    fun allowClose(ctx: Context): Boolean = prefs(ctx).getBoolean("notify_allow_close", true)
    fun saveSettings(ctx: Context, allowCopy: Boolean, allowClose: Boolean) {
        if (allowCopy(ctx) != allowCopy || allowClose(ctx) != allowClose)
            Diag.log("[通知] 弹窗设置变更：允许复制=" + (if (allowCopy) "开" else "关") +
                " 允许关闭=" + (if (allowClose) "开" else "关"))
        prefs(ctx).edit().putBoolean("notify_allow_copy", allowCopy)
            .putBoolean("notify_allow_close", allowClose).apply()
        // 实时生效：已显示弹窗立即按新设置重建（重建抑制关闭上报，不撤通知栏）
        Handler(Looper.getMainLooper()).post {
            // 按当前前台页重建（主页或计算器页），不固定挂主页被计算器挡住
            val act = foregroundActivity
            if (act == null || act.isFinishing || act.isDestroyed || popupContents.isEmpty()) return@post
            for ((id, content) in HashMap(popupContents)) {
                dialogs.remove(id)?.let { suppressReport(id); it.dismiss() }
                showPopup(act, id, content.first, content.second)
            }
        }
    }
    fun settingsJson(ctx: Context): JSONObject =
        JSONObject().put("allowCopy", allowCopy(ctx)).put("allowClose", allowClose(ctx))

    fun show(ctx: Context, id: String, title: String, body: String, popup: Boolean, bar: Boolean) {
        val allowCopy = allowCopy(ctx)
        val allowClose = allowClose(ctx)
        if (bar) {
            Notify.ensureChannel(ctx, CHANNEL, ctx.getString(R.string.notify_channel), android.app.NotificationManager.IMPORTANCE_DEFAULT)
            val n = Notify.builder(ctx, CHANNEL)
                .setContentTitle("BB Cast")
                .setContentIntent(Notify.openAppIntent(ctx, notifId(id)))
                .setContentText(body)
                .setStyle(Notification.BigTextStyle().bigText(body))
                .setSmallIcon(R.drawable.ic_notification)
                .setColor(0xFFFE0031.toInt())
                .setAutoCancel(true)
                .build()
            // 提醒：默认声音/震动（低版本 builder 已设 PRIORITY_MIN，这里覆盖为 DEFAULT）
            n.defaults = n.defaults or Notification.DEFAULT_ALL
            ctx.getSystemService(NotificationManager::class.java)?.notify(notifId(id), n)
            Diag.log("[通知] 通知栏已显示 id=$id 标题=BB Cast 正文长度=${body.length}")
        }
        if (popup) {
            Handler(Looper.getMainLooper()).post {
                // 只认前台界面：实例存在但已退后台时直接 show 弹窗挂在
                // 不可见窗口上，点通知栏回来也不一定看得到；入待弹队列，
                // 进入客户端 onResume 时补弹。
                val act = foregroundActivity
                if (act == null || act.isFinishing || act.isDestroyed) {
                    pendingPopups[id] = title to body
                    Diag.log("[通知] 弹窗无前台界面，待进入客户端补弹 id=$id")
                    return@post
                }
                pendingPopups.remove(id)
                dialogs.remove(id)?.let { suppressReport(id); it.dismiss() }
                showPopup(act, id, title, body)
            }
        }
        Diag.log("[通知] 服务端通知 id=$id popup=$popup bar=$bar allowCopy=$allowCopy allowClose=$allowClose title=$title")
    }

    /** 按当前本地设置构建并显示弹窗（主线程调用）；内容存 popupContents 供设置变更重建 */
    private fun showPopup(act: android.app.Activity, id: String, title: String, body: String) {
        val allowCopy = allowCopy(act)
        val allowClose = allowClose(act)
        popupContents[id] = title to body
        val tv = android.widget.TextView(act).apply {
            text = body; setTextIsSelectable(allowCopy); textSize = 16f
            setTextColor(if (BbTheme.isLight(act)) 0xFF5C270A.toInt() else 0xFFFFF8DC.toInt()) // 深色淡黄字，浅色改深琥珀防反色
            val pad = (20 * act.resources.displayMetrics.density).toInt(); setPadding(pad, pad, pad, pad)
        }
        val builder = BbTheme.dialog(act)
            .setTitle(title.ifEmpty { "BB Cast" })
            .setView(tv)
        if (allowCopy) builder.setNegativeButton(R.string.btn_copy, null)
        if (allowClose) builder.setPositiveButton(R.string.btn_close) { d, _ -> d.dismiss() }
        val dlg = builder
            .setCancelable(allowClose)
            .setOnDismissListener {
                // 仅当仍是当前弹窗时清理（重建时旧弹窗 dismiss 不误删新弹窗内容）
                if (dialogs[id] === it) { dialogs.remove(id); popupContents.remove(id); pendingPopups.remove(id) }
                if (!suppressClosedReport.remove(id)) {
                    // 用户点关闭/返回键/点外部：撤通知栏并上报，服务端标记已发送 Closed
                    act.getSystemService(NotificationManager::class.java)?.cancel(notifId(id))
                    Diag.log("[通知] 用户关闭弹窗，上报服务端 id=$id")
                    onClosed?.invoke(id)
                }
            }
            .create()
        dialogs[id] = dlg
        dlg.show()
        BbTheme.styleDialog(dlg)
        Diag.log("[通知] 弹窗显示 允许复制=$allowCopy 允许关闭=$allowClose")
        // 复制按钮紧挨关闭按钮（negative+positive 右侧相邻）；show 后重设监听，复制不关闭
        if (allowCopy) dlg.getButton(AlertDialog.BUTTON_NEGATIVE)?.setOnClickListener { v ->
            val btn = v as android.widget.Button
            val cm = act.getSystemService(android.content.ClipboardManager::class.java)
            cm?.setPrimaryClip(android.content.ClipData.newPlainText("BB Cast", body))
            Diag.log("[通知] 弹窗复制已点击 id=$id 正文长度=${body.length}")
            // 已复制动画：文字变“已复制”，缩放+淡入，1 秒后恢复“复制”
            btn.text = act.getString(R.string.copied)
            btn.animate().cancel()
            btn.scaleX = 0.8f; btn.scaleY = 0.8f; btn.alpha = 0.4f
            btn.animate().scaleX(1f).scaleY(1f).alpha(1f).setDuration(250).start()
            btn.postDelayed({
                if (btn.isAttachedToWindow) {
                    btn.text = act.getString(R.string.btn_copy)
                    btn.animate().cancel()
                    btn.scaleX = 0.8f; btn.scaleY = 0.8f; btn.alpha = 0.4f
                    btn.animate().scaleX(1f).scaleY(1f).alpha(1f).setDuration(250).start()
                }
            }, 1000)
        }
    }

    fun close(ctx: Context, id: String) {
        Handler(Looper.getMainLooper()).post {
            popupContents.remove(id)
            pendingPopups.remove(id)
            dialogs.remove(id)?.let { suppressReport(id); it.dismiss() }
        }
        ctx.getSystemService(NotificationManager::class.java)?.cancel(notifId(id))
        Diag.log("[通知] 服务端关闭通知 id=$id")
    }
}
