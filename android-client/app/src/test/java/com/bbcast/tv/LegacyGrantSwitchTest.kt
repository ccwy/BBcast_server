package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 旧版开关页策略只覆盖 Android 8（SDK 26–27）三项：车机 SDK 27
 * 安装未知应用/修改系统设置/通知使用权走开关行几何；SDK 28+
 * 已实测通用路径不被改动，其他目标不进本策略。
 */
class LegacyGrantSwitchTest {
    @Test
    fun appliesOnlyLegacySdkAndThreeTargets() {
        for (sdk in listOf(26, 27)) {
            for (id in listOf("install", "write_settings", "notify_read")) {
                assertTrue("$sdk/$id", LegacyGrantSwitch.applies(sdk, id))
            }
        }
        for (sdk in listOf(23, 25, 28, 29, 31, 34)) {
            for (id in listOf("install", "write_settings", "notify_read")) {
                assertFalse("$sdk/$id", LegacyGrantSwitch.applies(sdk, id))
            }
        }
        for (id in listOf("overlay", "accessibility", "adb", "battery_opt", "")) {
            assertFalse(id, LegacyGrantSwitch.applies(27, id))
            assertEquals(emptyList<String>(), LegacyGrantSwitch.rowLabels(27, id, "BB Cast"))
        }
    }

    @Test
    fun rowLabelsUseLegacySwitchRowText() {
        // 安装行文案与页标题不同，行文案排最前
        assertEquals(
            "允许来自此来源的应用",
            LegacyGrantSwitch.rowLabels(27, "install", "BB Cast").first(),
        )
        assertEquals(
            "允许修改系统设置",
            LegacyGrantSwitch.rowLabels(27, "write_settings", "BB Cast").first(),
        )
        // 通知使用权：详情开关行优先，列表页应用行兜底，不含页标题
        val notify = LegacyGrantSwitch.rowLabels(27, "notify_read", "BB Cast")
        assertEquals("授予通知使用权", notify.first())
        assertEquals("BB Cast", notify.last())
        assertFalse(notify.contains("通知使用权"))
        // 应用名为空时不留空文案候选
        assertFalse(LegacyGrantSwitch.rowLabels(27, "notify_read", "").contains(""))
    }

    @Test
    fun switchRowTargetsOnlyInstallAndWriteSettings() {
        assertTrue(LegacyGrantSwitch.isSwitchRow(27, "install"))
        assertTrue(LegacyGrantSwitch.isSwitchRow(27, "write_settings"))
        assertFalse(LegacyGrantSwitch.isSwitchRow(27, "notify_read"))
        assertFalse(LegacyGrantSwitch.isSwitchRow(28, "install"))
    }

    @Test
    fun sameRowAndSwitchTapGeometry() {
        // 文案行 400–460，开关中心同行/容半行，远行不认
        assertTrue(LegacyGrantSwitch.sameRow(400, 460, 430))
        assertTrue(LegacyGrantSwitch.sameRow(400, 460, 485))
        assertFalse(LegacyGrantSwitch.sameRow(400, 460, 600))
        assertFalse(LegacyGrantSwitch.sameRow(460, 400, 430))
        // 行右端内缩半行高，夹 24–96px；行太窄不乱点
        assertEquals(1920 - 60, LegacyGrantSwitch.switchTapX(0, 1920, 120))
        assertEquals(1920 - 24, LegacyGrantSwitch.switchTapX(0, 1920, 30))
        assertEquals(1920 - 96, LegacyGrantSwitch.switchTapX(0, 1920, 400))
        assertEquals(null, LegacyGrantSwitch.switchTapX(0, 150, 120))
    }

    @Test
    fun newerSdkKeepsGenericPath() {
        for (sdk in listOf(28, 34)) {
            for (id in listOf("install", "write_settings", "notify_read")) {
                assertEquals(
                    emptyList<String>(),
                    LegacyGrantSwitch.rowLabels(sdk, id, "BB Cast"),
                )
            }
        }
    }
}
