package com.bbcast.tv

/**
 * 无障碍开启 USB 调试的版本分类策略：只做分类与纯判定，
 * 不碰 Context/I/O，实际扫描/滑动/点击仍由无障碍服务执行。
 *
 * 安卓 9（SDK 28）竖屏实测：高亮 intent 在开发者选项页会
 * 错位高亮其他项并快速滑过 USB 调试行；旧滑动查找间隔太短，
 * 页面未停稳就继续滑动，中间页根本来不及识别。旧版因此不靠
 * 高亮定位：普通打开开发者选项后逐页慢速滑动，每滑一页必须
 * 等页面停稳并完成一次扫描，几何确认 USB 调试行（标题精确
 * 匹配+同行右侧未开开关+整行/开关完全可见）才点击。先向上
 * 逐页扫到顶部，再向下逐页扫到底部；每页只滑约半屏并保留
 * 重叠区，避免 USB 行被整页跳过。半行可见只小步调整，不点。
 *
 * 修法只在 SDK ≤28 生效。SDK ≥29（安卓 14 已实测正常）走原
 * 高亮重试/关于页兜底路径，零改动。
 */
object UsbDebugEnablePolicy {

    /** 旧版逐页慢速查找策略覆盖范围（安卓 9 及以下）。 */
    fun legacy(sdkInt: Int): Boolean = sdkInt <= 28

    /** 点行前要求行 bounds 短暂稳定，避免页面滑动中坐标失效。 */
    fun requireStableRow(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 行 bounds 需稳定的最短时间（毫秒）。 */
    const val ROW_STABLE_MS = 250L

    /** 节点点击走整行（SwitchPreference 行点击即切换），不点开关节点本身。 */
    fun clickRowNode(sdkInt: Int): Boolean = legacy(sdkInt)

    /**
     * 旧版先普通打开开发者选项逐页查找，不发高亮 intent 触发
     * 系统快速滚动。SDK ≥29 保持高亮直达原路径。
     */
    fun plainOpenFirst(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 是否启用逐页慢速滑动识别（只旧版）。 */
    fun pageSearch(sdkInt: Int): Boolean = legacy(sdkInt)

    /** 单页滑动手势时长：慢速滑动，不快速甩到底。 */
    const val PAGE_SWIPE_MS = 700L

    /** 滑动完成后先等页面惯性结束，再开始停稳判定。 */
    const val PAGE_AFTER_SCROLL_WAIT_MS = 800L

    /** 页面签名连续不变达到此时长，才算停稳并允许扫描结论/下一次滑动。 */
    const val PAGE_SETTLE_MS = 600L

    /** 停稳复扫间隔。 */
    const val PAGE_RESCAN_MS = 350L

    /** 每页滑动距离占可滚区域高度百分比，保留半屏重叠不跳行。 */
    const val PAGE_SCROLL_PERCENT = 50

    /** USB 行半行可见时的小步调整距离百分比。 */
    const val PARTIAL_ROW_SCROLL_PERCENT = 30

    /** 向上/向下逐页查找上限；到顶/到底由页面签名不变判定。 */
    const val PAGE_UP_MAX = 16
    const val PAGE_DOWN_MAX = 16

    /** USB 行已识别但开关未几何确认时的小步调整上限。 */
    const val PARTIAL_ROW_MAX = 4

    enum class PagePhase { UP, DOWN, DONE }
    enum class PageAction { SCROLL_UP, SCROLL_DOWN, DONE }

    /**
     * 当前页已停稳扫描且未确认 USB 行后的下一步。
     * UP 阶段先逐页向上扫；向上滑动后签名不变说明已到顶部，
     * 转 DOWN 阶段。DOWN 阶段逐页向下扫；向下签名不变说明已
     * 到底部，结束。moved 为上一次滑动后签名是否变化，首扫
     * 传 true。SDK ≥29 恒 DONE，不启用逐页查找。
     */
    fun nextPageAction(
        sdkInt: Int,
        phase: PagePhase,
        moved: Boolean,
        upScrolls: Int,
        downScrolls: Int,
    ): PageAction {
        if (!pageSearch(sdkInt)) return PageAction.DONE
        return when (phase) {
            PagePhase.UP -> when {
                !moved -> if (downScrolls < PAGE_DOWN_MAX) {
                    PageAction.SCROLL_DOWN
                } else {
                    PageAction.DONE
                }
                upScrolls < PAGE_UP_MAX -> PageAction.SCROLL_UP
                downScrolls < PAGE_DOWN_MAX -> PageAction.SCROLL_DOWN
                else -> PageAction.DONE
            }
            PagePhase.DOWN -> if (moved && downScrolls < PAGE_DOWN_MAX) {
                PageAction.SCROLL_DOWN
            } else {
                PageAction.DONE
            }
            PagePhase.DONE -> PageAction.DONE
        }
    }

    /** 滑动方向对应的新阶段。 */
    fun phaseAfter(action: PageAction): PagePhase = when (action) {
        PageAction.SCROLL_UP -> PagePhase.UP
        PageAction.SCROLL_DOWN -> PagePhase.DOWN
        PageAction.DONE -> PagePhase.DONE
    }

    /** 页面是否已停稳：只旧版要求签名连续不变达到 PAGE_SETTLE_MS。 */
    fun pageSettled(sdkInt: Int, stableMs: Long): Boolean =
        legacy(sdkInt) && stableMs >= PAGE_SETTLE_MS

    /**
     * 开发者选项页/可滚区域始终未出现时的最长等待（毫秒）。
     * 逐页查找进行中不受此限，由到顶/到底与页数上限结束。
     */
    const val PAGE_WAIT_MS = 12_000L

    fun pageWaitExpired(sdkInt: Int, waitMsAgo: Long): Boolean =
        legacy(sdkInt) && waitMsAgo >= PAGE_WAIT_MS

    /** 整行完全在屏内才算几何识别确认，半行可见等小步调整不点。 */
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
