package com.bbcast.tv

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * USB 调试开启策略按版本分类：安卓 9（SDK 28）竖屏高亮滚动
 * 未落定点开关失效、行丢失后重发高亮不再定位、误转关于页；
 * 旧版走稳定等待+整行点击+页内滚动查找。SDK ≥29 已实测路径
 * 不变（含已识别行时仍走原兜底），安卓 14 零改动。
 */
class UsbDebugEnablePolicyTest {
    @Test
    fun legacyOnlyAndroid9AndBelow() {
        for (sdk in listOf(23, 26, 27, 28)) {
            assertTrue("$sdk", UsbDebugEnablePolicy.legacy(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.requireStableRow(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.clickRowNode(sdk))
            assertTrue("$sdk", UsbDebugEnablePolicy.scrollSearch(sdk))
        }
        for (sdk in listOf(29, 30, 31, 34)) {
            assertFalse("$sdk", UsbDebugEnablePolicy.legacy(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.requireStableRow(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.clickRowNode(sdk))
            assertFalse("$sdk", UsbDebugEnablePolicy.scrollSearch(sdk))
        }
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
