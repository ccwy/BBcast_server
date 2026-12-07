package com.bbcast.tv

import android.content.Context
import android.os.Build
import android.util.Base64
import kotlinx.coroutines.*

/**
 * 实时画面推流：按指定帧率持续截屏并通过 WebSocket 发送给服务端。
 *
 * - API 30+：使用无障碍 takeScreenshot()（JPEG 质量 60，适合实时传输）
 * - API < 30：使用 ADB screencap 回退
 * - 协程循环，可随时 start/stop
 * - 截屏失败时跳过该帧，不中断推流
 */
object ScreenStreamer {
    private var job: Job? = null
    private var scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    fun start(ctx: Context, client: AgentClient, fps: Int = 2) {
        stop()
        val intervalMs = (1000 / fps).toLong()
        job = scope.launch {
            while (isActive) {
                try {
                    val jpg = captureScreen(ctx)
                    if (jpg != null && jpg.isNotEmpty()) {
                        val b64 = Base64.encodeToString(jpg, Base64.NO_WRAP)
                        client.sendScreenFrame(b64)
                    }
                } catch (e: Exception) {
                    // 截屏失败（无障碍未开启 / ADB 未连接），跳过该帧
                }
                delay(intervalMs)
            }
        }
    }

    fun stop() {
        job?.cancel()
        job = null
    }

    fun isRunning(): Boolean = job?.isActive == true

    private suspend fun captureScreen(ctx: Context): ByteArray? {
        return if (Build.VERSION.SDK_INT >= 30) {
            val a11y = BbAccessibilityService.instance ?: return null
            a11y.screenshot()
        } else {
            withContext(Dispatchers.IO) { Adb.screenshot(ctx) }
        }
    }
}
