package com.bbcast.tv

/**
 * 无障碍开启 USB 调试的版本分类策略：只做分类，不碰 Context/I/O，
 * 实际扫描/点击/滚动仍由无障碍服务执行。
 *
 * 安卓 9（SDK 28）竖屏实测：高亮 intent 能定位到 USB 调试行，
 * 但高亮滚动未落定时点开关未生效、行随即从节点树消失；对已
 * 打开的开发者选项页重发高亮 intent 不再滚动定位，之后旧逻辑
 * 无视「开发者模式检测=true」且本轮已识别过 USB 行，误判开发
 * 者模式未开启转关于页连点 Build 号，在开发者选项页里滚动
 * 8 次找 Build 号必然失败。横屏滚动距离短、落定快，不复现。
 *
 * 修法只在 SDK ≤28 生效：点开关前要求行 bounds 稳定（等高亮
 * 滚动落定）、节点点击走整行而非开关节点、行丢失后在开发者
 * 选项页内滚动查找而不是重发高亮、开发者模式已开启或本轮已
 * 识别过 USB 行时永不转关于页。SDK ≥29（安卓 14 已实测）走
 * 原高亮重试/关于页兜底路径，不改。
 */
object UsbDebugEnablePolicy {

    /** 旧版 Settings 高亮/滚动行为策略覆盖范围（安卓 9 及以下）。 */
    fun legacy(sdkInt: Int): Boolean = sdkInt <= 28

    /** 点开关前要求行 bounds 连续稳定，避免高亮滚动中坐标失效。 */
    fun requireStableRow(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 行 bounds 需稳定的最短时间（毫秒）。 */
    const val ROW_STABLE_MS = 600L

    /** 节点点击走整行（SwitchPreference 行点击即切换），不点开关节点本身。 */
    fun clickRowNode(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 高亮后行未出现/丢失时在开发者选项页内滚动查找，不重发高亮。 */
    fun scrollSearch(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 高亮打开后等滚动落定的时间，超时未见行才开始滚动查找。 */
    const val HIGHLIGHT_SETTLE_MS = 2_500L

    /** 滚动查找上限：先向上回顶，再向下逐屏找 USB 行。 */
    const val SCROLL_UP_MAX = 3
    const val SCROLL_DOWN_MAX = 12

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
