package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.res.Configuration
import android.graphics.Color
import android.os.Build
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.StateListDrawable
import android.view.View
import android.widget.Button
import android.widget.Switch

/**
 * 客户端主题：auto 跟随设备系统深浅色（uiMode），light/dark 手动固定。
 * 手动模式通过改写 Configuration.uiMode 让 -night 资源限定符按选择走；
 * 程序化颜色统一经 [map] 把原深色配色映射到浅色对应色，避免浅底近白字。
 */
object BbTheme {
    private const val PREF = "bbcast"
    private const val KEY = "theme_mode"
    val MODES = listOf("auto", "light", "dark")

    fun mode(ctx: Context): String {
        val m = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY, "auto")
        return if (m in MODES) m!! else "auto"
    }

    fun isLight(ctx: Context): Boolean = when (mode(ctx)) {
        "light" -> true
        "dark" -> false
        else -> (ctx.resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK) != Configuration.UI_MODE_NIGHT_YES
    }

    /** 手动模式改写 uiMode 后再建上下文，drawable-night/color-night 等资源随之切换；auto 原样（系统决定）。 */
    fun wrap(base: Context): Context {
        val m = mode(base)
        if (m == "auto") return base
        val cfg = Configuration(base.resources.configuration)
        val night = if (m == "dark") Configuration.UI_MODE_NIGHT_YES else Configuration.UI_MODE_NIGHT_NO
        cfg.uiMode = (cfg.uiMode and Configuration.UI_MODE_NIGHT_MASK.inv()) or night
        return base.createConfigurationContext(cfg)
    }

    fun cycle(ctx: Context): String {
        val next = MODES[(MODES.indexOf(mode(ctx)) + 1) % MODES.size]
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putString(KEY, next).apply()
        Diag.log("[主题] 切换为${label(Lang.ctx(ctx, "zh-CN"), next)}")
        return next
    }

    fun icon(ctx: Context): String = if (isLight(ctx)) "🌞" else "🌛"

    /**
     * 主题图标代码绘制（浅色太阳/深色月亮）：🌞/🌛 emoji 在车机等旧 ROM
     * 字体缺失时只剩空圆看不见，改 Canvas 画不依赖字形。
     */
    fun iconView(ctx: Context): View {
        val light = isLight(ctx)
        val color = text(ctx)
        return object : View(ctx) {
            private val paint = android.graphics.Paint(android.graphics.Paint.ANTI_ALIAS_FLAG).apply {
                this.color = color
                strokeCap = android.graphics.Paint.Cap.ROUND
            }
            override fun onDraw(canvas: android.graphics.Canvas) {
                val cx = width / 2f
                val cy = height / 2f
                val d = resources.displayMetrics.density
                if (light) {
                    paint.style = android.graphics.Paint.Style.FILL
                    canvas.drawCircle(cx, cy, 5f * d, paint)
                    paint.style = android.graphics.Paint.Style.STROKE
                    paint.strokeWidth = 2f * d
                    for (i in 0 until 8) {
                        val a = Math.PI * i / 4
                        canvas.drawLine(
                            cx + (8f * d * kotlin.math.cos(a)).toFloat(),
                            cy + (8f * d * kotlin.math.sin(a)).toFloat(),
                            cx + (11f * d * kotlin.math.cos(a)).toFloat(),
                            cy + (11f * d * kotlin.math.sin(a)).toFloat(), paint)
                    }
                } else {
                    // 双圆奇偶填充挖出月牙
                    val path = android.graphics.Path().apply {
                        fillType = android.graphics.Path.FillType.EVEN_ODD
                        addCircle(cx, cy, 10f * d, android.graphics.Path.Direction.CW)
                        addCircle(cx + 4.5f * d, cy - 3.5f * d, 8.5f * d, android.graphics.Path.Direction.CW)
                    }
                    paint.style = android.graphics.Paint.Style.FILL
                    canvas.drawPath(path, paint)
                }
            }
        }
    }

    fun label(ctx: Context, m: String = mode(ctx)): String = ctx.getString(when (m) {
        "light" -> R.string.theme_light
        "dark" -> R.string.theme_dark
        else -> R.string.theme_auto
    })

    fun buttonText(ctx: Context): String = "${icon(ctx)} ${label(ctx)}"

    // 语义色（浅/深各一份，浅色下状态色压暗保证对比度）
    fun bg(ctx: Context) = if (isLight(ctx)) 0xFFDFE3E9.toInt() else 0xFF0B0B0D.toInt()
    fun surface(ctx: Context) = if (isLight(ctx)) 0xFFFFFFFF.toInt() else 0xFF1C1C1E.toInt()
    fun text(ctx: Context) = if (isLight(ctx)) 0xFF111113.toInt() else 0xFFF5F5F7.toInt()
    fun muted(ctx: Context) = if (isLight(ctx)) 0xFF2C2C2E.toInt() else 0xFF8E8E93.toInt()
    fun ok(ctx: Context) = if (isLight(ctx)) 0xFF14532D.toInt() else 0xFF32D74B.toInt()
    fun warn(ctx: Context) = if (isLight(ctx)) 0xFF78350F.toInt() else 0xFFFF9F0A.toInt()
    fun bad(ctx: Context) = if (isLight(ctx)) 0xFF991B1B.toInt() else 0xFFFF453A.toInt()
    fun accentText(ctx: Context) = if (isLight(ctx)) 0xFF00458F.toInt() else 0xFF64D2FF.toInt()

    /** 原深色配色 → 浅色对应色；深色原样返回。未知颜色（品牌/状态点等）不动。 */
    fun map(ctx: Context, color: Int): Int {
        if (!isLight(ctx)) return color
        return when (color) {
            0xFFF5F5F7.toInt(), 0xFFE8E8EE.toInt() -> 0xFF111113.toInt()
            0xFFC7C7CC.toInt(), 0xFFD1D1D6.toInt() -> 0xFF1C1C1E.toInt()
            0xFF8E8E93.toInt() -> 0xFF2C2C2E.toInt()
            0xFF636366.toInt() -> 0xFF2C2C2E.toInt()
            0xFF48484A.toInt() -> 0xFF9AA3B1.toInt()
            0xFF0B0B0D.toInt(), 0xFF050507.toInt() -> 0xFFDFE3E9.toInt()
            0xFF1C1C1E.toInt(), 0xFF2C2C30.toInt() -> 0xFFFFFFFF.toInt()
            0xFF3A3A3C.toInt() -> 0xFFAEB6C2.toInt()
            0xFF32D74B.toInt(), 0xFF30D158.toInt(), 0xFF34C759.toInt() -> 0xFF14532D.toInt()
            0xFFFF9F0A.toInt() -> 0xFF78350F.toInt()
            0xFFFF453A.toInt(), 0xFFFF6961.toInt(), 0xFFFE0031.toInt() -> 0xFF991B1B.toInt()
            0xFF64D2FF.toInt() -> 0xFF00458F.toInt()
            0xFF2997FF.toInt() -> 0xFF00458F.toInt()
            0x0FFFFFFF -> 0x1F000000
            0x14FFFFFF -> 0x24000000
            0xF02C2C30.toInt() -> 0xF0FFFFFF.toInt()
            else -> color
        }
    }

    fun diagBg(ctx: Context) = if (isLight(ctx)) 0xFFCFE6CF.toInt() else 0xFF0A0A0C.toInt()
    fun diagText(ctx: Context) = if (isLight(ctx)) 0xFF052E12.toInt() else 0xFFB8F5C8.toInt()

    private fun rounded(ctx: Context, fill: Int, stroke: Int): GradientDrawable =
        GradientDrawable().apply {
            cornerRadius = 999f * ctx.resources.displayMetrics.density
            setColor(fill)
            setStroke((1.5f * ctx.resources.displayMetrics.density).toInt().coerceAtLeast(1), stroke)
        }

    /**
     * 系统默认 Button 在浅色下是浅灰底、文字发淡（截图），统一显式着色：
     * 浅灰实底 + 深描边 + 粗体深字；按下/聚焦再深一档。深色保持深灰底浅字。
     */
    fun styleButton(btn: Button, textColor: Int? = null) {
        val ctx = btn.context
        val light = isLight(ctx)
        val normal = rounded(ctx, if (light) 0xFFC3CAD4.toInt() else 0xFF2C2C2E.toInt(),
            if (light) 0xFF48484A.toInt() else 0xFF48484A.toInt())
        val pressed = rounded(ctx, if (light) 0xFF9AA3B1.toInt() else 0xFF48484A.toInt(),
            if (light) 0xFF111113.toInt() else 0xFF8E8E93.toInt())
        btn.background = StateListDrawable().apply {
            addState(intArrayOf(android.R.attr.state_pressed), pressed)
            addState(intArrayOf(android.R.attr.state_focused), pressed)
            addState(intArrayOf(), normal)
        }
        btn.setTextColor(textColor ?: text(ctx))
        btn.typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
        btn.stateListAnimator = null
    }

    /**
     * 开关显式着色：系统 Switch 轨道 drawable 自带半透明 alpha，tint 深绿乘 alpha 后
     * 变浅薄荷色（截图），改自定义不透明轨道/滑块：开=深绿轨白钮，关=深灰轨白钮，
     * 均带深描边；文字粗体状态色。
     */
    fun styleSwitch(sw: Switch, okState: Boolean) {
        val ctx = sw.context
        val light = isLight(ctx)
        val d = ctx.resources.displayMetrics.density
        fun track(fill: Int, stroke: Int) = GradientDrawable().apply {
            cornerRadius = 999f * d
            setColor(fill)
            setStroke((1.5f * d).toInt().coerceAtLeast(1), stroke)
            setSize((48 * d).toInt(), (28 * d).toInt())
        }
        fun thumb(stroke: Int) = GradientDrawable().apply {
            shape = GradientDrawable.OVAL
            setColor(0xFFFFFFFF.toInt())
            setStroke((1.5f * d).toInt().coerceAtLeast(1), stroke)
            setSize((22 * d).toInt(), (22 * d).toInt())
        }
        val onFill = if (light) 0xFF14532D.toInt() else 0xFF1F9E48.toInt()
        val onStroke = if (light) 0xFF0A2E19.toInt() else 0xFF14532D.toInt()
        val offFill = if (light) 0xFF636366.toInt() else 0xFF48484A.toInt()
        val offStroke = if (light) 0xFF2C2C2E.toInt() else 0xFF8E8E93.toInt()
        sw.trackDrawable = StateListDrawable().apply {
            addState(intArrayOf(android.R.attr.state_checked), track(onFill, onStroke))
            addState(intArrayOf(), track(offFill, offStroke))
        }
        sw.thumbDrawable = StateListDrawable().apply {
            addState(intArrayOf(android.R.attr.state_checked), thumb(onStroke))
            addState(intArrayOf(), thumb(offStroke))
        }
        sw.thumbTintList = null
        sw.trackTintList = null
        sw.switchMinWidth = (48 * d).toInt()
        sw.setTextColor(if (okState) ok(ctx) else warn(ctx))
        sw.typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
    }

    fun parse(ctx: Context, hex: String): Int = map(ctx, Color.parseColor(hex))

    /**
     * 弹窗统一入口：系统 DeviceDefault 弹窗主题只跟系统深浅、不跟手动主题，
     * 手动浅色+系统深色时弹窗仍是深底（或反之）。按当前实际主题选 Light/普通弹窗主题。
     */
    fun dialog(ctx: Context): AlertDialog.Builder = AlertDialog.Builder(ctx,
        if (isLight(ctx)) android.R.style.Theme_DeviceDefault_Light_Dialog_Alert
        else android.R.style.Theme_DeviceDefault_Dialog_Alert)

    /** show 后再显式着色兜底（各 OEM 弹窗主题不一致）：底色/标题/正文/按钮按当前主题，保证浅色可读。 */
    fun styleDialog(dlg: AlertDialog) {
        val ctx = dlg.context
        dlg.window?.setBackgroundDrawable(GradientDrawable().apply {
            cornerRadius = 16f * ctx.resources.displayMetrics.density
            setColor(surface(ctx))
        })
        dlg.findViewById<android.widget.TextView>(android.R.id.title)?.setTextColor(text(ctx))
        dlg.findViewById<android.widget.TextView>(android.R.id.message)?.setTextColor(text(ctx))
        for (which in intArrayOf(AlertDialog.BUTTON_POSITIVE, AlertDialog.BUTTON_NEGATIVE, AlertDialog.BUTTON_NEUTRAL)) {
            dlg.getButton(which)?.apply {
                setTextColor(accentText(ctx))
                typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
            }
        }
    }

    /**
     * 切换语言/主题：原地更新 Configuration 后重建界面，不走 Activity.recreate。
     * 安卓 9 上 recreate 会拆掉旧窗口 Surface、新窗口首帧未画出前露黑底，
     * 窗口底色改对了仍闪一下黑屏（v1.0.33 实测）；原地重建窗口不拆，无黑闪。
     * auto 时 locale/uiMode 取系统配置（手动切回 auto 不能沿用手动值）。
     */
    fun refresh(act: Activity, rebuild: () -> Unit) {
        val sys = android.content.res.Resources.getSystem().configuration
        val cfg = Configuration(act.resources.configuration)
        val locale = when (Lang.mode(act)) {
            "zh" -> java.util.Locale.forLanguageTag("zh-Hans-CN")
            "en" -> java.util.Locale.ENGLISH
            else -> Lang.systemLocale(sys)
        }
        cfg.setLocale(locale)
        if (Build.VERSION.SDK_INT >= 24) cfg.setLocales(android.os.LocaleList(locale))
        val night = when (mode(act)) {
            "dark" -> Configuration.UI_MODE_NIGHT_YES
            "light" -> Configuration.UI_MODE_NIGHT_NO
            else -> sys.uiMode and Configuration.UI_MODE_NIGHT_MASK
        }
        cfg.uiMode = (cfg.uiMode and Configuration.UI_MODE_NIGHT_MASK.inv()) or night
        @Suppress("DEPRECATION")
        act.resources.updateConfiguration(cfg, act.resources.displayMetrics)
        applyWindow(act)
        rebuild()
    }

    /** 状态栏/导航栏跟随主题，浅色用深色图标避免白底白字。 */
    fun applyWindow(act: Activity) {
        val light = isLight(act)
        // 窗口底色跟随主题：切换重建时不闪系统主题的底色
        act.window.setBackgroundDrawable(android.graphics.drawable.ColorDrawable(bg(act)))
        act.window.statusBarColor = bg(act)
        act.window.navigationBarColor = bg(act)
        var flags = act.window.decorView.systemUiVisibility
        flags = if (light) flags or View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR
        else flags and View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR.inv()
        if (Build.VERSION.SDK_INT >= 26) {
            flags = if (light) flags or View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR
            else flags and View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR.inv()
        }
        act.window.decorView.systemUiVisibility = flags
    }
}
