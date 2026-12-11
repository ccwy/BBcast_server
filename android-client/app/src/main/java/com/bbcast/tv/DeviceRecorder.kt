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
import kotlin.concurrent.thread

/**
 * 设备端录音：用 AudioRecord 把麦克风 PCM16 直接写成临时 WAV，停止后自动上传到服务端并删除本地文件。
 * 与 AudioCapture 的区别：AudioCapture 是实时推流，这里是临时落文件、录完立即上传。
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
        // 客户端不保留录音：清理上次异常退出/上传失败可能留下的临时 WAV。
        dir.listFiles()?.forEach { if (it.isFile && it.name.endsWith(".wav")) it.delete() }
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

    /** 停止并上传；返回上传接口的 JSON（含 id/name/size）。 */
    @Synchronized
    fun stopAndUpload(c: AgentClient): JSONObject {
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
        if (f == null || !f.exists() || f.length() <= 44) {
            f?.delete()
            Diag.log("[录音] 停止，但没有有效录音数据")
            return JSONObject().put("ok", false).put("reason", "empty_recording")
        }
        val bytes = f.length() - 44
        try {
            RandomAccessFile(f, "rw").use { raf ->
                raf.seek(0)
                raf.write(wavHeader(bytes.toInt()))
            }
        } catch (e: Exception) {
            Diag.log("[录音] 补 WAV 头失败：${e.message}")
        }
        return try {
            val res = MediaUploader.uploadFile(c, f, displayName, "audio", "recording-device", "wav")
            Diag.log("[录音] 已上传 name=$displayName size=${f.length()}")
            f.delete()
            JSONObject().put("ok", true).put("name", displayName).put("size", bytes).put("item", res)
        } catch (e: Exception) {
            Diag.log("[录音] 上传失败：${e.message}")
            // 客户端不保存录音文件；上传失败也删除临时文件，避免在设备上残留。
            f.delete()
            JSONObject().put("ok", false).put("reason", e.message ?: "upload_failed")
        }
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
