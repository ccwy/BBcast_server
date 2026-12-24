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
import android.media.MediaCodecList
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
 * MediaProjection 屏幕采集 + MediaCodec 硬件 H.264 编码 的前台服务（RustDesk 式）。
 *
 * 数据链路：MediaProjection → VirtualDisplay → MediaCodec(输入 Surface, 硬编 H.264)
 *          → 每个编码帧经 [ScreenStreamer] 发到服务端 → 浏览器 WebCodecs 解码渲染。
 *
 * 采集时机（按需采集，省电省 CPU）：
 *  - 设备端“开启屏幕共享”只是【拿到授权/持有 MediaProjection】，此时【不创建编码器、不采集】；
 *  - 只有当【前端页面开启“实时画面”】下发 screen_start 时，才 buildPipeline() 创建编码器+VirtualDisplay 真正开始采集；
 *  - 前端关闭“实时画面”（screen_stop）时 stopPipeline() 停采集：把 VirtualDisplay 输出置空并挂起编码器（停止出帧/编码），
 *    但【保留授权】，下次开启可秒开、无需重新授权。
 *  - 即：即使设备端已授予屏幕权限，只要前端没开实时画面，就不采集、不传输。
 *
 * 版本兼容（minSdk 28, targetSdk 35）：
 *  - Android 14+ 要求：getMediaProjection 前已用 mediaProjection 类型拉起前台服务；createVirtualDisplay 前 registerCallback。
 *    因此授权在 onStartCommand 里拿到 projection 并注册回调；编码器+VirtualDisplay 延迟到首次 screen_start 再创建，
 *    且每次授权会话只 createVirtualDisplay 一次（之后仅 attach/detach 输出 surface），避免重复创建的限制。
 */
class ScreenCaptureService : Service() {

    companion object {
        /** 服务存活（已拿到屏幕共享授权） */
        @Volatile var running = false
            private set
        /** 是否正在实际采集/编码（前端开启实时画面期间为 true） */
        @Volatile var capturing = false
            private set
        const val CH = "bbcast-screen-capture"
        const val EXTRA_RESULT_CODE = "result_code"
        const val EXTRA_RESULT_DATA = "result_data"
        private const val NOTIF_ID = 42

        @Volatile var instance: ScreenCaptureService? = null
            private set

        /** 内置声音采集需要 MediaProjection（AudioPlaybackCapture）*/
        fun currentProjection(): MediaProjection? = instance?.projection

        /** mediaProjection FGS 类型是否真生效（降级无类型时内录会被系统静音/拒绝） */
        fun projectionFgsReady(): Boolean = instance?.fgsTypeReady == true

        /**
         * 看屏投影截帧挂载 ImageReader Surface。Android 14+ 一份投影只能
         * createVirtualDisplay 一次，看屏与实时画面必须共用本服务这一个
         * VirtualDisplay（resize+setSurface 切换输出），不能各自再创建。
         * 实时采集进行中返回 false，不抢占编码器输出。
         */
        fun attachShotSurface(surface: Surface, w: Int, h: Int, dpi: Int): Boolean =
            instance?.attachShotSurfaceInternal(surface, w, h, dpi) ?: false

        /** 看屏停止/一次性截屏结束：摘掉截帧 Surface，保留 VirtualDisplay 供实时画面复用。 */
        fun detachShotSurface() {
            instance?.detachShotSurfaceInternal()
        }

        /** 最近一次屏幕共享授权 */
        @Volatile var lastRc: Int = 0
        @Volatile var lastData: Intent? = null
        fun lastResultData(): Intent? = lastData

        /** 供 CommandRouter/浏览器按需请求关键帧（等价 RustDesk OPTION_REFRESH） */
        fun requestKeyFrame() {
            instance?.onRequestKeyFrame()
        }

        /** 运行时调整编码器目标帧率：同档位仅更新码率提示；换档位则热重建编码器（KEY_MAX_FPS_TO_ENCODER 为 configure 时参数，运行时不可改） */
        fun applyFps(fps: Int) {
            instance?.let { s -> s.onFpsChanged(fps) }
        }

        /** 前端开启实时画面：创建/恢复采集管线并开始采集。返回是否成功（未授权时为 false）。 */
        fun startPipeline(): Boolean = instance?.startPipelineInternal() ?: false

        /** 前端关闭实时画面：停止采集（停出帧、挂起编码），保留授权以便下次秒开。 */
        fun stopPipeline() {
            instance?.stopPipelineInternal()
        }

        /** 长时间无活动释放挂起的编码器与 drain 线程；保留投影与 VirtualDisplay，下次开启重建编码器。 */
        fun releaseIdleEncoder() {
            instance?.releaseIdleEncoderInternal()
        }

        /** 常驻通知被划掉：采集服务仍存活时同 ID 重发；已停不复活。 */
        fun repostNotificationIfRunning() {
            val svc = instance ?: return
            if (svc.stopped) return
            runCatching {
                svc.getSystemService(NotificationManager::class.java)
                    ?.notify(NOTIF_ID, svc.captureNotification())
                Diag.log("[通知] 屏幕采集常驻通知被划掉，已重发")
            }.onFailure {
                Diag.log("[通知] 屏幕采集常驻通知重发失败：${it.javaClass.simpleName}")
            }
        }
    }

    private var projection: MediaProjection? = null
    @Volatile private var fgsTypeReady = false
    private var encoder: MediaCodec? = null
    private var inputSurface: Surface? = null
    private var virtualDisplay: VirtualDisplay? = null
    private var vdThread: HandlerThread? = null
    private var drainThread: Thread? = null

    /** 编码器+VirtualDisplay 是否已创建（一次授权会话内只创建一次 VirtualDisplay；编码器可按帧率档位热重建） */
    @Volatile private var pipelineReady = false
    /** VirtualDisplay 当前输出是否挂着看屏 ImageReader（与编码器互斥） */
    @Volatile private var shotAttached = false
    @Volatile private var stopped = false
    private var spsPps: ByteArray? = null
    private var codecStr: String = "avc1.42E01E"

    // 编码器热重建所需状态
    private val drainStop = java.util.concurrent.atomic.AtomicBoolean(false)
    /** 重建编码器后置 true：发送端等首个关键帧才发 delta，防止参考断裂（花屏） */
    @Volatile private var waitForKey = true
    @Volatile private var builtFps = 0
    @Volatile private var swEncFound = false
    private var curW = 0
    private var curH = 0
    private var curDpi = 0
    private var vdHandler: Handler? = null
    // 最近一帧编码输出时刻与最近一次静止重建时刻：静止画面部分编码器
    // 不执行 KEY_REPEAT_PREVIOUS_FRAME_AFTER、不产新帧，
    // PARAMETER_KEY_REQUEST_SYNC_FRAME 只作用于下一输入帧——RTC 切 WS
    // 后催帧石沉大海，新浏览器 0fps 卡“请求关键帧”，切换设备画面
    // 产帧才恢复（仅 WS 版无此问题，帧一直在 WS 分发/缓存）。催帧时
    // 若已超 1.5 秒无输出，节流重建编码器：新 Surface 触发 VirtualDisplay
    // 重绘当前帧，首帧即 IDR 经当前路由（WS）发出。
    @Volatile private var lastFrameAtMs = 0L
    @Volatile private var lastStaticRebuildAtMs = 0L
    // 催帧无 IDR 升级：部分编码器输出 delta 却忽略
    // REQUEST_SYNC_FRAME，静止重建判定（无输出）永不触发，
    // 浏览器等关键帧卡死。记录催帧时刻与最近 IDR 时刻，
    // 催后 2 秒仍无 IDR 则重建编码器强制 IDR。
    @Volatile private var keyRequestAtMs = 0L
    @Volatile private var lastKeyFrameAtMs = 0L
    // 真机日志证实：重建编码器新 Surface 不触发 VirtualDisplay
    // 重绘静止画面，无输入帧就无 IDR，约 14 秒一轮无限重建刷日志。
    // 逼帧靠 resize 抖动+Surface 重挂强制合成器重绘；重建连续
    // 无输出封顶退避，不无限重建。
    @Volatile private var lastForceRedrawAtMs = 0L
    @Volatile private var consecutiveRebuilds = 0
    @Volatile private var rebuildBackoffUntilMs = 0L

    fun onRequestKeyFrame() {
        try {
            val p = android.os.Bundle()
            p.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0)
            encoder?.setParameters(p)
        } catch (_: Exception) {}
        val now = System.currentTimeMillis()
        if (!capturing || !pipelineReady || stopped) return
        if (keyRequestAtMs == 0L || lastKeyFrameAtMs >= keyRequestAtMs) keyRequestAtMs = now
        val noOutput = now - lastFrameAtMs >= 1500
        val noIdr = now - keyRequestAtMs >= 2000 && lastKeyFrameAtMs < keyRequestAtMs
        if (!noOutput && !noIdr) return
        val h = vdHandler ?: return
        // 一级逼帧：resize 抖动+Surface 重挂强制合成器重绘静止画面，
        // 不重建编码器。KEY_REPEAT_PREVIOUS_FRAME_AFTER 需先有首帧
        // 才重复，静止+新 Surface 无首帧时它救不了。
        if (now - lastForceRedrawAtMs >= 2000) {
            lastForceRedrawAtMs = now
            h.post { synchronized(this) { forceRedrawLocked() } }
            return
        }
        // 二级：逼帧后仍无 IDR 才重建编码器，重建后立即再逼帧；
        // 连续重建无输出封顶 3 次退避 60 秒，只记一条日志不刷屏。
        if (now - keyRequestAtMs < 4000 || now - lastStaticRebuildAtMs < 4000) return
        if (now < rebuildBackoffUntilMs) return
        lastStaticRebuildAtMs = now
        h.post {
            synchronized(this) {
                if (!capturing || !pipelineReady || stopped) return@post
                if (lastKeyFrameAtMs >= keyRequestAtMs && keyRequestAtMs != 0L) return@post
                consecutiveRebuilds++
                if (consecutiveRebuilds >= 3) {
                    rebuildBackoffUntilMs = System.currentTimeMillis() + 30_000
                    Diag.log("[采集] 重建编码器仍无 IDR，退避 30 秒不再重建（期间仍周期逼帧，画面变化后自动恢复）")
                } else {
                    Diag.log("[采集] 逼帧无 IDR，重建编码器并强制重绘")
                }
                keyRequestAtMs = 0L
                stopEncoderLocked()
                startEncoderLocked(ScreenStreamer.fps.coerceIn(5, 60), suspendAfter = false)
                forceRedrawLocked()
            }
        }
    }

    /** 强制合成器重绘静止画面逼出输入帧：resize 抖动（宽-2 再恢复）
     *  + Surface 摘挂。仅换新 Surface 不触发重绘（真机日志证实）。 */
    private fun forceRedrawLocked() {
        if (!capturing || !pipelineReady || stopped) return
        val vd = virtualDisplay ?: return
        val surf = inputSurface ?: return
        try {
            if (curW > 4) vd.resize(curW - 2, curH, curDpi)
            vd.setSurface(null)
            vd.setSurface(surf)
            vd.resize(curW, curH, curDpi)
        } catch (_: Exception) {}
        try {
            val p = android.os.Bundle()
            p.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0)
            encoder?.setParameters(p)
        } catch (_: Exception) {}
    }

    /** 任意线程调用：把换档请求投递到采集线程串行执行 */
    fun onFpsChanged(fps: Int) {
        val f = fps.coerceIn(5, 60)
        val h = vdHandler
        if (h == null) return // 管线未建：buildPipeline 会直接采用 ScreenStreamer.fps
        h.post { rebuildEncoderIfNeeded(f) }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        Notify.ensureChannel(this, CH, getString(R.string.capture_channel))
        instance = this
        // 进程重启后无投影授权令牌被拉起时，mediaProjection 类型
        // startForeground 抛 SecurityException：捕获降级/停服，
        // 绝不未捕获主线程崩进程（完整日志第二崩溃即此）
        if (!startForegroundCompat()) {
            stopped = true
            running = false
            Diag.log("屏幕采集前台服务无授权无法启动，停止服务（不启动采集）")
            stopSelf()
        }
    }

    /** 屏幕采集常驻通知：Android 14+ 可被划掉，删除意图在服务仍存活时同 ID 重发。 */
    private fun captureNotification(): Notification {
        Notify.ensureChannel(this, CH, getString(R.string.capture_channel))
        return Notify.builder(this, CH)
            .setContentTitle(getString(R.string.capture_notif_title))
            .setContentIntent(Notify.openAppIntent(this, NOTIF_ID))
            .setDeleteIntent(Notify.deleteIntent(this, Notify.KIND_SCREEN_CAPTURE, NOTIF_ID))
            .setOngoing(true)
            .setSmallIcon(R.drawable.ic_notification)
            .setColor(0xFFFE0031.toInt())
            .build()
    }

    /**
     * Android 14 要求 getMediaProjection 前已是 mediaProjection 类型前台服务；
     * 重复调用是安全的。无投影授权令牌（进程重启后被无参拉起）时该类型
     * 抛 SecurityException：降级无类型真调满足 FGS 义务，无授权随后在
     * onStartCommand 停服、不启动采集；降级也失败返回 false 由调用方
     * stopSelf，任何路径都不把异常抛到主线程崩进程。
     */
    private fun startForegroundCompat(): Boolean {
        val n = captureNotification()
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                startForeground(NOTIF_ID, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION)
            } else {
                startForeground(NOTIF_ID, n)
            }
            fgsTypeReady = true
            return true
        } catch (e: Exception) {
            Diag.log("屏幕采集 mediaProjection 前台类型不可用（${e.javaClass.simpleName}），降级无类型")
        }
        return try {
            startForeground(NOTIF_ID, n)
            // 降级无类型只满足 FGS 义务，mediaProjection 类型未生效：
            // 内录据此明确失败，不假装采集后全程静音
            fgsTypeReady = Build.VERSION.SDK_INT < Build.VERSION_CODES.Q
            true
        } catch (e: Exception) {
            Diag.log("屏幕采集前台服务降级启动仍失败：${e.javaClass.simpleName}: ${e.message}")
            false
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // 每次 startForegroundService 都必须及时真调 startForeground，
        // 已持有授权/参数无效的早退路径也一样，只靠 onCreate 那次不够：
        // 服务已运行时重复拉起不真调，超时同样被系统杀进程。
        if (!startForegroundCompat()) {
            running = false
            stopSelf(startId)
            return START_NOT_STICKY
        }
        val rc = intent?.getIntExtra(EXTRA_RESULT_CODE, 0) ?: 0
        @Suppress("DEPRECATION")
        val data: Intent? = if (Build.VERSION.SDK_INT >= 33)
            intent?.getParcelableExtra(EXTRA_RESULT_DATA, Intent::class.java)
        else
            intent?.getParcelableExtra(EXTRA_RESULT_DATA)
        if (rc == 0 || data == null) {
            // 已在采集时忽略无效的重复启动，不要销毁正在运行的采集服务（否则会丢失屏幕共享授权）
            if (projection == null) {
                Diag.log("屏幕采集启动参数无效，停止服务")
                stopSelf()
            }
            return START_NOT_STICKY
        }
        // 同一份 MediaProjection 授权只能使用一次：重复 startService 时不能再调 getMediaProjection，
        // 否则 Android 14 会抛异常并把已授权的服务停掉（表现为权限区突然显示“未授权”）。
        if (projection != null) {
            lastRc = rc
            lastData = data
            Perms.cancelScreenConsentNotification(this)
            Diag.log("屏幕共享授权已持有，忽略重复启动")
            return START_NOT_STICKY
        }
        // 缓存本次授权，供内置音频复用
        lastRc = rc
        lastData = data
        try {
            // 再确保一次前台服务类型（部分机型 onCreate 后类型未生效）；
            // 失败抛给下方捕获停服，不带病 getMediaProjection
            if (!startForegroundCompat()) throw IllegalStateException("屏幕采集前台服务启动失败")
            // 拿到投影前记录悬浮窗永久基线：Android 11+ 投影期间
            // 系统临时打开悬浮窗，之后变真不能冒充永久授权
            Perms.noteOverlayStateBeforeCapture(this)
            // 仅拿到并持有 MediaProjection + 注册回调（满足 Android14+ 顺序要求），【不在此开始采集】。
            val mpm = getSystemService(MediaProjectionManager::class.java)
            val proj = mpm.getMediaProjection(rc, data) ?: throw IllegalStateException("getMediaProjection 返回空")
            projection = proj
            proj.registerCallback(object : MediaProjection.Callback() {
                override fun onStop() {
                    Diag.log("MediaProjection 被系统停止")
                    // 旧服务实例的回调迟到时新授权可能已生效：只认
                    // 当前实例的失效，不清新状态、不误触发重新授权
                    val wasRunning = running && instance === this@ScreenCaptureService
                    projection = null
                    if (instance === this@ScreenCaptureService) {
                        running = false
                        capturing = false
                    }
                    shotAttached = false
                    try { AudioCapture.stop() } catch (_: Exception) {}
                    stopSelf()
                    // 运行中失效：screenAuto 开着自动重新授权，
                    // 关着忽略；开着无封顶，有通道无条件拉起（判定在 Agent 侧）
                    if (wasRunning) {
                        AgentService.notifyScreenAutoProjectionLost(
                            this@ScreenCaptureService,
                            ScreenAutoRecovery.Loss.PROJECTION_STOPPED)
                    }
                }
            }, Handler(mainLooper))
            running = true
            // 授权成功结束上一未授权周期：清请求冷却，投影随后被
            // 系统停止时看门狗可立即重新拉起，不被本次请求挡住
            Perms.noteScreenConsentGranted()
            // 悬浮窗若只是采集临时打开，立即经已授权 ADB/root
            // 落永久；无 shell 通道由 Agent 持续监测在通道就绪后补
            Thread { runCatching { Perms.ensureOverlayPermanent(this) } }.start()
            // 授权成功撤旧全屏通知/横幅（开机先发横幅、一键授权后授权的残留）
            Perms.cancelScreenConsentNotification(this)
            Diag.log("屏幕共享已授权（待前端开启“实时画面”后再开始采集）")
        } catch (e: Exception) {
            Diag.log("屏幕采集授权失败：${e.javaClass.simpleName}: ${e.message}")
            // 已有采集管线时绝不能 stopSelf，否则正在使用的授权会一起丢失
            if (projection == null) {
                running = false
                stopSelf()
            }
        }
        return START_NOT_STICKY
    }

    /**
     * 令牌失效作废投影并通知自动恢复：createVirtualDisplay 因
     * resultData 复用/超时抛错时投影对象还在、running 仍为真，
     * 不作废则权限区假报已授权、后续开启永远失败。作废后
     * screenAuto 开着自动重新授权，关着忽略（判定在 Agent 侧）。
     * 调用方须已 teardownPipeline。
     */
    private fun invalidateProjectionAfterTokenFailure() {
        val wasRunning = running && instance === this
        projection = null
        if (instance === this) {
            running = false
            capturing = false
        }
        shotAttached = false
        try { AudioCapture.stop() } catch (_: Exception) {}
        stopSelf()
        if (wasRunning) {
            AgentService.notifyScreenAutoProjectionLost(
                this, ScreenAutoRecovery.Loss.TOKEN_INVALID)
        }
    }

    /** 前端开启实时画面：首次按需创建编码管线，之后 attach 输出 surface + 恢复编码 */
    @Synchronized
    private fun startPipelineInternal(): Boolean {
        if (stopped) return false
        val proj = projection ?: return false
        if (!pipelineReady) {
            try {
                buildPipeline(proj)
                pipelineReady = true
            } catch (e: Exception) {
                Diag.log("创建采集管线失败：${e.message}")
                teardownPipeline()
                // 令牌失效不是编码器问题：作废投影走自动重新授权，
                // 其余失败保留授权明确报错，不误触发弹窗
                if (ScreenAutoRecovery.isTokenInvalidFailure(
                        e.javaClass.name, e.message)) {
                    invalidateProjectionAfterTokenFailure()
                }
                return false
            }
        } else if (!capturing) {
            // 关闭实时画面时编码器被挂起、Surface 被摘掉；Android 14 复用旧 Surface 可能不再出帧（画面定格），
            // 重新开启时直接重建编码器和输入 Surface，保证立刻恢复出帧。
            synchronized(this) {
                // 看屏期间 VirtualDisplay 被 resize 到截帧尺寸，先恢复编码尺寸再挂编码器
                shotAttached = false
                try { virtualDisplay?.resize(curW, curH, curDpi) } catch (_: Exception) {}
                stopEncoderLocked()
                startEncoderLocked(ScreenStreamer.fps.coerceIn(5, 60), suspendAfter = false)
            }
            Diag.log("重新开启实时画面：已重建编码器")
            return true
        }
        try { virtualDisplay?.setSurface(inputSurface) } catch (_: Exception) {}
        try {
            val p = android.os.Bundle(); p.putInt(MediaCodec.PARAMETER_KEY_SUSPEND, 0); encoder?.setParameters(p)
        } catch (_: Exception) {}
        capturing = true
        requestKeyFrame()
        Diag.log("开始采集/推流")
        return true
    }

    /** 前端关闭实时画面：停止出帧/编码，保留授权（下次秒开、无需重新授权） */
    @Synchronized
    private fun stopPipelineInternal() {
        if (!pipelineReady) { capturing = false; return }
        val wasCapturing = capturing
        capturing = false
        try {
            val p = android.os.Bundle(); p.putInt(MediaCodec.PARAMETER_KEY_SUSPEND, 1); encoder?.setParameters(p)
        } catch (_: Exception) {}
        try { virtualDisplay?.setSurface(null) } catch (_: Exception) {}
        if (wasCapturing) Diag.log("已停止采集（保留授权，等待下次开启）")
    }

    /**
     * 看屏截帧挂载：已有 VirtualDisplay（实时画面建过）只 resize+换 Surface；
     * 尚无（只授权未开过实时画面）在此创建唯一一个，之后实时画面复用它，
     * 避免 Android 14+ 第二次 createVirtualDisplay 抛 SecurityException。
     */
    @Synchronized
    private fun attachShotSurfaceInternal(surface: Surface, w: Int, h: Int, dpi: Int): Boolean {
        val proj = projection ?: return false
        if (stopped || capturing) return false
        return try {
            if (vdThread == null) {
                vdThread = HandlerThread("bbcast-vd").also { it.start() }
                vdHandler = Handler(vdThread!!.looper)
            }
            val vd = virtualDisplay
            if (vd == null) {
                virtualDisplay = proj.createVirtualDisplay(
                    "bbcast", w, h, dpi,
                    DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
                    surface, null, vdHandler
                )
            } else {
                // resize 抖动逼合成器重绘静止画面，否则换 Surface 可能长时间无首帧
                if (w > 4) vd.resize(w - 2, h, dpi)
                vd.resize(w, h, dpi)
                vd.setSurface(surface)
            }
            shotAttached = true
            true
        } catch (e: Exception) {
            Diag.log("[看屏] 投影截帧挂载失败：${e.javaClass.simpleName}: ${e.message}")
            // 与实时画面管线同口径：令牌失效作废投影自动重新授权，
            // 本次截帧仍明确失败，不拿失效投影假装成功
            if (ScreenAutoRecovery.isTokenInvalidFailure(
                    e.javaClass.name, e.message)) {
                teardownPipeline()
                invalidateProjectionAfterTokenFailure()
            }
            false
        }
    }

    @Synchronized
    private fun detachShotSurfaceInternal() {
        if (!shotAttached) return
        shotAttached = false
        if (!capturing) try { virtualDisplay?.setSurface(null) } catch (_: Exception) {}
    }

    @Synchronized
    private fun releaseIdleEncoderInternal() {
        if (capturing || !pipelineReady || encoder == null) return
        stopEncoderLocked()
        spsPps = null
        Diag.log("[采集] 空闲释放编码器（保留授权）")
    }

    /** 横竖屏切换（含 App 强制横屏）：采集尺寸跟随重建，播放画面随之变横/竖。 */
    private var lastLocaleTag: String? = null

    override fun onConfigurationChanged(newConfig: android.content.res.Configuration) {
        super.onConfigurationChanged(newConfig)
        // 系统语言切换：刷新前台通知与渠道名（服务不重建）
        val tag = Lang.systemLocale(newConfig).toLanguageTag()
        if (lastLocaleTag != null && lastLocaleTag != tag) {
            Notify.ensureChannel(this, CH, getString(R.string.capture_channel))
            try { startForegroundCompat() } catch (_: Exception) {}
        }
        lastLocaleTag = tag
        synchronized(this) {
            if (!pipelineReady || stopped) return
            val dm = resources.displayMetrics
            val maxSide = if (swEncFound) 1280 else 1920
            var w = dm.widthPixels; var h = dm.heightPixels
            if (maxOf(w, h) > maxSide) {
                val r = maxSide.toFloat() / maxOf(w, h)
                w = ((w * r).toInt() / 2) * 2; h = ((h * r).toInt() / 2) * 2
            }
            if (w == curW && h == curH) return
            if (shotAttached) {
                // 看屏占用 VirtualDisplay：只更新编码尺寸记录，不抢 Surface；
                // 看屏下一帧按新方向重挂截帧，实时画面开启时 resize 回编码尺寸。
                curW = w; curH = h; curDpi = dm.densityDpi
                return
            }
            Diag.log("屏幕方向/尺寸变化 ${curW}x$curH -> ${w}x$h，重建采集管线")
            curW = w; curH = h; curDpi = dm.densityDpi
            val wasCapturing = capturing
            try { virtualDisplay?.resize(curW, curH, curDpi) } catch (_: Exception) {}
            stopEncoderLocked()
            startEncoderLocked(ScreenStreamer.fps.coerceIn(5, 60), suspendAfter = !wasCapturing)
            try { virtualDisplay?.setSurface(inputSurface) } catch (_: Exception) {}
            if (wasCapturing) requestKeyFrame()
        }
    }

    private fun buildPipeline(proj: MediaProjection) {
        // 软编检测：模拟器/部分低端盒只有 c2.android/OMX.google 等软件 AVC 编码器，
        // 1080p 全速编码会把 CPU 打满（软编 60fps 约需 2 个以上大核），自动降档为 720p/低码率。
        swEncFound = isSoftwareAvcEncoder()
        // 采集尺寸：长边限制 —— 硬编 1920（画质优先），软编 1280（720p，保住 CPU）
        val maxSide = if (swEncFound) 1280 else 1920
        val dm = resources.displayMetrics
        curW = dm.widthPixels
        curH = dm.heightPixels
        curDpi = dm.densityDpi
        if (maxOf(curW, curH) > maxSide) {
            val r = maxSide.toFloat() / maxOf(curW, curH)
            curW = ((curW * r).toInt() / 2) * 2
            curH = ((curH * r).toInt() / 2) * 2
        }

        if (vdThread == null) {
            vdThread = HandlerThread("bbcast-vd").also { it.start() }
            vdHandler = Handler(vdThread!!.looper)
        }
        builtFps = 0
        // 看屏可能已先创建唯一 VirtualDisplay：恢复编码尺寸后复用，
        // Android 14+ 同一投影第二次 createVirtualDisplay 必抛异常。
        shotAttached = false
        try { virtualDisplay?.resize(curW, curH, curDpi) } catch (_: Exception) {}
        startEncoderLocked(ScreenStreamer.fps.coerceIn(5, 60), suspendAfter = false)
        if (virtualDisplay == null) {
            virtualDisplay = proj.createVirtualDisplay(
                "bbcast", curW, curH, curDpi,
                DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
                inputSurface, null, vdHandler
            )
        }
    }

    /** 换档位时热重建编码器：VirtualDisplay 复用，仅更换输出 Surface；同档位只更新码率提示 */
    private fun rebuildEncoderIfNeeded(targetFps: Int) {
        synchronized(this) {
            if (stopped || !pipelineReady || targetFps == builtFps) {
                if (targetFps != builtFps) return
                try {
                    val p = android.os.Bundle(); p.putInt(MediaFormat.KEY_FRAME_RATE, targetFps)
                    encoder?.setParameters(p)
                } catch (_: Exception) {}
                return
            }
            val wasCapturing = capturing
            stopEncoderLocked()
            startEncoderLocked(targetFps, suspendAfter = !wasCapturing)
            Diag.log("编码器已按 ${targetFps}fps 热重建（档位切换）")
        }
    }

    private fun stopEncoderLocked() {
        drainStop.set(true)
        try { drainThread?.join(500) } catch (_: Exception) {}
        drainThread = null
        try { virtualDisplay?.setSurface(null) } catch (_: Exception) {}
        try { encoder?.stop() } catch (_: Exception) {}
        try { encoder?.release() } catch (_: Exception) {}
        try { inputSurface?.release() } catch (_: Exception) {}
        encoder = null
        inputSurface = null
    }

    /**
     * 构造编码 MediaFormat。
     * [strict] = true 时追加“低延迟 + 帧长可预测”参数（对齐 DD-Remote 的 H264Encoder）：
     *  - CBR 恒定码率：每帧大小可预测，发送队列不易堆积；
     *  - KEY_PRIORITY=0 实时优先级：编码线程抢在后台任务前，降低排队延迟；
     *  - Baseline Profile + 无 B 帧：解码严格按序输出，无重排等待，兼容 WebCodecs。
     * 部分编码器会拒绝 Profile/CBR/PRIORITY 组合，configure 失败时由调用方降级重试。
     */
    private fun buildVideoFormat(fps: Int, bitrate: Int, strict: Boolean): MediaFormat =
        MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, curW, curH).apply {
            setInteger(MediaFormat.KEY_COLOR_FORMAT, MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface)
            setInteger(MediaFormat.KEY_BIT_RATE, bitrate)
            setInteger(MediaFormat.KEY_FRAME_RATE, fps)
            // 硬性限制编码器输入帧率上限（Surface 输入在框架层子采样）：
            // 让编码器输出速率 = 目标帧率，发送端逐帧发送、绝不丢帧 ——
            // H.264 P 帧引用前一帧，发送端丢 P 帧会导致参考帧断裂（花屏/马赛克），只能等 IDR 恢复。
            setInteger(MediaFormat.KEY_MAX_FPS_TO_ENCODER, fps)
            // I 帧间隔：硬件 2s、软件 1s。软编静止画面常忽略催帧/
            // repeat，缩短 GOP 让重同步最坏等 1s 自行恢复，不全靠逼帧。
            setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, if (swEncFound) 1 else 2)
            // 重复帧间隔固定 500ms（对齐 DD-Remote）：静止画面仅 2fps 保活重绘、闲置 CPU 近零；
            // 动态画面按内容变化率全速出帧，受上方 KEY_MAX_FPS_TO_ENCODER=目标fps 硬性限流。
            setLong(MediaFormat.KEY_REPEAT_PREVIOUS_FRAME_AFTER, 500_000L)
            if (strict) {
                setInteger(MediaFormat.KEY_PROFILE, MediaCodecInfo.CodecProfileLevel.AVCProfileBaseline)
                // CBR：恒定码率让每帧大小可预测，发送队列更短（对齐 DD-Remote）
                setInteger(MediaFormat.KEY_BITRATE_MODE, MediaCodecInfo.EncoderCapabilities.BITRATE_MODE_CBR)
                // 编码器实时优先级（0 = real-time），避免被后台任务抢占
                setInteger(MediaFormat.KEY_PRIORITY, 0)
                // 禁用 B 帧：解码端无需重排缓冲，延迟稳定
                if (Build.VERSION.SDK_INT >= 29) setInteger(MediaFormat.KEY_MAX_B_FRAMES, 0)
                // 低延迟编码管线（API 30+）：降低编码端排队延迟，远控场景更跟手
                if (Build.VERSION.SDK_INT >= 30) setInteger(MediaFormat.KEY_LOW_LATENCY, 1)
            }
        }

    /** 创建/重建编码器（须在 vdHandler 线程或 @Synchronized 上下文中调用） */
    private fun startEncoderLocked(fps: Int, suspendAfter: Boolean) {
        val bitrate = (curW.toLong() * curH.toLong() * fps * (if (swEncFound) 0.10 else 0.15)).toInt()
            .coerceIn(2_000_000, if (swEncFound) 8_000_000 else 15_000_000)

        val enc = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_AVC)
        var surface: android.view.Surface? = null
        try {
            try {
                enc.configure(buildVideoFormat(fps, bitrate, strict = true), null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            } catch (e: Exception) {
                // 部分编码器不支持 Profile/CBR/PRIORITY 组合：降级为基础配置，保住推流可用性
                Diag.log("编码器低延迟配置被拒绝（${e.message}），降级为基础配置")
                enc.reset()
                enc.configure(buildVideoFormat(fps, bitrate, strict = false), null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            }
            surface = enc.createInputSurface()
            enc.start()
        } catch (e: Exception) {
            // 创建后任一步失败都要释放：此时 enc 还没赋给 encoder 字段，
            // 不 release 就泄漏一个硬件编码器实例（反复重试会耗尽编码器配额）
            try { surface?.release() } catch (_: Exception) {}
            try { enc.release() } catch (_: Exception) {}
            throw e
        }
        inputSurface = surface
        encoder = enc
        lastFrameAtMs = System.currentTimeMillis() // 新编码器宽限期，不立即判静止重建
        spsPps = null
        codecStr = "avc1.42E01E"
        builtFps = fps
        // 重建后先等首个关键帧再发 delta，防止新编码器的 delta 引用旧编码器画面导致花屏
        waitForKey = true
        try { virtualDisplay?.setSurface(inputSurface) } catch (_: Exception) {}
        drainStop.set(false)
        drainThread = Thread { drainLoop(enc) }.also { it.start() }
        Diag.log("编码器已创建 ${curW}x${curH} @${fps}fps ${bitrate / 1000}kbps 编码器=${if (swEncFound) "软件(已降档)" else "硬件"}")
        if (suspendAfter) {
            // 重建时处于非采集状态：挂起编码并摘掉 Surface，保持“待机”语义
            try {
                val p = android.os.Bundle(); p.putInt(MediaCodec.PARAMETER_KEY_SUSPEND, 1)
                enc.setParameters(p)
            } catch (_: Exception) {}
            try { virtualDisplay?.setSurface(null) } catch (_: Exception) {}
        } else {
            capturing = true
            requestKeyFrame()
        }
    }

    /** 检测默认 AVC 编码器是否为软件实现（c2.android.* / OMX.google.* / *.sw.* 命名特征） */
    private fun isSoftwareAvcEncoder(): Boolean {
        val name = try {
            val mf = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, 1280, 720)
            MediaCodecList(MediaCodecList.REGULAR_CODECS).findEncoderForFormat(mf)
        } catch (_: Exception) {
            null
        } ?: return false
        val n = name.lowercase()
        return n.contains("c2.android") || n.contains("omx.google") ||
            n.contains(".sw.") || n.endsWith(".sw") || n.contains("sw.avc") || n.contains("avc.sw")
    }

    private fun teardownPipeline() {
        pipelineReady = false
        shotAttached = false
        drainStop.set(true)
        try { virtualDisplay?.release() } catch (_: Exception) {}
        try { encoder?.stop() } catch (_: Exception) {}
        try { encoder?.release() } catch (_: Exception) {}
        try { inputSurface?.release() } catch (_: Exception) {}
        try { vdThread?.quitSafely() } catch (_: Exception) {}
        virtualDisplay = null; encoder = null; inputSurface = null; vdThread = null; drainThread = null
    }

    private fun drainLoop(enc: MediaCodec) {
        val bi = MediaCodec.BufferInfo()
        var formatReady = false
        var wasStreaming = false
        var produced = 0L
        var sent = 0L
        var idrCount = 0L
        var lastAutoKeyMs = 0L
        var lastStatsLogMs = 0L
        var kfBurstUntil = 0L
        var lastKfMs = 0L
        while (!stopped && !drainStop.get()) {
            try {
                // 推流开关 false->true：立即重发编码配置，并在接下来 ~1.5s 内反复请求关键帧（覆盖一个 GOP）
                if (ScreenStreamer.streaming != wasStreaming) {
                    wasStreaming = ScreenStreamer.streaming
                    if (wasStreaming) {
                        kfBurstUntil = System.currentTimeMillis() + 1000
                        lastKfMs = 0L
                        if (spsPps != null) {
                            try { ScreenStreamer.setConfig(codecStr, Base64.encodeToString(spsPps!!, Base64.NO_WRAP)) } catch (_: Exception) {}
                        }
                        Diag.log("开始推流：已重发配置 + 请求关键帧")
                    }
                }
                // 关键帧请求节流约 2 秒一次（与浏览器/服务端催帧同口径），
                // 300ms 连发只加重软编负担、不加速 IDR。
                val nowMs = System.currentTimeMillis()
                if (nowMs < kfBurstUntil && nowMs - lastKfMs >= 2000) {
                    lastKfMs = nowMs
                    try {
                        val p = android.os.Bundle()
                        p.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0)
                        enc.setParameters(p)
                    } catch (_: Exception) {}
                }
                // 编码器保底 IDR：推流中超过 4 秒无 IDR 主动走催帧升级链
                // （sync 请求→逼帧重绘→重建），不只等外部催帧；退避期间
                // onRequestKeyFrame 仍周期逼帧，静止画面不永久卡等关键帧。
                if (ScreenStreamer.streaming && lastKeyFrameAtMs > 0 &&
                    nowMs - lastKeyFrameAtMs >= 4000 && nowMs - lastAutoKeyMs >= 2000) {
                    lastAutoKeyMs = nowMs
                    onRequestKeyFrame()
                }
                // 计数日志：推流中每 10 秒一行 produced/sent/IDR 定层
                if (ScreenStreamer.streaming && nowMs - lastStatsLogMs >= 10_000) {
                    lastStatsLogMs = nowMs
                    Diag.log("[采集] produced=$produced sent=$sent idr=$idrCount")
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
                        if (key) idrCount++
                        lastFrameAtMs = System.currentTimeMillis()
                        if (key) {
                            lastKeyFrameAtMs = lastFrameAtMs
                            // 只有真出 IDR 才清重建计数：delta 输出不算恢复，
                            // 否则忽略催帧的软编永远攒不到退避、反复重建。
                            consecutiveRebuilds = 0
                        }
                        if (ScreenStreamer.streaming) {
                            // 编码器输出多少就发多少，绝不在发送端丢帧：
                            // 帧率控制已由 KEY_MAX_FPS_TO_ENCODER + REPEAT_PREVIOUS_FRAME_AFTER 在编码输入端完成，
                            // 丢 P 帧会打断 H.264 参考链导致花屏（马赛克），只能等 IDR 恢复。
                            // waitForKey：编码器刚创建/热重建时，delta 引用的是浏览器从未见过的旧画面 → 先等首个关键帧再恢复发送。
                            if (key) waitForKey = false
                            if (!waitForKey) {
                                val payload = if (key && spsPps != null) spsPps!! + bytes else bytes
                                ScreenStreamer.emit(payload, key)
                                sent++
                            }
                        }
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
        // 主页手动停、系统停服务、投影被停止后销毁同口径：
        // running 变未授权后由持续监测按 screenAuto 开关与
        // ADB/无障碍/root 通道决定是否自动重新拉起。
        // 旧实例迟到销毁不 clobber 已生效的新授权状态
        if (instance === this) {
            running = false
            capturing = false
            instance = null
        }
        teardownPipeline()
        try { projection?.stop() } catch (_: Exception) {}
        // 屏幕采集停止 => 实时画面结束，麦克风/内置声音也一并停止
        try { AudioCapture.stop() } catch (_: Exception) {}
        Diag.log("屏幕采集服务已停止")
        super.onDestroy()
    }
}
