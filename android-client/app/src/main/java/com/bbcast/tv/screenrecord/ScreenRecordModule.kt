package com.bbcast.tv.screenrecord

import android.content.Context
import android.os.Build
import com.bbcast.tv.Adb
import com.bbcast.tv.AgentClient
import com.bbcast.tv.AudioCapture
import com.bbcast.tv.Diag
import com.bbcast.tv.MediaUploader
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import org.json.JSONObject
import java.io.File

/**
 * 录屏独立模块门面：状态、启停、成品去向只在本包内实现，
 * CommandRouter 只做薄路由调用。按系统版本/通道/格式分类见
 * [ScreenRecordPolicy]；三通道实现分文件，互不混写。
 *
 * 模式只有两种：
 * - 客户端录屏（client）：进行中只在设备本地，停止后凭租约分片
 *   上传服务端，服务端内存中转、完成后落媒体库持久化；
 *   上传成功才删本地文件，失败保留、再次停止重试上传。
 * - 服务端录屏（server）：设备实时采集编码逐帧上传
 *   （kind=5，见 [ScreenRecordFrame]），服务端内存封装；
 *   设备端不落文件、不存相册，停止时停采集并 flush 编码器后返回，
 *   不上传成品文件。
 */
object ScreenRecordModule {

    private val mutex = Mutex()
    private var channel: ScreenRecordChannel? = null
    private var settings: ScreenRecordPolicy.Settings? = null
    private var plan: ScreenRecordPolicy.Plan? = null
    private var sidecar: AudioSidecar? = null
    private var realtimeAudio: RealtimeAacEncoder? = null
    private var streamSink: CountingSink? = null
    private var startedAtMs: Long = 0
    /** 客户端模式已停录但上传失败的成品：再次 stop 重试，不重复停通道。 */
    private var pendingFile: File? = null

    val isRecording: Boolean get() = channel != null || pendingFile != null

    fun statusJson(): JSONObject = JSONObject()
        .put("recording", isRecording)
        .put("mode", settings?.mode?.name?.lowercase() ?: "")
        .put("format", settings?.format?.name?.lowercase() ?: "")
        .put("channel", settings?.channel?.name?.lowercase() ?: "")
        .put("soundSource", settings?.soundSource?.name?.lowercase() ?: "")
        .put("startedAt", startedAtMs)

    /** 服务端模式帧出口：经 AgentClient 通用二进制发送，统计字节与失败。 */
    private class CountingSink(private val client: AgentClient) : ScreenRecordFrameSink {
        @Volatile var bytesSent: Long = 0
            private set
        @Volatile var failed: Boolean = false
            private set

        override fun send(frame: ByteArray): Boolean {
            val ok = client.sendBinary(frame)
            if (ok) bytesSent += frame.size else failed = true
            return ok
        }
    }

    suspend fun start(ctx: Context, client: AgentClient, args: JSONObject): JSONObject =
        mutex.withLock {
            if (isRecording) throw IllegalStateException("already_recording")
            val parsed = ScreenRecordPolicy.parse(
                args.optString("mode"), args.optString("format"),
                args.optString("channel"),
                args.optString("soundSource"), args.optBoolean("sound"),
                sanitizeName(args.optString("name")),
            ) ?: throw IllegalArgumentException("录屏参数无效")
            val decision = ScreenRecordPolicy.decide(Build.VERSION.SDK_INT, parsed)
            val p = when (decision) {
                is ScreenRecordPolicy.Decision.Ok -> decision.plan
                is ScreenRecordPolicy.Decision.Reject -> throw IllegalStateException(decision.reason)
            }
            // 声音档前置检查（两模式三通道同口径）：shell 须 ADB 已授权，
            // screen 须屏幕采集授权（无授权先触发确认等待）。
            // 在通道启动前完成，失败明确报错、不切换声音档，
            // 授权等待也不造成音画错位。
            when (p.audioSource) {
                ScreenRecordPolicy.AudioSource.SHELL -> {
                    if (!Adb.isAuthorized(ctx)) {
                        throw IllegalStateException(
                            "shell 整机输出录屏声音需要 ADB 已授权，请先完成 ADB 授权或改选屏幕录制声音")
                    }
                    // 引擎单客户端：实时画面 shell 声音在用时不抢占。
                    if (AudioCapture.isRunning && AudioCapture.source.startsWith("shell-")) {
                        throw IllegalStateException(
                            "实时画面 shell 声音正在使用整机输出，录屏 shell 声音不可用，请先停止实时画面声音")
                    }
                }
                ScreenRecordPolicy.AudioSource.SCREEN ->
                    PcmCaptureFactory.ensureProjection(ctx)
                ScreenRecordPolicy.AudioSource.NONE -> {}
            }
            // 投影通道画面授权同样前置：授权等待不计入录制时长/pts。
            if (parsed.channel == ScreenRecordPolicy.Channel.PROJECTION) {
                PcmCaptureFactory.ensureProjection(ctx)
            }
            val server = parsed.mode == ScreenRecordPolicy.Mode.SERVER
            val ext = if (parsed.format == ScreenRecordPolicy.Format.GIF) "gif" else "mp4"
            val fileName = "${parsed.name}.$ext"
            // 客户端 ADB MP4 由 shell 直接写目标路径，须用应用外部目录
            // （shell 可写、应用可读，停止后上传）；其余客户端成品写缓存目录。
            // 服务端模式不落文件，无输出路径。
            val directAdb = !server &&
                parsed.channel == ScreenRecordPolicy.Channel.ADB &&
                parsed.format == ScreenRecordPolicy.Format.MP4
            val output = when {
                server -> null
                directAdb -> File(ctx.getExternalFilesDir(null), "screenrecord/$fileName")
                else -> File(ctx.cacheDir, "screenrecord/$fileName")
            }
            output?.parentFile?.mkdirs()
            if (output?.exists() == true) output.delete()

            val ch: ScreenRecordChannel = when (parsed.channel) {
                ScreenRecordPolicy.Channel.PROJECTION -> ProjectionChannel()
                ScreenRecordPolicy.Channel.ADB -> AdbChannel()
                ScreenRecordPolicy.Channel.ACCESSIBILITY -> AccessibilityChannel()
            }
            val sink = if (server) CountingSink(client) else null
            val startNanoUs = System.nanoTime() / 1000
            // 声音：服务端 MP4 含声音实时 AAC、客户端 MP4 含声音录
            // PCM 停后混音，三通道同路（shell/screen 两档见策略）。
            val needRealtimeAudio = server &&
                p.audioSource != ScreenRecordPolicy.AudioSource.NONE
            val needSidecar = !server &&
                p.audioSource != ScreenRecordPolicy.AudioSource.NONE
            var sc: AudioSidecar? = null
            var ra: RealtimeAacEncoder? = null
            try {
                ch.start(ctx, parsed, p, output, sink, startNanoUs)
                // shell 引擎握手是阻塞 IO，放 IO 线程不堵命令处理。
                if (needRealtimeAudio) {
                    ra = withContext(Dispatchers.IO) {
                        RealtimeAacEncoder(ctx, p.audioSource, startNanoUs, sink!!)
                            .also { it.start() }
                    }
                }
                if (needSidecar) {
                    val pcm = File(ctx.cacheDir, "screenrecord/${parsed.name}.pcm")
                    pcm.parentFile?.mkdirs()
                    sc = withContext(Dispatchers.IO) {
                        AudioSidecar.open(ctx, p.audioSource, pcm)
                            .also { it.start(elapsedUs(startNanoUs)) }
                    }
                }
            } catch (e: Exception) {
                try { ra?.stopAndFlush() } catch (_: Exception) {}
                try { sc?.stop() } catch (_: Exception) {}
                try { ch.stop() } catch (_: Exception) {}
                output?.delete()
                Diag.log("[录屏] 启动失败：${e.message}")
                throw e
            }
            channel = ch
            settings = parsed
            plan = p
            sidecar = sc
            realtimeAudio = ra
            streamSink = sink
            pendingFile = null
            startedAtMs = System.currentTimeMillis()
            Diag.log("[录屏] 已开始（${parsed.mode} ${parsed.format} ${parsed.channel} " +
                "soundSource=${parsed.soundSource} SDK=${Build.VERSION.SDK_INT}）")
            JSONObject()
                .put("started", true)
                .put("startedAt", startedAtMs)
                .put("soundSource", parsed.soundSource.name.lowercase())
                .put("name", fileName)
        }

    suspend fun stop(ctx: Context, client: AgentClient,
                     lease: MediaUploader.UploadLease?): JSONObject = mutex.withLock {
        val s = settings ?: throw IllegalStateException("not_recording")
        val durationMs = System.currentTimeMillis() - startedAtMs
        if (s.mode == ScreenRecordPolicy.Mode.SERVER) {
            stopServer(s, durationMs)
        } else {
            stopClient(ctx, client, lease, s, durationMs)
        }
    }

    /**
     * 服务端模式停止：停采集并 flush 视频/JPEG 与 AAC 编码器后返回，
     * 不上传文件、不存相册。任一环节失败在全部 flush 后明确报错，
     * 状态一律清理（编码器已释放，不可重试停止）。
     */
    private suspend fun stopServer(
        s: ScreenRecordPolicy.Settings, durationMs: Long,
    ): JSONObject {
        val ch = channel
        val ra = realtimeAudio
        val sink = streamSink
        channel = null
        realtimeAudio = null
        streamSink = null
        settings = null
        plan = null
        startedAtMs = 0
        var error: String? = null
        try {
            ch?.stop()
        } catch (e: Exception) {
            error = e.message ?: "录屏停止失败"
        }
        try {
            ra?.stopAndFlush()
        } catch (e: Exception) {
            if (error == null) error = e.message ?: "录屏声音停止失败"
        }
        if (error == null) error = ch?.streamError ?: ra?.error
        if (error == null && sink?.failed == true) {
            error = "录屏帧发送失败（服务端连接中断）"
        }
        val ext = if (s.format == ScreenRecordPolicy.Format.GIF) "gif" else "mp4"
        val fileName = "${s.name}.$ext"
        if (error != null) {
            Diag.log("[录屏] 服务端录屏停止失败：$error")
            throw IllegalStateException(error)
        }
        Diag.log("[录屏] 服务端录屏已停止（$fileName，${durationMs / 1000} 秒，" +
            "上传 ${sink?.bytesSent ?: 0} 字节）")
        return JSONObject()
            .put("name", fileName)
            .put("mode", "server")
            .put("format", s.format.name.lowercase())
            .put("channel", s.channel.name.lowercase())
            .put("durationMs", durationMs)
            .put("streamedBytes", sink?.bytesSent ?: 0)
    }

    /** 客户端模式停止：本地成品混音后凭租约上传，成功删本地、失败保留重试。 */
    private suspend fun stopClient(
        ctx: Context, client: AgentClient, lease: MediaUploader.UploadLease?,
        s: ScreenRecordPolicy.Settings, durationMs: Long,
    ): JSONObject {
        var file = pendingFile
        if (file == null) {
            val ch = channel ?: throw IllegalStateException("not_recording")
            val sc = sidecar
            sidecar = null
            val pcm = try { sc?.stop() } catch (_: Exception) { null }
            val audioError = sc?.error
            var recorded = ch.stop()
                ?: throw IllegalStateException("录屏文件为空（通道未产生成品）")
            channel = null
            if (audioError != null) {
                recorded.delete()
                pcm?.delete()
                settings = null
                plan = null
                startedAtMs = 0
                Diag.log("[录屏] 声音采集中断，录屏失败：$audioError")
                throw IllegalStateException(audioError)
            }
            if (sc != null && pcm != null && pcm.length() > 0) {
                val mixed = File(ctx.cacheDir, "screenrecord/${s.name}-mixed.mp4")
                mixed.parentFile?.mkdirs()
                withContext(Dispatchers.IO) {
                    Mp4AudioMuxer.mux(recorded, pcm, sc.sampleRate, mixed)
                }
                if (recorded != mixed) recorded.delete()
                pcm.delete()
                recorded = mixed
            } else {
                pcm?.delete()
            }
            file = recorded
            pendingFile = recorded
        }
        val ext = if (s.format == ScreenRecordPolicy.Format.GIF) "gif" else "mp4"
        val fileName = "${s.name}.$ext"
        val result = try {
            val meta = withContext(Dispatchers.IO) {
                MediaUploader.uploadFile(
                    client, file, fileName,
                    if (s.format == ScreenRecordPolicy.Format.GIF) "photo" else "video",
                    "screen-recording", ext, lease)
            }
            val size = file.length()
            file.delete()
            meta.put("name", fileName)
                .put("size", meta.optLong("size", size))
                .put("durationMs", durationMs)
        } catch (e: Exception) {
            // 上传失败保留成品与状态，再次停止重试；不假装成功。
            Diag.log("[录屏] 成品上传失败（保留待重试）：${e.message}")
            throw e
        }
        pendingFile = null
        settings = null
        plan = null
        startedAtMs = 0
        Diag.log("[录屏] 已停止并上传（$fileName，${durationMs / 1000} 秒）")
        return result
    }

    private fun sanitizeName(raw: String): String {
        val cleaned = raw.trim()
            .replace(Regex("[\\\\/:*?\"<>|'\\u0000-\\u001F]"), "_")
            .removeSuffix(".mp4").removeSuffix(".gif")
            .take(80)
        return cleaned.ifEmpty { "录屏" }
    }
}
