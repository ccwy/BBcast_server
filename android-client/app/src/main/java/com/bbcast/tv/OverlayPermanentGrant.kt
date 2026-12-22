package com.bbcast.tv

/**
 * 悬浮窗永久授权策略模块：只做版本分类与状态判定，不碰
 * Android Context、不做 I/O，实际 AppOps 落永久由 Perms 执行。
 *
 * Android 11+（SDK 30+）MediaProjection 采集期间，系统会把
 * 原本未明确允许/拒绝的 SYSTEM_ALERT_WINDOW 临时置为允许，
 * 采集停止后恢复未授权。canDrawOverlays 在采集期间为真，
 * 不能证明永久授权；打开即永久的口径是：
 *
 * - 采集未运行时 canDrawOverlays 为真：设置页/AppOps 已落
 *   永久授权，采集关闭不失效。
 * - 采集运行前已确认永久授权：采集期间仍认永久授权。
 * - 采集运行中才变真且采集前未确认：只算临时打开，须用已
 *   授权 ADB/root 执行 appops allow 落永久；无 shell 通道时
 *   明确报未永久授权，不拿临时授权冒充完成，也不靠无障碍
 *   点已打开的开关（会把开关点关）。
 *
 * SDK 29 及以下无投影临时悬浮窗机制，canDrawOverlays 本身
 * 即永久授权判定，不改已实测路径。
 */
object OverlayPermanentGrant {

    enum class State {
        /** 永久授权：采集关闭后仍有效。 */
        PERMANENT,

        /** Android 11+ 采集期间的系统临时打开，尚未落永久。 */
        TEMPORARY,

        /** 未打开。 */
        OFF,
    }

    /** 临时悬浮窗机制起始版本：Android 11。 */
    const val TEMPORARY_SINCE_SDK = 30

    /** shell 落永久失败后的重试间隔；通道刚就绪时由监测
     *  下一轮立即重试，不受此间隔挡（调用方只在真执行过
     *  shell 命令失败时记尝试时刻）。 */
    const val RETRY_INTERVAL_MS = 30_000L

    /**
     * 当前悬浮窗状态。[knownPermanent] 为采集开始前确认或
     * shell 落永久成功后记录的永久状态；null=本进程尚未确认。
     */
    fun state(
        sdkInt: Int,
        canDrawOverlays: Boolean,
        captureRunning: Boolean,
        knownPermanent: Boolean?,
    ): State = when {
        sdkInt < 23 -> State.PERMANENT
        !canDrawOverlays -> State.OFF
        sdkInt < TEMPORARY_SINCE_SDK -> State.PERMANENT
        !captureRunning -> State.PERMANENT
        knownPermanent == true -> State.PERMANENT
        else -> State.TEMPORARY
    }

    fun isPermanent(
        sdkInt: Int,
        canDrawOverlays: Boolean,
        captureRunning: Boolean,
        knownPermanent: Boolean?,
    ): Boolean = state(sdkInt, canDrawOverlays, captureRunning, knownPermanent) ==
        State.PERMANENT

    /** 是否需要把已打开的临时悬浮窗落永久。未打开不自动打开，
     *  打开动作仍归一键授权/手动设置页。 */
    fun needsPermanentConversion(
        sdkInt: Int,
        canDrawOverlays: Boolean,
        captureRunning: Boolean,
        knownPermanent: Boolean?,
    ): Boolean = state(sdkInt, canDrawOverlays, captureRunning, knownPermanent) ==
        State.TEMPORARY
}
