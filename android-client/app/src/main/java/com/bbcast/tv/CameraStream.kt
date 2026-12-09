package com.bbcast.tv

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.graphics.ImageFormat
import android.graphics.Rect
import android.graphics.YuvImage
import android.hardware.Camera
import android.media.CamcorderProfile
import android.media.MediaRecorder
import android.os.Build
import android.util.Base64
import java.io.ByteArrayOutputStream
import java.io.File
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

/**
 * 相机预览与录像（Camera1 兼容实现，minSdk 28 全版本可用）。
 *
 * 预览：Camera.startPreview + onPreviewFrame(NV21) → 按目标 fps 抽帧 → YUV 转 JPEG →
 *       通过 AgentClient.sendCameraFrame 走现有 WS 通道回传浏览器（复用实时画面的中继链路）。
 * 录像：MediaRecorder 直接录到 cache 目录的 MP4，停止时整段直传服务端媒体库并返回媒体元数据。
 * 拍照：沿用 CameraCapture(Camera2 单张)，所以拍照前必须先停预览，避免相机被占用。
 */
object CameraStream {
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

    fun isStreaming(): Boolean = streaming

    @Synchronized
    fun startPreview(ctx: Context, c: AgentClient, fps: Int): Boolean {
        if (streaming) { client = c; targetFps = fps.coerceIn(1, 10); return true }
        if (recorder != null) throw IllegalStateException("正在录像，请先停止录像")
        if (ctx.checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
            throw IllegalStateException("设备未授予相机权限")
        }
        val cam = try { Camera.open() } catch (e: Exception) {
            throw IllegalStateException("打开相机失败：${e.message}")
        }
        try {
            val params = cam.parameters
            val size = pickPreviewSize(params)
            params.setPreviewFormat(ImageFormat.NV21)
            params.setPreviewSize(size.first, size.second)
            cam.parameters = params
            val buffer = ByteArray(size.first * size.second * 3 / 2)
            cam.addCallbackBuffer(buffer)
            cam.setPreviewCallbackWithBuffer { data, cam2 ->
                try {
                    if (streaming && data != null) {
                        val now = System.currentTimeMillis()
                        val interval = 1000L / targetFps.coerceIn(1, 10)
                        if (now - lastSent >= interval && busy.compareAndSet(false, true)) {
                            lastSent = now
                            val w = size.first
                            val h = size.second
                            val c2 = client
                            // 相机回调 buffer 会立刻被复用，必须先拷贝再交给编码线程
                            val frame = data.copyOf()
                            encoder.execute {
                                try {
                                    val jpeg = nv21ToJpeg(frame, w, h)
                                    c2?.sendCameraFrame(Base64.encodeToString(jpeg, Base64.NO_WRAP))
                                } catch (_: Exception) {
                                } finally {
                                    busy.set(false)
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
            camera = cam
            client = c
            streaming = true
            targetFps = fps.coerceIn(1, 10)
            lastSent = 0L
            Diag.log("[相机] 预览已开启 ${size.first}x${size.second}@${targetFps}fps")
            return true
        } catch (e: Exception) {
            try { cam.release() } catch (_: Exception) {}
            throw IllegalStateException("启动相机预览失败：${e.message}")
        }
    }

    @Synchronized
    fun stopPreview() {
        streaming = false
        val cam = camera
        camera = null
        if (cam != null) {
            try { cam.setPreviewCallbackWithBuffer(null) } catch (_: Exception) {}
            try { cam.stopPreview() } catch (_: Exception) {}
            try { cam.release() } catch (_: Exception) {}
            Diag.log("[相机] 预览已关闭")
        }
    }

    /** 开始录像：先停预览（相机独占），录到 cache 目录。 */
    @Synchronized
    fun startRecording(ctx: Context): Boolean {
        if (recorder != null) return true
        stopPreview()
        if (ctx.checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
            throw IllegalStateException("设备未授予相机权限")
        }
        val cam = try { Camera.open() } catch (e: Exception) {
            throw IllegalStateException("打开相机失败：${e.message}")
        }
        val profile = try {
            pickProfile()
        } catch (e: Exception) {
            try { cam.release() } catch (_: Exception) {}
            throw IllegalStateException("设备不支持录像配置")
        }
        val file = File(ctx.cacheDir, "bbcast-" + System.currentTimeMillis() + ".mp4")
        try {
            var useAudio = ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
            var rec = newRecorder(ctx)
            try {
                setupRecorder(rec, cam, profile, file, useAudio)
            } catch (e: Exception) {
                // 部分电视盒子没有麦克风：带音频 prepare 失败时回退为纯视频录制
                try { rec.reset() } catch (_: Exception) {}
                try { rec.release() } catch (_: Exception) {}
                if (!useAudio) throw e
                useAudio = false
                rec = newRecorder(ctx)
                setupRecorder(rec, cam, profile, file, false)
            }
            recorder = rec
            recordCamera = cam
            recordFile = file
            Diag.log("[相机] 开始录像 ${profile.videoFrameWidth}x${profile.videoFrameHeight} -> ${file.name}")
            return true
        } catch (e: Exception) {
            try { cam.lock() } catch (_: Exception) {}
            try { cam.release() } catch (_: Exception) {}
            throw IllegalStateException("开始录像失败：${e.message}")
        }
    }

    @Suppress("DEPRECATION")
    private fun setupRecorder(
        rec: MediaRecorder, cam: Camera, profile: CamcorderProfile, file: File, useAudio: Boolean,
    ) {
        cam.unlock()
        rec.setCamera(cam)
        if (useAudio) rec.setAudioSource(MediaRecorder.AudioSource.MIC)
        rec.setVideoSource(MediaRecorder.VideoSource.CAMERA)
        rec.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
        if (useAudio) {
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
    fun stopRecording(c: AgentClient): org.json.JSONObject {
        val rec = recorder ?: throw IllegalStateException("当前没有进行中的录像")
        val cam = recordCamera
        val file = recordFile
        recorder = null
        recordCamera = null
        recordFile = null
        var stopOk = true
        try { rec.stop() } catch (e: Exception) { stopOk = false } finally {
            try { rec.reset() } catch (_: Exception) {}
            try { rec.release() } catch (_: Exception) {}
        }
        if (cam != null) {
            try { cam.lock() } catch (_: Exception) {}
            try { cam.release() } catch (_: Exception) {}
        }
        if (file == null || !file.isFile || file.length() <= 0) {
            throw IllegalStateException("录像失败：没有生成视频文件")
        }
        if (!stopOk) {
            file.delete()
            throw IllegalStateException("录像时间过短或录制异常")
        }
        try {
            val meta = MediaUploader.uploadFile(c, file, file.name, "video", "camera", "mp4")
            Diag.log("[相机] 录像已上传 ${file.length() / 1024}KB")
            return meta
        } finally {
            file.delete()
        }
    }

    fun isRecording(): Boolean = recorder != null

    @Suppress("DEPRECATION")
    private fun newRecorder(ctx: Context): MediaRecorder =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) MediaRecorder(ctx) else MediaRecorder()

    private fun pickProfile(): CamcorderProfile {
        for (q in intArrayOf(CamcorderProfile.QUALITY_480P, CamcorderProfile.QUALITY_720P, CamcorderProfile.QUALITY_HIGH)) {
            try {
                if (CamcorderProfile.hasProfile(q)) return CamcorderProfile.get(q)
            } catch (_: Exception) {
            }
        }
        throw IllegalStateException("设备不支持录像配置")
    }

    /** 选最接近 640x480 的预览尺寸，控制回传带宽与 JPEG 编码 CPU。 */
    private fun pickPreviewSize(params: Camera.Parameters): Pair<Int, Int> {
        val sizes = params.supportedPreviewSizes ?: emptyList()
        if (sizes.isEmpty()) return Pair(640, 480)
        val targetArea = 640 * 480
        val best = sizes.minByOrNull { kotlin.math.abs(it.width * it.height - targetArea) } ?: sizes[0]
        return Pair(best.width, best.height)
    }

    private fun nv21ToJpeg(data: ByteArray, w: Int, h: Int): ByteArray {
        val yuv = YuvImage(data, ImageFormat.NV21, w, h, null)
        val out = ByteArrayOutputStream()
        yuv.compressToJpeg(Rect(0, 0, w, h), 55, out)
        return out.toByteArray()
    }
}
