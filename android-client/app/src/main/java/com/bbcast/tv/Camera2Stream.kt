package com.bbcast.tv

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.graphics.ImageFormat
import android.graphics.Rect
import android.graphics.YuvImage
import android.hardware.camera2.CameraCaptureSession
import android.hardware.camera2.CameraCharacteristics
import android.hardware.camera2.CameraDevice
import android.hardware.camera2.CameraManager
import android.hardware.camera2.CaptureRequest
import android.media.Image
import android.media.ImageReader
import android.media.MediaRecorder
import android.os.Build
import android.os.Handler
import android.os.HandlerThread
import android.os.SystemClock
import android.util.Size
import android.view.Surface
import java.io.ByteArrayOutputStream
import java.io.File
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

/**
 * 相机预览/拍照/录像（Camera2 主实现，Android 6 / API 23 起可用）。
 *
 * 预览：ImageReader(YUV_420_888) 出帧 → 转 NV21 → JPEG → WS 回传；
 * 拍照：从最近一帧预览出图（与 Camera1 路径一致）；
 * 录像：MediaRecorder(SURFACE) 与 ImageReader 同会话双目标，录像期间预览帧持续回传，
 *       停止后切回纯预览会话，不重开相机。
 *
 * 打开/出帧失败时由 CameraStream 门面回退 Camera1Stream 兜底。
 */
object Camera2Stream {
    @Volatile private var device: CameraDevice? = null
    @Volatile private var session: CameraCaptureSession? = null
    @Volatile private var reader: ImageReader? = null
    @Volatile private var streaming = false
    @Volatile private var client: AgentClient? = null
    @Volatile private var targetFps = 4
    @Volatile private var facing = "back"
    @Volatile private var cameraId: String? = null
    @Volatile private var sensorOrientation = 0
    @Volatile private var lastSent = 0L
    @Volatile private var lastFrameAt = 0L
    @Volatile private var framesSent = 0L
    private val busy = AtomicBoolean(false)
    private val encoder = Executors.newSingleThreadExecutor { r -> Thread(r, "bbcast-cam2-jpeg").apply { isDaemon = true } }
    private var thread: HandlerThread? = null
    private var handler: Handler? = null

    @Volatile private var recorder: MediaRecorder? = null
    @Volatile private var recordFile: File? = null

    @Volatile private var latestFrame: ByteArray? = null
    @Volatile private var latestFrameW = 0
    @Volatile private var latestFrameH = 0
    @Volatile private var latestFrameAt = 0L
    @Volatile private var appCtx: Context? = null
    @Volatile private var previewW = 640
    @Volatile private var previewH = 480

    fun isStreaming(): Boolean = streaming
    fun isRecording(): Boolean = recorder != null

    @Synchronized
    fun startPreview(ctx: Context, c: AgentClient, fps: Int, facing: String = "back"): Boolean {
        if (recorder != null) throw IllegalStateException("正在录像，请先停止录像")
        val wantedFacing = if (facing == "front") "front" else "back"
        if (streaming && wantedFacing == this.facing &&
            SystemClock.elapsedRealtime() - lastFrameAt < 3000) {
            client = c
            targetFps = fps.coerceIn(1, 10)
            return true
        }
        if (streaming || device != null) stopPreview()
        this.facing = wantedFacing
        targetFps = fps.coerceIn(1, 10)
        client = c
        appCtx = ctx.applicationContext

        val manager = ctx.getSystemService(Context.CAMERA_SERVICE) as? CameraManager
            ?: throw IllegalStateException("设备不支持 Camera2")
        val id = pickCameraId(manager, wantedFacing)
            ?: throw IllegalStateException(if (wantedFacing == "front") "设备没有前置摄像头" else "设备没有后置摄像头")
        cameraId = id
        val chars = manager.getCameraCharacteristics(id)
        sensorOrientation = chars.get(CameraCharacteristics.SENSOR_ORIENTATION) ?: 0
        val level = chars.get(CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL)
        val size = pickSize(chars, ImageFormat.YUV_420_888, 640, 480)
        previewW = size.width; previewH = size.height

        ensureThread()
        val firstFrame = CountDownLatch(1)
        try {
            val r = ImageReader.newInstance(previewW, previewH, ImageFormat.YUV_420_888, 3)
            reader = r
            r.setOnImageAvailableListener({ rd -> onImage(rd, firstFrame) }, handler)

            device = openDevice(manager, id)
            session = createSession(device!!, listOf(r.surface))
            startRepeating(listOf(r.surface))
            if (!firstFrame.await(5, TimeUnit.SECONDS)) {
                throw IllegalStateException("Camera2 已打开但 5 秒内没有有效画面（${previewW}x${previewH}）")
            }
            streaming = true
            framesSent = 0
            Diag.log("[相机2] 预览已开启 id=$id ${previewW}x${previewH}@${targetFps}fps level=$level（有效首帧已到达）")
            return true
        } catch (e: Exception) {
            Diag.log("[相机2] 启动预览失败：${describe(e)}")
            cleanup()
            throw IllegalStateException("Camera2 启动预览失败：${describe(e)}")
        }
    }

    private fun onImage(rd: ImageReader, firstFrame: CountDownLatch) {
        var image: Image? = null
        try {
            image = rd.acquireLatestImage() ?: return
            val nowElapsed = SystemClock.elapsedRealtime()
            if (firstFrame.count > 0L) {
                // 首帧有效性：Y 平面不能全 0
                val y = image.planes[0].buffer.duplicate()
                var nonZero = false
                val probe = ByteArray(minOf(y.remaining(), 4096))
                y.get(probe)
                for (b in probe) if (b.toInt() != 0) { nonZero = true; break }
                if (nonZero) {
                    lastFrameAt = nowElapsed
                    firstFrame.countDown()
                }
            } else {
                lastFrameAt = nowElapsed
            }
            val now = System.currentTimeMillis()
            val interval = 1000L / targetFps.coerceIn(1, 10)
            if (now - lastSent >= interval && busy.compareAndSet(false, true)) {
                lastSent = now
                val nv21 = yuv420ToNv21(image)
                latestFrame = nv21
                latestFrameW = image.width; latestFrameH = image.height
                latestFrameAt = nowElapsed
                val c2 = client
                val w = image.width; val h = image.height
                encoder.execute {
                    try {
                        val jpeg = nv21ToJpeg(nv21, w, h)
                        c2?.sendCameraFrame(jpeg)
                        framesSent++
                        if (framesSent == 1L || framesSent % 100 == 0L) Diag.log("[相机2] 已回传 $framesSent 帧")
                    } catch (e: Exception) {
                        Diag.log("[相机2] 帧编码失败：${e.message}")
                    } finally {
                        busy.set(false)
                    }
                }
            }
        } catch (_: Exception) {
            busy.set(false)
        } finally {
            try { image?.close() } catch (_: Exception) {}
        }
    }

    @Synchronized
    fun stopPreview() {
        streaming = false
        lastFrameAt = 0L
        cleanup()
        Diag.log("[相机2] 预览已关闭")
    }

    private fun cleanup() {
        try { session?.stopRepeating() } catch (_: Exception) {}
        try { session?.close() } catch (_: Exception) {}
        session = null
        try { device?.close() } catch (_: Exception) {}
        device = null
        try { reader?.close() } catch (_: Exception) {}
        reader = null
    }

    /**
     * 开始录像：必须先开预览；录像与预览同会话，预览帧不中断。
     * 录像尺寸逐级回退（720P → 预览尺寸 → 480P → 240P）并做存活检测：
     * 部分 HAL/模拟器不支持大录像面+预览面双流组合，启动即 ERROR_CAMERA_DEVICE(code=4)，
     * 检测到后重开预览再试下一档，而不是把死相机留给用户。
     */
    @Synchronized
    fun startRecording(ctx: Context): Boolean {
        if (recorder != null) return true
        if (!streaming || device == null || reader == null) throw IllegalStateException("请先开启预览，再开始录像")
        appCtx = ctx.applicationContext
        val hasMic = ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
        // 记住把相机打死过的录像尺寸（持久化）：下次直接跳过，
        // 不再每次先崩一次 HAL、重开预览等 4 秒才开始录。
        val prefs = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
        val badKey = "camBadRecSizes_${cameraId ?: "?"}"
        val badSizes = prefs.getStringSet(badKey, emptySet()) ?: emptySet()
        val sizes = listOf(
            Size(1280, 720), Size(previewW, previewH), Size(640, 480), Size(320, 240),
        ).distinctBy { it.width to it.height }
            .filter { "${it.width}x${it.height}" !in badSizes }
            .ifEmpty { listOf(Size(previewW, previewH)) }
        if (badSizes.isNotEmpty()) Diag.log("[相机2] 跳过已知不支持的录像尺寸：${badSizes.joinToString()}")
        var lastError: Exception? = null
        for (recSize in sizes) {
            for (useAudio in if (hasMic) listOf(true, false) else listOf(false)) {
                var deviceDied = false
                var rec: MediaRecorder? = null
                try {
                    val dev = device ?: throw IllegalStateException("相机已断开")
                    val rd = reader ?: throw IllegalStateException("预览已关闭")
                    val file = File(ctx.cacheDir, "bbcast-" + System.currentTimeMillis() + ".mp4")
                    rec = newRecorder(ctx)
                    if (useAudio) rec.setAudioSource(MediaRecorder.AudioSource.MIC)
                    rec.setVideoSource(MediaRecorder.VideoSource.SURFACE)
                    rec.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
                    if (useAudio) {
                        rec.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
                        rec.setAudioEncodingBitRate(96_000)
                        rec.setAudioSamplingRate(44_100)
                    }
                    rec.setVideoEncoder(MediaRecorder.VideoEncoder.H264)
                    rec.setVideoSize(recSize.width, recSize.height)
                    rec.setVideoFrameRate(30)
                    rec.setVideoEncodingBitRate(if (recSize.width >= 1280) 6_000_000 else 2_500_000)
                    rec.setOrientationHint(sensorOrientation)
                    rec.setOutputFile(file.absolutePath)
                    rec.prepare()
                    try { session?.stopRepeating() } catch (_: Exception) {}
                    try { session?.close() } catch (_: Exception) {}
                    session = createSession(dev, listOf(rd.surface, rec.surface))
                    startRepeating(listOf(rd.surface, rec.surface), record = true)
                    rec.start()
                    // 存活检测：双流组合不被 HAL 支持时相机立即报错断开，帧也会停
                    val frameMark = lastFrameAt
                    SystemClock.sleep(900)
                    if (device == null || !streaming || lastFrameAt == frameMark) {
                        throw IllegalStateException("录像启动后相机无响应（${recSize.width}x${recSize.height} 双流组合可能不被支持）")
                    }
                    recorder = rec
                    recordFile = file
                    Diag.log("[相机2] 开始录像 ${recSize.width}x${recSize.height} audio=$useAudio -> ${file.name}")
                    return true
                } catch (e: Exception) {
                    lastError = e
                    Diag.log("[相机2] 录像尝试 ${recSize.width}x${recSize.height} audio=$useAudio 失败：${describe(e)}")
                    try { rec?.stop() } catch (_: Exception) {}
                    try { rec?.reset() } catch (_: Exception) {}
                    try { rec?.release() } catch (_: Exception) {}
                    // 相机可能已被 HAL 杀掉：重开预览，保证下一档尝试和用户预览可用
                    if (device == null || !streaming) {
                        deviceDied = true
                        // 记住该尺寸，下次录像直接跳过
                        val prefs2 = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
                        val key2 = "camBadRecSizes_${cameraId ?: "?"}"
                        val set2 = (prefs2.getStringSet(key2, emptySet()) ?: emptySet()) + "${recSize.width}x${recSize.height}"
                        prefs2.edit().putStringSet(key2, set2).apply()
                        val c2 = client
                        val ctx2 = appCtx
                        if (c2 != null && ctx2 != null) {
                            // HAL 崩溃后相机列表可能短暂为空（报“没有后置摄像头”），
                            // 等待恢复并多次重试，而不是一次失败就放弃整个录像。
                            var reopened = false
                            var lastReopenError: Exception? = null
                            for (attempt in 1..6) {
                                try {
                                    cleanup()
                                    streaming = false
                                    SystemClock.sleep(400L + attempt * 300L)
                                    startPreview(ctx2, c2, targetFps, facing)
                                    reopened = true
                                    break
                                } catch (e2: Exception) {
                                    lastReopenError = e2
                                    Diag.log("[相机2] 录像失败后重开预览第 $attempt 次失败：${describe(e2)}")
                                }
                            }
                            if (reopened) {
                                Diag.log("[相机2] 录像失败后已重开预览")
                            } else {
                                throw IllegalStateException("开始录像失败且预览恢复失败：${describe(lastReopenError ?: Exception())}")
                            }
                        }
                    } else {
                        // 相机还活着：切回纯预览会话
                        try {
                            val dev = device!!; val rd = reader!!
                            session = createSession(dev, listOf(rd.surface))
                            startRepeating(listOf(rd.surface))
                        } catch (_: Exception) {
                        }
                    }
                    // 该尺寸已把相机打死：同尺寸换 audio 再试只会再崩一次 HAL，直接降下一档
                    if (deviceDied) break
                }
            }
        }
        throw IllegalStateException("开始录像失败：${describe(lastError ?: Exception())}")
    }

    /** 停止录像并上传；预览会话切回纯预览，画面不中断、不重开相机。 */
    @Synchronized
    fun stopRecording(ctx: Context, c: AgentClient, lease: MediaUploader.UploadLease?): org.json.JSONObject {
        val rec = recorder ?: throw IllegalStateException("当前没有进行中的录像")
        val file = recordFile
        recorder = null
        recordFile = null
        var stopOk = true
        try { rec.stop() } catch (_: Exception) { stopOk = false } finally {
            try { rec.reset() } catch (_: Exception) {}
            try { rec.release() } catch (_: Exception) {}
        }
        // 切回纯预览会话
        val dev = device; val rd = reader
        if (dev != null && rd != null && streaming) {
            try {
                try { session?.stopRepeating() } catch (_: Exception) {}
                try { session?.close() } catch (_: Exception) {}
                session = createSession(dev, listOf(rd.surface))
                startRepeating(listOf(rd.surface))
                Diag.log("[相机2] 录像后已恢复纯预览会话")
            } catch (e: Exception) {
                Diag.log("[相机2] 录像后恢复预览失败：${describe(e)}")
            }
        }
        if (file == null || !file.isFile || file.length() <= 0) {
            throw IllegalStateException("录像失败：没有生成视频文件")
        }
        if (!stopOk) {
            file.delete()
            throw IllegalStateException("录像时间过短或录制异常")
        }
        try {
            val meta = MediaUploader.uploadFile(c, file, file.name, "video", "camera", "mp4", lease)
            Diag.log("[相机2] 录像已上传 ${file.length() / 1024}KB")
            return meta
        } finally {
            file.delete()
        }
    }

    /** 拍照：从最近一帧预览出图，必须先开预览。 */
    @Synchronized
    fun takePhoto(ctx: Context): ByteArray {
        if (recorder != null) throw IllegalStateException("正在录像，请先停止录像")
        if (!streaming) throw IllegalStateException("请先开启预览，再拍照")
        val snap = latestFrame
        if (snap == null || snap.isEmpty() || SystemClock.elapsedRealtime() - latestFrameAt >= 3000) {
            throw IllegalStateException("预览暂无有效画面，请稍候再拍照")
        }
        val jpeg = nv21ToJpeg(snap, latestFrameW, latestFrameH)
        if (jpeg.size < 512) throw IllegalStateException("拍照失败：画面为空")
        Diag.log("[相机2] 从预览帧拍照 ${latestFrameW}x${latestFrameH} ${jpeg.size / 1024}KB")
        return jpeg
    }

    private fun ensureThread() {
        if (thread == null) {
            thread = HandlerThread("bbcast-cam2").apply { start() }
            handler = Handler(thread!!.looper)
        }
    }

    private fun openDevice(manager: CameraManager, id: String): CameraDevice {
        val latch = CountDownLatch(1)
        var opened: CameraDevice? = null
        var error: String? = null
        manager.openCamera(id, object : CameraDevice.StateCallback() {
            override fun onOpened(camera: CameraDevice) {
                opened = camera
                latch.countDown()
            }
            override fun onDisconnected(camera: CameraDevice) {
                Diag.log("[相机2] 相机断开 id=$id")
                if (device === camera) { streaming = false; cleanup() }
                try { camera.close() } catch (_: Exception) {}
                error = "相机断开"
                latch.countDown()
            }
            override fun onError(camera: CameraDevice, code: Int) {
                Diag.log("[相机2] 相机错误 id=$id code=$code")
                if (device === camera) { streaming = false; cleanup() }
                try { camera.close() } catch (_: Exception) {}
                error = "相机错误 code=$code"
                latch.countDown()
            }
        }, handler)
        if (!latch.await(6, TimeUnit.SECONDS)) throw IllegalStateException("打开相机超时")
        return opened ?: throw IllegalStateException(error ?: "打开相机失败")
    }

    private fun createSession(dev: CameraDevice, surfaces: List<Surface>): CameraCaptureSession {
        val latch = CountDownLatch(1)
        var created: CameraCaptureSession? = null
        var error: String? = null
        @Suppress("DEPRECATION")
        dev.createCaptureSession(surfaces, object : CameraCaptureSession.StateCallback() {
            override fun onConfigured(s: CameraCaptureSession) {
                created = s
                latch.countDown()
            }
            override fun onConfigureFailed(s: CameraCaptureSession) {
                error = "会话配置失败"
                latch.countDown()
            }
        }, handler)
        if (!latch.await(6, TimeUnit.SECONDS)) throw IllegalStateException("创建相机会话超时")
        return created ?: throw IllegalStateException(error ?: "创建相机会话失败")
    }

    private fun startRepeating(surfaces: List<Surface>, record: Boolean = false) {
        val dev = device ?: throw IllegalStateException("相机未打开")
        val s = session ?: throw IllegalStateException("相机会话未创建")
        val builder = dev.createCaptureRequest(if (record) CameraDevice.TEMPLATE_RECORD else CameraDevice.TEMPLATE_PREVIEW)
        for (surface in surfaces) builder.addTarget(surface)
        builder.set(CaptureRequest.CONTROL_AF_MODE, CaptureRequest.CONTROL_AF_MODE_CONTINUOUS_VIDEO)
        builder.set(CaptureRequest.CONTROL_AE_MODE, CaptureRequest.CONTROL_AE_MODE_ON)
        s.setRepeatingRequest(builder.build(), null, handler)
    }

    /** 按朝向选相机：优先非 LEGACY、非辅助（深度/红外等无 YUV 输出的直接排除）。 */
    private fun pickCameraId(manager: CameraManager, facing: String): String? {
        val want = if (facing == "front") CameraCharacteristics.LENS_FACING_FRONT
            else CameraCharacteristics.LENS_FACING_BACK
        val candidates = mutableListOf<Pair<String, Int>>()
        for (id in manager.cameraIdList) {
            try {
                val chars = manager.getCameraCharacteristics(id)
                if (chars.get(CameraCharacteristics.LENS_FACING) != want) continue
                val map = chars.get(CameraCharacteristics.SCALER_STREAM_CONFIGURATION_MAP) ?: continue
                val yuvSizes = map.getOutputSizes(ImageFormat.YUV_420_888)
                if (yuvSizes.isNullOrEmpty()) continue
                val level = chars.get(CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL)
                    ?: CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_LEGACY
                candidates += id to level
            } catch (_: Exception) {
            }
        }
        if (candidates.isEmpty()) return null
        // 硬件等级越高越优先（FULL > LIMITED > LEGACY），同级保持枚举顺序（主摄通常在前）
        return candidates.maxByOrNull { it.second }?.first
    }

    private fun pickSize(chars: CameraCharacteristics, format: Int?, targetW: Int, targetH: Int): Size {
        val map = chars.get(CameraCharacteristics.SCALER_STREAM_CONFIGURATION_MAP)
        val sizes: Array<Size>? = try {
            if (format != null) map?.getOutputSizes(format)
            else map?.getOutputSizes(MediaRecorder::class.java)
        } catch (_: Exception) {
            null
        }
        if (sizes.isNullOrEmpty()) return Size(targetW, targetH)
        val targetArea = targetW * targetH
        return sizes.minByOrNull { kotlin.math.abs(it.width * it.height - targetArea) } ?: sizes[0]
    }

    /** YUV_420_888（平面带 stride）转 NV21。 */
    private fun yuv420ToNv21(image: Image): ByteArray {
        val w = image.width; val h = image.height
        val out = ByteArray(w * h * 3 / 2)
        val yPlane = image.planes[0]
        val yBuf = yPlane.buffer.duplicate()
        var pos = 0
        for (row in 0 until h) {
            yBuf.position(row * yPlane.rowStride)
            yBuf.get(out, pos, w)
            pos += w
        }
        val uPlane = image.planes[1]
        val vPlane = image.planes[2]
        val uBuf = uPlane.buffer.duplicate()
        val vBuf = vPlane.buffer.duplicate()
        for (row in 0 until h / 2) {
            for (col in 0 until w / 2) {
                out[pos++] = vBuf.get(row * vPlane.rowStride + col * vPlane.pixelStride)
                out[pos++] = uBuf.get(row * uPlane.rowStride + col * uPlane.pixelStride)
            }
        }
        return out
    }

    private fun nv21ToJpeg(data: ByteArray, w: Int, h: Int): ByteArray {
        val yuv = YuvImage(data, ImageFormat.NV21, w, h, null)
        val out = ByteArrayOutputStream()
        yuv.compressToJpeg(Rect(0, 0, w, h), 55, out)
        return out.toByteArray()
    }

    @Suppress("DEPRECATION")
    private fun newRecorder(ctx: Context): MediaRecorder =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) MediaRecorder(ctx) else MediaRecorder()

    private fun describe(e: Throwable): String {
        val msg = e.message?.trim().orEmpty()
        return if (msg.isEmpty()) e.javaClass.simpleName else "${e.javaClass.simpleName}: $msg"
    }
}
