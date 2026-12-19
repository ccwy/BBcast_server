package com.bbcast.tv.calculator

/**
 * 计算历史的纯逻辑：条数上限与文本编解码，无 Android 依赖可独立测试。
 * 存储格式一行一条：时间戳 \t 表达式 \t 结果（表达式/结果只含数字与运算符，无制表符）。
 */
object CalcHistory {
    const val MAX_ENTRIES = 50

    /** 新记录置顶，超上限丢最旧。 */
    fun add(list: List<CalcRecord>, record: CalcRecord): List<CalcRecord> =
        (listOf(record) + list).take(MAX_ENTRIES)

    fun encode(list: List<CalcRecord>): String =
        list.joinToString("\n") { "${it.timeMillis}\t${it.expression}\t${it.result}" }

    /** 坏行跳过不整表丢失；超上限只保留最新。 */
    fun decode(text: String?): List<CalcRecord> {
        if (text.isNullOrEmpty()) return emptyList()
        return text.lineSequence().mapNotNull { line ->
            val parts = line.split('\t')
            if (parts.size != 3) return@mapNotNull null
            val time = parts[0].toLongOrNull() ?: return@mapNotNull null
            if (parts[1].isEmpty() || parts[2].toBigDecimalOrNull() == null) return@mapNotNull null
            CalcRecord(parts[1], parts[2], time)
        }.take(MAX_ENTRIES).toList()
    }
}
