package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * USB 调试开启策略按版本分类：安卓 9（SDK 28）高亮定位错位
 * 并快速滑过 USB 行，旧版普通打开后逐页慢速滑动、每页停稳
 * 扫描、几何确认再点。SDK ≥29 已实测路径不变，安卓 14 零改动。
 */
class UsbDebugEnablePolicyTest {
    @Test
    fun legacyOnlyAndroid9AndBelow() {
        for (sdk in listOf(23, 26, 27, 28)) {
            assertTrue("$sdk", UsbDebugEnablePolicy.legacy(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.requireStableRow(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.clickRowNode(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.plainOpenFirst(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.pageSearch(sdk))
        }
        for (sdk in listOf(29, 30, 31, 34)) {
            assertFalse("$sdk", UsbDebugEnablePolicy.legacy(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.requireStableRow(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.clickRowNode(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.plainOpenFirst(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.pageSearch(sdk))
        }
    }

    @Test
    fun pageSettledOnlyAfterStableWaitOnLegacy() {
        assertFalse(UsbDebugEnablePolicy.pageSettled(
            28, UsbDebugEnablePolicy.PAGE_SETTLE_MS - 1))
        assertTrue(UsbDebugEnablePolicy.pageSettled(
            28, UsbDebugEnablePolicy.PAGE_SETTLE_MS))
        assertTrue(UsbDebugEnablePolicy.pageSettled(27, 60_000))
        // 安卓 14 不走逐页停稳门控，原高亮路径零改动
        assertFalse(UsbDebugEnablePolicy.pageSettled(34, 60_000))
        assertFalse(UsbDebugEnablePolicy.pageSettled(29, 60_000))
    }

    @Test
    fun pageSearchScansUpThenDownPageByPage() {
        val up = UsbDebugEnablePolicy.PagePhase.UP
        val down = UsbDebugEnablePolicy.PagePhase.DOWN
        // 首扫停稳未确认：先向上逐页
        assertEquals(UsbDebugEnablePolicy.PageAction.SCROLL_UP,
            UsbDebugEnablePolicy.nextPageAction(28, up, true, 0, 0))
        // 向上滑动后页面变化：继续向上逐页
        assertEquals(UsbDebugEnablePolicy.PageAction.SCROLL_UP,
            UsbDebugEnablePolicy.nextPageAction(28, up, true, 3, 0))
        // 向上滑动后签名不变：已到顶部，转向下逐页
        assertEquals(UsbDebugEnablePolicy.PageAction.SCROLL_DOWN,
            UsbDebugEnablePolicy.nextPageAction(28, up, false, 4, 0))
        // 向下滑动后页面变化：继续向下逐页
        assertEquals(UsbDebugEnablePolicy.PageAction.SCROLL_DOWN,
            UsbDebugEnablePolicy.nextPageAction(28, down, true, 4, 3))
        // 向下滑动后签名不变：已到底部，结束不快速乱滑
        assertEquals(UsbDebugEnablePolicy.PageAction.DONE,
            UsbDebugEnablePolicy.nextPageAction(28, down, false, 4, 4))
        // 页数上限兜底
        assertEquals(UsbDebugEnablePolicy.PageAction.DONE,
            UsbDebugEnablePolicy.nextPageAction(
                28, down, true, 4, UsbDebugEnablePolicy.PAGE_DOWN_MAX))
        // 安卓 14 恒不启用逐页查找
        assertEquals(UsbDebugEnablePolicy.PageAction.DONE,
            UsbDebugEnablePolicy.nextPageAction(34, up, true, 0, 0))
        assertEquals(UsbDebugEnablePolicy.PageAction.DONE,
            UsbDebugEnablePolicy.nextPageAction(29, down, true, 0, 0))
    }

    @Test
    fun pageWaitExpiresOnlyOnLegacy() {
        assertFalse(UsbDebugEnablePolicy.pageWaitExpired(28, 11_999))
        assertTrue(UsbDebugEnablePolicy.pageWaitExpired(28, 12_000))
        assertTrue(UsbDebugEnablePolicy.pageWaitExpired(27, 60_000))
        assertFalse(UsbDebugEnablePolicy.pageWaitExpired(34, 60_000))
        assertFalse(UsbDebugEnablePolicy.pageWaitExpired(29, 60_000))
    }

    @Test
    fun rowFullyVisibleGate() {
        val h = 1600
        assertTrue(UsbDebugEnablePolicy.rowFullyVisible(581, 726, h))
        assertTrue(UsbDebugEnablePolicy.rowFullyVisible(0, h, h))
        // 半行可见不算几何识别确认，只小步调整不点
        assertFalse(UsbDebugEnablePolicy.rowFullyVisible(-50, 95, h))
        assertFalse(UsbDebugEnablePolicy.rowFullyVisible(1550, 1695, h))
        assertFalse(UsbDebugEnablePolicy.rowFullyVisible(726, 581, h))
    }

    @Test
    fun forceAboutNeverAfterRowRecognizedOnLegacy() {
        for (sdk in listOf(27, 28)) {
            assertFalse("$sdk", UsbDebugEnablePolicy.forceAboutAllowed(
                sdk, devModeOn = true, rowRecognized = true))
            assertFalse("$sdk", UsbDebugEnablePolicy.forceAboutAllowed(
                sdk, devModeOn = false, rowRecognized = true))
        }
        // 安卓 14 正常：已识别行也保持原兜底口径，路径零改动
        for (sdk in listOf(29, 34)) {
            assertTrue("$sdk", UsbDebugEnablePolicy.forceAboutAllowed(
                sdk, devModeOn = true, rowRecognized = true))
            assertTrue("$sdk", UsbDebugEnablePolicy.forceAboutAllowed(
                sdk, devModeOn = false, rowRecognized = true))
        }
    }

    @Test
    fun forceAboutGuardByVersionAndDevMode() {
        // 旧版开发者模式已开：定位问题不转关于页
        assertFalse(UsbDebugEnablePolicy.forceAboutAllowed(
            28, devModeOn = true, rowRecognized = false))
        // 旧版开发者模式未开：仍可关于页连点 Build 号兜底
        assertTrue(UsbDebugEnablePolicy.forceAboutAllowed(
            28, devModeOn = false, rowRecognized = false))
        // 新版保持原兜底口径（检测值可能说谎）
        assertTrue(UsbDebugEnablePolicy.forceAboutAllowed(
            34, devModeOn = true, rowRecognized = false))
        assertTrue(UsbDebugEnablePolicy.forceAboutAllowed(
            34, devModeOn = false, rowRecognized = false))
    }
}
