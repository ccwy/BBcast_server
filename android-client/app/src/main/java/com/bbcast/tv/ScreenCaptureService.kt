package com.bbcast.tv

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Intent
import android.content.pm.ServiceInfo
import android.hardware.display.DisplayManager
import android.hardware.display.VirtualDisplay
import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaFormat
import android.media.projection.MediaProjection
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Handler
import android.os.HandlerThread
import android.os.IBinder
import android.util.Base64
import android.view.Surface

/**
 * MediaProjection 连续采集 + MediaCodec 硬件 H.264 编码 的前台服务（RustDesk 式）。
 *
 * 数据链路：MediaProjection → VirtualDisplay → MediaCodec(输入 Surface, 硬编 H.264)
 *          → 每个编码帧经 [ScreenStreamer] 发到服务端 → 浏览器 WebCodecs 解码渲染。
 *
 * 权限：面板由 MainActivity 通过 createScreenCaptureIntent 申请，把 resultCode/resultData 传进来。
 * 版本兼容（minSdk 28）：
 *  - API 29+：startForeground 带 FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION；
 *  - API 34+：必须先用 mediaProjection 类型拉起前台服务、并在 createVirtualDisplay 前 registerCallback；
 *  - API 28：普通 startForeground，MediaProjection 本身 API21+ 即可用。
 * 每次“开始共享”是一次新的授权会话（Android 14+ 强制每次重新同意），停止后再点按钮重新申请。
 */
class ScreenCaptureService : Service() {

    companion object {
        @Volatile var running = false
            private set
        const val CH = "bbcast-screen-capture"
        const val EXTRA_RESULT_CODE = "result_code"
        const val EXTRA_RESULT_DATA = "result_data"
        private const val NOTIF_ID = 42

        @Volatile var instance: ScreenCaptureService? = null
            private set

        /** 内置声音采集需要 MediaProjection（AudioPlaybackCapture）*/
        fun currentProjection(): MediaProjection? = instance?.projection

        /** 最近一次屏幕共享授权（供 WebRTC 复用同一授权建立 RTC 通道）*/
        @Volatile var lastRc: Int = 0
        @Volatile var lastData: Intent? = null
        fun lastResultData(): Intent? = lastData

        /** 供 CommandRouter/浏览器按需请求关键帧（等价 RustDesk OPTION_REFRESH） */
        fun requestKeyFrame() {
            instance?.let { s ->
                try {
                    val p = android.os.Bundle()
                    p.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0)
                    s.encoder?.setParameters(p)
                } catch (_: Exception) {}
            }
        }

        /** 运行时调整编码器目标帧率（best-effort，部分机型可能忽略；实际出帧速率由 drainLoop 节流兜底） */
        fun applyFps(fps: Int) {
            instance?.let { s ->
                try {
                    val p = android.os.Bundle()
                    p.putInt(MediaFormat.KEY_FRAME_RATE, fps)
                    s.encoder?.setParameters(p)
                } catch (_: Exception) {}
            }
        }
    }

    private var projection: MediaProjection? = null
    private var encoder: MediaCodec? = null
    private var inputSurface: Surface? = null
    private var virtualDisplay: VirtualDisplay? = null
    private var vdThread: HandlerThread? = null
    private var drainThread: Thread? = null

    @Volatile private var stopped = false
    private var spsPps: ByteArray? = null
    private var codecStr: String = "avc1.42E01E"

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(NotificationChannel(CH, "屏幕共享", NotificationManager.IMPORTANCE_LOW))
        val n = Notification.Builder(this, CH)
            .setContentTitle("BB Cast 正在共享屏幕")
            .setSmallIcon(R.mipmap.ic_launcher)
            .build()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIF_ID, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION)
        } else {
            startForeground(NOTIF_ID, n)
        }
        instance = this
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val rc = intent?.getIntExtra(EXTRA_RESULT_CODE, 0) ?: 0
        @Suppress("DEPRECATION")
        val data: Intent? = if (Build.VERSION.SDK_INT >= 33)
            intent?.getParcelableExtra(EXTRA_RESULT_DATA, Intent::class.java)
        else
            intent?.getParcelableExtra(EXTRA_RESULT_DATA)
        if (rc == 0 || data == null) {
            stopSelf()
            return START_NOT_STICKY
        }
        // 缓存本次授权，供 WebRTC 通道按需（收到浏览器 rtc hello 时）复用
        lastRc = rc
        lastData = data
        try {
            startCapture(rc, data)
        } catch (e: Exception) {
            Diag.log("屏幕采集启动失败：${e.message}")
            stopSelf()
        }
        return START_NOT_STICKY
    }

    private fun startCapture(rc: Int, data: Intent) {
        // 统一走 MediaCodec + WS 推流：WebRTC 需要 UDP 直连，经反向代理/内网穿透时媒体面连不上，
        // 且一旦走 WebRTC 就不再发 WS 帧，后开的浏览器会永远黑屏。RTC 通道暂时停用。
        val mpm = getSystemService(MediaProjectionManager::class.java)
        val proj = mpm.getMediaProjection(rc, data) ?: throw IllegalStateException("getMediaProjection 返回空")
        projection = proj

        // 采集尺寸：原生分辨率，长边限制到 1920（画质优先，忽略带宽）
        val dm = resources.displayMetrics
        var w = dm.widthPixels
        var h = dm.heightPixels
        val dpi = dm.densityDpi
        val maxSide = 1920
        if (maxOf(w, h) > maxSide) {
            val r = maxSide.toFloat() / maxOf(w, h)
            w = ((w * r).toInt() / 2) * 2
            h = ((h * r).toInt() / 2) * 2
        }
        val fps = ScreenStreamer.fps.coerceIn(5, 60)
        // 画质优先：位宽给足（约 0.25 bit/px/frame，上限 25 Mbps）
        val bitrate = (w.toLong() * h.toLong() * fps * 0.15).toInt().coerceIn(2_000_000, 15_000_000)

        val format = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, w, h).apply {
            setInteger(MediaFormat.KEY_COLOR_FORMAT, MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface)
            setInteger(MediaFormat.KEY_BIT_RATE, bitrate)
            setInteger(MediaFormat.KEY_FRAME_RATE, fps)
            setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, 1) // 每 1s 一个关键帧，晚来的浏览器很快能起播
            // 关键：静止画面时也让编码器重复上一帧，保证持续有帧输出（否则 VirtualDisplay 无变化时 0 帧 → 无上行）。
            // 重复间隔按最高 60fps 设置，使 45/60 高档位在静态画面下也能达到目标帧率；
            // 实际发送速率由 drainLoop 按用户当前目标 fps 精确节流（低档位减少上行带宽与客户端解码开销）。
            setLong(MediaFormat.KEY_REPEAT_PREVIOUS_FRAME_AFTER, (1_000_000L / 60))
        }

        val enc = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_AVC)
        enc.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
        inputSurface = enc.createInputSurface()
        enc.start()
        encoder = enc

        // Android 14+ 要求 createVirtualDisplay 之前注册回调
        proj.registerCallback(object : MediaProjection.Callback() {
            override fun onStop() {
                Diag.log("MediaProjection 被系统停止")
                stopSelf()
            }
        }, Handler(mainLooper))

        vdThread = HandlerThread("bbcast-vd").also { it.start() }
        virtualDisplay = proj.createVirtualDisplay(
            "bbcast", w, h, dpi,
            DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
            inputSurface, null, Handler(vdThread!!.looper)
        )
        running = true
        Diag.log("屏幕采集已启动 ${w}x${h} @${fps}fps ${bitrate / 1000}kbps")

        drainThread = Thread { drainLoop(enc) }.also { it.start() }
    }

    private fun drainLoop(enc: MediaCodec) {
        val bi = MediaCodec.BufferInfo()
        var formatReady = false
        var wasStreaming = false
        var produced = 0L
        var sent = 0L
        var kfBurstUntil = 0L
        var lastKfMs = 0L
        var lastEmitMs = 0L
        while (!stopped) {
            try {
                // 推流开关 false->true：立即重发编码配置，并在接下来 ~1.5s 内反复请求关键帧（覆盖一个 GOP）
                if (ScreenStreamer.streaming != wasStreaming) {
                    wasStreaming = ScreenStreamer.streaming
                    if (wasStreaming) {
                        kfBurstUntil = System.currentTimeMillis() + 1500
                        lastKfMs = 0L
                        if (spsPps != null) {
                            try { ScreenStreamer.setConfig(codecStr, Base64.encodeToString(spsPps!!, Base64.NO_WRAP)) } catch (_: Exception) {}
                        }
                        Diag.log("开始推流：已重发配置 + 连发关键帧请求")
                    }
                }
                // 连发关键帧请求（每 ~120ms 一次，直到 burst 结束），促使尽快出 IDR
                val nowMs = System.currentTimeMillis()
                if (nowMs < kfBurstUntil && nowMs - lastKfMs >= 120) {
                    lastKfMs = nowMs
                    try {
                        val p = android.os.Bundle()
                        p.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0)
                        enc.setParameters(p)
                    } catch (_: Exception) {}
                }
                if (!formatReady) {
                    val idx = enc.dequeueOutputBuffer(bi, 10_000)
                    if (idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED) {
                        val of = enc.outputFormat
                        val csd0 = of.getByteBuffer("csd-0")?.let { b -> ByteArray(b.remaining()).also { b.get(it) } }
                        val csd1 = of.getByteBuffer("csd-1")?.let { b -> ByteArray(b.remaining()).also { b.get(it) } }
                        if (csd0 != null) {
                            spsPps = if (csd1 != null) csd0 + csd1 else csd0
                            codecStr = avcCodecString(csd0)
                            ScreenStreamer.setConfig(codecStr, Base64.encodeToString(spsPps, Base64.NO_WRAP))
                            Diag.log("编码配置 codec=$codecStr csd=${spsPps!!.size}B")
                        }
                        formatReady = true
                    } else if (idx >= 0) {
                        enc.releaseOutputBuffer(idx, false)
                    }
                    continue
                }

                val idx = enc.dequeueOutputBuffer(bi, 10_000)
                if (idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED) {
                    continue
                }
                if (idx >= 0) {
                    val buf = enc.getOutputBuffer(idx)
                    if (buf != null && bi.size > 0 && (bi.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0) {
                        buf.position(bi.offset)
                        buf.limit(bi.offset + bi.size)
                        val bytes = ByteArray(bi.size)
                        buf.get(bytes)
                        val key = (bi.flags and MediaCodec.BUFFER_FLAG_KEY_FRAME) != 0
                        produced++
                        if (ScreenStreamer.streaming) {
                            // 设备端运行时帧率节流：关键帧立即发送；普通帧按用户当前目标 fps 限流。
                            // 切换 15/24/30/45/60 档可即时生效，降低上行带宽与客户端解码开销。
                            val targetFps = ScreenStreamer.fps.coerceIn(5, 60)
                            val minIntervalMs = (1000L / targetFps).coerceAtLeast(1L)
                            val nowEmit = System.currentTimeMillis()
                            if (key || nowEmit - lastEmitMs >= minIntervalMs) {
                                lastEmitMs = nowEmit
                                val payload = if (key && spsPps != null) spsPps!! + bytes else bytes
                                ScreenStreamer.emit(payload, key)
                                sent++
                            }
                        }
                        if (produced % 100L == 1L) Diag.log("编码帧 produced=$produced sent=$sent key=$key size=${bytes.size}")
                    }
                    enc.releaseOutputBuffer(idx, false)
                }
            } catch (e: Exception) {
                if (!stopped) Diag.log("编码循环异常：${e.message}")
                break
            }
        }
    }

    /** 从 SPS（含起始码）解析 profile/constraint/level，拼出 WebCodecs 用的 avc1.PPCCLL */
    private fun avcCodecString(csd0: ByteArray): String {
        var i = -1
        if (csd0.size >= 4 && csd0[0].toInt() == 0 && csd0[1].toInt() == 0 && csd0[2].toInt() == 0 && csd0[3].toInt() == 1) i = 4
        else if (csd0.size >= 3 && csd0[0].toInt() == 0 && csd0[1].toInt() == 0 && csd0[2].toInt() == 1) i = 3
        if (i >= 0 && i + 3 < csd0.size) {
            return "avc1." + "%02x%02x%02x".format(csd0[i + 1].toInt() and 0xff, csd0[i + 2].toInt() and 0xff, csd0[i + 3].toInt() and 0xff)
        }
        return "avc1.42E01E"
    }

    override fun onDestroy() {
        stopped = true
        running = false
        instance = null
        try { virtualDisplay?.release() } catch (_: Exception) {}
        try { encoder?.stop() } catch (_: Exception) {}
        try { encoder?.release() } catch (_: Exception) {}
        try { inputSurface?.release() } catch (_: Exception) {}
        try { projection?.stop() } catch (_: Exception) {}
        try { vdThread?.quitSafely() } catch (_: Exception) {}
        // 屏幕采集停止 => 实时画面结束，麦克风/内置声音也一并停止
        try { AudioCapture.stop() } catch (_: Exception) {}
        Diag.log("屏幕采集已停止")
        super.onDestroy()
    }
}
