package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 悬浮窗打开即永久：Android 11+ 采集期间系统临时打开不算
 * 永久授权，须落 AppOps；采集前已永久、采集外打开、旧系统
 * 打开都认永久，采集关闭不失效。
 */
class OverlayPermanentGrantTest {

    @Test
    fun temporaryOnlyOnAndroid11PlusWhileCapturing() {
        // 安卓 14：采集前未确认、采集期间 canDraw=true 只是临时
        assertEquals(
            OverlayPermanentGrant.State.TEMPORARY,
            OverlayPermanentGrant.state(34, true, true, knownPermanent = false))
        assertEquals(
            OverlayPermanentGrant.State.TEMPORARY,
            OverlayPermanentGrant.state(34, true, true, knownPermanent = null))
        assertTrue(OverlayPermanentGrant.needsPermanentConversion(
            34, true, true, knownPermanent = false))
        assertFalse(OverlayPermanentGrant.isPermanent(
            34, true, true, knownPermanent = false))

        // 采集前已确认永久 / shell 已落永久：采集期间仍永久
        assertEquals(
            OverlayPermanentGrant.State.PERMANENT,
            OverlayPermanentGrant.state(34, true, true, knownPermanent = true))

        // 采集关闭后仍打开：必然是设置页/AppOps 永久授权
        assertEquals(
            OverlayPermanentGrant.State.PERMANENT,
            OverlayPermanentGrant.state(34, true, false, knownPermanent = false))
        assertFalse(OverlayPermanentGrant.needsPermanentConversion(
            34, true, false, knownPermanent = false))
    }

    @Test
    fun legacyVersionsHaveNoTemporaryOverlay() {
        // 安卓 9/10 无投影临时悬浮窗机制，打开即永久，不改旧路径
        assertEquals(
            OverlayPermanentGrant.State.PERMANENT,
            OverlayPermanentGrant.state(28, true, true, knownPermanent = null))
        assertEquals(
            OverlayPermanentGrant.State.PERMANENT,
            OverlayPermanentGrant.state(29, true, true, knownPermanent = false))
        // Android 6 以下无悬浮窗特殊授权项
        assertEquals(
            OverlayPermanentGrant.State.PERMANENT,
            OverlayPermanentGrant.state(22, false, false, knownPermanent = null))
    }

    @Test
    fun offIsNotOpenedOrConverted() {
        assertEquals(
            OverlayPermanentGrant.State.OFF,
            OverlayPermanentGrant.state(34, false, true, knownPermanent = true))
        assertFalse(OverlayPermanentGrant.needsPermanentConversion(
            34, false, true, knownPermanent = false))
        assertFalse(OverlayPermanentGrant.isPermanent(
            34, false, false, knownPermanent = true))
    }
}
