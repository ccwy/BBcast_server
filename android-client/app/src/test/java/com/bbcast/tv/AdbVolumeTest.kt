package com.bbcast.tv

import android.view.KeyEvent
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

/** 音量推拉方向与步数：滑块拖动最终要落到 KEYCODE_VOLUME_UP/DOWN。 */
class AdbVolumeTest {
    @Test
    fun raisingVolumeUsesVolumeUp() {
        val (code, steps) = Adb.volumeKeySteps(current = 5, target = 9)!!
        assertEquals(KeyEvent.KEYCODE_VOLUME_UP, code)
        assertEquals(4, steps)
    }

    @Test
    fun loweringVolumeUsesVolumeDown() {
        val (code, steps) = Adb.volumeKeySteps(current = 9, target = 2)!!
        assertEquals(KeyEvent.KEYCODE_VOLUME_DOWN, code)
        assertEquals(7, steps)
    }

    @Test
    fun sameVolumeNeedsNoKey() {
        assertNull(Adb.volumeKeySteps(current = 7, target = 7))
    }
}
