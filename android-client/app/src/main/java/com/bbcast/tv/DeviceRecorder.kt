package com.bbcast.tv

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioFormat
import android.media.AudioRecord
import android.media.MediaRecorder
import org.json.JSONObject
import java.io.File
import java.io.FileOutputStream
import java.io.RandomAccessFile
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.UUID
import kotlin.concurrent.thread

/**
 * 设备端录音：用 AudioRecord 把麦克风 PCM16 直接写成 WAV，停止后上传到服务端媒体库。
 * 与 AudioCapture 的区别：AudioCapture 是实时推流，这里是本地落文件、录完再上传。
 */
object DeviceRecorder {
    private const val SR = 44100
    private var rec: AudioRecord? = null
    private var worker: Thread? = null
    private var file: File? = null
    private var displayName: String = ""
    @Volatile private var running = false
    @Volatile var isRecording: Boolean = false; private set

    @Synchronized
    fun start(ctx: Context, name: String): String {
        stopLocal()
        if (ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            return "no_record_audio"
        }
        // 实时推流和本地录音不能同时占用麦克风；开始本地录音前先停掉推流。
        try { AudioCapture.stop() } catch (_: Exception) {}
        val dir = File(ctx.filesDir, "recordings").apply { mkdirs() }
        val ts = SimpleDateFormat("yyyyMMdd-HHmmss", Locale.US).format(Date())
        val f = File(dir, "rec-$ts.wav")
        val out = try { FileOutputStream(f) } catch (e: Exception) {
            Diag.log("[录音] 创建文件失败：${e.message}")
            return "file_create_failed"
        }
        try {
            out.write(wavHeader(0))
            out.flush()
        } catch (e: Exception) {
            try { out.close() } catch (_: Exception) {}
            f.delete()
            return "file_create_failed"
        }
        val minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        val buf = if (minBuf > 0) minBuf * 2 else 16384
        val r = try {
            AudioRecord.Builder()
                .setAudioSource(MediaRecorder.AudioSource.MIC)
                .setAudioFormat(
                    AudioFormat.Builder()
                        .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                        .setSampleRate(SR)
                        .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                        .build()
                )
                .setBufferSizeInBytes(buf)
                .build()
        } catch (e: Exception) {
            try { out.close() } catch (_: Exception) {}
            f.delete()
            Diag.log("[录音] 初始化失败：${e.message}")
            return "record_init_failed"
        }
        if (r.state != AudioRecord.STATE_INITIALIZED) {
            try { r.release() } catch (_: Exception) {}
            try { out.close() } catch (_: Exception) {}
            f.delete()
            return "record_not_initialized"
        }
        try {
            r.startRecording()
        } catch (e: Exception) {
            try { r.release() } catch (_: Exception) {}
            try { out.close() } catch (_: Exception) {}
            f.delete()
            Diag.log("[录音] 启动失败：${e.message}")
            return "record_start_failed"
        }
        rec = r
        file = f
        displayName = name.ifBlank { "录音-$ts" }
        // 待传标记：进程被杀/上传失败后凭 sidecar 找回显示名重试，
        // 服务端确认落盘后与 WAV 一起删除。
        try {
            File(dir, f.name + ".json").writeText(JSONObject().put("name", displayName).toString())
        } catch (_: Exception) {}
        running = true
        isRecording = true
        worker = thread(name = "bbcast-recorder") {
            val chunk = ByteArray(minOf(buf, 4096))
            try {
                out.use { fo ->
                    while (running) {
                        val n = try { r.read(chunk, 0, chunk.size) } catch (_: Exception) { -1 }
                        if (n > 0) fo.write(chunk, 0, n)
                        else if (n < 0) break
                    }
                    fo.flush()
                }
            } catch (e: Exception) {
                Diag.log("[录音] 写入失败：${e.message}")
            } finally {
                try { if (r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
                try { r.release() } catch (_: Exception) {}
                running = false
                isRecording = false
            }
        }
        Diag.log("[录音] 开始 name=$displayName file=${f.name}")
        return "ok"
    }

    /**
     * 停止并上传，服务端确认落盘才删本地文件：
     * - 上传响应须带条目 id 且 size/SHA-256 与本地一致才算成功；
     * - 失败先凭名称+大小+哈希向服务端核对（最后一片响应丢失时
     *   服务端可能已保存），已落盘直接清理，不重复上传；
     * - 未落盘整轮重试（同一 uploadId 续传已收分片），仍失败保留
     *   WAV+sidecar 并回报失败，服务端保留录音状态，再次停止用
     *   新租约重试同一份待传录音，不再报空录音把文件 orphan 化。
     */
    @Synchronized
    fun stopAndUpload(ctx: Context, c: AgentClient, lease: MediaUploader.UploadLease?): JSONObject {
        running = false
        val r = rec
        rec = null
        try { if (r != null && r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
        val w = worker
        worker = null
        if (w != null && Thread.currentThread() != w) {
            try { w.join(3000) } catch (_: Exception) {}
        }
        try { r?.release() } catch (_: Exception) {}
        isRecording = false
        val current = file
        file = null
        val currentName = displayName
        displayName = ""
        // 本次录音优先；没有本次文件（上传失败后再次停止/进程重启）取最旧待传。
        var f = current
        var name = currentName
        if (f == null || !f.exists() || f.length() <= 44) {
            if (f != null && f.exists()) deletePending(f)
            val pending = pendingFiles(ctx).firstOrNull()
            f = pending
            name = pending?.let { pendingName(it) } ?: ""
        }
        if (f == null || !f.exists() || f.length() <= 44) {
            f?.let { deletePending(it) }
            Diag.log("[录音] 停止，但没有有效录音数据")
            return JSONObject().put("ok", false).put("reason", "empty_recording")
        }
        if (name.isBlank()) name = f.nameWithoutExtension
        val bytes = f.length() - 44
        try {
            RandomAccessFile(f, "rw").use { raf ->
                raf.seek(0)
                raf.write(wavHeader(bytes.toInt()))
            }
        } catch (e: Exception) {
            Diag.log("[录音] 补 WAV 头失败：${e.message}")
        }
        val size = f.length()
        val sha = sha256Hex(f)
        // 先核对服务端是否已有同一份（上次最后一片已落盘但响应丢失/
        // 进程在删本地前被杀）：有则直接清理，不重复上传。
        confirmedOnServer(c, name, size, sha)?.let { item ->
            Diag.log("[录音] 服务端已确认落盘，清理本地 name=$name size=$size")
            deletePending(f)
            return successResult(ctx, name, bytes, item)
        }
        val uploadId = UUID.randomUUID().toString()
        var lastError: Exception? = null
        for (attempt in 1..3) {
            try {
                val res = MediaUploader.uploadFile(c, f, name, "audio", "recording-device", "wav", lease, uploadId)
                val resSha = res.optString("sha256")
                if (res.optString("id").isEmpty() || res.optLong("size", -1) != size ||
                    (resSha.isNotEmpty() && !resSha.equals(sha, ignoreCase = true))) {
                    throw IllegalStateException("服务端上传确认不一致")
                }
                Diag.log("[录音] 已上传并确认 name=$name size=$size")
                deletePending(f)
                return successResult(ctx, name, bytes, res)
            } catch (e: Exception) {
                lastError = e
                // 失败先核对服务端：已落盘（响应丢失）清理本地，不重试重复传。
                confirmedOnServer(c, name, size, sha)?.let { item ->
                    Diag.log("[录音] 上传响应异常但服务端已落盘，清理本地 name=$name size=$size")
                    deletePending(f)
                    return successResult(ctx, name, bytes, item)
                }
                if (e is MediaUploader.UploadTaskExpiredException) break
                if (attempt < 3) {
                    Diag.log("[录音] 上传失败，准备重试（$attempt/3）：${e.message}")
                    try { Thread.sleep(if (attempt == 1) 2000 else 5000) } catch (_: InterruptedException) {
                        Thread.currentThread().interrupt()
                        break
                    }
                }
            }
        }
        Diag.log("[录音] 上传失败，本地保留待重试 name=$name size=$size：${lastError?.message}")
        return JSONObject().put("ok", false).put("pending", true)
            .put("reason", lastError?.message ?: "upload_failed")
    }

    /** 成功结果；还有更旧待传时回报失败保留状态，再次停止继续上传下一份。 */
    private fun successResult(ctx: Context, name: String, bytes: Long, item: JSONObject): JSONObject {
        if (pendingFiles(ctx).isNotEmpty()) {
            return JSONObject().put("ok", false).put("pending", true)
                .put("reason", "录音已保存，还有待上传录音，请再次停止重试")
                .put("name", name).put("size", bytes).put("item", item)
        }
        return JSONObject().put("ok", true).put("name", name).put("size", bytes).put("item", item)
    }

    private fun confirmedOnServer(c: AgentClient, name: String, size: Long, sha: String): JSONObject? =
        try { c.recordingUploaded(name, size, sha) } catch (_: Exception) { null }

    private fun pendingFiles(ctx: Context): List<File> {
        val dir = File(ctx.filesDir, "recordings")
        return dir.listFiles { file -> file.isFile && file.name.endsWith(".wav") }
            ?.filter { it.length() > 44 }
            ?.sortedBy { it.lastModified() }
            ?: emptyList()
    }

    private fun pendingName(f: File): String {
        val sidecar = File(f.parentFile, f.name + ".json")
        return try {
            JSONObject(sidecar.readText()).optString("name")
        } catch (_: Exception) { "" }
    }

    private fun deletePending(f: File) {
        try { f.delete() } catch (_: Exception) {}
        try { File(f.parentFile, f.name + ".json").delete() } catch (_: Exception) {}
    }

    private fun sha256Hex(f: File): String {
        val md = java.security.MessageDigest.getInstance("SHA-256")
        f.inputStream().use { input ->
            val buf = ByteArray(64 * 1024)
            while (true) {
                val n = input.read(buf)
                if (n < 0) break
                md.update(buf, 0, n)
            }
        }
        return md.digest().joinToString("") { "%02x".format(it) }
    }

    /** 只清理本地状态，不删除已录文件（用于重新开始前复位）。 */
    @Synchronized
    private fun stopLocal() {
        running = false
        val r = rec
        rec = null
        try { if (r != null && r.recordingState == AudioRecord.RECORDSTATE_RECORDING) r.stop() } catch (_: Exception) {}
        try { r?.release() } catch (_: Exception) {}
        val w = worker
        worker = null
        if (w != null && Thread.currentThread() != w) {
            try { w.join(1000) } catch (_: Exception) {}
        }
        isRecording = false
    }

    private fun wavHeader(dataLen: Int): ByteArray {
        val b = ByteArray(44)
        fun putStr(off: Int, s: String) { for (i in s.indices) b[off + i] = s[i].code.toByte() }
        fun putI32(off: Int, v: Int) {
            b[off] = (v and 0xFF).toByte()
            b[off + 1] = ((v shr 8) and 0xFF).toByte()
            b[off + 2] = ((v shr 16) and 0xFF).toByte()
            b[off + 3] = ((v shr 24) and 0xFF).toByte()
        }
        fun putI16(off: Int, v: Int) {
            b[off] = (v and 0xFF).toByte()
            b[off + 1] = ((v shr 8) and 0xFF).toByte()
        }
        putStr(0, "RIFF"); putI32(4, 36 + dataLen); putStr(8, "WAVE")
        putStr(12, "fmt "); putI32(16, 16); putI16(20, 1); putI16(22, 1)
        putI32(24, SR); putI32(28, SR * 2); putI16(32, 2); putI16(34, 16)
        putStr(36, "data"); putI32(40, dataLen)
        return b
    }
}
