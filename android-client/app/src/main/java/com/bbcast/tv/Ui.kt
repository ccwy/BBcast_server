package com.bbcast.tv

import android.content.Context
import android.graphics.Bitmap
import android.graphics.Color
import android.graphics.drawable.Drawable
import android.graphics.drawable.GradientDrawable
import android.view.View
import android.widget.TextView
import com.google.zxing.BarcodeFormat
import com.google.zxing.EncodeHintType
import com.google.zxing.qrcode.QRCodeWriter
import kotlin.math.roundToInt

/** 设计稿里反复出现的视觉元素：彩色图标块、状态点、焦点放大、二维码。 */
object Ui {
    // 设计稿 .c-*：图标块的渐变色（上 → 下）
    val BLUE = intArrayOf(0xFF0F5FA8.toInt(), 0xFF00458F.toInt())
    val GREEN = intArrayOf(0xFF17803A.toInt(), 0xFF14532D.toInt())
    val ORANGE = intArrayOf(0xFFD97706.toInt(), 0xFF9A3412.toInt())
    val RED = intArrayOf(0xFFC81E1E.toInt(), 0xFF991B1B.toInt())
    val GRAY = intArrayOf(0xFF48484A.toInt(), 0xFF2C2C2E.toInt())
    val INDIGO = intArrayOf(0xFF4F46E5.toInt(), 0xFF3730A3.toInt())
    val TEAL = intArrayOf(0xFF0E7490.toInt(), 0xFF155E75.toInt())
    val DARK = intArrayOf(0xFF2C2C2E.toInt(), 0xFF111113.toInt())

    /** 推送记录的首字母图标：按文件名取色，与网页 app.js 的取法一致（UTF-16 码元之和 % 6） */
    fun appColors(name: String): IntArray = listOf(BLUE, GREEN, ORANGE, INDIGO, TEAL, RED)[name.sumOf { it.code } % 6]

    /** 文件大小：68.7 MB；不到 1 MB 的显示 KB（与网页 app.js 一致） */
    fun mb(bytes: Long) = if (bytes < 1048576) "${(bytes + 1023) / 1024} KB" else "%.1f MB".format(bytes / 1048576.0)

    /** 记录时间：今天显示“21:02”，昨天显示“昨天”，更早显示“11-17”（与网页 app.js 一致） */
    fun day(ctx: Context, time: Long): String {
        // java.time 是 API26，低版本用 Calendar 等价实现
        val t = java.util.Calendar.getInstance().apply { timeInMillis = time }
        val today = java.util.Calendar.getInstance()
        val yesterday = java.util.Calendar.getInstance().apply { add(java.util.Calendar.DAY_OF_YEAR, -1) }
        fun sameDay(a: java.util.Calendar, b: java.util.Calendar) =
            a.get(java.util.Calendar.YEAR) == b.get(java.util.Calendar.YEAR) &&
                a.get(java.util.Calendar.DAY_OF_YEAR) == b.get(java.util.Calendar.DAY_OF_YEAR)
        return when {
            sameDay(t, today) -> "%02d:%02d".format(
                t.get(java.util.Calendar.HOUR_OF_DAY), t.get(java.util.Calendar.MINUTE))
            sameDay(t, yesterday) -> ctx.getString(R.string.yesterday)
            else -> "%02d-%02d".format(
                t.get(java.util.Calendar.MONTH) + 1, t.get(java.util.Calendar.DAY_OF_MONTH))
        }
    }

    // 设计稿 .dot：状态点颜色
    const val DOT_OK = 0xFF17803A.toInt()
    const val DOT_WARN = 0xFFB45309.toInt()
    const val DOT_ERROR = 0xFFB91C1C.toInt()
    const val DOT_IDLE = 0xFF2C2C2E.toInt()

    fun dp(ctx: Context, v: Float) = (v * ctx.resources.displayMetrics.density).roundToInt()

    /**
     * 界面按设备的 960×540 dp 设计。屏幕比这小时（例如 5 寸 720p 触屏设备，约 640×360 dp），
     * 按长边比 960、短边比 540 调小 density，整页等比缩小，和设备上看到的一样（竖屏启动的服务比例也一致）。设备（960×540 dp）原样不动。
     * 界面（Activity）和无障碍浮层调用。
     */
    fun fit(baseIn: Context): Context {
        val base = BbTheme.wrap(Lang.wrap(baseIn))
        val cfg = base.resources.configuration
        val w = maxOf(cfg.screenWidthDp, cfg.screenHeightDp)
        val h = minOf(cfg.screenWidthDp, cfg.screenHeightDp)
        val scale = minOf(w / 960f, h / 540f)
        if (scale >= 1f) return base
        val c = android.content.res.Configuration(cfg)
        c.densityDpi = (cfg.densityDpi * scale).toInt()
        c.screenWidthDp = (cfg.screenWidthDp / scale).toInt()
        c.screenHeightDp = (cfg.screenHeightDp / scale).toInt()
        c.smallestScreenWidthDp = (cfg.smallestScreenWidthDp / scale).toInt()
        return base.createConfigurationContext(c)
    }

    /** 圆角彩色图标块（设计稿 .sq） */
    fun square(ctx: Context, colors: IntArray, radiusDp: Float): Drawable {
        // 图标块上是白色图标，深灰块浅色下也保持深底，否则白图标压浅灰底看不见
        return GradientDrawable(GradientDrawable.Orientation.TOP_BOTTOM, colors).apply { cornerRadius = dp(ctx, radiusDp).toFloat() }
    }

    /** 文字左侧加一个图标或状态点 */
    fun setLeading(view: TextView, drawable: Drawable, sizeDp: Float) {
        val px = dp(view.context, sizeDp)
        drawable.setBounds(0, 0, px, px)
        view.setCompoundDrawablesRelative(drawable, null, null, null)
    }

    fun dot(color: Int): Drawable = GradientDrawable().apply {
        shape = GradientDrawable.OVAL
        setColor(color)
    }

    fun icon(ctx: Context, res: Int, color: Int): Drawable = ctx.getDrawable(res)!!.mutate().apply { setTint(BbTheme.map(ctx, color)) }

    /** 焦点规范：获得焦点的控件放大 4% 并浮到最上层 */
    fun scaleOnFocus(vararg views: View) {
        for (v in views) v.setOnFocusChangeListener { view, focused ->
            val s = if (focused) 1.04f else 1f
            view.animate().scaleX(s).scaleY(s).setDuration(150).start()
            view.translationZ = if (focused) dp(view.context, 8f).toFloat() else 0f
        }
    }

    /** 代码里搭界面用的文字（设置页、首次引导） */
    fun text(ctx: Context, value: String, size: Float, color: Int, bold: Boolean = false, medium: Boolean = false) = TextView(ctx).apply {
        text = value
        textSize = size
        setTextColor(BbTheme.map(ctx, color))
        if (bold) setTypeface(typeface, android.graphics.Typeface.BOLD)
        if (medium) typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.NORMAL)
    }

    /** 设计稿 .bt 按钮，获得焦点时放大 */
    fun button(ctx: Context, label: String, onClick: () -> Unit) = TextView(ctx, null, 0, R.style.Btn).apply {
        text = label
        setOnClickListener { onClick() }
        scaleOnFocus(this)
    }

    /** 自适应大小、带上边距 / 左边距的 LinearLayout 布局参数 */
    fun wrap(ctx: Context, top: Float = 0f, start: Float = 0f) =
        android.widget.LinearLayout.LayoutParams(android.widget.LinearLayout.LayoutParams.WRAP_CONTENT, android.widget.LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            topMargin = dp(ctx, top)
            marginStart = dp(ctx, start)
        }

    fun qr(content: String, sizePx: Int): Bitmap {
        // 外面已有白色圆角底，二维码自带的留白只保留 1 格
        val m = QRCodeWriter().encode(content, BarcodeFormat.QR_CODE, sizePx, sizePx, mapOf(EncodeHintType.MARGIN to 1))
        val px = IntArray(m.width * m.height) { if (m[it % m.width, it / m.width]) Color.BLACK else Color.WHITE }
        return Bitmap.createBitmap(px, m.width, m.height, Bitmap.Config.ARGB_8888)
    }
}
