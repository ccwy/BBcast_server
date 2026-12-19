package com.bbcast.tv

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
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

    /** 按版本返回合适的 Notification.Builder */
    fun builder(ctx: Context, channelId: String): Notification.Builder =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            Notification.Builder(ctx, channelId)
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(ctx).setPriority(Notification.PRIORITY_MIN)
        }
}
