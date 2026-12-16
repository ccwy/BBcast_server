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
    private var suppressedCount = 0
    private var lastSummaryAt = 0L

    override fun onListenerConnected() {
        NotifyStore.setListener(this)
        // 敏感通知授予后等这次重绑确认才算生效（Perms 记成功日志）
        Perms.noteSensitiveListenerConnected(this)
        // 连接时把当前通知栏已有消息一并灌入，网页打开即能看到；
        // 先与已清理 key 对账：断开期间已被系统移除的解除抑制，
        // 仍活动的已清理条目不重新灌入（否则清理后重连即复活）。
        val active = try { activeNotifications } catch (_: Exception) { null }
        var added = 0
        var suppressed = 0
        var reconciled = 0
        if (active != null) {
            reconciled = NotifyStore.reconcileCleared(active.map { it.key }.toSet())
            for (sbn in active) {
                when (ingest(sbn)) {
                    1 -> added++
                    2 -> suppressed++
                }
            }
        }
        Diag.log("[通知] 通知监听已连接（授权生效）：活动通知=${active?.size?.toString() ?: "未知"} " +
            "灌入=$added 抑制已清理=$suppressed 解除失效抑制=$reconciled 列表=${NotifyStore.size()}")
    }

    override fun onListenerDisconnected() {
        NotifyStore.clearListener(this)
        // API 24+：断开后唯一可调用的是 requestRebind（官方文档），请求系统重绑；
        // 未授权时系统会拒绝。API 23 无此回调/API，只能等系统自行重绑。
        var rebind = false
        if (android.os.Build.VERSION.SDK_INT >= 24) {
            rebind = try {
                requestRebind(android.content.ComponentName(this, BbNotificationListener::class.java))
                true
            } catch (_: Exception) { false }
        }
        Diag.log("[通知] 通知监听已断开（授权被撤销或系统回收），保留已清理抑制=${NotifyStore.clearedCount()}" +
            if (rebind) "，已请求重绑" else "")
    }

    override fun onDestroy() {
        NotifyStore.clearListener(this)
        super.onDestroy()
    }

    override fun onNotificationPosted(sbn: StatusBarNotification?) { sbn?.let { ingest(it) } }

    override fun onNotificationRemoved(sbn: StatusBarNotification?) {
        sbn?.let { NotifyStore.remove(it.key) }
    }

    /** 返回 0=跳过（空内容）1=已加入 2=已清理被抑制 */
    private fun ingest(sbn: StatusBarNotification): Int {
        val ex = sbn.notification.extras
        val title = ex.getCharSequence(Notification.EXTRA_TITLE)?.toString() ?: ""
        val body = (ex.getCharSequence(Notification.EXTRA_BIG_TEXT)
            ?: ex.getCharSequence(Notification.EXTRA_TEXT))?.toString() ?: ""
        if (title.isEmpty() && body.isEmpty()) return 0
        val app = try {
            packageManager.getApplicationLabel(packageManager.getApplicationInfo(sbn.packageName, 0)).toString()
        } catch (_: Exception) { sbn.packageName }
        if (!NotifyStore.add(NotifyStore.Item(sbn.key, sbn.packageName, app, title, body, sbn.postTime))) {
            suppressedCount++
            return 2
        }
        readCount++
        val now = System.currentTimeMillis()
        if (now - lastSummaryAt >= 60_000) {
            lastSummaryAt = now
            Diag.log("[通知] 通知栏读取汇总 累计=$readCount 条 抑制已清理累计=$suppressedCount 条（节流，每分钟一条）")
        }
        return 1
    }
}
