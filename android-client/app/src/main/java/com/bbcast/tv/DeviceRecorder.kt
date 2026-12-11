package com.bbcast.tv

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioFormat
import android.media.AudioRecord
import android.media.MediaRecorder
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.io.FileOutputStream
import java.io.RandomAccessFile
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import kotlin.concurrent.thread

/**
 * 设备端录音：用 AudioRecord 把麦克风 PCM16 写成 WAV，默认只保存在设备本地。
 * 服务端可以列出本地录音、手动上传、删除；上传只是复制到服务端媒体库，本地文件保留。
 */
object DeviceRecorder {
    private const val SR = 44100
    private const val HEADER = 44
    private var rec: AudioRecord? = null
    private var worker: Thread? = null
    private var file: File? = null
    @Volatile private var running = false
    @Volatile var isRecording: Boolean = false; private set

    private fun dir(ctx: Context): File = File(ctx.filesDir, "recordings").apply { mkdirs() }

    @Synchronized
    fun start(ctx: Context, name: String): String {
        // 如果上一段录音还在进行，先按正常停止流程补 WAV 头并保留文件。
        if (isRecording) { try { stop() } catch (_: Exception) {} } else stopLocal()
        if (ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            return "no_record_audio"
        }
        // 实时推流和本地录音不能同时占用麦克风；开始本地录音前先停掉推流。
        try { AudioCapture.stop() } catch (_: Exception) {}
        val d = dir(ctx)
        val ts = SimpleDateFormat("yyyyMMdd-HHmmss", Locale.US).format(Date())
        val f = File(d, "rec-$ts.wav")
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
        Diag.log("[录音] 开始 file=${f.name}${if (name.isBlank()) "" else " name=$name"}")
        return "ok"
    }

    /** 停止录音，只落本地文件，不上传。返回本地录音元数据。 */
    @Synchronized
    fun stop(): JSONObject {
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
        val f = file
        file = null
        if (f == null || !f.exists() || f.length() <= HEADER) {
            f?.delete()
            Diag.log("[录音] 停止，但没有有效录音数据")
            return JSONObject().put("ok", false).put("reason", "empty_recording")
        }
        try {
            RandomAccessFile(f, "rw").use { raf ->
                raf.seek(0)
                raf.write(wavHeader((f.length() - HEADER).toInt()))
            }
        } catch (e: Exception) {
            Diag.log("[录音] 补 WAV 头失败：${e.message}")
        }
        Diag.log("[录音] 已保存到设备本地 ${f.name} size=${f.length()}")
        return JSONObject().put("ok", true)
            .put("id", f.name)
            .put("name", f.name.removeSuffix(".wav"))
            .put("size", f.length())
            .put("duration", durationSec(f))
    }

    /** 列出设备本地录音，最新的在前。 */
    fun list(ctx: Context): JSONObject {
        val files = dir(ctx).listFiles { f -> f.isFile && f.name.endsWith(".wav") } ?: emptyArray()
        files.sortByDescending { it.lastModified() }
        val arr = JSONArray()
        for (f in files) {
            arr.put(
                JSONObject()
                    .put("id", f.name)
                    .put("name", f.name.removeSuffix(".wav"))
                    .put("size", f.length())
                    .put("duration", durationSec(f))
                    .put("createdAt", f.lastModified())
            )
        }
        return JSONObject().put("items", arr)
    }

    /** 手动上传一条本地录音到服务端媒体库；本地文件保留。 */
    fun upload(c: AgentClient, ctx: Context, id: String): JSONObject {
        if (isRecording) return JSONObject().put("ok", false).put("reason", "recording")
        val f = findIn(ctx, id) ?: return JSONObject().put("ok", false).put("reason", "not_found")
        if (f.length() <= HEADER) return JSONObject().put("ok", false).put("reason", "empty_recording")
        return try {
            val res = MediaUploader.uploadFile(c, f, f.name.removeSuffix(".wav"), "audio", "recording-device", "wav")
            Diag.log("[录音] 已手动上传 ${f.name} size=${f.length()}")
            JSONObject().put("ok", true).put("id", f.name).put("item", res)
        } catch (e: Exception) {
            Diag.log("[录音] 手动上传失败 ${f.name}：${e.message}")
            JSONObject().put("ok", false).put("reason", e.message ?: "upload_failed")
        }
    }

    /** 重命名一条本地录音，保留 .wav 后缀。 */
    fun rename(ctx: Context, id: String, name: String): JSONObject {
        if (isRecording && file?.name == id) return JSONObject().put("ok", false).put("reason", "recording")
        val f = findIn(ctx, id) ?: return JSONObject().put("ok", false).put("reason", "not_found")
        var base = name.trim().replace(Regex("[\\\\/:*?\"<>|]"), "_").removeSuffix(".wav")
        if (base.isBlank()) return JSONObject().put("ok", false).put("reason", "empty_name")
        if (base.length > 80) base = base.take(80)
        val dest = File(dir(ctx), "$base.wav")
        if (dest.absolutePath == f.absolutePath) {
            return JSONObject().put("ok", true).put("id", f.name).put("name", base)
        }
        if (dest.exists()) return JSONObject().put("ok", false).put("reason", "name_exists")
        if (!f.renameTo(dest)) return JSONObject().put("ok", false).put("reason", "rename_failed")
        Diag.log("[录音] 本地重命名 ${f.name} -> ${dest.name}")
        return JSONObject().put("ok", true).put("id", dest.name).put("name", base)
    }

    /** 删除一条本地录音。 */
    fun delete(ctx: Context, id: String): Boolean {
        if (isRecording && file?.name == id) return false
        val f = findIn(ctx, id) ?: return false
        return f.delete()
    }

    private fun findIn(ctx: Context, id: String): File? {
        val name = id.trim()
        if (name.isEmpty() || name.contains('/') || name.contains('\\') || !name.endsWith(".wav")) return null
        if (File(name).name != name) return null
        val f = File(dir(ctx), name)
        return if (f.isFile) f else null
    }

    private fun durationSec(f: File): Double {
        val bytes = (f.length() - HEADER).coerceAtLeast(0)
        return bytes.toDouble() / (SR * 2.0)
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
