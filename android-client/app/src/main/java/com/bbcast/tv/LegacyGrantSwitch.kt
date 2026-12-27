package com.bbcast.tv

/**
 * 旧版（Android 8 / SDK 26–27）一键授权开关页策略模块：只做分类，
 * 不碰 Android Context、不做 I/O，实际点击仍由无障碍服务执行。
 *
 * 车机 SDK 27 实测三项几何识别失败：安装未知应用、修改系统设置、
 * 通知使用权。共同点是开关行文案与新版不同、且横屏下开关节点
 * 本身可能不在可见区，通用「关键词关联 checkable 开关」认不到：
 *
 * - 安装未知应用：开关行文案是「允许来自此来源的应用」，通用
 *   关键词只有页标题「安装未知应用」，标题与开关不在同一行，
 *   同行几何关联不上；单开关兜底又要求开关节点可见。
 * - 修改系统设置：开关行文案「允许修改系统设置」虽在通用关键词
 *   里，但开关节点不可见时关联与单开关兜底同样全失效，且该项
 *   没有目标行几何兜底（只有通知读取/后台定位/电池有）。
 * - 通知使用权：旧版是应用列表页，没有新版详情页的「授予通知
 *   使用权」开关行；通用导航文案含页标题「通知使用权」且排在
 *   应用名前，先点中标题挡住本应用行，永远进不到确认弹窗。
 *
 * 修法只在 SDK 26–27 生效：按开关行/应用行文案定位，复核以
 * 实际授权状态为准，防节点点击已切换、文案节点未变化时再补
 * 手势把开关点回去。SDK 28+ 已实测的通用路径不改，避免修
 * 车机坏其他系统。
 *
 * 2026-12-27 车机 v1.2.28 实测补充：安装未知应用页点行文案
 * 中心仍不切换（该 ROM 整行不可点、只有右侧开关可点），故
 * 开关类目标先点同行 checkable 开关节点本身；开关节点不在
 * 无障碍树/不可见时，按行 bounds 右端几何点开关位置（由行
 * 实际 bounds 推导，不是固定屏幕坐标）。
 */
object LegacyGrantSwitch {

    /** 本策略覆盖的系统版本：Android 8.0/8.1（安装未知应用项 26+ 才有）。 */
    fun applies(sdkInt: Int, targetId: String): Boolean =
        sdkInt in 26..27 && targetId in setOf("install", "write_settings", "notify_read")

    /**
     * 开关行/应用行几何点击的文案候选（等值匹配，按序尝试）。
     * 非本策略版本/目标返回空，调用方走通用路径。
     */
    fun rowLabels(sdkInt: Int, targetId: String, appLabel: String): List<String> {
        if (!applies(sdkInt, targetId)) return emptyList()
        return when (targetId) {
            // 旧版开关行文案与页标题不同，行文案优先
            "install" -> listOf(
                "允许来自此来源的应用", "Allow from this source",
                "允许安装未知应用", "Allow install unknown apps",
            )
            "write_settings" -> listOf(
                "允许修改系统设置", "Allow modifying system settings",
            )
            // 详情页开关行优先；列表页点本应用行进确认弹窗，
            // 不点页标题「通知使用权」
            "notify_read" -> listOf(
                "授予通知使用权", "允许通知使用权", "Allow notification access",
                appLabel,
            ).filter { it.isNotEmpty() }
            else -> emptyList()
        }
    }

    /** 是否开关行目标（点开关本身）；通知使用权是列表/详情行，不在此列。 */
    fun isSwitchRow(sdkInt: Int, targetId: String): Boolean =
        applies(sdkInt, targetId) && targetId != "notify_read"

    /** 开关中心是否与行文案同行（中心 Y 落在文案行高内，容半行误差）。 */
    fun sameRow(labelTop: Int, labelBottom: Int, centerY: Int): Boolean {
        val h = labelBottom - labelTop
        if (h <= 0) return false
        return centerY in (labelTop - h / 2)..(labelBottom + h / 2)
    }

    /**
     * 开关节点不可见时行右端开关的几何 X：行右边缘内缩半行高
     * （开关贴右端、内缩量随行高缩放），夹在 24–96px，避免
     * 点到行外或太靠里点中文案区。行太窄返回 null 不乱点。
     */
    fun switchTapX(rowLeft: Int, rowRight: Int, rowHeight: Int): Int? {
        if (rowRight - rowLeft < 200 || rowHeight <= 0) return null
        val inset = (rowHeight / 2).coerceIn(24, 96)
        return rowRight - inset
    }
}
