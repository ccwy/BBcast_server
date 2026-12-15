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

/** 网页的语言：和 web/i18n.js 一样只有五种，其他一律英文 */
object Lang {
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

    /** 当前应用的界面语言：安卓 13+ 设了按应用语言时优先用它，否则取系统语言 */
    fun app(ctx: Context): String {
        val tag = if (android.os.Build.VERSION.SDK_INT >= 33) {
            ctx.getSystemService(android.app.LocaleManager::class.java).applicationLocales.takeIf { !it.isEmpty }?.get(0)?.toLanguageTag()
        } else null
        return of(tag ?: ctx.resources.configuration.locales[0].toLanguageTag())
    }

    /**
     * 写进日志、诊断的文字一律简体中文，不随设备语言变：读日志的是开发者，各国用户发来的诊断要能直接看懂。
     * 界面给用户看的文字不要用它
     */
    fun log(msg: Msg) = msg.text(ctx(App.ctx, "zh-CN"))

    fun log(id: Int) = log(Msg(id))

    private val contexts = ConcurrentHashMap<String, Context>()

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
        base.createConfigurationContext(Configuration(base.resources.configuration).apply { setLocale(locale) })
    }
}
