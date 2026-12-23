package com.bbcast.tv

/**
 * 无障碍开启 USB 调试的版本分类策略：只做分类，不碰 Context/I/O，
 * 实际扫描/点击仍由无障碍服务执行。
 *
 * 安卓 9（SDK 28）竖屏实测：主页 USB 开关同款高亮 intent 能
 * 直接定位到 USB 调试行，但快速滑动中行未被识别就划过；
 * v1.2.7 页内滚动查找（回顶+整页下滑）把高亮定位好的行直接
 * 划走跳过，开关点击 0 次。滑动查找整段撤掉：只高亮定位
 * 一次，之后不滑动、不重发高亮，等行落定后几何识别确认
 * （标题精确匹配+同行右侧未开开关+整行可见）再点行，几何
 * 补点前复核行位置未变，不乱点其他开关。等待超时明确判
 * 失败，不滑动找回。横屏滚动距离短、落定快，不复现。
 *
 * 修法只在 SDK ≤28 生效。SDK ≥29（安卓 14 已实测）走原
 * 高亮重试/关于页兜底路径，不改。
 */
object UsbDebugEnablePolicy {

    /** 旧版 Settings 高亮行为策略覆盖范围（安卓 9 及以下）。 */
    fun legacy(sdkInt: Int): Boolean = sdkInt <= 28

    /** 点行前要求行 bounds 短暂稳定，避免高亮滚动中坐标失效。 */
    fun requireStableRow(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 行 bounds 需稳定的最短时间（毫秒）：落定即点，不久等。 */
    const val ROW_STABLE_MS = 250L

    /** 节点点击走整行（SwitchPreference 行点击即切换），不点开关节点本身。 */
    fun clickRowNode(sdkInt: Int): Boolean = legacy(sdkInt)

    /**
     * 高亮定位后等行几何识别的最长等待（毫秒），从开发者选项
     * 页首次出现计时（页未出现从打开计时）。超时未识别明确
     * 判失败，不滑动查找、不重发高亮多次滑动。
     */
    const val HIGHLIGHT_WAIT_MS = 12_000L

    fun highlightWaitExpired(sdkInt: Int, waitMsAgo: Long): Boolean =
        legacy(sdkInt) && waitMsAgo >= HIGHLIGHT_WAIT_MS

    /** 整行完全在屏内才算几何识别确认，半行可见等落定不点。 */
    fun rowFullyVisible(rowTop: Int, rowBottom: Int, screenH: Int): Boolean =
        rowTop >= 0 && rowBottom <= screenH && rowBottom > rowTop

    /**
     * 是否允许转关于页连点 Build 号兜底。
     * 旧版：本轮已识别过 USB 行说明开发者选项页真实可达，不许
     * 误判未开启；开发者模式检测已开启时同样不许，问题在定位
     * 不在开发者模式。检测未开启时仍可兜底。
     * SDK ≥29（安卓 14 正常）恒允许，保持原路径零改动。
     */
    fun forceAboutAllowed(sdkInt: Int, devModeOn: Boolean, rowRecognized: Boolean): Boolean {
        if (!legacy(sdkInt)) return true
        if (rowRecognized) return false
        if (devModeOn) return false
        return true
    }
}
