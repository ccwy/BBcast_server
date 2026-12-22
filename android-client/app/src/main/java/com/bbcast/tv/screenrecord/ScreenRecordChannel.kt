package com.bbcast.tv.screenrecord

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import java.io.File

/**
 * 录屏通道接口：三通道（屏幕采集/ADB/无障碍）各自独立文件实现，
 * 只通过本接口被模块调用，不与实时画面/看屏代码混写。
 * start 失败抛可读异常（明确报错，不静默换通道）；stop 返回成品文件。
 */
interface ScreenRecordChannel {
    suspend fun start(ctx: Context, settings: ScreenRecordPolicy.Settings,
                      plan: ScreenRecordPolicy.Plan, outputFile: File)
    suspend fun stop(): File
}

internal object ScreenRecordSize {
    /** 显示尺寸按长边上限缩放并取偶数（编码器要求）。 */
    fun capped(ctx: Context, maxSide: Int): Pair<Int, Int> {
        val dm = ctx.resources.displayMetrics
        var w = dm.widthPixels
        var h = dm.heightPixels
        val longest = maxOf(w, h)
        if (longest > maxSide) {
            val r = maxSide.toFloat() / longest
            w = (w * r).toInt()
            h = (h * r).toInt()
        }
        return maxOf(2, w / 2 * 2) to maxOf(2, h / 2 * 2)
    }

    fun scaleBitmap(src: Bitmap, w: Int, h: Int): Bitmap =
        if (src.width == w && src.height == h) src
        else Bitmap.createScaledBitmap(src, w, h, true)

    fun decodeJpeg(bytes: ByteArray): Bitmap =
        BitmapFactory.decodeByteArray(bytes, 0, bytes.size)
            ?: throw IllegalStateException("截屏帧解码失败")
}
