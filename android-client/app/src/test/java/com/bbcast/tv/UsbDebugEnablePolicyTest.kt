package com.bbcast.tv

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * USB 调试开启策略按版本分类：安卓 9（SDK 28）关于页刚开开发者
 * 模式就高亮跳转，系统快照位置滚动滑到最底部找不到 USB 行；
 * 旧版普通打开落顶部几何识别，未识别才高亮兜底一次，不滑动查找。SDK ≥29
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

    @Test
    fun plainOpenFirstOnlyOnLegacy() {
        for (sdk in listOf(23, 26, 27, 28)) {
            assertTrue("$sdk", UsbDebugEnablePolicy.plainOpenFirst(sdk))
        }
        // 安卓 14 高亮直达正常，普通打开优先恒关，路径零改动
        for (sdk in listOf(29, 30, 31, 34)) {
            assertFalse("$sdk", UsbDebugEnablePolicy.plainOpenFirst(sdk))
        }
    }

    @Test
    fun highlightFallbackOnceAfterPlainWaitOnLegacy() {
        assertFalse(UsbDebugEnablePolicy.highlightFallbackDue(28, 3_499, false))
        assertTrue(UsbDebugEnablePolicy.highlightFallbackDue(28, 3_500, false))
        assertTrue(UsbDebugEnablePolicy.highlightFallbackDue(27, 60_000, false))
        // 已兜底过不再重发高亮多次滑动
        assertFalse(UsbDebugEnablePolicy.highlightFallbackDue(28, 60_000, true))
        // 安卓 14 不走普通打开兜底，原高亮重试路径零改动
        assertFalse(UsbDebugEnablePolicy.highlightFallbackDue(34, 60_000, false))
        assertFalse(UsbDebugEnablePolicy.highlightFallbackDue(29, 60_000, false))
    }
}
