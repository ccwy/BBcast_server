package com.bbcast.tv

import android.app.Activity
import android.content.Context
import android.content.res.Configuration
import android.graphics.Color
import android.os.Build
import android.view.View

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
        Diag.log("[主题] 切换为${label(ctx, next)}")
        return next
    }

    fun icon(ctx: Context): String = if (isLight(ctx)) "🌞" else "🌛"

    fun label(ctx: Context, m: String = mode(ctx)): String = when (m) {
        "light" -> "浅色"
        "dark" -> "深色"
        else -> "跟随设备"
    }

    fun buttonText(ctx: Context): String = "${icon(ctx)} ${label(ctx)}"

    // 语义色（浅/深各一份，浅色下状态色压暗保证对比度）
    fun bg(ctx: Context) = if (isLight(ctx)) 0xFFF5F5F7.toInt() else 0xFF0B0B0D.toInt()
    fun surface(ctx: Context) = if (isLight(ctx)) 0xFFFFFFFF.toInt() else 0xFF1C1C1E.toInt()
    fun text(ctx: Context) = if (isLight(ctx)) 0xFF111113.toInt() else 0xFFF5F5F7.toInt()
    fun muted(ctx: Context) = if (isLight(ctx)) 0xFF636366.toInt() else 0xFF8E8E93.toInt()
    fun ok(ctx: Context) = if (isLight(ctx)) 0xFF15803D.toInt() else 0xFF32D74B.toInt()
    fun warn(ctx: Context) = if (isLight(ctx)) 0xFFB45309.toInt() else 0xFFFF9F0A.toInt()
    fun bad(ctx: Context) = if (isLight(ctx)) 0xFFDC2626.toInt() else 0xFFFF453A.toInt()
    fun accentText(ctx: Context) = if (isLight(ctx)) 0xFF0060DF.toInt() else 0xFF64D2FF.toInt()

    /** 原深色配色 → 浅色对应色；深色原样返回。未知颜色（品牌/状态点等）不动。 */
    fun map(ctx: Context, color: Int): Int {
        if (!isLight(ctx)) return color
        return when (color) {
            0xFFF5F5F7.toInt(), 0xFFE8E8EE.toInt() -> 0xFF111113.toInt()
            0xFFC7C7CC.toInt(), 0xFFD1D1D6.toInt() -> 0xFF2C2C2E.toInt()
            0xFF8E8E93.toInt() -> 0xFF636366.toInt()
            0xFF636366.toInt() -> 0xFF86868B.toInt()
            0xFF48484A.toInt() -> 0xFFC7C7CC.toInt()
            0xFF0B0B0D.toInt(), 0xFF050507.toInt() -> 0xFFF5F5F7.toInt()
            0xFF1C1C1E.toInt(), 0xFF2C2C30.toInt() -> 0xFFFFFFFF.toInt()
            0xFF3A3A3C.toInt() -> 0xFFD9D9DE.toInt()
            0xFF32D74B.toInt(), 0xFF30D158.toInt() -> 0xFF15803D.toInt()
            0xFFFF9F0A.toInt() -> 0xFFB45309.toInt()
            0xFFFF453A.toInt(), 0xFFFF6961.toInt() -> 0xFFDC2626.toInt()
            0xFF64D2FF.toInt() -> 0xFF0060DF.toInt()
            0xFF2997FF.toInt() -> 0xFF0060DF.toInt()
            0x0FFFFFFF -> 0x0F000000
            0x14FFFFFF -> 0x14000000
            0xF02C2C30.toInt() -> 0xF0FFFFFF.toInt()
            else -> color
        }
    }

    fun parse(ctx: Context, hex: String): Int = map(ctx, Color.parseColor(hex))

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
