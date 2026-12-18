package com.bbcast.tv

import android.content.Context

/**
 * 相机门面：优先 Camera2（Android 6+ 原生适配多摄/外接摄像头/新隐私模型），
 * 打开或出帧失败时回退 Camera1 兜底（老设备、LEGACY HAL）。
 * 预览/拍照/录像始终走同一引擎，避免跨引擎状态不一致。
 */
object CameraStream {
    private enum class Engine { NONE, CAMERA2, CAMERA1 }

    @Volatile private var engine = Engine.NONE

    fun isStreaming(): Boolean = when (engine) {
        Engine.CAMERA2 -> Camera2Stream.isStreaming()
        Engine.CAMERA1 -> Camera1Stream.isStreaming()
        Engine.NONE -> false
    }

    fun isRecording(): Boolean = when (engine) {
        Engine.CAMERA2 -> Camera2Stream.isRecording()
        Engine.CAMERA1 -> Camera1Stream.isRecording()
        Engine.NONE -> false
    }

    @Synchronized
    fun startPreview(ctx: Context, c: AgentClient, fps: Int, facing: String = "back"): Boolean {
        // 权限校验统一在门面做（含拉起客户端授权），两个引擎内部不再重复等待
        Camera1Stream.ensureCameraAllowed(ctx)
        // 授权可能刚授予：刷新前台服务类型带上 camera，否则 Android 11+ 后台相机被拦。
        // 显式开相机强制重试一次（后台升级降级后资格可能已恢复），
        // 日常 onStartCommand 则不反复重试刷报错。
        AgentService.refreshForegroundTypes(ctx, forceRetry = true)
        if (isRecording()) throw IllegalStateException("正在录像，请先停止录像")
        // 已在预览中不切引擎（切朝向由当前引擎内部处理），避免无谓重开相机
        if (isStreaming()) {
            return when (engine) {
                Engine.CAMERA2 -> Camera2Stream.startPreview(ctx, c, fps, facing)
                Engine.CAMERA1 -> Camera1Stream.startPreview(ctx, c, fps, facing)
                Engine.NONE -> false
            }
        }
        // 每次新开预览都优先 Camera2：旧逻辑一次失败锁 Camera1 十分钟，
        // 合成判定误杀/宿主弹窗未点等偶发失败会把后续预览全拖进
        // Camera1 慢路径且录像后更易无帧。Camera1 只做本次兜底。
        try {
            if (engine == Engine.CAMERA1) Camera1Stream.stopPreview()
            val ok = Camera2Stream.startPreview(ctx, c, fps, facing)
            engine = Engine.CAMERA2
            return ok
        } catch (e: Exception) {
            Diag.log("[相机] Camera2 失败，回退 Camera1 兜底：${e.message}")
            try { Camera2Stream.stopPreview() } catch (_: Exception) {}
        }
        val ok = Camera1Stream.startPreview(ctx, c, fps, facing)
        engine = Engine.CAMERA1
        return ok
    }

    @Synchronized
    fun stopPreview() {
        when (engine) {
            Engine.CAMERA2 -> Camera2Stream.stopPreview()
            Engine.CAMERA1 -> Camera1Stream.stopPreview()
            Engine.NONE -> {
                try { Camera2Stream.stopPreview() } catch (_: Exception) {}
                try { Camera1Stream.stopPreview() } catch (_: Exception) {}
            }
        }
        engine = Engine.NONE
    }

    fun clearFrameCache() {
        Camera1Stream.clearFrameCache()
        Camera2Stream.clearFrameCache()
    }

    @Synchronized
    fun startRecording(ctx: Context): Boolean = when (engine) {
        Engine.CAMERA2 -> Camera2Stream.startRecording(ctx)
        Engine.CAMERA1 -> Camera1Stream.startRecording(ctx)
        Engine.NONE -> throw IllegalStateException("请先开启预览，再开始录像")
    }

    @Synchronized
    fun stopRecording(ctx: Context, c: AgentClient, lease: MediaUploader.UploadLease?): org.json.JSONObject =
        when (engine) {
            Engine.CAMERA2 -> Camera2Stream.stopRecording(ctx, c, lease)
            Engine.CAMERA1 -> Camera1Stream.stopRecording(ctx, c, lease)
            Engine.NONE -> throw IllegalStateException("当前没有进行中的录像")
        }

    @Synchronized
    fun takePhoto(ctx: Context): ByteArray = when (engine) {
        Engine.CAMERA2 -> Camera2Stream.takePhoto(ctx)
        Engine.CAMERA1 -> Camera1Stream.takePhoto(ctx)
        Engine.NONE -> throw IllegalStateException("请先开启预览，再拍照")
    }
}
