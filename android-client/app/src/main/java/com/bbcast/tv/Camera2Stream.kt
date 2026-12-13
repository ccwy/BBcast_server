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
    /** 首帧亮度均值（Y 平面抽样），-1=尚未收到帧；纯黑帧约 16（limited range）或 0 */
    @Volatile private var firstFrameMean = -1
    @Volatile private var firstFrameLogged = false
    /** 当前相机支持的 AE 帧率范围，null=不设置 */
    @Volatile private var aeFpsRange: android.util.Range<Int>? = null

    /** 亮度均值低于此值判定全黑（黑电平 16，留少量余量）；等 AE 收敛后仍全黑则换相机 */
    private const val BLACK_MEAN_MAX = 18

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
        val candidates = rankedCameraIds(manager, wantedFacing)
        if (candidates.isEmpty()) {
            throw IllegalStateException(if (wantedFacing == "front") "设备没有前置摄像头" else "设备没有后置摄像头")
        }
        ensureThread()
        // 逐个候选尝试：打开失败或等 AE 收敛后仍全黑，关掉换下一个同朝向相机
        var lastError: Exception? = null
        for ((index, id) in candidates.withIndex()) {
            try {
                tryStartPreview(manager, id)
                return true
            } catch (e: Exception) {
                lastError = e
                Diag.log("[相机2] 相机 id=$id 启动失败（${index + 1}/${candidates.size}）：${describe(e)}" +
                    if (index + 1 < candidates.size) "，换下一个相机重试" else "")
                cleanup()
            }
        }
        throw IllegalStateException("Camera2 启动预览失败：${describe(lastError ?: IllegalStateException("无可用相机"))}")
    }

    /** 打开单个相机并等非全黑首帧（给 AE 收敛时间）；全黑/超时抛异常由上层换相机。 */
    private fun tryStartPreview(manager: CameraManager, id: String) {
        cameraId = id
        val chars = manager.getCameraCharacteristics(id)
        sensorOrientation = chars.get(CameraCharacteristics.SENSOR_ORIENTATION) ?: 0
        val level = chars.get(CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL)
        val size = pickSize(chars, ImageFormat.YUV_420_888, 640, 480)
        previewW = size.width; previewH = size.height
        aeFpsRange = pickAeFpsRange(chars)
        firstFrameMean = -1
        firstFrameLogged = false

        val firstFrame = CountDownLatch(1)
        val r = ImageReader.newInstance(previewW, previewH, ImageFormat.YUV_420_888, 3)
        reader = r
        r.setOnImageAvailableListener({ rd -> onImage(rd, firstFrame) }, handler)

        device = openDevice(manager, id)
        session = createSession(device!!, listOf(r.surface))
        startRepeating(listOf(r.surface))
        if (!firstFrame.await(5, TimeUnit.SECONDS)) {
            throw IllegalStateException(
                if (firstFrameMean in 0..BLACK_MEAN_MAX)
                    "Camera2 画面全黑（亮度均值=$firstFrameMean，${previewW}x${previewH}）"
                else "Camera2 已打开但 5 秒内没有有效画面（${previewW}x${previewH}）")
        }
        streaming = true
        framesSent = 0
        Diag.log("[相机2] 预览已开启 id=$id ${previewW}x${previewH}@${targetFps}fps level=$level（有效首帧亮度均值=$firstFrameMean）")
    }

    private fun onImage(rd: ImageReader, firstFrame: CountDownLatch) {
        var image: Image? = null
        try {
            image = rd.acquireLatestImage() ?: return
            val nowElapsed = SystemClock.elapsedRealtime()
            if (firstFrame.count > 0L) {
                // 首帧有效性看亮度均值：纯黑帧 Y≈16 非零，只查非零会把黑屏当有效画面。
                // 全黑时不回传、不计数，继续等 AE 收敛；超时由启动方换相机。
                val mean = frameBrightnessMean(image)
                firstFrameMean = mean
                if (!firstFrameLogged) {
                    firstFrameLogged = true
                    Diag.log("[相机2] 首帧亮度均值=$mean（全黑阈值<=$BLACK_MEAN_MAX）")
                }
                if (mean > BLACK_MEAN_MAX) {
                    lastFrameAt = nowElapsed
                    firstFrame.countDown()
                } else {
                    return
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
                        if (framesSent == 1L) Diag.log("[相机2] 已回传 $framesSent 帧")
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
        // NV21 前 w*h 字节是 Y 平面，抽样亮度均值便于对照黑图问题
        var sum = 0L; var n = 0L
        val yEnd = minOf(snap.size, latestFrameW * latestFrameH)
        var i = 0
        while (i < yEnd) { sum += snap[i].toInt() and 0xFF; n++; i += 97 }
        val mean = if (n > 0) sum / n else 0
        Diag.log("[相机2] 从预览帧拍照 ${latestFrameW}x${latestFrameH} ${jpeg.size / 1024}KB 亮度均值=$mean")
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
        // 明确全自动 3A：CONTROL_MODE_AUTO 下 AE/AWB/AF 才按各自模式工作，
        // 部分模拟器/HAL 在模板默认值下 AE 不收敛、画面一直全黑。
        builder.set(CaptureRequest.CONTROL_MODE, CaptureRequest.CONTROL_MODE_AUTO)
        builder.set(CaptureRequest.CONTROL_AF_MODE, CaptureRequest.CONTROL_AF_MODE_CONTINUOUS_VIDEO)
        builder.set(CaptureRequest.CONTROL_AE_MODE, CaptureRequest.CONTROL_AE_MODE_ON)
        builder.set(CaptureRequest.CONTROL_AWB_MODE, CaptureRequest.CONTROL_AWB_MODE_AUTO)
        aeFpsRange?.let { builder.set(CaptureRequest.CONTROL_AE_TARGET_FPS_RANGE, it) }
        s.setRepeatingRequest(builder.build(), null, handler)
    }

    /**
     * 按朝向列候选相机（无 YUV 输出的深度/红外等直接排除），按硬件等级排序后逐个尝试。
     * 注意等级常量数值不是优劣序：LIMITED=0、FULL=1、LEGACY=2、LEVEL_3=3、EXTERNAL=4，
     * 直接取最大值会选到 LEGACY/外接辅助相机（可能出黑帧），必须映射成评分。
     */
    private fun rankedCameraIds(manager: CameraManager, facing: String): List<String> {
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
                val score = when (level) {
                    CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_3 -> 4
                    CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_FULL -> 3
                    CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_LIMITED -> 2
                    CameraCharacteristics.INFO_SUPPORTED_HARDWARE_LEVEL_EXTERNAL -> 1
                    else -> 0 // LEGACY
                }
                candidates += id to score
            } catch (_: Exception) {
            }
        }
        // 评分高优先，同级保持枚举顺序（主摄通常在前）；sortedByDescending 是稳定排序
        val ranked = candidates.sortedByDescending { it.second }.map { it.first }
        if (ranked.size > 1) Diag.log("[相机2] 同朝向候选相机顺序：${ranked.joinToString(",")}")
        return ranked
    }

    /** AE 帧率范围：下限越低暗光曝光越充分，同下限取上限高者；无可用范围返回 null。 */
    private fun pickAeFpsRange(chars: CameraCharacteristics): android.util.Range<Int>? {
        val ranges = chars.get(CameraCharacteristics.CONTROL_AE_AVAILABLE_TARGET_FPS_RANGES)
        if (ranges.isNullOrEmpty()) return null
        return ranges.minWithOrNull(compareBy({ it.lower }, { -it.upper }))
    }

    /** Y 平面亮度均值（0~255，stride 感知网格抽样），用于全黑判定与诊断日志。 */
    private fun frameBrightnessMean(image: Image): Int {
        val plane = image.planes[0]
        val buf = plane.buffer.duplicate()
        val w = image.width; val h = image.height
        val stepX = maxOf(1, w / 64); val stepY = maxOf(1, h / 48)
        var sum = 0L; var n = 0L
        var row = 0
        while (row < h) {
            var col = 0
            val rowBase = row * plane.rowStride
            while (col < w) {
                val idx = rowBase + col * plane.pixelStride
                if (idx < buf.limit()) { sum += buf.get(idx).toInt() and 0xFF; n++ }
                col += stepX
            }
            row += stepY
        }
        return if (n > 0) (sum / n).toInt() else 0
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
        if (yPlane.pixelStride == 1) {
            for (row in 0 until h) {
                yBuf.position(row * yPlane.rowStride)
                yBuf.get(out, pos, w)
                pos += w
            }
        } else {
            // 个别 HAL 的 Y 平面 pixelStride>1，逐像素取样，不能整行拷贝
            for (row in 0 until h) {
                val rowBase = row * yPlane.rowStride
                for (col in 0 until w) {
                    out[pos++] = yBuf.get(rowBase + col * yPlane.pixelStride)
                }
            }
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
