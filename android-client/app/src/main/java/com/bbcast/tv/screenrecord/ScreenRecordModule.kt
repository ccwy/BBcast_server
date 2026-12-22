package com.bbcast.tv.screenrecord

import android.content.ContentValues
import android.content.Context
import android.content.pm.PackageManager
import android.media.MediaScannerConnection
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.provider.MediaStore
import com.bbcast.tv.AgentClient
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
 * 成品去向：
 * - 设备端录屏：保存到设备相册（Movies/BBCast 或 Pictures/BBCast）。
 * - 客户端录屏：进行中只在设备本地，停止后凭租约分片上传服务端，
 *   服务端内存中转、完成后落媒体库 screen-recordings 目录持久化；
 *   上传成功才删本地文件，失败保留、再次停止重试上传。
 */
object ScreenRecordModule {

    private val mutex = Mutex()
    private var channel: ScreenRecordChannel? = null
    private var settings: ScreenRecordPolicy.Settings? = null
    private var plan: ScreenRecordPolicy.Plan? = null
    private var sidecar: AudioSidecar? = null
    private var startedAtMs: Long = 0
    /** 已停录但发布/上传失败的成品：再次 stop 重试，不重复停通道。 */
    private var pendingFile: File? = null
    private var pendingDirectPath: Boolean = false

    val isRecording: Boolean get() = channel != null || pendingFile != null

    fun statusJson(): JSONObject = JSONObject()
        .put("recording", isRecording)
        .put("mode", settings?.mode?.name?.lowercase() ?: "")
        .put("format", settings?.format?.name?.lowercase() ?: "")
        .put("channel", settings?.channel?.name?.lowercase() ?: "")
        .put("startedAt", startedAtMs)

    suspend fun start(ctx: Context, args: JSONObject): JSONObject = mutex.withLock {
        if (isRecording) throw IllegalStateException("already_recording")
        val parsed = ScreenRecordPolicy.parse(
            args.optString("mode"), args.optString("format"),
            args.optString("channel"), args.optBoolean("sound"),
            sanitizeName(args.optString("name")),
        ) ?: throw IllegalArgumentException("录屏参数无效")
        val decision = ScreenRecordPolicy.decide(Build.VERSION.SDK_INT, parsed)
        val p = when (decision) {
            is ScreenRecordPolicy.Decision.Ok -> decision.plan
            is ScreenRecordPolicy.Decision.Reject -> throw IllegalStateException(decision.reason)
        }
        val ext = if (parsed.format == ScreenRecordPolicy.Format.GIF) "gif" else "mp4"
        val fileName = "${parsed.name}.$ext"
        // ADB MP4 由 shell 直接写目标路径：设备端写相册目录，
        // 客户端写应用外部目录（shell 可写、应用可读，停止后上传）。
        val directAdb = parsed.channel == ScreenRecordPolicy.Channel.ADB &&
            parsed.format == ScreenRecordPolicy.Format.MP4
        val output = when {
            directAdb && parsed.mode == ScreenRecordPolicy.Mode.DEVICE ->
                File(Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_MOVIES),
                    "BBCast/$fileName")
            directAdb -> File(ctx.getExternalFilesDir(null), "screenrecord/$fileName")
            else -> File(ctx.cacheDir, "screenrecord/$fileName")
        }
        output.parentFile?.mkdirs()
        if (output.exists()) output.delete()

        val ch: ScreenRecordChannel = when (parsed.channel) {
            ScreenRecordPolicy.Channel.PROJECTION -> ProjectionChannel()
            ScreenRecordPolicy.Channel.ADB -> AdbChannel()
            ScreenRecordPolicy.Channel.ACCESSIBILITY -> AccessibilityChannel()
        }
        // 声音侧车：投影/ADB 的 MP4 含声音时录 PCM 停后混音；
        // 无障碍 MP4 麦克风在 MediaRecorder 内直录，不用侧车。
        val needSidecar = p.audioSource != ScreenRecordPolicy.AudioSource.NONE &&
            parsed.channel != ScreenRecordPolicy.Channel.ACCESSIBILITY
        var sc: AudioSidecar? = null
        try {
            ch.start(ctx, parsed, p, output)
            if (needSidecar) {
                val pcm = File(ctx.cacheDir, "screenrecord/${parsed.name}.pcm")
                pcm.parentFile?.mkdirs()
                sc = AudioSidecar.open(ctx, p.audioSource, pcm)
                sc.start()
            }
        } catch (e: Exception) {
            try { sc?.stop() } catch (_: Exception) {}
            try { ch.stop() } catch (_: Exception) {}
            if (!directAdb || parsed.mode == ScreenRecordPolicy.Mode.CLIENT) output.delete()
            Diag.log("[录屏] 启动失败：${e.message}")
            throw e
        }
        channel = ch
        settings = parsed
        plan = p
        sidecar = sc
        pendingFile = null
        pendingDirectPath = directAdb && parsed.mode == ScreenRecordPolicy.Mode.DEVICE
        startedAtMs = System.currentTimeMillis()
        Diag.log("[录屏] 已开始（${parsed.mode} ${parsed.format} ${parsed.channel} " +
            "sound=${parsed.sound} SDK=${Build.VERSION.SDK_INT}）")
        JSONObject()
            .put("started", true)
            .put("startedAt", startedAtMs)
            .put("name", fileName)
    }

    suspend fun stop(ctx: Context, client: AgentClient,
                     lease: MediaUploader.UploadLease?): JSONObject = mutex.withLock {
        val s = settings ?: throw IllegalStateException("not_recording")
        val durationMs = System.currentTimeMillis() - startedAtMs
        var file = pendingFile
        if (file == null) {
            val ch = channel ?: throw IllegalStateException("not_recording")
            val sc = sidecar
            sidecar = null
            val pcm = try { sc?.stop() } catch (_: Exception) { null }
            var recorded = ch.stop()
            channel = null
            if (sc != null && pcm != null && pcm.length() > 0) {
                val mixed = File(ctx.cacheDir, "screenrecord/${s.name}-mixed.mp4")
                mixed.parentFile?.mkdirs()
                withContext(Dispatchers.IO) {
                    Mp4AudioMuxer.mux(recorded, pcm, sc.sampleRate, mixed)
                }
                if (recorded != mixed) recorded.delete()
                pcm.delete()
                recorded = mixed
                pendingDirectPath = false
            } else {
                pcm?.delete()
            }
            file = recorded
            pendingFile = recorded
        }
        val ext = if (s.format == ScreenRecordPolicy.Format.GIF) "gif" else "mp4"
        val fileName = "${s.name}.$ext"
        val result = try {
            when (s.mode) {
                ScreenRecordPolicy.Mode.DEVICE -> {
                    val path = if (pendingDirectPath) {
                        scanFile(ctx, file)
                        "Movies/BBCast/$fileName"
                    } else {
                        publishToGallery(ctx, file, fileName, s.format)
                    }
                    val size = file.length()
                    if (!pendingDirectPath) file.delete()
                    JSONObject()
                        .put("name", fileName)
                        .put("path", path)
                        .put("size", size)
                        .put("durationMs", durationMs)
                }
                ScreenRecordPolicy.Mode.CLIENT -> {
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
                }
            }
        } catch (e: Exception) {
            // 发布/上传失败保留成品与状态，再次停止重试；不假装成功。
            Diag.log("[录屏] 成品保存失败（保留待重试）：${e.message}")
            throw e
        }
        pendingFile = null
        pendingDirectPath = false
        settings = null
        plan = null
        startedAtMs = 0
        Diag.log("[录屏] 已停止并保存（$fileName，${durationMs / 1000} 秒）")
        result
    }

    /** 设备端成品发布到相册：API 29+ MediaStore，低版本公开目录+媒体扫描。 */
    private fun publishToGallery(ctx: Context, file: File, fileName: String,
                                 format: ScreenRecordPolicy.Format): String {
        val isGif = format == ScreenRecordPolicy.Format.GIF
        val dirName = if (isGif) Environment.DIRECTORY_PICTURES else Environment.DIRECTORY_MOVIES
        val mime = if (isGif) "image/gif" else "video/mp4"
        if (Build.VERSION.SDK_INT >= 29) {
            val collection = if (isGif) {
                MediaStore.Images.Media.getContentUri(MediaStore.VOLUME_EXTERNAL_PRIMARY)
            } else {
                MediaStore.Video.Media.getContentUri(MediaStore.VOLUME_EXTERNAL_PRIMARY)
            }
            val values = ContentValues().apply {
                put(MediaStore.MediaColumns.DISPLAY_NAME, fileName)
                put(MediaStore.MediaColumns.MIME_TYPE, mime)
                put(MediaStore.MediaColumns.RELATIVE_PATH, "$dirName/BBCast")
                put(MediaStore.MediaColumns.IS_PENDING, 1)
            }
            val uri: Uri = ctx.contentResolver.insert(collection, values)
                ?: throw IllegalStateException("相册条目创建失败")
            try {
                ctx.contentResolver.openOutputStream(uri)?.use { out ->
                    file.inputStream().use { it.copyTo(out) }
                } ?: throw IllegalStateException("相册条目打开失败")
                values.clear()
                values.put(MediaStore.MediaColumns.IS_PENDING, 0)
                ctx.contentResolver.update(uri, values, null, null)
            } catch (e: Exception) {
                try { ctx.contentResolver.delete(uri, null, null) } catch (_: Exception) {}
                throw e
            }
            return "$dirName/BBCast/$fileName"
        }
        if (ctx.checkSelfPermission(android.Manifest.permission.WRITE_EXTERNAL_STORAGE) !=
            PackageManager.PERMISSION_GRANTED) {
            throw IllegalStateException("保存到相册需要存储权限（Android 9 及以下），请先在权限页授予文件访问")
        }
        val dest = File(Environment.getExternalStoragePublicDirectory(dirName), "BBCast/$fileName")
        dest.parentFile?.mkdirs()
        file.inputStream().use { input -> dest.outputStream().use { input.copyTo(it) } }
        scanFile(ctx, dest)
        return "$dirName/BBCast/$fileName"
    }

    private fun scanFile(ctx: Context, file: File) {
        try {
            MediaScannerConnection.scanFile(ctx, arrayOf(file.absolutePath), null, null)
        } catch (_: Exception) {}
    }

    private fun sanitizeName(raw: String): String {
        val cleaned = raw.trim()
            .replace(Regex("[\\\\/:*?\"<>|'\\u0000-\\u001F]"), "_")
            .removeSuffix(".mp4").removeSuffix(".gif")
            .take(80)
        return cleaned.ifEmpty { "录屏" }
    }
}
