package com.bbcast.tv

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * USB 调试开启策略按版本分类：安卓 9（SDK 28）竖屏高亮定位
 * 后快速滑动未识别就划过行，滑动查找把行划走、开关点击 0 次；
 * 旧版撤滑动查找，只高亮一次等落定几何识别确认再点。SDK ≥29
 * 已实测路径不变，安卓 14 零改动。
 */
class UsbDebugEnablePolicyTest {
    @Test
    fun legacyOnlyAndroid9AndBelow() {
        for (sdk in listOf(23, 26, 27, 28)) {
            assertTrue("$sdk", UsbDebugEnablePolicy.legacy(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.requireStableRow(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.clickRowNode(sdk))
        }
        for (sdk in listOf(29, 30, 31, 34)) {
            assertFalse("$sdk", UsbDebugEnablePolicy.legacy(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.requireStableRow(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.clickRowNode(sdk))
        }
    }

    @Test
    fun highlightWaitExpiresOnlyOnLegacy() {
        assertFalse(UsbDebugEnablePolicy.highlightWaitExpired(28, 11_999))
        assertTrue(UsbDebugEnablePolicy.highlightWaitExpired(28, 12_000))
        assertTrue(UsbDebugEnablePolicy.highlightWaitExpired(27, 60_000))
        // 安卓 14 不走高亮等待判失败，原高亮重试路径零改动
        assertFalse(UsbDebugEnablePolicy.highlightWaitExpired(34, 60_000))
        assertFalse(UsbDebugEnablePolicy.highlightWaitExpired(29, 60_000))
    }

    @Test
    fun rowFullyVisibleGate() {
        val h = 1600
        assertTrue(UsbDebugEnablePolicy.rowFullyVisible(581, 726, h))
        assertTrue(UsbDebugEnablePolicy.rowFullyVisible(0, h, h))
        // 半行可见（高亮滑动中）不算几何识别确认，不点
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
