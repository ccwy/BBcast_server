package com.bbcast.tv

/**
 * 屏幕采集运行中失效自动恢复策略模块：只做分类与防反复判定，
 * 不碰 Android Context、不做 I/O，实际重新授权仍由 AgentService
 * 既有自动授权任务（等 ADB/无障碍/root 通道、自动确认）执行。
 *
 * 此前 screenAuto 只有事件触发（开机/覆盖升级/拨开关/通道就绪），
 * 运行中 MediaProjection 被系统停止或令牌失效后无人重新排任务，
 * 通道本来就绪也须关再开才恢复（安卓 14 实测）。本策略只认
 * 「已授权后失效」两类事件，不把初始未授权、手动停止服务、
 * 编码器等无关失败算进来：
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
 */
object ScreenAutoRecovery {

    enum class Loss { PROJECTION_STOPPED, TOKEN_INVALID }

    enum class Decision {
        RECOVER,
        IGNORE_SWITCH_OFF,
        IGNORE_INTENTIONAL_STOP,
        SUPPRESS_REPEAT,
    }

    /** 滚动窗口内自动恢复次数上限：正常失效一次即恢复，
     *  反复失效说明系统在持续回收，继续弹框只会骚扰。 */
    const val WINDOW_MS = 10 * 60_000L
    const val MAX_ATTEMPTS_IN_WINDOW = 3

    /**
     * 本次失效是否自动重新授权。[recentAttemptsMs] 为窗口内已
     * 发起的自动恢复时刻（elapsedRealtime 口径，调用方维护并
     * 在 RECOVER 时记入本次）。
     */
    fun decide(
        screenAutoEnabled: Boolean,
        intentionalStop: Boolean,
        nowMs: Long,
        recentAttemptsMs: List<Long>,
    ): Decision {
        if (!screenAutoEnabled) return Decision.IGNORE_SWITCH_OFF
        if (intentionalStop) return Decision.IGNORE_INTENTIONAL_STOP
        val inWindow = recentAttemptsMs.count { nowMs - it in 0 until WINDOW_MS }
        if (inWindow >= MAX_ATTEMPTS_IN_WINDOW) return Decision.SUPPRESS_REPEAT
        return Decision.RECOVER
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
