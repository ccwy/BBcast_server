package com.bbcast.tv

import android.content.Context
import com.bbcast.tv.rtc.RtcSession

/**
 * 实时画面控制器（RustDesk 式视频链路）。
 *
 * 真正的采集/编码在 [ScreenCaptureService]（MediaProjection + MediaCodec 硬件 H.264）；
 * 这里只保存“谁在推、推不推、帧率、以及编码配置(codec + SPS/PPS)”，并在需要时把帧发给服务端。
 * 视频帧经 [AgentClient.sendScreenFrameVideo]，配置经 [AgentClient.sendScreenConfig]。
 */
object ScreenStreamer {
    @Volatile var streaming = false
    @Volatile var fps: Int = 24
    /** 当前视频源是否为虚拟屏（不走 MediaProjection / ScreenCaptureService） */
    @Volatile var virtual = false
        private set
    @Volatile private var client: AgentClient? = null
    @Volatile private var cfgCodec: String? = null
    @Volatile private var cfgSps: String? = null

    fun isRunning(): Boolean = ScreenCaptureService.running || VirtualScreen.active

    /** web 请求开始播放：若采集服务未运行（设备端未授权），抛出可读异常 */
    fun start(ctx: Context, c: AgentClient, fps: Int = 24) {
        // 不能在这里 close RTC：浏览器开流时会紧接着发 offer，close 和 PeerConnection 初始化/应用 offer 并发，
        // 既会把刚建好的链路关掉，也可能在 native WebRTC 线程里直接崩进程。
        // 旧链路由下一次 offer 在 RtcSession 内安全替换，或由 stop()/cancel 关闭。
        if (virtual) {
            VirtualScreen.stop()
            virtual = false
        }
        if (!ScreenCaptureService.running) {
            throw IllegalStateException("实时画面需要先在设备/设备上点“开启屏幕共享”完成授权")
        }
        client = c
        this.fps = fps.coerceIn(5, 60)
        // 按需采集：只有前端开启“实时画面”才真正开始采集（设备已授权的前提下）。失败则抛错给前端。
        if (!ScreenCaptureService.startPipeline()) {
            throw IllegalStateException("实时画面启动失败：屏幕采集不可用，请在设备上重新授权屏幕共享")
        }
        streaming = true
        Diag.log("[采集] 屏幕共享 H.264 启动 fps=${this.fps}")
        ScreenCaptureService.applyFps(this.fps)
        val code = cfgCodec
        val sps = cfgSps
        if (code != null && sps != null) c.sendScreenConfig(code, sps)
    }

    /**
     * 开启虚拟屏视频源：引擎已经编码，不需要 MediaProjection；本对象只负责把帧交给 WS。
     */
    fun startVirtual(ctx: Context, c: AgentClient, fps: Int = 30) {
        if (ScreenCaptureService.capturing) ScreenCaptureService.stopPipeline()
        // 即使采集已挂起，也摘掉旧 Surface，避免两路输出同时存在
        client = c
        this.fps = fps.coerceIn(5, 60)
        streaming = true
        virtual = true
        Diag.log("[采集] 虚拟屏 H.264 启动 fps=${this.fps}（音频由 AudioCapture 独立采集）")
        try {
            if (!VirtualScreen.start(ctx, this.fps)) {
                throw IllegalStateException("虚拟屏启动被新的请求取消")
            }
        } catch (e: Exception) {
            streaming = false
            virtual = false
            throw e
        }
    }

    /** 运行时重配帧率：更新目标值并尝试热更新编码器（不重启采集、无需重新授权） */
    fun setFps(newFps: Int): Int {
        val f = newFps.coerceIn(5, 60)
        this.fps = f
        if (virtual) VirtualScreen.setFps(f) else ScreenCaptureService.applyFps(f)
        return f
    }

    fun stop() {
        // streaming 已被引擎断开等路径清掉时，只要虚拟屏/采集管线还活着，关闭也要有日志
        if (streaming || VirtualScreen.active || ScreenCaptureService.capturing)
            Diag.log("[采集] 已关闭（${if (virtual) "虚拟屏" else "屏幕采集"}）")
        streaming = false
        client = null
        cfgCodec = null
        cfgSps = null
        RtcSession.close()
        if (virtual) {
            virtual = false
            VirtualScreen.stop()
            return
        }
        // 停止采集（停出帧/挂起编码），保留授权，下次开启“实时画面”秒开、无需重新授权
        ScreenCaptureService.stopPipeline()
    }

    /** 虚拟屏引擎断开时调用：清理本地状态，避免网页继续显示“正在推流”。 */
    fun onVirtualEnded() {
        if (!virtual) return
        RtcSession.close()
        virtual = false
        streaming = false
    }

    /** 采集服务解析出编码配置后调用 */
    fun setConfig(codec: String, spsB64: String) {
        cfgCodec = codec
        cfgSps = spsB64
        if (streaming) {
            client?.sendScreenConfig(codec, spsB64)
            // RTC 路径不依赖 WS 的 screen_config，单独在 ctl 上再发一份，避免切到 RTC 后没有解码配置。
            RtcSession.sendConfig(codec, spsB64)
        }
    }

    /** 采集服务每编码出一帧调用；关键帧时附带重发一次配置，保证晚到的浏览器也能起播 */
    fun emit(frame: ByteArray, key: Boolean) {
        if (!streaming) return
        val c = client ?: return
        // RTC 已就绪且浏览器确认切换后，视频只走 DataChannel；不能再同时发 WS，
        // 否则两条路径的帧会交叉，WebCodecs 参考链会花屏。RTC 断开时 RtcSession 会把路由切回 WS。
        // 以 sendVideo 返回值为准决定是否回退：先查 videoActive 再发送的
        // 两步之间路由可能刚切 WS，sendVideo 返回 false 却直接 return 会把
        // 催出的首个 IDR 两路都丢，新浏览器只能等下一 GOP 才出画。
        try {
            if (RtcSession.sendVideo(frame, key)) return
        } catch (e: Exception) {
            // DataChannel 发送异常不能把虚拟屏的 reader 线程带死，否则画面还在、
            // VirtualScreen.active 已被清空，后续点击就会提示“虚拟屏未连接”。
            Diag.log("[视频] RTC 发送失败，本帧回退 WS：${e.message}")
        }
        try {
            if (key) {
                val code = cfgCodec
                val sps = cfgSps
                if (code != null && sps != null) c.sendScreenConfig(code, sps)
            }
            c.sendScreenFrameVideo(frame, key)
        } catch (e: Exception) {
            // 单帧发送失败只丢这一帧，保持采集/控制会话继续运行。
            Diag.log("[视频] WS 发送失败：${e.message}")
        }
    }

    /** 请求关键帧（浏览器解码出错/重新加入时）→ 采集服务强制 IDR */
    fun requestKeyFrame() {
        if (virtual) VirtualScreen.requestKeyFrame() else ScreenCaptureService.requestKeyFrame()
    }
}
