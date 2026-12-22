package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 运行中失效自动恢复与持续监测：拉起只按 screenAuto 开关与
 * ADB/无障碍/root 通道区分——开关开无封顶无退避无条件恢复，
 * 关忽略；主页手动停与系统停止同口径；任务在途不重复叠弹窗。
 * 令牌失效只认投影令牌类失败，
 * 编码器等无关失败不误触发重新授权。
 */
class ScreenAutoRecoveryTest {

    @Test
    fun switchOffIgnoredManualStopRecovers() {
        assertEquals(
            ScreenAutoRecovery.Decision.IGNORE_SWITCH_OFF,
            ScreenAutoRecovery.decide(false),
        )
        // 主页手动停不再是例外：开关开即与系统停止同口径恢复，
        // 通道是否就绪由 Agent 任务等待判定
        assertEquals(
            ScreenAutoRecovery.Decision.RECOVER,
            ScreenAutoRecovery.decide(true),
        )
    }

    @Test
    fun recoversWithoutCapRepeatedly() {
        // 无 10 分钟 3 次封顶：反复停止反复拉起，只看开关
        repeat(10) {
            assertEquals(
                ScreenAutoRecovery.Decision.RECOVER,
                ScreenAutoRecovery.decide(true),
            )
        }
    }

    @Test
    fun monitorRecoversOnlyWhenUnauthorizedAndIdle() {
        fun monitor(
            enabled: Boolean = true,
            authorized: Boolean = false,
            jobActive: Boolean = false,
        ) = ScreenAutoRecovery.decideMonitor(enabled, authorized, jobActive)

        assertEquals(ScreenAutoRecovery.MonitorDecision.RECOVER, monitor())
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_SWITCH_OFF,
            monitor(enabled = false))
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_AUTHORIZED,
            monitor(authorized = true))
        // 主页手动停后未授权：持续监测同口径排恢复任务，
        // 任务内只等 ADB/无障碍/root 任一通道就绪
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.RECOVER,
            monitor(authorized = false))
        // 弹窗/等待通道任务在途：不重复排任务叠弹窗
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_JOB_ACTIVE,
            monitor(jobActive = true))
        // 无封顶无退避：失败/取消后下一轮监测仍无条件排恢复，
        // 反复监测反复排，只等通道就绪
        repeat(10) {
            assertEquals(
                ScreenAutoRecovery.MonitorDecision.RECOVER,
                monitor())
        }
    }

    @Test
    fun requestCooldownOnlyDelaysRetry() {
        val last = 500_000L
        assertEquals(
            ScreenAutoRecovery.REQUEST_COOLDOWN_MS,
            ScreenAutoRecovery.cooldownRetryAfterMs(last, last))
        assertEquals(
            5_000L,
            ScreenAutoRecovery.cooldownRetryAfterMs(last, last + 10_000L))
        assertEquals(
            0L,
            ScreenAutoRecovery.cooldownRetryAfterMs(
                last, last + ScreenAutoRecovery.REQUEST_COOLDOWN_MS))
        // 授权成功清冷却的等价状态：上次请求记为负冷却时长，
        // 随后投影被停止可立即重新拉起
        assertEquals(
            0L,
            ScreenAutoRecovery.cooldownRetryAfterMs(
                -ScreenAutoRecovery.REQUEST_COOLDOWN_MS, 0L))
    }

    @Test
    fun tokenInvalidFailureClassification() {
        // 安卓 14 实测文案
        assertTrue(ScreenAutoRecovery.isTokenInvalidFailure(
            "java.lang.SecurityException",
            "Don't re-use the resultData to retrieve the same projection instance, " +
                "and don't use a token that has timed out. Don't take multiple " +
                "captures by invoking MediaProjection#createVirtualDisplay " +
                "multiple times on the same instance.",
        ))
        assertTrue(ScreenAutoRecovery.isTokenInvalidFailure(
            "java.lang.IllegalStateException", "MediaProjection is stopped"))
        // 无关失败不误判：编码器配置、空文案、其他异常类型
        assertFalse(ScreenAutoRecovery.isTokenInvalidFailure(
            "android.media.MediaCodec\$CodecException", "configure failed"))
        assertFalse(ScreenAutoRecovery.isTokenInvalidFailure(
            "java.lang.SecurityException", null))
        assertFalse(ScreenAutoRecovery.isTokenInvalidFailure(
            "java.lang.IllegalArgumentException", "resultData is null"))
        assertFalse(ScreenAutoRecovery.isTokenInvalidFailure(
            "java.lang.SecurityException", "permission denied"))
    }
}
