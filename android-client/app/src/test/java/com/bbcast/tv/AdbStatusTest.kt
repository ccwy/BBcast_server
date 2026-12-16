package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Test

/**
 * ADB 状态机：AUTHORIZED 只认开关开着的通道的真实授权证据（按通道分开存，
 * 成功连接/shell 写入、该通道认证被拒清除）；只开 USB/无线调试、无线已配对、
 * 端口可连、另一条关着的通道的证据都不等于已授权。
 */
class AdbStatusTest {
    @Test
    fun authorizedEvidenceSurvivesBeforeFirstPortProbe() {
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = true, usbAuthorized = true, portChecked = false, portOk = false),
        )
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = true, usbAuthorized = true, portChecked = true, portOk = true),
        )
    }

    @Test
    fun switchOnAloneIsNotAuthorized() {
        // 只开 USB 调试、从未授权：未授权，不是未知
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = true, usbAuthorized = false, portChecked = false, portOk = false),
        )
        // 端口可连也只是端口可连，未握手授权仍是未授权
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = true, usbAuthorized = false, portChecked = true, portOk = true),
        )
    }

    @Test
    fun wirelessOnOrPairedAloneIsNotAuthorized() {
        // USB 关、无线开但未配对：未授权，不是已关闭
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = false, wirelessOn = true, usbAuthorized = false, portChecked = false, portOk = false),
        )
        // 无线已配对但从未成功连接验证（无线证据=false）：仍未授权
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = false, wirelessOn = true, usbAuthorized = false, portChecked = true, portOk = true),
        )
    }

    @Test
    fun wirelessAuthorizedWithUsbOffNeedsEvidence() {
        // USB 关、无线开已配对且无线有真实授权证据：已授权（无线通道走 ADB）
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(
                debug = false, wirelessOn = true, wirelessPaired = true,
                usbAuthorized = false, wirelessAuthorized = true,
                portChecked = true, portOk = true,
            ),
        )
        // 只有 USB 证据、USB 关着：关着的通道证据不算数，无线未验证仍是未授权
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(
                debug = false, wirelessOn = true, wirelessPaired = true,
                usbAuthorized = true, wirelessAuthorized = false,
                portChecked = true, portOk = true,
            ),
        )
        // 无线证据但未配对（配对被清）：不算已授权
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(
                debug = false, wirelessOn = true, wirelessPaired = false,
                usbAuthorized = false, wirelessAuthorized = true,
                portChecked = true, portOk = true,
            ),
        )
    }

    @Test
    fun oneChannelEvidenceDoesNotNeedTheOther() {
        // USB 未授权但无线已授权：整体已授权（连接时无线优先，不堵 USB 弹窗等待）
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(
                debug = true, wirelessOn = true, wirelessPaired = true,
                usbAuthorized = false, wirelessAuthorized = true,
                portChecked = true, portOk = true,
            ),
        )
        // 无线被拒清掉无线证据后，USB 证据仍在：整体仍已授权，不被单通道拒绝污染
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(
                debug = true, wirelessOn = true, wirelessPaired = true,
                usbAuthorized = true, wirelessAuthorized = false,
                portChecked = true, portOk = true,
            ),
        )
    }

    @Test
    fun portClosedBeatsAuthorizedCache() {
        // 授权过但端口已探明未监听（USB 未 tcpip / 当前 WiFi 未授权）：报端口未开，不报已授权
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = true, usbAuthorized = true, portChecked = true, portOk = false),
        )
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = false, wirelessOn = true, usbAuthorized = true, portChecked = true, portOk = false),
        )
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = true, usbAuthorized = false, portChecked = true, portOk = false),
        )
    }

    @Test
    fun authorizedDetailChannelFollowsActualChannel() {
        // USB 关、无线已授权：detail 必报无线，即使 activePort 还停在默认 5555、
        // USB 还留着旧授权证据，也不能报已授权（USB）
        assertEquals(
            Adb.Channel.WIRELESS,
            Adb.authorizedChannel(
                debug = false, wireless = true,
                usbAuthorized = true, wirelessAuthorized = true, activePort = 5555,
            ),
        )
        // USB 开且只有 USB 证据：报 USB
        assertEquals(
            Adb.Channel.USB,
            Adb.authorizedChannel(
                debug = true, wireless = true,
                usbAuthorized = true, wirelessAuthorized = false, activePort = 40000,
            ),
        )
        // 两通道都有证据：按当前 active 通道报
        assertEquals(
            Adb.Channel.WIRELESS,
            Adb.authorizedChannel(
                debug = true, wireless = true,
                usbAuthorized = true, wirelessAuthorized = true, activePort = 40000,
            ),
        )
        assertEquals(
            Adb.Channel.USB,
            Adb.authorizedChannel(
                debug = true, wireless = true,
                usbAuthorized = true, wirelessAuthorized = true, activePort = 5555,
            ),
        )
        // 无候选（开关关的通道证据不算）：null
        assertEquals(
            null,
            Adb.authorizedChannel(
                debug = false, wireless = false,
                usbAuthorized = true, wirelessAuthorized = true, activePort = 5555,
            ),
        )
    }

    @Test
    fun bothSwitchesOffIsDisabledAndKeepsStoredAuthorization() {
        assertEquals(
            Adb.Auth.DISABLED,
            Adb.classify(debug = false, wirelessOn = false, usbAuthorized = true, portChecked = true, portOk = true),
        )
        assertEquals(
            Adb.Auth.DISABLED,
            Adb.classify(debug = false, wirelessOn = false, usbAuthorized = false, portChecked = false, portOk = false),
        )
    }
}
