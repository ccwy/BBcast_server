package com.bbcast.tv

import android.util.Base64
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject
import java.io.File
import java.net.URLEncoder
import java.security.MessageDigest
import java.util.UUID
import java.util.concurrent.TimeUnit

/**
 * 把设备上的媒体（相机照片/录像、相册按需抓取、文件管理下载）直传到中心服务端媒体库。
 * 按 2MB 分片上传，绕开网关对单请求体积的限制（>8MB 会 413），整体文件大小不再限制。
 * 鉴权：设备长期 Ed25519 私钥对每一片 body 的 SHA-256 签名。
 */
object MediaUploader {

    private const val CHUNK = 2 * 1024 * 1024

    fun upload(c: AgentClient, bytes: ByteArray, name: String, kind: String, source: String, ext: String): JSONObject {
        val uploadId = UUID.randomUUID().toString()
        if (bytes.isEmpty()) return postChunk(c, uploadId, bytes, false, true, name, kind, source, ext)
        var off = 0
        while (off < bytes.size) {
            val end = minOf(off + CHUNK, bytes.size)
            val finish = end >= bytes.size
            val part = bytes.copyOfRange(off, end)
            if (off > 0 && off % (10 * 1024 * 1024) < CHUNK) {
                Diag.log("[媒体] 上传中 $name ${off / 1024}KB/${bytes.size / 1024}KB")
            }
            val res = postChunk(c, uploadId, part, off > 0, finish, name, kind, source, ext)
            if (finish) return res
            off = end
        }
        return postChunk(c, uploadId, ByteArray(0), true, true, name, kind, source, ext)
    }

    /** 从磁盘文件分片上传，避免把整段视频读进内存。 */
    fun uploadFile(c: AgentClient, file: File, name: String, kind: String, source: String, ext: String): JSONObject {
        val uploadId = UUID.randomUUID().toString()
        val total = file.length()
        if (total <= 0) return postChunk(c, uploadId, ByteArray(0), false, true, name, kind, source, ext)
        file.inputStream().use { input ->
            var off = 0L
            while (off < total) {
                val want = minOf(CHUNK.toLong(), total - off).toInt()
                val buf = ByteArray(want)
                var read = 0
                while (read < want) {
                    val r = input.read(buf, read, want - read)
                    if (r < 0) break
                    read += r
                }
                if (read <= 0) break
                if (off > 0 && off % (10L * 1024 * 1024) < CHUNK) {
                    Diag.log("[媒体] 上传中 $name ${off / 1024}KB/${total / 1024}KB")
                }
                val finish = off + read >= total
                val part = if (read == buf.size) buf else buf.copyOf(read)
                val res = postChunk(c, uploadId, part, off > 0, finish, name, kind, source, ext)
                if (finish) return res
                off += read
            }
        }
        return postChunk(c, uploadId, ByteArray(0), true, true, name, kind, source, ext)
    }

    private fun postChunk(
        c: AgentClient, uploadId: String, bytes: ByteArray, append: Boolean, finish: Boolean,
        name: String, kind: String, source: String, ext: String,
    ): JSONObject {
        val digest = MessageDigest.getInstance("SHA-256").digest(bytes)
        val sig = c.sign(digest)
        val url = c.serverBaseUrl() + "/api/media/device/chunk?upload=" + URLEncoder.encode(uploadId, "UTF-8") +
            "&append=" + (if (append) 1 else 0) +
            "&finish=" + (if (finish) 1 else 0) +
            "&name=" + URLEncoder.encode(name, "UTF-8") +
            "&kind=" + URLEncoder.encode(kind, "UTF-8") +
            "&source=" + URLEncoder.encode(source, "UTF-8") +
            "&ext=" + URLEncoder.encode(ext, "UTF-8")
        val req = Request.Builder()
            .url(url)
            .header("X-BB-Device", c.deviceId())
            .header("X-BB-Sig", Base64.encodeToString(sig, Base64.NO_WRAP))
            .post(bytes.toRequestBody("application/octet-stream".toMediaType()))
            .build()
        val http = c.httpClient().newBuilder()
            .writeTimeout(180, TimeUnit.SECONDS)
            .readTimeout(180, TimeUnit.SECONDS)
            .build()
        try {
            http.newCall(req).execute().use { resp ->
                val txt = resp.body?.string().orEmpty()
                if (!resp.isSuccessful) throw IllegalStateException("上传媒体失败：${HttpErr.message(resp.code, txt)}")
                if (finish) Diag.log("[媒体] 已上传 $name（$source/$kind）")
                return JSONObject(txt)
            }
        } catch (e: Exception) {
            Diag.log("[媒体] 上传失败 $name（$source）：${e.message}")
            throw e
        }
    }
}
