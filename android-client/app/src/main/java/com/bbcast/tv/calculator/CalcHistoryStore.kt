package com.bbcast.tv.calculator

import android.content.Context

/** 计算历史持久化：SharedPreferences 私有存储，重启/覆盖安装保留，卸载清除。 */
class CalcHistoryStore(ctx: Context) {
    private val prefs = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)

    fun load(): List<CalcRecord> = CalcHistory.decode(prefs.getString(KEY, null))

    fun save(list: List<CalcRecord>) {
        prefs.edit().putString(KEY, CalcHistory.encode(list)).apply()
    }

    fun clear() {
        prefs.edit().remove(KEY).apply()
    }

    private companion object {
        const val PREF = "bbcast_calculator"
        const val KEY = "history"
    }
}
