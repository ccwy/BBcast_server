package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Test

/** ADB 状态机：状态查询不能把一次瞬时连接失败当成“授权被撤销”。 */
class AdbStatusTest {
    @Test
    fun authorizedSurvivesTransientPortFailureBeforeFirstProbe() {
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = true, authorized = true, portChecked = false, portOk = false, hasAuthError = false),
        )
    }

    @Test
    fun stalePortCacheDoesNotFlipAuthorizedBackAndForth() {
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = true, authorized = true, portChecked = true, portOk = true, hasAuthError = true),
        )
    }

    @Test
    fun explicitPortFailureIsReportedOnce() {
        assertEquals(
            Adb.Auth.PORT_CLOSED,
            Adb.classify(debug = true, authorized = true, portChecked = true, portOk = false, hasAuthError = false),
        )
    }

    @Test
    fun authErrorIsVisibleOnlyBeforeAuthorization() {
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = true, authorized = false, portChecked = false, portOk = false, hasAuthError = true),
        )
        assertEquals(
            Adb.Auth.UNAUTHORIZED,
            Adb.classify(debug = true, authorized = false, portChecked = true, portOk = true, hasAuthError = true),
        )
    }

    @Test
    fun wirelessPairedIsAuthorizedWithUsbOff() {
        assertEquals(
            Adb.Auth.AUTHORIZED,
            Adb.classify(debug = false, wireless = true, authorized = false, portChecked = false, portOk = false, hasAuthError = false),
        )
        assertEquals(
            Adb.Auth.DISABLED,
            Adb.classify(debug = false, wireless = false, authorized = true, portChecked = true, portOk = true, hasAuthError = false),
        )
    }

    @Test
    fun usbDebuggingOffDoesNotEraseStoredAuthorization() {
        assertEquals(
            Adb.Auth.DISABLED,
            Adb.classify(debug = false, authorized = true, portChecked = true, portOk = true, hasAuthError = false),
        )
    }
}
