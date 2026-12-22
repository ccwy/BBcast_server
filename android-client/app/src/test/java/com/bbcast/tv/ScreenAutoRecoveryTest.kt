package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 运行中失效自动恢复：开关开才恢复、关忽略、手动停不抢回、
 * 窗口内封顶防反复弹窗；令牌失效只认投影令牌类失败，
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
