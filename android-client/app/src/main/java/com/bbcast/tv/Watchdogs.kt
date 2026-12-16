package com.bbcast.tv

import android.content.Context
import org.json.JSONObject

/**
 * 客户端看门狗开关：5 个看门狗逐个可开关，默认全部开启，本地持久化（重启保持），
 * 入网/state 上报服务端落库，网页修改经 cfg 下发即时生效（数据库为真值）。
 * 服务端下载停滞看门狗不在内：它在服务端进程、与设备无关，不随设备下发。
 */
object Watchdogs {
    const val KEEP_ALIVE = "keepAlive"      // 保活：15 分钟 Alarm 拉回被杀进程
    const val FRAME = "frame"               // 收帧：45 秒无服务端帧主动断开重连
    const val HANDSHAKE = "handshake"       // 握手：15 秒未验签判失败重连
    const val AUDIO = "audio"               // 音频输出：2 秒无音频释放扬声器
    const val ACCESSIBILITY = "accessibility" // 无障碍自恢复：30 秒检查被关写回

    val KEYS = listOf(KEEP_ALIVE, FRAME, HANDSHAKE, AUDIO, ACCESSIBILITY)

    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)

    fun enabled(ctx: Context, key: String): Boolean =
        prefs(ctx).getBoolean("wd_$key", true)

    /** 当前全部开关（入网/state 上报用）。 */
    fun all(ctx: Context): JSONObject {
        val o = JSONObject()
        for (k in KEYS) o.put(k, enabled(ctx, k))
        return o
    }

    /**
     * 应用服务端下发的开关（可只带部分键）：持久化并即时启停各看门狗。
     * 返回是否有变化；无变化不记日志（握手每次都下发）。
     */
    fun apply(ctx: Context, data: JSONObject): Boolean {
        val p = prefs(ctx)
        val changed = mutableListOf<String>()
        val ed = p.edit()
        for (k in KEYS) {
            if (!data.has(k)) continue
            val want = data.optBoolean(k, true)
            if (p.getBoolean("wd_$k", true) != want) {
                ed.putBoolean("wd_$k", want)
                changed.add("$k=${if (want) "开" else "关"}")
            }
        }
        if (changed.isEmpty()) return false
        ed.apply()
        // 即时生效：保活闹钟布防/取消、音频输出看门狗启停；
        // 收帧由 AgentService 通知当前连接刷新，无障碍下一轮检查（≤30 秒）按新开关走，
        // 握手看门狗下次连接按新开关走。
        if (enabled(ctx, KEEP_ALIVE)) KeepAlive.scheduleWatchdog(ctx) else KeepAlive.cancelWatchdog(ctx)
        AudioPlayer.setWatchdogEnabled(enabled(ctx, AUDIO))
        Diag.log("[设置] 看门狗开关已更新：${changed.joinToString("、")}")
        return true
    }
}
