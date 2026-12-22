package com.bbcast.tv

/**
 * ADB 自动授权策略模块：只做分类与计划，不碰 Android Context、不做 I/O，
 * 实际握手仍由 [Adb] 执行。此前 USB 开关事件、无障碍开启、连接/onResume
 * 三条入口共用一条全盘 autoAuthorize：USB 事件会连带尝试无线通道，
 * 无线已授权/无线冷却/无线已尝试都能把 USB 触发吞掉（安卓 14 双通道
 * 设备 USB 开着却不自动获取 ADB），拒绝标记又跨开关周期不清除，
 * 重拨开关也无法重试。按触发来源与系统版本分类后：
 *
 * - 经典单通道（SDK ≤ 30，本应用无线调试支持门槛为 Android 12）：
 *   只有 USB 经典 5555 通道，USB 事件与连接触发同走 USB。
 * - 双通道（SDK ≥ 31）：USB 与无线 TLS 是两条独立通道，授权证据、
 *   已尝试标记、端口冷却都按通道分开；USB 开关事件只打 USB 通道，
 *   不被无线状态掩盖，也不连带消耗无线的一次机会。
 *
 * 触发来源决定目标通道与门控：连接/onResume 是通用补握手（两通道、
 * 受 USB 调试看门狗门控）；USB 开关关→开是明确的本次开启，只打 USB、
 * 等端口就绪、并重置本次开启的已尝试标记（拒绝后重拨开关可重试，
 * 同一次开启内不反复弹框）；无障碍自动开启 USB 是明确动作，只打 USB
 * 且不受看门狗门控（与手动点 ADB 项同口径）。
 */
object AdbAutoAuth {

    /** 系统版本分类：以本应用无线调试支持门槛（Android 12 / SDK 31）为界。 */
    enum class PlatformClass { CLASSIC_ONLY, DUAL_CHANNEL }

    /** 自动授权触发来源，不同来源目标通道与门控不同，不再共用全盘路径。 */
    enum class Trigger { CONNECT_OR_RESUME, USB_SWITCH_ON, ACCESSIBILITY_USB_ON }

    data class Plan(
        val platform: PlatformClass,
        /** 本次触发要尝试的通道（仍按开关开着/未尝试过滤，顺序由 Adb 决定）。 */
        val targets: List<Adb.Channel>,
        /** 是否受 USB 调试看门狗门控（无障碍明确动作不受）。 */
        val respectWatchdog: Boolean,
        /** USB 开关刚开时 adbd/5555 可能未就绪，是否等待端口重试。 */
        val waitForUsbPort: Boolean,
        /** 是否为明确的 USB 本次开启：重置 USB 已尝试标记，重拨开关可重试。 */
        val resetUsbAttempt: Boolean,
    )

    fun platformClass(sdkInt: Int): PlatformClass =
        if (sdkInt >= 31) PlatformClass.DUAL_CHANNEL else PlatformClass.CLASSIC_ONLY

    fun plan(sdkInt: Int, trigger: Trigger): Plan {
        val platform = platformClass(sdkInt)
        return when (trigger) {
            Trigger.CONNECT_OR_RESUME -> Plan(
                platform = platform,
                targets = if (platform == PlatformClass.DUAL_CHANNEL) {
                    listOf(Adb.Channel.USB, Adb.Channel.WIRELESS)
                } else {
                    listOf(Adb.Channel.USB)
                },
                respectWatchdog = true,
                waitForUsbPort = false,
                resetUsbAttempt = false,
            )
            Trigger.USB_SWITCH_ON -> Plan(
                platform = platform,
                targets = listOf(Adb.Channel.USB),
                respectWatchdog = true,
                waitForUsbPort = true,
                resetUsbAttempt = true,
            )
            Trigger.ACCESSIBILITY_USB_ON -> Plan(
                platform = platform,
                targets = listOf(Adb.Channel.USB),
                respectWatchdog = false,
                waitForUsbPort = false,
                resetUsbAttempt = false,
            )
        }
    }

    /**
     * 是否可因已授权跳过本次计划。明确 USB 触发只认 USB 通道自己的
     * 授权证据与端口，无线已授权不能掩盖 USB 未授权；通用补握手任一
     * 通道已授权且端口通即可跳过（连接时已授权通道优先）。
     */
    fun alreadySatisfied(
        plan: Plan,
        usbAuthorized: Boolean,
        usbPortOk: Boolean,
        wirelessAuthorized: Boolean,
        wirelessPortOk: Boolean,
    ): Boolean = if (plan.targets == listOf(Adb.Channel.USB)) {
        usbAuthorized && usbPortOk
    } else {
        (usbAuthorized && usbPortOk) || (wirelessAuthorized && wirelessPortOk)
    }
}
