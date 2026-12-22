package com.bbcast.tv.screenrecord

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Rect
import android.view.Surface
import java.io.ByteArrayOutputStream
import java.io.File

/** 服务端模式帧出口：返回 false 表示连接已断/发送失败，调用方须明确报错。 */
fun interface ScreenRecordFrameSink {
    fun send(frame: ByteArray): Boolean
}

/**
 * 录屏通道接口：三通道（屏幕采集/ADB/无障碍）各自独立文件实现，
 * 只通过本接口被模块调用，不与实时画面/看屏代码混写。
 *
 * 两种模式共用通道、去向不同：
 * - CLIENT：outputFile 非空、sink 为空，本地录成文件，stop 返回成品文件。
 * - SERVER：sink 非空、outputFile 为空，实时编码逐帧上传，
 *   stop 停采集并 flush 编码器后返回 null，不落文件。
 * start 失败抛可读异常（明确报错，不静默换通道）。
 */
interface ScreenRecordChannel {
    suspend fun start(
        ctx: Context,
        settings: ScreenRecordPolicy.Settings,
        plan: ScreenRecordPolicy.Plan,
        outputFile: File?,
        sink: ScreenRecordFrameSink?,
        startNanoUs: Long,
    )

    suspend fun stop(): File?

    /** 服务端模式流错误（编码/采集/发送失败），无错误为 null；stop 后可读。 */
    val streamError: String? get() = null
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

    /** 服务端 GIF 帧载荷：JPEG（与截屏同为 80 质量）。 */
    fun jpegBytes(bmp: Bitmap): ByteArray =
        ByteArrayOutputStream().also { bmp.compress(Bitmap.CompressFormat.JPEG, 80, it) }
            .toByteArray()

    /** 截屏帧绘制到编码器输入 Surface（帧喂 H.264）。 */
    fun drawToSurface(surface: Surface, bmp: Bitmap, w: Int, h: Int) {
        val canvas = surface.lockCanvas(null)
        try {
            canvas.drawBitmap(bmp, null, Rect(0, 0, w, h), null)
        } finally {
            surface.unlockCanvasAndPost(canvas)
        }
    }
}
