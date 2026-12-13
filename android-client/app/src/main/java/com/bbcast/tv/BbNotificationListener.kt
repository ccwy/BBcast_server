package com.bbcast.tv

import android.app.Notification
import android.service.notification.NotificationListenerService
import android.service.notification.StatusBarNotification

/**
 * 通知读取：用户在系统“通知使用权”授权后，系统把通知栏消息投递到这里，
 * 存入 NotifyStore 内存列表供网页实时查看/清理/复制。不落盘，进程重启清空。
 */
class BbNotificationListener : NotificationListenerService() {
    override fun onListenerConnected() {
        Diag.log("[通知] 通知监听已连接")
        // 连接时把当前通知栏已有消息一并灌入，网页打开即能看到
        try { activeNotifications?.forEach { ingest(it) } } catch (_: Exception) {}
    }

    override fun onNotificationPosted(sbn: StatusBarNotification?) { sbn?.let { ingest(it) } }

    override fun onNotificationRemoved(sbn: StatusBarNotification?) {
        sbn?.let { NotifyStore.remove(it.key) }
    }

    private fun ingest(sbn: StatusBarNotification) {
        if (sbn.packageName == packageName) return // 自己的前台/消息通知不回读
        val ex = sbn.notification.extras
        val title = ex.getCharSequence(Notification.EXTRA_TITLE)?.toString() ?: ""
        val body = (ex.getCharSequence(Notification.EXTRA_BIG_TEXT)
            ?: ex.getCharSequence(Notification.EXTRA_TEXT))?.toString() ?: ""
        if (title.isEmpty() && body.isEmpty()) return
        val app = try {
            packageManager.getApplicationLabel(packageManager.getApplicationInfo(sbn.packageName, 0)).toString()
        } catch (_: Exception) { sbn.packageName }
        NotifyStore.add(NotifyStore.Item(sbn.key, sbn.packageName, app, title, body, sbn.postTime))
    }
}
