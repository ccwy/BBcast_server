package com.bbcast.tv

/**
 * 屏幕采集运行中失效自动恢复策略模块：只做分类与防反复判定，
 * 不碰 Android Context、不做 I/O，实际重新授权仍由 AgentService
 * 既有自动授权任务（等 ADB/无障碍/root 通道、自动确认）执行。
 *
 * screenAuto 开启时持续跟踪屏幕采集授权：事件触发（开机/覆盖
 * 升级/拨开关/ADB·无障碍·root 通道就绪/投影被停止）立即排任务，
 * Agent 每 2 秒监测一轮兜底事件被任务收尾竞态、令牌僵尸等
 * 漏检面。监测只认未授权状态，不把主页手动停止、编码器等
 * 无关失败算进来；手动停止后抑制监测，直到拨开看门狗、通道
 * 就绪等显式事件或重新授权成功才解除。
 *
 * - [Loss.PROJECTION_STOPPED]：MediaProjection.Callback.onStop，
 *   系统停止投影（用户在系统界面停止、系统回收等）。
 * - [Loss.TOKEN_INVALID]：创建 VirtualDisplay 时令牌已失效
 *   （resultData 复用/超时、多次 createVirtualDisplay），投影
 *   对象还在但已不可用，须作废后重新授权。
 *
 * 防反复弹窗：自动恢复在滚动窗口内封顶，系统反复停投影时
 * 不连环弹授权框；封顶后等窗口过期、或服务端把开关关再开
 * （显式动作清计数）才再自动恢复。开关关一律忽略。
 *
 * 授权请求另有 15 秒防重复冷却：它只能推迟本次拉起，不能把
 * 「授权被停止」事件吞掉。看门狗任务拿到冷却剩余时间后等满
 * 再重试；授权成功即结束上一未授权周期并清冷却，随后投影被
 * 停止与 ADB/无障碍刚就绪同为显式事件，可立即重新拉起。
 */
object ScreenAutoRecovery {

    enum class Loss { PROJECTION_STOPPED, TOKEN_INVALID }

    enum class Decision {
        RECOVER,
        IGNORE_SWITCH_OFF,
        IGNORE_INTENTIONAL_STOP,
        SUPPRESS_REPEAT,
    }

    /** 持续监测一轮的判定：与失效事件共用封顶/手动停止口径，
     *  另加任务在途与失败退避，避免弹窗未答时重复拉起。 */
    enum class MonitorDecision {
        RECOVER,
        IGNORE_SWITCH_OFF,
        IGNORE_AUTHORIZED,
        IGNORE_INTENTIONAL_STOP,
        IGNORE_JOB_ACTIVE,
        WAIT_BACKOFF,
        SUPPRESS_REPEAT,
    }

    /** 滚动窗口内自动恢复次数上限：正常失效一次即恢复，
     *  反复失效说明系统在持续回收，继续弹框只会骚扰。 */
    const val WINDOW_MS = 10 * 60_000L
    const val MAX_ATTEMPTS_IN_WINDOW = 3

    /** 持续监测间隔：搭 Agent 前台服务既有节奏，只读布尔/开关，
     *  不新增唤醒锁；事件触发仍即时，不等监测轮次。 */
    const val MONITOR_INTERVAL_MS = 2_000L

    /** 自动拉起后等授权结果上限：弹窗在途期间监测不重复拉起。 */
    const val RESULT_WAIT_MS = 90_000L

    /** 拉起失败/取消/超时后的监测退避，之后仍受窗口封顶约束。 */
    const val RETRY_BACKOFF_MS = 60_000L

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

    /** 窗口内已真正拉起的自动恢复次数。等待通道/冷却不计数，
     *  否则事件还没弹窗就把封顶次数耗掉。 */
    fun attemptsInWindow(nowMs: Long, recentAttemptsMs: List<Long>): Int =
        recentAttemptsMs.count { nowMs - it in 0 until WINDOW_MS }

    /**
     * 本次失效是否自动重新授权。[recentAttemptsMs] 为窗口内已
     * 真正拉起的自动恢复时刻（elapsedRealtime 口径，调用方维护，
     * 任务真正拉起授权页时才记入本次）。
     */
    fun decide(
        screenAutoEnabled: Boolean,
        intentionalStop: Boolean,
        nowMs: Long,
        recentAttemptsMs: List<Long>,
    ): Decision {
        if (!screenAutoEnabled) return Decision.IGNORE_SWITCH_OFF
        if (intentionalStop) return Decision.IGNORE_INTENTIONAL_STOP
        if (attemptsInWindow(nowMs, recentAttemptsMs) >= MAX_ATTEMPTS_IN_WINDOW) {
            return Decision.SUPPRESS_REPEAT
        }
        return Decision.RECOVER
    }

    /**
     * 持续监测一轮是否排自动重新授权任务。已授权、手动停止、
     * 任务在途、失败退避、窗口封顶都不排；其余未授权状态排，
     * 任务内再等 ADB/无障碍/root 通道与请求冷却。
     */
    fun decideMonitor(
        screenAutoEnabled: Boolean,
        authorized: Boolean,
        intentionalStop: Boolean,
        jobActive: Boolean,
        nowMs: Long,
        nextRetryAtMs: Long,
        recentAttemptsMs: List<Long>,
    ): MonitorDecision = when {
        !screenAutoEnabled -> MonitorDecision.IGNORE_SWITCH_OFF
        authorized -> MonitorDecision.IGNORE_AUTHORIZED
        intentionalStop -> MonitorDecision.IGNORE_INTENTIONAL_STOP
        jobActive -> MonitorDecision.IGNORE_JOB_ACTIVE
        nowMs < nextRetryAtMs -> MonitorDecision.WAIT_BACKOFF
        attemptsInWindow(nowMs, recentAttemptsMs) >= MAX_ATTEMPTS_IN_WINDOW ->
            MonitorDecision.SUPPRESS_REPEAT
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
