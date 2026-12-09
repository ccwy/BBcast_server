package com.bbcast.tv

import android.content.Context
import android.graphics.ImageFormat
import android.hardware.camera2.CameraCaptureSession
import android.hardware.camera2.CameraCharacteristics
import android.hardware.camera2.CameraDevice
import android.hardware.camera2.CameraManager
import android.hardware.camera2.CameraMetadata
import android.hardware.camera2.CaptureRequest
import android.media.ImageReader
import android.os.Handler
import android.os.HandlerThread
import android.util.Base64
import android.util.Size
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Camera2 静态拍照（尽力而为）：开相机 → ImageReader(JPEG) 作为输出目标 → 触发一次 STILL_CAPTURE，
 * 拿到 JPEG 后转 Base64 返回。无相机/无权限/超时会抛异常，由上层回传网页。
 */
object CameraCapture {
    fun capture(ctx: Context): String {
        val mgr = ctx.getSystemService(Context.CAMERA_SERVICE) as CameraManager
        val id = pickCamera(mgr) ?: throw IllegalStateException("没有可用相机")
        val thread = HandlerThread("bbcast-cam").also { it.start() }
        val handler = Handler(thread.looper)
        val latch = CountDownLatch(1)
        val result = arrayOfNulls<String>(1)
        val error = arrayOfNulls<String>(1)
        var device: CameraDevice? = null
        var session: CameraCaptureSession? = null
        var reader: ImageReader? = null
        try {
            val chars = mgr.getCameraCharacteristics(id)
            val map = chars.get(CameraCharacteristics.SCALER_STREAM_CONFIGURATION_MAP)
            val size: Size = map?.getOutputSizes(ImageFormat.JPEG)?.minByOrNull { it.width * it.height } ?: Size(640, 480)
            Diag.log("[相机] 开始拍照 id=$id ${size.width}x${size.height}")
            val r = ImageReader.newInstance(size.width, size.height, ImageFormat.JPEG, 1)
            reader = r
            r.setOnImageAvailableListener({ ir ->
                try {
                    val img = ir.acquireNextImage()
                    if (img != null) {
                        try {
                            val buf = img.planes[0].buffer
                            val bytes = ByteArray(buf.remaining())
                            buf.get(bytes)
                            result[0] = Base64.encodeToString(bytes, Base64.NO_WRAP)
                        } finally {
                            img.close()
                        }
                    }
                } catch (e: Exception) {
                    error[0] = e.message
                } finally {
                    latch.countDown()
                }
            }, handler)

            mgr.openCamera(id, object : CameraDevice.StateCallback() {
                override fun onOpened(camera: CameraDevice) {
                    device = camera
                    try {
                        val surface = r.surface
                        camera.createCaptureSession(listOf(surface), object : CameraCaptureSession.StateCallback() {
                            override fun onConfigured(s: CameraCaptureSession) {
                                session = s
                                try {
                                    val req = camera.createCaptureRequest(CameraDevice.TEMPLATE_STILL_CAPTURE).apply {
                                        addTarget(surface)
                                        set(CaptureRequest.CONTROL_MODE, CameraMetadata.CONTROL_MODE_AUTO)
                                    }.build()
                                    s.capture(req, object : CameraCaptureSession.CaptureCallback() {}, handler)
                                } catch (e: Exception) {
                                    error[0] = e.message
                                    latch.countDown()
                                }
                            }

                            override fun onConfigureFailed(s: CameraCaptureSession) {
                                error[0] = "capture session 配置失败"
                                latch.countDown()
                            }
                        }, handler)
                    } catch (e: Exception) {
                        error[0] = e.message
                        latch.countDown()
                    }
                }

                override fun onDisconnected(camera: CameraDevice) {
                    error[0] = "相机断开"
                    latch.countDown()
                }

                override fun onError(camera: CameraDevice, code: Int) {
                    error[0] = "相机错误 $code"
                    latch.countDown()
                }
            }, handler)

            latch.await(15, TimeUnit.SECONDS)
        } finally {
            try { session?.close() } catch (_: Exception) {}
            try { device?.close() } catch (_: Exception) {}
            try { reader?.close() } catch (_: Exception) {}
            thread.quitSafely()
        }
        val out = result[0]
        if (out != null) {
            Diag.log("[相机] 拍照成功约 ${out.length * 3 / 4 / 1024}KB")
            return out
        }
        throw IllegalStateException(error[0] ?: "拍照超时或失败")
    }

    private fun pickCamera(mgr: CameraManager): String? {
        val ids = mgr.cameraIdList
        if (ids.isEmpty()) return null
        for (id in ids) {
            val facing = mgr.getCameraCharacteristics(id).get(CameraCharacteristics.LENS_FACING)
            if (facing == CameraCharacteristics.LENS_FACING_BACK) return id
        }
        return ids[0]
    }
}
