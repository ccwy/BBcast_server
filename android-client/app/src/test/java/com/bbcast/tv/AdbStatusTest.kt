package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Test

/**
 * ADB 状态机：AUTHORIZED 只认真实授权证据（authorized 仅由成功连接/shell 写入、
 * 认证被明确拒绝清除）；只开 USB/无线调试、无线已配对、端口可连都不等于已授权。
 */
class AdbStatusTest {
    @Test
    fun authorizedEvidenceSurvivesBeforeFirstPortProbe() {
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = true, authorized = true, portChecked = false, portOk = false),
        )
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = true, authorized = true, portChecked = true, portOk = true),
        )
    }

    @Test
    fun switchOnAloneIsNotAuthorized() {
        // 只开 USB 调试、从未授权：未授权，不是未知
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = true, authorized = false, portChecked = false, portOk = false),
        )
        // 端口可连也只是端口可连，未握手授权仍是未授权
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = true, authorized = false, portChecked = true, portOk = true),
        )
    }

    @Test
    fun wirelessOnOrPairedAloneIsNotAuthorized() {
        // USB 关、无线开但未配对：未授权，不是已关闭
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = false, wirelessOn = true, authorized = false, portChecked = false, portOk = false),
        )
        // 无线已配对但从未成功连接验证（authorized=false）：仍未授权
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = false, wirelessOn = true, authorized = false, portChecked = true, portOk = true),
        )
    }

    @Test
    fun wirelessAuthorizedWithUsbOffNeedsEvidence() {
        // USB 关、无线开且有真实授权证据：已授权（无线通道走 ADB）
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = false, wirelessOn = true, authorized = true, portChecked = true, portOk = true),
        )
    }

    @Test
    fun portClosedBeatsAuthorizedCache() {
        // 授权过但端口已探明未监听（USB 未 tcpip / 当前 WiFi 未授权）：报端口未开，不报已授权
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = true, authorized = true, portChecked = true, portOk = false),
        )
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = false, wirelessOn = true, authorized = true, portChecked = true, portOk = false),
        )
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = true, authorized = false, portChecked = true, portOk = false),
        )
    }

    @Test
    fun bothSwitchesOffIsDisabledAndKeepsStoredAuthorization() {
        assertEquals(
            Adb.Auth.DISABLED,
            Adb.classify(debug = false, wirelessOn = false, authorized = true, portChecked = true, portOk = true),
        )
        assertEquals(
            Adb.Auth.DISABLED,
            Adb.classify(debug = false, wirelessOn = false, authorized = false, portChecked = false, portOk = false),
        )
    }
}
