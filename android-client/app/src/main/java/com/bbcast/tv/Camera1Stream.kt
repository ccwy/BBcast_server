package com.bbcast.tv

import android.Manifest
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.ImageFormat
import android.graphics.Rect
import android.graphics.SurfaceTexture
import android.graphics.YuvImage
import android.hardware.Camera
import android.media.CamcorderProfile
import android.media.MediaRecorder
import android.os.Build
import android.os.SystemClock
import java.io.ByteArrayOutputStream
import java.io.File
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

/**
 * 相机预览与录像（Camera1 兜底实现：Camera2 打开失败的老设备/LEGACY HAL 使用）。
 *
 * 预览：Camera.startPreview + onPreviewFrame(NV21) → 按目标 fps 抽帧 → YUV 转 JPEG →
 *       通过 AgentClient.sendCameraFrame 走现有 WS 通道回传浏览器（复用实时画面的中继链路）。
 * 录像：MediaRecorder 直接录到 cache 目录的 MP4，停止时整段直传服务端媒体库并返回媒体元数据。
 * 拍照：同样走 Camera1（takePicture），与预览/录像互斥，拍完立即释放相机。
 */
object Camera1Stream {
    @Volatile private var camera: Camera? = null
    @Volatile private var streaming = false
    @Volatile private var client: AgentClient? = null
    @Volatile private var targetFps = 4
    @Volatile private var lastSent = 0L
    private val busy = AtomicBoolean(false)
    private val encoder = Executors.newSingleThreadExecutor { r -> Thread(r, "bbcast-cam-jpeg").apply { isDaemon = true } }

    @Volatile private var recorder: MediaRecorder? = null
    @Volatile private var recordCamera: Camera? = null
    @Volatile private var recordFile: File? = null
    /** 预览回调需要相机有输出目标；部分设备盒子没有 SurfaceView 时完全不回调帧 */
    private var previewTexture: SurfaceTexture? = null
    /** MediaRecorder 预览 Surface 包装，录像结束必须释放，不能只释放底层纹理 */
    private var recordSurface: android.view.Surface? = null
    @Volatile private var framesSent = 0L
    @Volatile private var frameErrors = 0L
    @Volatile private var cameraId = -1
    /** 当前选择的摄像头朝向："back" 后置 / "front" 前置 */
    @Volatile private var facing = "back"

    @Volatile private var lastFrameAt = 0L
    @Volatile private var lastPermAskAt = 0L
    // 最近一帧预览画面（NV21/YV12），供「拍照」直接从预览出图，规避部分系统 takePicture 返回空画面
    @Volatile private var latestFrame: ByteArray? = null
    @Volatile private var latestFrameW = 0
    @Volatile private var latestFrameH = 0
    @Volatile private var latestFrameFmt = ImageFormat.NV21
    @Volatile private var latestFrameAt = 0L

    fun isStreaming(): Boolean = streaming

    @Synchronized
    fun startPreview(ctx: Context, c: AgentClient, fps: Int, facing: String = "back"): Boolean {
        if (recorder != null) throw IllegalStateException("正在录像，请先停止录像")
        ensureCameraAllowed(ctx)
        val wantedFacing = if (facing == "front") "front" else "back"
        if (wantedFacing != this.facing) {
            // 切换前后置：先释放当前相机，再按新朝向打开
            if (streaming || camera != null) stopPreview()
            this.facing = wantedFacing
            Diag.log("[相机] 切换摄像头：${if (wantedFacing == "front") "前置" else "后置"}")
        }
        val wantedFps = fps.coerceIn(1, 10)
        // 已开启且最近 3 秒内确实收到过画面才算成功；否则视为僵尸预览，重启
        if (streaming) {
            if (SystemClock.elapsedRealtime() - lastFrameAt < 3000) {
                client = c
                targetFps = wantedFps
                return true
            }
            Diag.log("[相机] 预览超过 3 秒没有画面，重新启动")
            stopPreview()
        }
        var lastError = "未知错误"
        for (attempt in 1..2) {
            val cam = try {
                // 复用已经打开的相机（模拟器每次重新 Camera.open 都可能卡住/拿不到帧）
                camera ?: openCamera(facing).also { camera = it }
            } catch (e: Exception) {
                lastError = describe(e)
                Diag.log("[相机] 第 $attempt 次打开相机失败：$lastError")
                if (attempt < 2) SystemClock.sleep(800)
                continue
            }
            var tex: SurfaceTexture? = null
            try {
                val params = cam.parameters
                val size = pickPreviewSize(params)
                params.setPreviewFormat(ImageFormat.NV21)
                params.setPreviewSize(size.first, size.second)
                cam.parameters = params
                // 部分机型/模拟器会忽略 NV21 请求（返回 YV12）；必须按实际格式分配缓冲并转换，否则颜色异常（绿屏）
                val actual = cam.parameters
                val w = actual.previewSize?.width ?: size.first
                val h = actual.previewSize?.height ?: size.second
                val fmt = actual.previewFormat
                // 每轮都必须挂 dummy SurfaceTexture：Camera1 无预览目标时预览根本不启动、
                // 回调永不来（旧逻辑第二轮故意不挂，录像后第一轮慢出帧时第二轮必失败）。
                // 新纹理挂上后立即释放旧纹理，避免录像遗留纹理与新纹理同名冲突。
                tex = SurfaceTexture(0)
                tex.setDefaultBufferSize(w, h)
                cam.setPreviewTexture(tex)
                if (previewTexture !== tex) {
                    try { previewTexture?.release() } catch (_: Exception) {}
                    previewTexture = tex
                }
                val bits = try { ImageFormat.getBitsPerPixel(fmt) } catch (_: Exception) { 12 }
                // 多备回调缓冲：单缓冲时 HAL/编码稍有抖动就丢帧，首帧校验也更容易饿死
                repeat(3) { cam.addCallbackBuffer(ByteArray(w * h * bits / 8)) }
                framesSent = 0
                frameErrors = 0
                lastSent = 0L
                val firstFrame = CountDownLatch(1)
                val callbackFrames = AtomicInteger(0)
                val zeroFrames = AtomicInteger(0)
                var zeroLogged = false
                // 合成空帧校验（与 Camera2 同口径防误杀）：Y 均 127..129、全范围、
                // 全帧哈希逐字节恒定满 2.5 秒才判合成，静态真帧不得误杀。
                var suspectHash = 0L
                var suspectSince = 0L
                var suspectFrames = 0
                var synthetic = false
                cam.setPreviewCallbackWithBuffer { data, cam2 ->
                    try {
                        if (data != null) {
                            callbackFrames.incrementAndGet()
                            val nowElapsed = SystemClock.elapsedRealtime()
                            if (firstFrame.count > 0L) {
                                var nonZero = false
                                for (b in data) {
                                    if (b.toInt() != 0) { nonZero = true; break }
                                }
                                if (nonZero) {
                                    val (hash, yMean, yMin, yMax) = fullHashAndStats(data, w, h)
                                    if (suspectFrames == 0 && yMean in 127..129 && yMin <= 8 && yMax >= 240) {
                                        suspectHash = hash
                                        suspectSince = nowElapsed
                                        suspectFrames = 1
                                        Diag.log("[相机] 首帧呈合成签名 Y均值=$yMean Y范围=$yMin..$yMax，校验后续帧内容是否变化")
                                    } else if (suspectFrames > 0 && hash == suspectHash) {
                                        suspectFrames++
                                        if (suspectFrames >= 30 && nowElapsed - suspectSince >= 2500) {
                                            synthetic = true
                                            Diag.log("[相机] 合成空帧确认：$suspectFrames 帧全帧哈希不变 Y均值=$yMean")
                                            firstFrame.countDown()
                                        }
                                    } else {
                                        lastFrameAt = nowElapsed
                                        firstFrame.countDown()
                                    }
                                } else {
                                    zeroFrames.incrementAndGet()
                                    if (!zeroLogged) {
                                        zeroLogged = true
                                        Diag.log("[相机] 首帧数据全为 0（预览格式/目标异常），本轮回调不计为成功")
                                    }
                                }
                            } else {
                                lastFrameAt = nowElapsed
                            }
                            if (streaming) {
                                val now = System.currentTimeMillis()
                                val interval = 1000L / targetFps.coerceIn(1, 10)
                                if (now - lastSent >= interval && busy.compareAndSet(false, true)) {
                                    lastSent = now
                                    val c2 = client
                                    // 相机回调 buffer 会立刻被复用，必须先拷贝再交给编码线程
                                    val frame = data.copyOf()
                                    // 留存最近一帧，供「拍照」直接从预览画面出图（规避部分系统 takePicture 返回空画面）
                                    latestFrame = frame
                                    latestFrameW = w; latestFrameH = h; latestFrameFmt = fmt
                                    latestFrameAt = SystemClock.elapsedRealtime()
                                    encoder.execute {
                                        try {
                                            val nv21 = if (fmt == ImageFormat.YV12) yv12ToNv21(frame, w, h) else frame
                                            val jpeg = nv21ToJpeg(nv21, w, h)
                                            c2?.sendCameraFrame(jpeg)
                                            framesSent++
                                            if (framesSent == 1L) {
                                                Diag.log("[相机] 已回传 $framesSent 帧")
                                            }
                                        } catch (e: Exception) {
                                            frameErrors++
                                            if (frameErrors <= 3) Diag.log("[相机] 帧编码失败：${e.message}")
                                        } finally {
                                            busy.set(false)
                                        }
                                    }
                                }
                            }
                        }
                    } catch (_: Exception) {
                        busy.set(false)
                    }
                    try { cam2.addCallbackBuffer(data) } catch (_: Exception) {}
                }
                cam.startPreview()
                // 只启动不校验会出现“日志已开启、页面全黑/绿屏”：必须等到真实（非全 0）首帧才判定成功。
                // 等 8 秒：模拟器重开相机要等宿主弹窗点允许、录像后 HAL 重初始化也慢，
                // 旧 4 秒常在用户点完允许/首帧到达前就释放相机判失败。
                if (!firstFrame.await(8, TimeUnit.SECONDS)) {
                    throw IllegalStateException(
                        "相机已打开但 8 秒内没有有效画面（格式 ${fmtName(fmt)} ${w}x${h}，" +
                            "回调帧=${callbackFrames.get()} 全0帧=${zeroFrames.get()} 合成嫌疑帧=$suspectFrames）"
                    )
                }
                if (synthetic) {
                    throw IllegalStateException("HAL 返回合成空帧（Y 均值恒 128、内容不变，未真调用相机）")
                }
                camera = cam
                client = c
                streaming = true
                targetFps = wantedFps
                Diag.log("[相机] 预览已开启 ${w}x${h}@${targetFps}fps 格式=${fmtName(fmt)}（有效首帧已到达）")
                return true
            } catch (e: Exception) {
                lastError = describe(e)
                Diag.log("[相机] 第 $attempt 次启动预览失败：$lastError")
                try { cam.setPreviewCallbackWithBuffer(null) } catch (_: Exception) {}
                try { cam.stopPreview() } catch (_: Exception) {}
                try { cam.release() } catch (_: Exception) {}
                if (camera === cam) camera = null
                try { tex?.release() } catch (_: Exception) {}
                if (previewTexture === tex) previewTexture = null
                if (attempt < 2) SystemClock.sleep(800)
            }
        }
        throw IllegalStateException("启动相机预览失败：$lastError")
    }

    /** 权限 + AppOps 双重校验：部分设备权限列表显示已开启，但系统实际仍禁止相机。 */
    internal fun ensureCameraAllowed(ctx: Context) {
        if (ctx.checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
            // 网页只负责下发指令，运行时授权必须由客户端界面弹出：
            // 拉起客户端并等待用户在系统弹窗中允许，避免“权限弹窗还没关就打开相机”导致必然失败。
            val now = SystemClock.elapsedRealtime()
            if (now - lastPermAskAt > 15000) {
                lastPermAskAt = now
                // 前台普通页当前页直接弹相机权限，后台按开关落点拉起
                if (Perms.requestLocal(ctx, "camera")) {
                    Diag.log("[相机] 未授权，已请求相机权限")
                } else {
                    Diag.log("[相机] 拉起授权界面失败")
                }
            }
            val deadline = SystemClock.elapsedRealtime() + 20000
            while (SystemClock.elapsedRealtime() < deadline &&
                ctx.checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED
            ) {
                SystemClock.sleep(300)
            }
            if (ctx.checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
                throw IllegalStateException("设备未授予相机权限：请在设备弹窗中允许「相机」后重试")
            }
            Diag.log("[相机] 用户已授权相机，继续启动预览")
        }
        try {
            val ops = ctx.getSystemService(Context.APP_OPS_SERVICE) as? android.app.AppOpsManager ?: return
            val mode = if (Build.VERSION.SDK_INT >= 29) {
                ops.unsafeCheckOpNoThrow(android.app.AppOpsManager.OPSTR_CAMERA, android.os.Process.myUid(), ctx.packageName)
            } else {
                @Suppress("DEPRECATION")
                ops.checkOpNoThrow(android.app.AppOpsManager.OPSTR_CAMERA, android.os.Process.myUid(), ctx.packageName)
            }
            if (mode == android.app.AppOpsManager.MODE_IGNORED || mode == android.app.AppOpsManager.MODE_ERRORED) {
                throw IllegalStateException("系统实际未允许使用摄像头，请在设备设置中重新开启相机权限")
            }
        } catch (e: IllegalStateException) {
            throw e
        } catch (_: Exception) {
        }
    }

    @Synchronized
    fun stopPreview() {
        streaming = false
        lastFrameAt = 0L
        latestFrame = null
        val cam = camera
        camera = null
        if (cam != null) {
            try { cam.setPreviewCallbackWithBuffer(null) } catch (_: Exception) {}
            try { cam.stopPreview() } catch (_: Exception) {}
            try { cam.release() } catch (_: Exception) {}
            Diag.log("[相机] 预览已关闭")
        }
        releaseRecordSurface()
        releasePreviewTexture()
    }

    fun clearFrameCache() { latestFrame = null }

    private fun releaseRecordSurface() {
        try { recordSurface?.release() } catch (_: Exception) {}
        recordSurface = null
    }

    private fun releasePreviewTexture() {
        try { previewTexture?.release() } catch (_: Exception) {}
        previewTexture = null
    }

    /**
     * 开始录像：必须先开启预览（录像期间保持预览帧回传，网页能看到画面）。
     * 复用预览已打开的相机，按分辨率/有无音频逐级回退（模拟器往往只支持低分辨率）。
     */
    @Synchronized
    fun startRecording(ctx: Context): Boolean {
        if (recorder != null) return true
        if (!streaming || camera == null) throw IllegalStateException("请先开启预览，再开始录像")
        ensureCameraAllowed(ctx)
        val profileList = try { profiles() } catch (e: Exception) {
            throw IllegalStateException("开始录像失败：${describe(e)}")
        }
        var lastError: Exception? = null
        var lastStage = "读取录像配置"
        val hasMic = ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
        for (profile in profileList) {
            // 麦克风直接由系统处理：VOICE_COMMUNICATION 首选（系统降噪/回声
            // 消除/增益），配置/启动失败依次回退 MIC → UNPROCESSED →
            // VOICE_RECOGNITION，最后纯视频。MediaRecorder 拿不到 PCM，
            // 静音无法在此实测回退（与 MicCapture 路径不同）。
            val audioOptions: List<Int?> = if (hasMic) buildList {
                add(MediaRecorder.AudioSource.VOICE_COMMUNICATION)
                add(MediaRecorder.AudioSource.MIC)
                if (Build.VERSION.SDK_INT >= 24) add(MediaRecorder.AudioSource.UNPROCESSED)
                add(MediaRecorder.AudioSource.VOICE_RECOGNITION)
                add(null)
            } else listOf(null)
            for (audioSource in audioOptions) {
                val useAudio = audioSource != null
                val cam = try {
                    camera ?: openCamera(facing).also { camera = it }
                } catch (e: Exception) {
                    lastError = e
                    continue
                }
                var rec: MediaRecorder? = null
                var stage = "配置录像器"
                try {
                    // 不清预览回调、不停预览：录像期间继续回传预览帧，网页保持可见画面。
                    // 只把预览尺寸对齐录像尺寸，避免 MediaRecorder prepare 因尺寸不一致失败。
                    try { cam.stopPreview() } catch (_: Exception) {}
                    try {
                        val p = cam.parameters
                        p.setPreviewSize(profile.videoFrameWidth, profile.videoFrameHeight)
                        cam.parameters = p
                    } catch (_: Exception) {}
                    val file = File(ctx.cacheDir, "bbcast-" + System.currentTimeMillis() + ".mp4")
                    rec = newRecorder(ctx)
                    stage = if (useAudio) "配置录像器" else "配置纯视频录像"
                    setupRecorder(rec, cam, profile, file, audioSource)
                    recorder = rec
                    recordCamera = cam
                    recordFile = file
                    Diag.log("[相机] 开始录像 ${profile.videoFrameWidth}x${profile.videoFrameHeight} 麦克风音源=${audioSourceName(audioSource)} -> ${file.name}")
                    return true
                } catch (e: Exception) {
                    lastError = e
                    lastStage = stage
                    Diag.log("[相机] 录像尝试 ${profile.videoFrameWidth}x${profile.videoFrameHeight} 麦克风音源=${audioSourceName(audioSource)} 失败（$stage）：${describe(e)}")
                    try { rec?.reset() } catch (_: Exception) {}
                    try { rec?.release() } catch (_: Exception) {}
                    try { cam.lock() } catch (_: Exception) {}
                    try { cam.release() } catch (_: Exception) {}
                    if (camera === cam) camera = null
                    releaseRecordSurface()
                    releasePreviewTexture()
                    streaming = false
                    lastFrameAt = 0L
                    latestFrame = null
                    SystemClock.sleep(350)
                }
            }
        }
        throw IllegalStateException("开始录像失败（$lastStage）：${describe(lastError ?: Exception())}")
    }

    private fun audioSourceName(source: Int?): String = when (source) {
        MediaRecorder.AudioSource.VOICE_COMMUNICATION -> "VOICE_COMMUNICATION（系统降噪/回声消除/增益）"
        MediaRecorder.AudioSource.MIC -> "MIC"
        MediaRecorder.AudioSource.UNPROCESSED -> "UNPROCESSED"
        MediaRecorder.AudioSource.VOICE_RECOGNITION -> "VOICE_RECOGNITION"
        else -> "无"
    }

    @Suppress("DEPRECATION")
    private fun setupRecorder(
        rec: MediaRecorder, cam: Camera, profile: CamcorderProfile, file: File, audioSource: Int?,
    ) {
        cam.unlock()
        rec.setCamera(cam)
        // 给录像器一个预览目标（复用预览纹理），部分机型没有预览目标 prepare 会失败。
        // Surface 包装必须留存并在录像结束释放，遗留包装会占住纹理生产者端，
        // 录像后重开预览时 HAL 拿不到新帧。
        try {
            previewTexture?.let {
                val surface = android.view.Surface(it)
                recordSurface = surface
                rec.setPreviewDisplay(surface)
            }
        } catch (_: Exception) {
        }
        if (audioSource != null) rec.setAudioSource(audioSource)
        rec.setVideoSource(MediaRecorder.VideoSource.CAMERA)
        rec.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
        if (audioSource != null) {
            rec.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
            rec.setAudioEncodingBitRate(96_000)
            rec.setAudioSamplingRate(44_100)
        }
        rec.setVideoEncoder(MediaRecorder.VideoEncoder.H264)
        rec.setVideoSize(profile.videoFrameWidth, profile.videoFrameHeight)
        rec.setVideoFrameRate(profile.videoFrameRate.coerceIn(15, 30))
        rec.setVideoEncodingBitRate(profile.videoBitRate.coerceAtLeast(2_000_000))
        rec.setOutputFile(file.absolutePath)
        rec.prepare()
        rec.start()
    }

    /** 停止录像并上传服务端，返回媒体元数据 JSON。 */
    @Synchronized
    fun stopRecording(ctx: Context, c: AgentClient, lease: MediaUploader.UploadLease?): org.json.JSONObject {
        val rec = recorder ?: throw IllegalStateException("当前没有进行中的录像")
        val cam = recordCamera
        val file = recordFile
        recorder = null
        recordCamera = null
        recordFile = null
        val wasStreaming = streaming
        var stopOk = true
        try { rec.stop() } catch (e: Exception) { stopOk = false } finally {
            try { rec.reset() } catch (_: Exception) {}
            try { rec.release() } catch (_: Exception) {}
        }
        releaseRecordSurface()
        // 不释放相机：lock 收回后复用同一实例恢复预览。旧逻辑 release 后重开，
        // 模拟器每次重开都要重新向宿主申请摄像头、HAL 重初始化慢且常无回调帧，
        // 录像后恢复预览因此必失败；复用失败时 startPreview 第二轮仍会释放重开。
        if (cam != null) {
            try { cam.lock() } catch (_: Exception) {}
            try { cam.setPreviewCallbackWithBuffer(null) } catch (_: Exception) {}
            try { cam.stopPreview() } catch (_: Exception) {}
            camera = cam
        }
        streaming = false
        lastFrameAt = 0L
        latestFrame = null
        try {
            if (file == null || !file.isFile || file.length() <= 0) {
                throw IllegalStateException("录像失败：没有生成视频文件")
            }
            if (!stopOk) {
                throw IllegalStateException("录像时间过短或录制异常")
            }
            val meta = MediaUploader.uploadFile(c, file, file.name, "video", "camera", "mp4", lease)
            Diag.log("[相机] 录像已上传 ${file.length() / 1024}KB")
            return meta
        } finally {
            file?.delete()
            // 录像前是预览状态：停止后自动恢复预览，网页画面不中断。
            // 上传失败也恢复，不能让预览僵死在 streaming=false 又占着相机。
            if (wasStreaming && client != null) {
                try {
                    startPreview(ctx, client!!, targetFps, facing)
                    Diag.log("[相机] 录像后已恢复预览")
                } catch (e: Exception) {
                    Diag.log("[相机] 录像后恢复预览失败：${describe(e)}")
                }
            } else if (cam != null && camera === cam) {
                try { cam.release() } catch (_: Exception) {}
                camera = null
                releasePreviewTexture()
            }
        }
    }

    fun isRecording(): Boolean = recorder != null

    /**
     * 拍照（Camera1）：优先复用已打开的相机，拍完不销毁实例并自动恢复预览。
     * 模拟器每次重新 Camera.open 都会重新走一遍系统授权/初始化，很容易出现“拍照后预览一直失败”。
     */
    @Synchronized
    fun takePhoto(ctx: Context): ByteArray {
        if (recorder != null) throw IllegalStateException("正在录像，请先停止录像")
        if (!streaming || camera == null) throw IllegalStateException("请先开启预览，再拍照")
        ensureCameraAllowed(ctx)
        // 优先从「实时预览帧」出图：安卓14等系统上 Camera1 takePicture 可能返回全 0 空画面，
        // 而预览通道正常。只要正在预览且有 3 秒内有效帧，就直接编码该帧，保证拍到真实画面。
        val snap = latestFrame
        if (streaming && snap != null && snap.isNotEmpty() &&
            SystemClock.elapsedRealtime() - latestFrameAt < 3000) {
            val nv21 = if (latestFrameFmt == ImageFormat.YV12) yv12ToNv21(snap, latestFrameW, latestFrameH) else snap
            val jpeg = nv21ToJpeg(nv21, latestFrameW, latestFrameH)
            if (isValidJpeg(jpeg)) {
                Diag.log("[相机] 从预览帧拍照 ${latestFrameW}x${latestFrameH} ${jpeg.size / 1024}KB")
                return jpeg
            }
        }
        val wasStreaming = streaming
        val cam = camera ?: openCamera(facing).also { camera = it }
        var tex: SurfaceTexture? = null
        try {
            streaming = false
            try { cam.setPreviewCallbackWithBuffer(null) } catch (_: Exception) {}
            try { cam.stopPreview() } catch (_: Exception) {}
            val params = cam.parameters
            val size = pickPreviewSize(params)
            params.setPreviewFormat(ImageFormat.NV21)
            params.setPreviewSize(size.first, size.second)
            params.setPictureFormat(ImageFormat.JPEG)
            params.setJpegQuality(85)
            cam.parameters = params
            try {
                tex = SurfaceTexture(0)
                tex.setDefaultBufferSize(size.first, size.second)
                cam.setPreviewTexture(tex)
                if (previewTexture !== tex) {
                    try { previewTexture?.release() } catch (_: Exception) {}
                    previewTexture = tex
                }
            } catch (_: Exception) {
                try { tex?.release() } catch (_: Exception) {}
                tex = previewTexture
            }
            cam.startPreview()
            val latch = CountDownLatch(1)
            val out = arrayOfNulls<ByteArray>(1)
            cam.takePicture(null, null, Camera.PictureCallback { data, _ ->
                out[0] = data
                latch.countDown()
            })
            if (!latch.await(20, TimeUnit.SECONDS)) throw IllegalStateException("拍照超时")
            val data = out[0] ?: throw IllegalStateException("拍照失败：未返回图像")
            if (!isValidJpeg(data)) throw IllegalStateException("相机返回空画面（请先开启预览并确认画面正常后再拍照）")
            Diag.log("[相机] 拍照完成 ${data.size / 1024}KB")
            try { cam.stopPreview() } catch (_: Exception) {}
            // 保留相机与预览纹理，下一次预览直接复用
            previewTexture = tex
            if (wasStreaming && client != null) {
                try {
                    startPreview(ctx, client!!, targetFps, facing)
                    Diag.log("[相机] 拍照后已恢复预览")
                } catch (e: Exception) {
                    Diag.log("[相机] 拍照后恢复预览失败：${describe(e)}")
                }
            } else {
                // 拍照前没有预览：拍完释放相机，避免一直占用/不关闭
                try { cam.release() } catch (_: Exception) {}
                if (camera === cam) camera = null
                try { tex?.release() } catch (_: Exception) {}
                previewTexture = null
                Diag.log("[相机] 拍照后已释放相机")
            }
            return data
        } catch (e: Exception) {
            Diag.log("[相机] 拍照失败：${describe(e)}")
            // 拍照失败可能已破坏相机状态，释放后让下一次预览重新打开
            try { cam.stopPreview() } catch (_: Exception) {}
            try { cam.release() } catch (_: Exception) {}
            if (camera === cam) camera = null
            try { tex?.release() } catch (_: Exception) {}
            previewTexture = null
            SystemClock.sleep(350)
            throw IllegalStateException("拍照失败：${describe(e)}")
        }
    }

    /** 打开指定朝向相机；刚释放后系统可能短暂报错（第二次预览/录像失败的主因），重试几次再放弃。 */
    private fun openCamera(facing: String): Camera {
        val n = Camera.getNumberOfCameras()
        if (n <= 0) throw IllegalStateException("设备没有可用相机")
        val ids = cameraIds(n, facing)
        if (ids.isEmpty()) {
            throw IllegalStateException(if (facing == "front") "设备没有前置摄像头" else "设备没有后置摄像头")
        }
        var last: Exception? = null
        for (attempt in 1..6) {
            for (id in ids) {
                try {
                    val c = Camera.open(id)
                    cameraId = id
                    return c
                } catch (e: Exception) {
                    last = e
                }
            }
            if (attempt < 6) SystemClock.sleep(600)
        }
        throw IllegalStateException("打开相机失败：${describe(last ?: Exception())}（已重试 6 次）")
    }

    /** 指定朝向的相机 id 列表（多摄时全部候选，逐个尝试）。 */
    private fun cameraIds(n: Int, facing: String): List<Int> {
        val want = if (facing == "front") Camera.CameraInfo.CAMERA_FACING_FRONT
            else Camera.CameraInfo.CAMERA_FACING_BACK
        return (0 until n).filter { id ->
            try {
                val info = Camera.CameraInfo()
                Camera.getCameraInfo(id, info)
                info.facing == want
            } catch (_: Exception) {
                false
            }
        }
    }

    private fun describe(e: Throwable): String {
        val msg = e.message?.trim().orEmpty()
        return if (msg.isEmpty()) e.javaClass.simpleName else "${e.javaClass.simpleName}: $msg"
    }

    @Suppress("DEPRECATION")
    private fun newRecorder(ctx: Context): MediaRecorder =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) MediaRecorder(ctx) else MediaRecorder()

    /** 录像配置候选：模拟器优先低分辨率（高分辨率 prepare 常失败），真机优先 480P/720P。 */
    private fun profiles(): List<CamcorderProfile> {
        val id = cameraId.coerceAtLeast(0)
        val out = mutableListOf<CamcorderProfile>()
        for (q in intArrayOf(
            CamcorderProfile.QUALITY_480P, CamcorderProfile.QUALITY_720P, CamcorderProfile.QUALITY_HIGH,
            CamcorderProfile.QUALITY_LOW, CamcorderProfile.QUALITY_QCIF,
        )) {
            try {
                if (CamcorderProfile.hasProfile(id, q)) out += CamcorderProfile.get(id, q)
            } catch (_: Exception) {
            }
            try {
                if (CamcorderProfile.hasProfile(q)) out += CamcorderProfile.get(q)
            } catch (_: Exception) {
            }
        }
        if (out.isEmpty()) throw IllegalStateException("设备不支持录像配置")
        return if (isEmulator()) out.sortedBy { it.videoFrameWidth * it.videoFrameHeight } else out
    }

    private fun isEmulator(): Boolean {
        val f = Build.FINGERPRINT.lowercase()
        val m = Build.MODEL.lowercase()
        val p = Build.PRODUCT.lowercase()
        return f.contains("generic") || f.contains("emulator") || m.contains("emulator") ||
            m.contains("sdk_gphone") || p.contains("sdk") || p.contains("emulator")
    }

    /** 选最接近 640x480 的预览尺寸，控制回传带宽与 JPEG 编码 CPU。 */
    private fun pickPreviewSize(params: Camera.Parameters): Pair<Int, Int> {
        val sizes = params.supportedPreviewSizes ?: emptyList()
        if (sizes.isEmpty()) return Pair(640, 480)
        val targetArea = 640 * 480
        val best = sizes.minByOrNull { kotlin.math.abs(it.width * it.height - targetArea) } ?: sizes[0]
        return Pair(best.width, best.height)
    }

    /**
     * Y 平面（NV21/YV12 均在帧首 w*h）全帧哈希 + 抽样均值/最小/最大。
     * 全帧哈希防静态真帧抽样点全同被误杀，口径与 Camera2 一致。
     */
    private fun fullHashAndStats(data: ByteArray, w: Int, h: Int): LongArray {
        var hash = -3750763034362895579L // FNV-1a 64 offset basis
        var min = 255; var max = 0; var sum = 0L; var n = 0
        val stepX = maxOf(1, w / 32)
        val stepY = maxOf(1, h / 24)
        val ySize = minOf(w * h, data.size)
        for (idx in 0 until ySize) {
            val v = data[idx].toInt() and 0xFF
            hash = (hash xor v.toLong()) * 1099511628211L
            val row = idx / w; val col = idx % w
            if (row % stepY == 0 && col % stepX == 0) {
                if (v < min) min = v
                if (v > max) max = v
                sum += v; n++
            }
        }
        return longArrayOf(hash, if (n > 0) sum / n else -1, min.toLong(), max.toLong())
    }

    private fun nv21ToJpeg(data: ByteArray, w: Int, h: Int): ByteArray {
        val yuv = YuvImage(data, ImageFormat.NV21, w, h, null)
        val out = ByteArrayOutputStream()
        yuv.compressToJpeg(Rect(0, 0, w, h), 55, out)
        return out.toByteArray()
    }

    /** YV12（Y + V + U 平面）转 NV21（Y + VU 交错），避免模拟器返回 YV12 时绿屏/偏色。 */
    private fun yv12ToNv21(data: ByteArray, w: Int, h: Int): ByteArray {
        val ySize = w * h
        val cSize = ySize / 4
        if (data.size < ySize + cSize * 2) return data
        val out = ByteArray(ySize + cSize * 2)
        System.arraycopy(data, 0, out, 0, ySize)
        for (i in 0 until cSize) {
            out[ySize + i * 2] = data[ySize + cSize + i]     // V
            out[ySize + i * 2 + 1] = data[ySize + i]         // U
        }
        return out
    }

    /** 校验数据是否为有效 JPEG（部分模拟器 takePicture 会返回全 0 固定长度空画面）。 */
    private fun isValidJpeg(data: ByteArray?): Boolean {
        if (data == null || data.size < 512) return false
        if (data[0] != 0xFF.toByte() || data[1] != 0xD8.toByte()) return false
        for (b in data) { if (b.toInt() != 0) return true }
        return false
    }

    private fun fmtName(fmt: Int): String = when (fmt) {
        ImageFormat.NV21 -> "NV21"
        ImageFormat.YV12 -> "YV12"
        ImageFormat.YUY2 -> "YUY2"
        else -> fmt.toString()
    }
}
