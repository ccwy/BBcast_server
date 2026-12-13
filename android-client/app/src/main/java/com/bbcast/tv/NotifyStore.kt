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
 * - 服务端下发的通知 notify_show：可选弹窗（AlertDialog，MainActivity 在前台时）+ 通知栏 Notification；
 *   客户端不保存，弹窗关闭即消失；notify_close 按 id 关弹窗并撤通知栏。
 * - 弹窗允许复制/允许关闭是实时设置：保存在客户端 SharedPreferences（默认开），随 state 上报；
 *   服务端 notify_settings 修改后下发保存，已显示弹窗立即按新设置重建（抑制关闭上报）。
 */
object NotifyStore {
    data class Item(val id: String, val pkg: String, val app: String, val title: String, val body: String, val time: Long)

    private const val MAX = 200
    private val items = ConcurrentLinkedDeque<Item>()

    fun add(item: Item) {
        // 同一通知更新（进度条等）按 id 去重，只留最新
        items.removeIf { it.id == item.id }
        items.addFirst(item)
        while (items.size > MAX) items.pollLast()
    }

    fun remove(id: String) { items.removeIf { it.id == id } }

    fun list(limit: Int): JSONArray {
        val arr = JSONArray()
        for (it in items.take(limit.coerceIn(1, MAX))) {
            arr.put(JSONObject()
                .put("id", it.id).put("pkg", it.pkg).put("app", it.app)
                .put("title", it.title).put("body", it.body).put("time", it.time))
        }
        return arr
    }

    fun clear() { items.clear() }

    /** 通知监听是否已授权（系统“通知使用权”里开启本服务） */
    fun listenerOn(ctx: Context): Boolean {
        val flat = Settings.Secure.getString(ctx.contentResolver, "enabled_notification_listeners") ?: return false
        val mine = ComponentName(ctx, BbNotificationListener::class.java).flattenToString()
        return flat.split(':').any { it.equals(mine, ignoreCase = true) }
    }

    // ---- 服务端下发通知：弹窗 + 通知栏，按 id 可远程关闭 ----
    private val dialogs = HashMap<String, AlertDialog>()
    /** 已显示弹窗内容（id -> title/body），设置变更时按新设置重建 */
    private val popupContents = HashMap<String, Pair<String, String>>()
    /** 用户关闭弹窗时上报服务端（AgentService 注入 WS 发送）；服务端远程关闭/同 id 替换不重复上报。 */
    @Volatile var onClosed: ((String) -> Unit)? = null
    private val suppressClosedReport = HashSet<String>()
    private const val CHANNEL = "bbcast_msg"
    private const val NOTIF_BASE = 0xBB00

    private fun notifId(id: String): Int = NOTIF_BASE + (id.hashCode() and 0x3FF)

    // ---- 弹窗实时设置：允许复制 / 允许关闭，客户端保存、state 上报 ----
    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
    fun allowCopy(ctx: Context): Boolean = prefs(ctx).getBoolean("notify_allow_copy", true)
    fun allowClose(ctx: Context): Boolean = prefs(ctx).getBoolean("notify_allow_close", true)
    fun saveSettings(ctx: Context, allowCopy: Boolean, allowClose: Boolean) {
        prefs(ctx).edit().putBoolean("notify_allow_copy", allowCopy)
            .putBoolean("notify_allow_close", allowClose).apply()
        Diag.log("[通知] 弹窗设置已保存 allowCopy=$allowCopy allowClose=$allowClose")
        // 实时生效：已显示弹窗立即按新设置重建（重建抑制关闭上报，不撤通知栏）
        Handler(Looper.getMainLooper()).post {
            val act = MainActivity.instance
            if (act == null || act.isFinishing || popupContents.isEmpty()) return@post
            for ((id, content) in HashMap(popupContents)) {
                dialogs.remove(id)?.let { suppressClosedReport.add(id); it.dismiss() }
                showPopup(act, id, content.first, content.second)
            }
            Diag.log("[通知] 已显示弹窗按新设置重建 count=${popupContents.size}")
        }
    }
    fun settingsJson(ctx: Context): JSONObject =
        JSONObject().put("allowCopy", allowCopy(ctx)).put("allowClose", allowClose(ctx))

    fun show(ctx: Context, id: String, title: String, body: String, popup: Boolean, bar: Boolean) {
        val allowCopy = allowCopy(ctx)
        val allowClose = allowClose(ctx)
        if (bar) {
            Notify.ensureChannel(ctx, CHANNEL, "BB Cast 消息")
            val n = Notify.builder(ctx, CHANNEL)
                .setContentTitle("BB Cast")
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
                val act = MainActivity.instance
                if (act == null || act.isFinishing) {
                    Diag.log("[通知] 弹窗无前台界面，仅通知栏 id=$id")
                    return@post
                }
                dialogs.remove(id)?.let { suppressClosedReport.add(id); it.dismiss() }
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
            setTextColor(0xFFFFF8DC.toInt()) // 文字淡黄色
            val pad = (20 * act.resources.displayMetrics.density).toInt(); setPadding(pad, pad, pad, pad)
        }
        val builder = AlertDialog.Builder(act)
            .setTitle(title.ifEmpty { "BB Cast" })
            .setView(tv)
        if (allowCopy) builder.setNegativeButton("复制", null)
        if (allowClose) builder.setPositiveButton("关闭") { d, _ -> d.dismiss() }
        val dlg = builder
            .setCancelable(allowClose)
            .setOnDismissListener {
                // 仅当仍是当前弹窗时清理（重建时旧弹窗 dismiss 不误删新弹窗内容）
                if (dialogs[id] === it) { dialogs.remove(id); popupContents.remove(id) }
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
        Diag.log("[通知] 弹窗已显示 id=$id allowCopy=$allowCopy allowClose=$allowClose")
        // 复制按钮紧挨关闭按钮（negative+positive 右侧相邻）；show 后重设监听，复制不关闭
        if (allowCopy) dlg.getButton(AlertDialog.BUTTON_NEGATIVE)?.setOnClickListener { v ->
            val btn = v as android.widget.Button
            val cm = act.getSystemService(android.content.ClipboardManager::class.java)
            cm?.setPrimaryClip(android.content.ClipData.newPlainText("BB Cast", body))
            Diag.log("[通知] 弹窗复制已点击 id=$id 正文长度=${body.length}")
            // 已复制动画：文字变“已复制”，缩放+淡入，1 秒后恢复“复制”
            btn.text = "已复制"
            btn.animate().cancel()
            btn.scaleX = 0.8f; btn.scaleY = 0.8f; btn.alpha = 0.4f
            btn.animate().scaleX(1f).scaleY(1f).alpha(1f).setDuration(250).start()
            btn.postDelayed({
                if (btn.isAttachedToWindow) {
                    btn.text = "复制"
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
            dialogs.remove(id)?.let { suppressClosedReport.add(id); it.dismiss() }
        }
        ctx.getSystemService(NotificationManager::class.java)?.cancel(notifId(id))
        Diag.log("[通知] 服务端关闭通知 id=$id")
    }
}
