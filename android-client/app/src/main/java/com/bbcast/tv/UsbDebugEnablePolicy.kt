package com.bbcast.tv

/**
 * 无障碍开启 USB 调试的版本分类策略：只做分类，不碰 Context/I/O，
 * 实际扫描/点击仍由无障碍服务执行。
 *
 * 安卓 9（SDK 28）竖屏实测：关于页连点版本号刚开启开发者
 * 模式就高亮 intent 跳开发者选项，1 秒内直接滑到最底部报
 * 找不到 USB 行。AOSP 证据：Settings 高亮不是落点校准，
 * SettingsPreferenceFragment.onResume/onDataSetChanged 按
 * fragment_args_key 在 adapter 里快照 position 后
 * scrollToPosition（新版 HighlightablePreferenceGroupAdapter
 * 延迟 600ms smoothScrollToPosition 同口径），且
 * mPreferenceHighlighted 置位后数据集再变不重定位。开发者
 * 选项页首次创建时 preference 控制器动态增删/可用性过滤，
 * 快照位置与落定后真实行序不一致即可滑过头到底部，之后
 * 无人把行带回来。主页入口开发者模式早已开启、页已落定，
 * 同款高亮才正常。
 *
 * 因此旧版不先触发高亮滚动：普通打开开发者选项落顶部
 * （USB 调试在调试分类首项，竖屏首屏可见，实测截图），
 * 几何识别确认（标题精确匹配+同行右侧未开开关+整行可见）
 * 再点行，几何补点前复核行位置未变，不滑动、不乱点其他
 * 开关。普通打开等满仍未识别（ROM 行序不同不在首屏）才
 * 高亮兜底一次，之后等落定几何识别，超时明确判失败，
 * 不滑动找回。横屏滚动距离短、落定快，不复现。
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
     * 旧版先普通打开开发者选项落顶部几何识别，不先发高亮
     * intent 触发系统快照位置滚动（关于页刚开开发者模式时
     * 实测滑到最底部）。SDK ≥29 保持高亮直达原路径。
     */
    fun plainOpenFirst(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 普通打开后等 USB 行几何识别的最长等待（毫秒）。 */
    const val PLAIN_WAIT_MS = 3_500L

    /**
     * 普通打开等满仍未几何识别时是否高亮兜底一次：只旧版、
     * 只兜底一次。已发过高亮不再重发（重发对已打开的页不
     * 再滚动定位，只会再滑一次）。SDK ≥29 恒不走此兜底，
     * 原高亮重试路径零改动。
     */
    fun highlightFallbackDue(sdkInt: Int, waitMsAgo: Long,
                             highlightSent: Boolean): Boolean =
        legacy(sdkInt) && !highlightSent && waitMsAgo >= PLAIN_WAIT_MS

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
