package com.bbcast.tv

import android.content.Context

/**
 * 服务端 RTC 全局开关（环境变量 RTC_ENABLED）：RTC 涉及 TURN 端口占用，
 * 只能在服务端启动环境变量里确认，客户端不设本地开关，只接收握手 cfg 下发。
 * 状态本地持久化：下次连接 hello 的 caps 就能报对（关=ws），不必等 cfg 才纠正；
 * 从未收到过下发时默认开启，与服务端默认 RTC_ENABLED=true 一致。
 */
object RtcGate {
    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)

    fun enabled(ctx: Context): Boolean =
        prefs(ctx).getBoolean("rtc_enabled", true)

    /** hello 上报的传输能力：full 包且服务端 RTC 开才报 full，否则 ws（前端强制仅 WS）。 */
    fun caps(ctx: Context): String =
        if (BuildConfig.TRANSPORT == "full" && enabled(ctx)) "full" else "ws"

    /**
     * 应用服务端下发的开关：持久化，返回是否有变化。
     * 无变化不记日志（每次握手都下发）；变化记一条中文诊断日志。
     * 实际启停 RtcSession 由 AgentService 按返回值处理。
     */
    fun apply(ctx: Context, want: Boolean): Boolean {
        if (enabled(ctx) == want) return false
        // commit 同步落盘：刚下发就被杀/断电也不能回退，否则下次 hello caps 又报反
        prefs(ctx).edit().putBoolean("rtc_enabled", want).commit()
        Diag.log(
            if (want) "[设置] 服务端 RTC 已开启，WebRTC 可用"
            else "[设置] 服务端 RTC 已关闭（RTC_ENABLED=false），不发起 WebRTC，实时画面走 WS 中继"
        )
        return true
    }
}
