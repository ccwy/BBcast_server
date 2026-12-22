package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * ADB 自动授权分类：USB 开关事件只打 USB 通道，不被无线已授权/
 * 冷却/已尝试掩盖；连接通用补握手才两通道都试。经典单通道
 * （SDK ≤ 30）与双通道（SDK ≥ 31）分别判定。
 */
class AdbAutoAuthTest {
    @Test
    fun platformClassBySdk() {
        assertEquals(AdbAutoAuth.PlatformClass.CLASSIC_ONLY, AdbAutoAuth.platformClass(27))
        assertEquals(AdbAutoAuth.PlatformClass.CLASSIC_ONLY, AdbAutoAuth.platformClass(28))
        assertEquals(AdbAutoAuth.PlatformClass.CLASSIC_ONLY, AdbAutoAuth.platformClass(30))
        assertEquals(AdbAutoAuth.PlatformClass.DUAL_CHANNEL, AdbAutoAuth.platformClass(31))
        assertEquals(AdbAutoAuth.PlatformClass.DUAL_CHANNEL, AdbAutoAuth.platformClass(34))
    }

    @Test
    fun usbSwitchOnTargetsUsbOnlyOnEveryVersion() {
        for (sdk in listOf(27, 28, 30, 31, 34)) {
            val plan = AdbAutoAuth.plan(sdk, AdbAutoAuth.Trigger.USB_SWITCH_ON)
            assertEquals(listOf(Adb.Channel.USB), plan.targets)
            assertTrue(plan.respectWatchdog)
            assertTrue(plan.waitForUsbPort)
            assertTrue(plan.resetUsbAttempt)
        }
    }

    @Test
    fun connectTargetsFollowPlatformClass() {
        assertEquals(
            listOf(Adb.Channel.USB),
            AdbAutoAuth.plan(28, AdbAutoAuth.Trigger.CONNECT_OR_RESUME).targets,
        )
        assertEquals(
            listOf(Adb.Channel.USB, Adb.Channel.WIRELESS),
            AdbAutoAuth.plan(34, AdbAutoAuth.Trigger.CONNECT_OR_RESUME).targets,
        )
        assertFalse(
            AdbAutoAuth.plan(34, AdbAutoAuth.Trigger.CONNECT_OR_RESUME).resetUsbAttempt,
        )
    }

    @Test
    fun accessibilityUsbOnBypassesWatchdogUsbOnly() {
        val plan = AdbAutoAuth.plan(34, AdbAutoAuth.Trigger.ACCESSIBILITY_USB_ON)
        assertEquals(listOf(Adb.Channel.USB), plan.targets)
        assertFalse(plan.respectWatchdog)
    }

    @Test
    fun wirelessAuthorizedDoesNotSatisfyUsbPlan() {
        val usbPlan = AdbAutoAuth.plan(34, AdbAutoAuth.Trigger.USB_SWITCH_ON)
        assertFalse(
            AdbAutoAuth.alreadySatisfied(
                usbPlan,
                usbAuthorized = false, usbPortOk = true,
                wirelessAuthorized = true, wirelessPortOk = true,
            ),
        )
        assertTrue(
            AdbAutoAuth.alreadySatisfied(
                usbPlan,
                usbAuthorized = true, usbPortOk = true,
                wirelessAuthorized = false, wirelessPortOk = false,
            ),
        )
        // USB 有证据但端口未通不算满足，仍要握手复核
        assertFalse(
            AdbAutoAuth.alreadySatisfied(
                usbPlan,
                usbAuthorized = true, usbPortOk = false,
                wirelessAuthorized = true, wirelessPortOk = true,
            ),
        )
    }

    @Test
    fun connectPlanSatisfiedByEitherChannel() {
        val plan = AdbAutoAuth.plan(34, AdbAutoAuth.Trigger.CONNECT_OR_RESUME)
        assertTrue(
            AdbAutoAuth.alreadySatisfied(
                plan,
                usbAuthorized = false, usbPortOk = false,
                wirelessAuthorized = true, wirelessPortOk = true,
            ),
        )
        assertFalse(
            AdbAutoAuth.alreadySatisfied(
                plan,
                usbAuthorized = false, usbPortOk = true,
                wirelessAuthorized = false, wirelessPortOk = true,
            ),
        )
    }
}
