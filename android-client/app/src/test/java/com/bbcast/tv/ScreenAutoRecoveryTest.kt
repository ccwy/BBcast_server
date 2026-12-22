package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 运行中失效自动恢复与持续监测：开关开才恢复、关忽略、手动停
 * 不抢回、任务在途/失败退避不重复拉起、窗口内封顶防反复弹窗；
 * 请求冷却只推迟不吞事件；令牌失效只认投影令牌类失败，
 * 编码器等无关失败不误触发重新授权。
 */
class ScreenAutoRecoveryTest {

    @Test
    fun switchOffAndIntentionalStopIgnored() {
        assertEquals(
            ScreenAutoRecovery.Decision.IGNORE_SWITCH_OFF,
            ScreenAutoRecovery.decide(false, false, 100_000L, emptyList()),
        )
        assertEquals(
            ScreenAutoRecovery.Decision.IGNORE_INTENTIONAL_STOP,
            ScreenAutoRecovery.decide(true, true, 100_000L, emptyList()),
        )
        // 关开关优先：手动停且关着仍是忽略，不恢复
        assertEquals(
            ScreenAutoRecovery.Decision.IGNORE_SWITCH_OFF,
            ScreenAutoRecovery.decide(false, true, 100_000L, emptyList()),
        )
    }

    @Test
    fun recoversUntilWindowCapThenSuppresses() {
        val t0 = 1_000_000L
        assertEquals(
            ScreenAutoRecovery.Decision.RECOVER,
            ScreenAutoRecovery.decide(true, false, t0, emptyList()),
        )
        val attempts = listOf(t0, t0 + 60_000L, t0 + 120_000L)
        assertEquals(
            ScreenAutoRecovery.Decision.SUPPRESS_REPEAT,
            ScreenAutoRecovery.decide(true, false, t0 + 180_000L, attempts),
        )
        // 窗口过期后可再恢复：旧尝试不永久封死
        assertEquals(
            ScreenAutoRecovery.Decision.RECOVER,
            ScreenAutoRecovery.decide(
                true, false, t0 + ScreenAutoRecovery.WINDOW_MS + 120_000L, attempts),
        )
    }

    @Test
    fun monitorRecoversOnlyWhenUnauthorizedAndIdle() {
        val now = 2_000_000L
        fun monitor(
            enabled: Boolean = true,
            authorized: Boolean = false,
            intentional: Boolean = false,
            jobActive: Boolean = false,
            nextRetryAt: Long = 0L,
            attempts: List<Long> = emptyList(),
        ) = ScreenAutoRecovery.decideMonitor(
            enabled, authorized, intentional, jobActive, now, nextRetryAt, attempts)

        assertEquals(ScreenAutoRecovery.MonitorDecision.RECOVER, monitor())
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_SWITCH_OFF,
            monitor(enabled = false))
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_AUTHORIZED,
            monitor(authorized = true))
        // 主页手动停：持续监测不抢回，等显式事件解除抑制
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_INTENTIONAL_STOP,
            monitor(intentional = true))
        // 弹窗/等待通道任务在途：不重复排任务叠弹窗
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.IGNORE_JOB_ACTIVE,
            monitor(jobActive = true))
        // 刚失败/取消：退避内不立即再弹，退避满后继续监测恢复
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.WAIT_BACKOFF,
            monitor(nextRetryAt = now + ScreenAutoRecovery.RETRY_BACKOFF_MS))
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.RECOVER,
            monitor(nextRetryAt = now))
        // 窗口封顶：监测不绕过防反复上限，窗口过期后恢复
        val attempts = listOf(now - 180_000L, now - 120_000L, now - 60_000L)
        assertEquals(
            ScreenAutoRecovery.MonitorDecision.SUPPRESS_REPEAT,
            monitor(attempts = attempts))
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
