package com.bbcast.tv

import android.os.Build
import java.util.concurrent.TimeUnit

/**
 * Process.waitFor(超时)/destroyForcibly 是 API26，API23–25 直接调用会 NoSuchMethodError。
 * 低版本轮询 exitValue 等价等待，强杀退化为 destroy()。
 */
object ProcWait {
    fun await(proc: Process, timeoutMs: Long): Boolean {
        if (Build.VERSION.SDK_INT >= 26) return proc.waitFor(timeoutMs, TimeUnit.MILLISECONDS)
        val deadline = System.currentTimeMillis() + timeoutMs
        while (true) {
            try {
                proc.exitValue()
                return true
            } catch (_: IllegalThreadStateException) {
                if (System.currentTimeMillis() >= deadline) return false
                try { Thread.sleep(50) } catch (_: InterruptedException) { Thread.currentThread().interrupt(); return false }
            }
        }
    }

    fun destroyForcibly(proc: Process) {
        if (Build.VERSION.SDK_INT >= 26) proc.destroyForcibly() else proc.destroy()
    }
}
