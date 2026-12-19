package com.bbcast.tv

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build

/**
 * 通知兼容helper：Android 8(API 26)起必须有 NotificationChannel，且 Notification.Builder 必须传 channelId；
 * Android 6/7(API 23~25)没有 channel 概念，只能用老的 Notification.Builder(context)。
 * 本 App 之前两处无条件 new NotificationChannel + new Notification.Builder(ctx, channel) 在 Android 6 上会直接崩溃（NoClassDefFoundError / NoSuchMethod），
 * 统一收敛到这里做版本判断，保证 minSdk 23 可用。
 */
object Notify {
    /** 创建通知渠道（仅 API 26+ 生效；低版本是 no-op） */
    fun ensureChannel(ctx: Context, id: String, name: String, importance: Int = NotificationManager.IMPORTANCE_MIN) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val nm = ctx.getSystemService(NotificationManager::class.java)
            nm?.createNotificationChannel(NotificationChannel(id, name, importance))
        }
    }

    /**
     * 通知点击打开客户端页面。没设 contentIntent 的通知点下去毫无反应
     * （车机通知栏点常驻通知无法跳转即此因）；singleTop + CLEAR_TOP
     * 把已有界面带到前台，不叠新实例。
     */
    fun openAppIntent(ctx: Context, requestCode: Int): PendingIntent {
        val intent = Intent(ctx, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
        return PendingIntent.getActivity(ctx, requestCode, intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
    }

    const val KIND_AGENT = "agent"
    const val KIND_SCREEN_CAPTURE = "screen_capture"
    const val KIND_INSTALL = "install"
    const val EXTRA_KIND = "ongoing_kind"
    const val EXTRA_PUSH_ID = "push_id"
    const val EXTRA_SESSION = "session"

    /**
     * 常驻通知删除意图：Android 14+ 前台服务/ongoing 通知可被用户划掉，
     * 划掉后系统发此广播，接收器在对应服务/安装仍活跃时同 ID 重发恢复入口；
     * 服务已停/安装已终态时接收器直接忽略，不复活。data 带 kind/id/session
     * 保证不同通知的 PendingIntent 不互相覆盖（extras 不参与 PendingIntent 身份）。
     */
    fun deleteIntent(
        ctx: Context,
        kind: String,
        requestCode: Int,
        pushId: String? = null,
        session: Int = -1,
    ): PendingIntent {
        val intent = Intent(ctx, OngoingNotificationReceiver::class.java)
            .setData(Uri.parse("bbcast://ongoing/$kind/${pushId ?: ""}/$session"))
            .putExtra(EXTRA_KIND, kind)
            .putExtra(EXTRA_PUSH_ID, pushId)
            .putExtra(EXTRA_SESSION, session)
        return PendingIntent.getBroadcast(
            ctx, requestCode, intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
    }

    /** 按版本返回合适的 Notification.Builder */
    fun builder(ctx: Context, channelId: String): Notification.Builder =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            Notification.Builder(ctx, channelId)
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(ctx).setPriority(Notification.PRIORITY_MIN)
        }
}

/** 常驻通知被划掉后的重发入口：只恢复仍活跃的通知，不拉起已停服务。 */
class OngoingNotificationReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        when (intent.getStringExtra(Notify.EXTRA_KIND)) {
            Notify.KIND_AGENT -> AgentService.repostNotificationIfRunning()
            Notify.KIND_SCREEN_CAPTURE -> ScreenCaptureService.repostNotificationIfRunning()
            Notify.KIND_INSTALL -> Pushes.repostInstallNotificationIfActive(
                intent.getStringExtra(Notify.EXTRA_PUSH_ID),
                intent.getIntExtra(Notify.EXTRA_SESSION, -1),
            )
        }
    }
}
