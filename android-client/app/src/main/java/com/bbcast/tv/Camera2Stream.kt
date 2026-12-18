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
import android.hardware.camera2.CaptureFailure
import android.hardware.camera2.CaptureRequest
import android.hardware.camera2.CaptureResult
import android.hardware.camera2.TotalCaptureResult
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
    // 黑屏定层诊断计数：只记首帧与约 2 秒后一帧，不周期刷屏
    @Volatile private var framesReceived = 0L
    @Volatile private var previewStartedAt = 0L
    @Volatile private var lateFrameLogged = false
    @Volatile private var firstCaptureLogged = false
    @Volatile private var lateCaptureLogged = false
    @Volatile private var captureFailures = 0
    private val busy = AtomicBoolean(false)
    private val encoder = Executors.newSingleThreadExecutor { r -> Thread(r, "bbcast-cam2-jpeg").apply { isDaemon = true } }
    private var thread: HandlerThread? = null
    private var handler: Handler? = null

    @Volatile private var recorder: FrameRecorder? = null
    @Volatile private var lastRecordFrameAt = 0L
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
        framesReceived = 0
        previewStartedAt = SystemClock.elapsedRealtime()
        lateFrameLogged = false
        firstCaptureLogged = false
        lateCaptureLogged = false
        captureFailures = 0
        // 定层诊断一行：硬件级别/format35/实际 FGS 类型。
        // LEGACY 分不到 format35 缓冲会走 onError/无帧；FGS 无 camera 类型时
        // 后台相机可能被系统静默喂黑帧（Y≈16、U/V≈128），与传输/播放层无关。
        Diag.log("[相机2] 打开 id=$id 朝向=$wantedFacing SDK=${Build.VERSION.SDK_INT}" +
            " 硬件级别=${levelName(level)}($level) format=${ImageFormat.YUV_420_888}(YUV_420_888)" +
            " ${previewW}x${previewH} 传感器方向=$sensorOrientation" +
            " 相机权限=${ctx.checkSelfPermission(Manifest.permission.CAMERA) == PackageManager.PERMISSION_GRANTED}" +
            " FGS类型=${AgentService.activeFgsType} 含相机=${AgentService.hasCameraFgsType()}")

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
            framesReceived++
            // 首帧 + 约 2 秒后一帧的像素统计：Y 均值≈16 且 U/V≈128 是系统喂的
            // 黑帧（采集层），Y 正常而页面黑才是传输/播放层。只记日志不判黑兜底。
            if (framesReceived == 1L || (!lateFrameLogged && nowElapsed - previewStartedAt >= 2000)) {
                if (framesReceived > 1L) lateFrameLogged = true
                Diag.log("[相机2] 帧统计 第${framesReceived}帧 ${image.width}x${image.height}" +
                    " format=${image.format} ${planeStats(image)}")
            }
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
            // 录像：预览帧直接喂编码器（15fps），录到的就是预览真实画面
            val interval = 1000L / targetFps.coerceIn(1, 10)
            val wantPreview = now - lastSent >= interval
            val rec = recorder
            val wantRecord = rec != null && now - lastRecordFrameAt >= 66
            // 录像与预览共用一次 YUV 转换，避免同帧转两遍抢 CPU 影响音频
            val sharedNv21 = if (wantRecord || wantPreview) yuv420ToNv21(image) else null
            if (wantRecord && sharedNv21 != null) {
                lastRecordFrameAt = now
                try { rec.offerFrame(sharedNv21) } catch (_: Exception) {}
            }
            if (wantPreview && busy.compareAndSet(false, true)) {
                lastSent = now
                val nv21 = sharedNv21 ?: yuv420ToNv21(image)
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
                        if (framesSent == 1L) Diag.log("[相机2] 已回传 $framesSent 帧 JPEG=${jpeg.size}字节")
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
        latestFrame = null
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

    fun clearFrameCache() { latestFrame = null }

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
        val file = File(ctx.cacheDir, "bbcast-" + System.currentTimeMillis() + ".mp4")
        // 预览帧编码录像：不走 MediaRecorder 双流（模拟器/HAL 会给录像面喂绿幕空帧）
        val rec = FrameRecorder(file, previewW, previewH, hasMic)
        rec.start()
        recorder = rec
        recordFile = file
        Diag.log("[相机2] 开始录像 ${previewW}x${previewH} audio=$hasMic（预览帧编码） -> ${file.name}")
        return true
    }

    /** 停止录像并上传；预览全程不中断。 */
    @Synchronized
    fun stopRecording(ctx: Context, c: AgentClient, lease: MediaUploader.UploadLease?): org.json.JSONObject {
        val rec = recorder ?: throw IllegalStateException("当前没有进行中的录像")
        val file = recordFile
        recorder = null
        recordFile = null
        val stopOk = rec.stop()
        Diag.log("[相机2] 录像停止，写入 ${rec.framesWritten} 帧")
        if (file == null || !file.isFile || file.length() <= 0 || !stopOk) {
            file?.delete()
            throw IllegalStateException("录像失败：没有生成有效视频（帧数=${rec.framesWritten}）")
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
        val opened = java.util.concurrent.atomic.AtomicReference<CameraDevice?>(null)
        var error: String? = null
        // 超时后迟到的 onOpened 没人接管：必须当场关闭，否则相机被永久占用
        val abandoned = AtomicBoolean(false)
        manager.openCamera(id, object : CameraDevice.StateCallback() {
            override fun onOpened(camera: CameraDevice) {
                opened.set(camera)
                if (abandoned.get()) {
                    Diag.log("[相机2] 打开超时后迟到回调，关闭相机 id=$id")
                    try { camera.close() } catch (_: Exception) {}
                }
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
                Diag.log("[相机2] 相机错误 id=$id code=$code(${errorName(code)}) 已收帧=$framesReceived")
                if (device === camera) { streaming = false; cleanup() }
                try { camera.close() } catch (_: Exception) {}
                error = "相机错误 code=$code"
                latch.countDown()
            }
        }, handler)
        if (!latch.await(6, TimeUnit.SECONDS)) {
            abandoned.set(true)
            // 与迟到回调竞态：回调已赋值但还没看到 abandoned 时在这里补关
            opened.get()?.let { try { it.close() } catch (_: Exception) {} }
            throw IllegalStateException("打开相机超时")
        }
        return opened.get() ?: throw IllegalStateException(error ?: "打开相机失败")
    }

    private fun createSession(dev: CameraDevice, surfaces: List<Surface>): CameraCaptureSession {
        val latch = CountDownLatch(1)
        val created = java.util.concurrent.atomic.AtomicReference<CameraCaptureSession?>(null)
        var error: String? = null
        // 超时后迟到的 onConfigured 没人接管：必须当场关闭会话
        val abandoned = AtomicBoolean(false)
        @Suppress("DEPRECATION")
        dev.createCaptureSession(surfaces, object : CameraCaptureSession.StateCallback() {
            override fun onConfigured(s: CameraCaptureSession) {
                created.set(s)
                if (abandoned.get()) {
                    Diag.log("[相机2] 会话创建超时后迟到回调，关闭会话")
                    try { s.close() } catch (_: Exception) {}
                }
                latch.countDown()
            }
            override fun onConfigureFailed(s: CameraCaptureSession) {
                try { s.close() } catch (_: Exception) {}
                error = "会话配置失败"
                latch.countDown()
            }
        }, handler)
        if (!latch.await(6, TimeUnit.SECONDS)) {
            abandoned.set(true)
            created.get()?.let { try { it.close() } catch (_: Exception) {} }
            throw IllegalStateException("创建相机会话超时")
        }
        return created.get() ?: throw IllegalStateException(error ?: "创建相机会话失败")
    }

    private fun startRepeating(surfaces: List<Surface>, record: Boolean = false) {
        val dev = device ?: throw IllegalStateException("相机未打开")
        val s = session ?: throw IllegalStateException("相机会话未创建")
        val builder = dev.createCaptureRequest(if (record) CameraDevice.TEMPLATE_RECORD else CameraDevice.TEMPLATE_PREVIEW)
        for (surface in surfaces) builder.addTarget(surface)
        builder.set(CaptureRequest.CONTROL_AF_MODE, CaptureRequest.CONTROL_AF_MODE_CONTINUOUS_VIDEO)
        builder.set(CaptureRequest.CONTROL_AE_MODE, CaptureRequest.CONTROL_AE_MODE_ON)
        // 带 CaptureCallback：此前传 null，捕获失败/AE 状态全不可见，黑屏无法定层。
        // 只记首个与约 2 秒后一个结果，失败记前 3 次，不刷屏。
        s.setRepeatingRequest(builder.build(), object : CameraCaptureSession.CaptureCallback() {
            override fun onCaptureCompleted(
                session: CameraCaptureSession, request: CaptureRequest, result: TotalCaptureResult
            ) {
                val nowElapsed = SystemClock.elapsedRealtime()
                val late = !lateCaptureLogged && nowElapsed - previewStartedAt >= 2000
                if (firstCaptureLogged && !late) return
                if (late) lateCaptureLogged = true else firstCaptureLogged = true
                Diag.log("[相机2] 捕获结果 frame=${result.frameNumber}" +
                    " AE状态=${result.get(CaptureResult.CONTROL_AE_STATE)}" +
                    " AF状态=${result.get(CaptureResult.CONTROL_AF_STATE)}" +
                    " 曝光ns=${result.get(CaptureResult.SENSOR_EXPOSURE_TIME)}" +
                    " ISO=${result.get(CaptureResult.SENSOR_SENSITIVITY)} 已收帧=$framesReceived")
            }

            override fun onCaptureFailed(
                session: CameraCaptureSession, request: CaptureRequest, failure: CaptureFailure
            ) {
                captureFailures++
                if (captureFailures <= 3) {
                    Diag.log("[相机2] 捕获失败 reason=${failure.reason}" +
                        " frame=${failure.frameNumber} 已收帧=$framesReceived")
                }
            }
        }, handler)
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

    private fun levelName(level: Int?): String = when (level) {
        CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_LIMITED -> "LIMITED"
        CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_FULL -> "FULL"
        CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_LEGACY -> "LEGACY"
        CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_3 -> "LEVEL_3"
        CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_EXTERNAL -> "EXTERNAL"
        else -> "未知"
    }

    private fun errorName(code: Int): String = when (code) {
        CameraDevice.StateCallback.ERROR_CAMERA_IN_USE -> "IN_USE"
        CameraDevice.StateCallback.ERROR_MAX_CAMERAS_IN_USE -> "MAX_CAMERAS_IN_USE"
        CameraDevice.StateCallback.ERROR_CAMERA_DISABLED -> "DISABLED"
        CameraDevice.StateCallback.ERROR_CAMERA_DEVICE -> "DEVICE"
        CameraDevice.StateCallback.ERROR_CAMERA_SERVICE -> "SERVICE"
        else -> "未知"
    }

    /** 抽样统计三平面（步长/像素步长 + Y 最小/最大/均值 + U/V 均值），只供定层日志。 */
    private fun planeStats(image: Image): String {
        fun sample(plane: Image.Plane, cols: Int, rows: Int): Triple<Int, Int, Int> {
            val buf = plane.buffer.duplicate()
            var min = 255; var max = 0; var sum = 0L; var n = 0
            val stepX = maxOf(1, cols / 32); val stepY = maxOf(1, rows / 24)
            var row = 0
            while (row < rows) {
                var col = 0
                while (col < cols) {
                    val idx = row * plane.rowStride + col * plane.pixelStride
                    if (idx in 0 until buf.capacity()) {
                        val v = buf.get(idx).toInt() and 0xFF
                        if (v < min) min = v
                        if (v > max) max = v
                        sum += v; n++
                    }
                    col += stepX
                }
                row += stepY
            }
            return Triple(min, max, if (n > 0) (sum / n).toInt() else -1)
        }
        val planes = image.planes
        val strides = planes.joinToString("/") { "${it.rowStride},${it.pixelStride}" }
        val y = sample(planes[0], image.width, image.height)
        val u = if (planes.size > 1) sample(planes[1], image.width / 2, image.height / 2).third else -1
        val v = if (planes.size > 2) sample(planes[2], image.width / 2, image.height / 2).third else -1
        return "平面步长=$strides Y最小=${y.first} Y最大=${y.second} Y均值=${y.third} U均值=$u V均值=$v"
    }

    private fun describe(e: Throwable): String {
        val msg = e.message?.trim().orEmpty()
        return if (msg.isEmpty()) e.javaClass.simpleName else "${e.javaClass.simpleName}: $msg"
    }
}
