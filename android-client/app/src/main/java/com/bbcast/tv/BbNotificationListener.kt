package com.bbcast.tv

import android.app.Notification
import android.service.notification.NotificationListenerService
import android.service.notification.StatusBarNotification

/**
 * 通知读取：用户在系统“通知使用权”授权后，系统把通知栏消息投递到这里，
 * 存入 NotifyStore 内存列表供网页实时查看/清理/复制。不落盘，进程重启清空。
 */
class BbNotificationListener : NotificationListenerService() {
    // 读取计数节流汇总：每条通知不写日志，避免刷屏；每分钟最多一条汇总
    private var readCount = 0
    private var lastSummaryAt = 0L

    override fun onListenerConnected() {
        Diag.log("[通知] 通知监听已连接（授权生效）")
        // 连接时把当前通知栏已有消息一并灌入，网页打开即能看到
        try { activeNotifications?.forEach { ingest(it) } } catch (_: Exception) {}
    }

    override fun onListenerDisconnected() {
        Diag.log("[通知] 通知监听已断开（授权被撤销或系统回收）")
    }

    override fun onNotificationPosted(sbn: StatusBarNotification?) { sbn?.let { ingest(it) } }

    override fun onNotificationRemoved(sbn: StatusBarNotification?) {
        sbn?.let { NotifyStore.remove(it.key) }
    }

    private fun ingest(sbn: StatusBarNotification) {
        val ex = sbn.notification.extras
        val title = ex.getCharSequence(Notification.EXTRA_TITLE)?.toString() ?: ""
        val body = (ex.getCharSequence(Notification.EXTRA_BIG_TEXT)
            ?: ex.getCharSequence(Notification.EXTRA_TEXT))?.toString() ?: ""
        if (title.isEmpty() && body.isEmpty()) return
        val app = try {
            packageManager.getApplicationLabel(packageManager.getApplicationInfo(sbn.packageName, 0)).toString()
        } catch (_: Exception) { sbn.packageName }
        NotifyStore.add(NotifyStore.Item(sbn.key, sbn.packageName, app, title, body, sbn.postTime))
        readCount++
        val now = System.currentTimeMillis()
        if (now - lastSummaryAt >= 60_000) {
            lastSummaryAt = now
            Diag.log("[通知] 通知栏读取汇总 累计=$readCount 条（节流，每分钟一条）")
        }
    }
}
