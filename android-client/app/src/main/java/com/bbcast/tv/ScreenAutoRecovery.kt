package com.bbcast.tv

/**
 * 屏幕采集运行中失效自动恢复策略模块：只做分类与拉起判定，
 * 不碰 Android Context、不做 I/O，实际重新授权仍由 AgentService
 * 既有自动授权任务（等 ADB/无障碍/root 通道、自动确认）执行。
 *
 * screenAuto 开启时持续跟踪屏幕采集授权：事件触发（开机/覆盖
 * 升级/拨开关/ADB·无障碍·root 通道就绪/投影被停止）立即排任务，
 * Agent 每 2 秒监测一轮兜底事件被任务收尾竞态、令牌僵尸等
 * 漏检面。监测只认未授权状态：主页手动停止与系统停止同口径，
 * 是否自动重新拉起只取决于 screenAuto 开关与 ADB/无障碍/root
 * 通道是否就绪；编码器等无关失败不误触发。
 *
 * - [Loss.PROJECTION_STOPPED]：MediaProjection.Callback.onStop，
 *   系统停止投影（用户在系统界面停止、系统回收等）。
 * - [Loss.TOKEN_INVALID]：创建 VirtualDisplay 时令牌已失效
 *   （resultData 复用/超时、多次 createVirtualDisplay），投影
 *   对象还在但已不可用，须作废后重新授权。
 *
 * 无次数封顶、无失败退避：只要 screenAuto 开着且 ADB/无障碍/
 * root 任一通道就绪，未授权就无条件拉起，反复停止反复拉起。
 * 开关关一律忽略。任务在途只防同一轮重复叠弹窗，不算额外
 * 拉起条件；看门狗请求绕过通用 15 秒请求冷却。
 */
object ScreenAutoRecovery {

    enum class Loss { PROJECTION_STOPPED, TOKEN_INVALID }

    enum class Decision {
        RECOVER,
        IGNORE_SWITCH_OFF,
    }

    /** 持续监测一轮的判定：只看开关与是否已授权；任务在途
     *  表示本轮已在拉起/等通道，不重复排任务叠弹窗。 */
    enum class MonitorDecision {
        RECOVER,
        IGNORE_SWITCH_OFF,
        IGNORE_AUTHORIZED,
        IGNORE_JOB_ACTIVE,
    }

    /** 持续监测间隔：搭 Agent 前台服务既有节奏，只读布尔/开关，
     *  不新增唤醒锁；事件触发仍即时，不等监测轮次。 */
    const val MONITOR_INTERVAL_MS = 2_000L

    /** 自动拉起后等授权结果上限：弹窗在途期间监测不重复拉起。 */
    const val RESULT_WAIT_MS = 90_000L

    /** 同一未授权周期内重复拉起授权页的防抖冷却。 */
    const val REQUEST_COOLDOWN_MS = 15_000L

    /**
     * 距可再次请求授权还剩多久；0 表示可立即请求。调用方拿到
     * 非零值必须等满后重试，不能把本次事件当已触发结束。
     */
    fun cooldownRetryAfterMs(lastRequestAtMs: Long, nowMs: Long): Long {
        val elapsedMs = nowMs - lastRequestAtMs
        return if (elapsedMs >= REQUEST_COOLDOWN_MS) 0L
        else REQUEST_COOLDOWN_MS - elapsedMs
    }

    /** 本次失效是否自动重新授权：只看 screenAuto 开关，
     *  通道是否就绪由 Agent 任务等待判定，无次数上限。 */
    fun decide(screenAutoEnabled: Boolean): Decision =
        if (screenAutoEnabled) Decision.RECOVER
        else Decision.IGNORE_SWITCH_OFF

    /**
     * 持续监测一轮是否排自动重新授权任务。开关开且未授权就排
     * （包括主页手动停止后），无封顶无退避；任务内只等
     * ADB/无障碍/root 任一通道就绪后无条件拉起。
     */
    fun decideMonitor(
        screenAutoEnabled: Boolean,
        authorized: Boolean,
        jobActive: Boolean,
    ): MonitorDecision = when {
        !screenAutoEnabled -> MonitorDecision.IGNORE_SWITCH_OFF
        authorized -> MonitorDecision.IGNORE_AUTHORIZED
        jobActive -> MonitorDecision.IGNORE_JOB_ACTIVE
        else -> MonitorDecision.RECOVER
    }

    /**
     * 管线/截帧挂载失败是否令牌失效：只认异常类型与系统文案
     * 明确指向投影令牌的失败。编码器配置、Surface 等无关失败
     * 不作废授权、不触发重新授权，避免误判连环弹窗。
     * 文案各 ROM/语言不一，关键词取框架固定标识
     * （resultData/MediaProjection/createVirtualDisplay/token），
     * 不靠整句匹配。
     */
    fun isTokenInvalidFailure(errorClassName: String, message: String?): Boolean {
        val type = errorClassName.substringAfterLast('.')
        if (type != "SecurityException" && type != "IllegalStateException") return false
        val m = message?.lowercase() ?: return false
        return "resultdata" in m || "mediaprojection" in m ||
            "createvirtualdisplay" in m || ("projection" in m && "token" in m)
    }
}
