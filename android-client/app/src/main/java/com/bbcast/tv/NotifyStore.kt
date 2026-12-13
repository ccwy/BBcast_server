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
    private const val CHANNEL = "bbcast_msg"
    private const val NOTIF_BASE = 0xBB00

    private fun notifId(id: String): Int = NOTIF_BASE + (id.hashCode() and 0x3FF)

    fun show(ctx: Context, id: String, title: String, body: String, popup: Boolean, bar: Boolean, allowCopy: Boolean = true, allowClose: Boolean = true) {
        if (bar) {
            Notify.ensureChannel(ctx, CHANNEL, "BB Cast 消息")
            val n = Notify.builder(ctx, CHANNEL)
                .setContentTitle(title.ifEmpty { "BB Cast" })
                .setContentText(body)
                .setStyle(Notification.BigTextStyle().bigText(body))
                .setSmallIcon(R.drawable.ic_notification)
                .setColor(0xFFFE0031.toInt())
                .setAutoCancel(true)
                .build()
            // 提醒：默认声音/震动（低版本 builder 已设 PRIORITY_MIN，这里覆盖为 DEFAULT）
            n.defaults = n.defaults or Notification.DEFAULT_ALL
            ctx.getSystemService(NotificationManager::class.java)?.notify(notifId(id), n)
        }
        if (popup) {
            Handler(Looper.getMainLooper()).post {
                val act = MainActivity.instance
                if (act == null || act.isFinishing) {
                    Diag.log("[通知] 弹窗无前台界面，仅通知栏 id=$id")
                    return@post
                }
                dialogs.remove(id)?.dismiss()
                val tv = android.widget.TextView(act).apply {
                    text = body; setTextIsSelectable(allowCopy); textSize = 16f
                    setBackgroundColor(0xFFFFF8DC.toInt()) // 淡黄色
                    setTextColor(0xFF333333.toInt())
                    val pad = (20 * act.resources.displayMetrics.density).toInt(); setPadding(pad, pad, pad, pad)
                }
                val builder = AlertDialog.Builder(act)
                    .setTitle(title.ifEmpty { "BB Cast" })
                    .setView(tv)
                if (allowCopy) builder.setNeutralButton("复制", null)
                if (allowClose) builder.setPositiveButton("关闭") { d, _ -> d.dismiss() }
                val dlg = builder
                    .setCancelable(allowClose)
                    .setOnDismissListener { dialogs.remove(id) }
                    .create()
                dlg.window?.setBackgroundDrawable(android.graphics.drawable.ColorDrawable(0xFFFFF8DC.toInt()))
                dialogs[id] = dlg
                dlg.show()
                // 复制后不关闭弹窗：show 后重设 neutral 按钮监听，覆盖默认 dismiss
                if (allowCopy) dlg.getButton(AlertDialog.BUTTON_NEUTRAL)?.setOnClickListener {
                    val cm = act.getSystemService(android.content.ClipboardManager::class.java)
                    cm?.setPrimaryClip(android.content.ClipData.newPlainText("BB Cast", body))
                }
            }
        }
        Diag.log("[通知] 服务端通知 id=$id popup=$popup bar=$bar allowCopy=$allowCopy allowClose=$allowClose title=$title")
    }

    fun close(ctx: Context, id: String) {
        Handler(Looper.getMainLooper()).post { dialogs.remove(id)?.dismiss() }
        ctx.getSystemService(NotificationManager::class.java)?.cancel(notifId(id))
        Diag.log("[通知] 服务端关闭通知 id=$id")
    }
}
