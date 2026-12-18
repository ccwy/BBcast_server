package com.bbcast.tv

import android.content.Context
import android.content.res.Configuration
import java.util.Locale
import java.util.concurrent.ConcurrentHashMap

/**
 * 要给用户看的一句话：存文案编号和参数，用到时再按语言生成。
 * 设备界面用设备的系统语言；推给网页时用那个网页的语言。参数也可以是 Msg。
 */
class Msg(val id: Int, vararg val args: Any) {
    fun text(ctx: Context): String = ctx.getString(id, *args.map { if (it is Msg) it.text(ctx) else it }.toTypedArray())

    // 状态（TvState）靠相等判断有没有变化
    override fun equals(other: Any?) = other is Msg && other.id == id && other.args.contentEquals(args)
    override fun hashCode() = id * 31 + args.contentHashCode()
}

/**
 * 客户端界面语言：auto 跟随系统（默认），zh/en 手动固定，持久化在 SharedPreferences。
 * 手动模式通过改写 Configuration locale 让 values-zh/values 资源按选择走（与 BbTheme 同理）。
 * 网页语言归类（of/app）也在此。
 */
object Lang {
    private const val PREF = "bbcast"
    private const val KEY = "lang_mode"
    val MODES = listOf("auto", "zh", "en")

    /** 系统首选语言：getLocales 是 API24，API23 用旧 locale 字段 */
    fun systemLocale(cfg: Configuration): Locale =
        if (android.os.Build.VERSION.SDK_INT >= 24) cfg.locales[0]
        else @Suppress("DEPRECATION") cfg.locale

    fun mode(ctx: Context): String {
        val m = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY, "auto")
        return if (m in MODES) m!! else "auto"
    }

    /** 实际显示语言：手动 zh/en 直接用；auto 按系统语言（中文→zh，其余→en） */
    fun effective(ctx: Context): String = when (val m = mode(ctx)) {
        "zh", "en" -> m
        else -> if (systemLocale(ctx.resources.configuration).language == "zh") "zh" else "en"
    }

    /** 手动模式改写 locale 后再建上下文，字符串资源随之切换；auto 原样（系统决定）。 */
    fun wrap(base: Context): Context {
        val m = mode(base)
        if (m == "auto") return base
        val locale = if (m == "zh") Locale.forLanguageTag("zh-Hans-CN") else Locale.ENGLISH
        val cfg = Configuration(base.resources.configuration)
        cfg.setLocale(locale)
        if (android.os.Build.VERSION.SDK_INT >= 24) cfg.setLocales(android.os.LocaleList(locale))
        return base.createConfigurationContext(cfg)
    }

    fun cycle(ctx: Context): String {
        val next = MODES[(MODES.indexOf(mode(ctx)) + 1) % MODES.size]
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit().putString(KEY, next).apply()
        Diag.log("[语言] 切换为${when (next) { "zh" -> "中文"; "en" -> "English"; else -> "跟随系统" }}")
        return next
    }

    fun label(ctx: Context, m: String = mode(ctx)): String = ctx.getString(when (m) {
        "zh" -> R.string.lang_zh
        "en" -> R.string.lang_en
        else -> R.string.lang_auto
    })

    /** 语言按钮文字：当前实际语言 中/EN（auto 时另加小 A 角标，见 MainActivity） */
    fun buttonText(ctx: Context): String = if (effective(ctx) == "zh") "中" else "EN"

    /** 浏览器给的语言（如 zh-Hant-HK、ja-JP）归到五种之一 */
    fun of(raw: String?): String {
        val tag = (raw ?: "").lowercase()
        return when {
            tag.startsWith("zh") -> if ("hant" in tag || "-tw" in tag || "-hk" in tag || "-mo" in tag) "zh-TW" else "zh-CN"
            tag.startsWith("ja") -> "ja"
            tag.startsWith("ko") -> "ko"
            else -> "en"
        }
    }

    /** 当前应用的界面语言：手动选择优先；否则安卓 13+ 按应用语言，再否则系统语言 */
    fun app(ctx: Context): String {
        when (mode(ctx)) {
            "zh" -> return "zh-CN"
            "en" -> return "en"
        }
        val tag = if (android.os.Build.VERSION.SDK_INT >= 33) {
            ctx.getSystemService(android.app.LocaleManager::class.java).applicationLocales.takeIf { !it.isEmpty }?.get(0)?.toLanguageTag()
        } else null
        return of(tag ?: systemLocale(ctx.resources.configuration).toLanguageTag())
    }

    /**
     * 写进日志、诊断的文字一律简体中文，不随设备语言变：读日志的是开发者，各国用户发来的诊断要能直接看懂。
     * 界面给用户看的文字不要用它
     */
    fun log(msg: Msg) = msg.text(ctx(App.ctx, "zh-CN"))

    fun log(id: Int) = log(Msg(id))

    private val contexts = ConcurrentHashMap<String, Context>()

    /** 空闲释放语言 Context 缓存，下次使用按需重建。 */
    fun clearCache() { contexts.clear() }

    /** 按网页语言取资源用的 Context（资源目录是 values（英文）与 values-zh（中文，覆盖简繁 locale）） */
    fun ctx(base: Context, lang: String): Context = contexts.getOrPut(
        // 缓存键带深浅色：系统切换深浅后浮层不能还拿旧 uiMode 的上下文
        lang + "/" + (base.resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK)
    ) {
        val locale = when (lang) {
            "zh-CN" -> Locale.forLanguageTag("zh-Hans-CN")
            "zh-TW" -> Locale.forLanguageTag("zh-Hant-TW")
            else -> Locale.forLanguageTag(lang)
        }
        // 静态缓存只挂 applicationContext：base 可能是 Activity/Service，
        // 直接 createConfigurationContext 会把已销毁的宿主长期持有泄漏；
        // uiMode 从 base 抄过来保持深浅资源变体不变
        val app = base.applicationContext
        app.createConfigurationContext(Configuration(app.resources.configuration).apply {
            uiMode = base.resources.configuration.uiMode
            setLocale(locale)
        })
    }
}
