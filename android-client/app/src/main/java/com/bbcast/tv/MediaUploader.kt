package com.bbcast.tv

import android.util.Base64
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.net.URLEncoder
import java.security.MessageDigest
import java.util.UUID
import java.util.concurrent.TimeUnit

/**
 * 把设备上的媒体（相机照片/录像、相册按需抓取、文件管理下载）直传到中心服务端媒体库。
 * 按 2MB 分片上传，绕开网关对单请求体积的限制（>8MB 会 413），整体文件大小不再限制。
 *
 * 鉴权分两层：
 * 1. 服务端下发命令时附带内存租约（taskId + lease），没有租约不允许上传；
 * 2. 设备长期 Ed25519 私钥对每一片 body 的 SHA-256 签名。
 *
 * 租约/任务只在服务端内存里。服务端重启后旧 taskId 查不到，客户端收到 410 必须停止，
 * 重新发起命令后使用新的 uploadId 从 0 上传，不能拿旧 offset 续传。
 */
object MediaUploader {

    private const val CHUNK = 2 * 1024 * 1024

    data class UploadLease(val taskId: String, val token: String, val action: String)

    private class LeaseRejected(message: String) : Exception(message)
    private class OffsetMismatch(val received: Long, message: String) : Exception(message)

    class UploadTaskExpiredException(message: String) : Exception(message)

    /** 从服务端命令参数里取租约；没有租约就是默认拒绝。 */
    fun leaseFrom(args: JSONObject, action: String): UploadLease? {
        val taskId = args.optString("_taskId").trim()
        val token = args.optString("_lease").trim()
        if (taskId.isEmpty() || token.isEmpty()) return null
        return UploadLease(taskId, token, action)
    }

    fun upload(
        c: AgentClient, bytes: ByteArray, name: String, kind: String, source: String, ext: String,
        lease: UploadLease?,
    ): JSONObject {
        val l = requireLease(lease)
        val uploadId = UUID.randomUUID().toString()
        if (bytes.isEmpty()) return postChunkWithRetry(c, l, uploadId, 0, ByteArray(0), false, true, name, kind, source, ext)
        var off = 0
        while (off < bytes.size) {
            val end = minOf(off + CHUNK, bytes.size)
            val finish = end >= bytes.size
            val part = bytes.copyOfRange(off, end)
            if (off > 0 && off % (10 * 1024 * 1024) < CHUNK) {
                Diag.log("[媒体] 上传中 $name ${off / 1024}KB/${bytes.size / 1024}KB")
            }
            try {
                val res = postChunkWithRetry(c, l, uploadId, off.toLong(), part, off > 0, finish, name, kind, source, ext)
                if (finish) return res
            } catch (e: OffsetMismatch) {
                // 服务端已经收到了一部分（例如响应丢失）；跳到它确认的 offset 继续。
                if (e.received < 0 || e.received > bytes.size) {
                    throw IllegalStateException("服务端上传进度异常：${e.received}")
                }
                off = e.received.toInt()
                continue
            }
            off = end
        }
        return postChunkWithRetry(c, l, uploadId, off.toLong(), ByteArray(0), true, true, name, kind, source, ext)
    }

    /**
     * 从磁盘文件分片上传，避免把整段视频读进内存。
     * uploadId 可由调用方固定（设备录音整轮重试复用同一 ID）：
     * 服务端已收到的分片以 409 received 回告，客户端跳过已收部分续传，
     * 不重复追加；任务已完成/失效时抛 UploadTaskExpiredException，
     * 调用方先向服务端核对是否已落盘再决定删本地还是换新任务重试。
     */
    fun uploadFile(
        c: AgentClient, file: File, name: String, kind: String, source: String, ext: String,
        lease: UploadLease?, uploadId: String = UUID.randomUUID().toString(),
    ): JSONObject {
        val l = requireLease(lease)
        val total = file.length()
        if (total <= 0) return postChunkWithRetry(c, l, uploadId, 0, ByteArray(0), false, true, name, kind, source, ext)
        var off = 0L
        var input = file.inputStream()
        try {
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
                try {
                    val res = postChunkWithRetry(c, l, uploadId, off, part, off > 0, finish, name, kind, source, ext)
                    if (finish) return res
                    off += read
                } catch (e: OffsetMismatch) {
                    if (e.received < 0 || e.received > total) {
                        throw IllegalStateException("服务端上传进度异常：${e.received}")
                    }
                    if (e.received < off) {
                        throw IllegalStateException("服务端上传进度回退：${e.received} < $off")
                    }
                    // 本片已从 input 读出（流位置在 off+read），不能再按
                    // received-off 跳过，否则多跳一片、后续字节整体错位。
                    // 重开文件定位到服务端已接收 offset 再续传。
                    input.close()
                    input = file.inputStream()
                    skipFully(input, e.received)
                    off = e.received
                }
            }
        } finally {
            try { input.close() } catch (_: Exception) {}
        }
        return postChunkWithRetry(c, l, uploadId, off, ByteArray(0), true, true, name, kind, source, ext)
    }

    private fun requireLease(lease: UploadLease?): UploadLease =
        lease ?: throw IllegalStateException("服务端未下发上传任务，已拒绝上传")

    private fun skipFully(input: java.io.InputStream, n: Long) {
        var left = n
        while (left > 0) {
            val skipped = input.skip(left)
            if (skipped > 0) {
                left -= skipped
            } else if (input.read() >= 0) {
                left--
            } else {
                throw IOException("文件读取提前结束")
            }
        }
    }

    private fun postChunkWithRetry(
        c: AgentClient, initialLease: UploadLease, uploadId: String, offset: Long, bytes: ByteArray,
        append: Boolean, finish: Boolean, name: String, kind: String, source: String, ext: String,
    ): JSONObject {
        var lease = initialLease
        var attempt = 0
        while (true) {
            try {
                return postChunk(c, lease, uploadId, offset, bytes, append, finish, name, kind, source, ext)
            } catch (e: LeaseRejected) {
                // 租约过期但任务还在内存：换一张新租约后重试同一片。
                // 任务不在（服务端重启/被撤销）：claim 返回 410，必须重新发起任务。
                val token = c.claimMediaLease(lease.taskId, lease.action)
                    ?: throw UploadTaskExpiredException("上传任务已失效（服务端可能重启），请重新发起")
                lease = lease.copy(token = token)
                if (++attempt > 2) throw UploadTaskExpiredException("上传租约续期失败，请重新发起")
            } catch (e: IOException) {
                if (++attempt > 3) throw e
                try { Thread.sleep(1000L * attempt) } catch (_: InterruptedException) { Thread.currentThread().interrupt(); throw e }
            }
        }
    }

    private fun postChunk(
        c: AgentClient, lease: UploadLease, uploadId: String, offset: Long, bytes: ByteArray,
        append: Boolean, finish: Boolean, name: String, kind: String, source: String, ext: String,
    ): JSONObject {
        val digest = MessageDigest.getInstance("SHA-256").digest(bytes)
        // 签名必须覆盖设备、任务、uploadId、offset、追加/结束标记和 body 摘要；
        // 只签 body 会让中途篡改 offset/finish 成为可能。
        val payload = "bbcast-media-v2\n" + c.deviceId() + "\n" + lease.taskId + "\n" + uploadId + "\n" +
            lease.action + "\n" + offset + "\n" + (if (append) "1" else "0") + "\n" +
            (if (finish) "1" else "0") + "\n" + Base64.encodeToString(digest, Base64.NO_WRAP)
        val sig = c.sign(payload.toByteArray())
        val url = c.serverBaseUrl() + "/api/media/device/chunk?upload=" + URLEncoder.encode(uploadId, "UTF-8") +
            "&offset=" + offset +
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
            .header("X-BB-Lease", lease.token)
            .header("X-BB-Action", lease.action)
            .post(bytes.toRequestBody("application/octet-stream".toMediaType()))
            .build()
        val http = c.httpClient().newBuilder()
            .writeTimeout(180, TimeUnit.SECONDS)
            .readTimeout(180, TimeUnit.SECONDS)
            .build()
        try {
            http.newCall(req).execute().use { resp ->
                val txt = resp.body?.string().orEmpty()
                if (resp.code == 401 || resp.code == 403 || resp.code == 410) {
                    throw LeaseRejected(HttpErr.message(resp.code, txt))
                }
                if (resp.code == 409) {
                    val received = runCatching { JSONObject(txt).optLong("received", -1) }.getOrDefault(-1)
                    if (received >= 0) throw OffsetMismatch(received, "offset mismatch")
                }
                if (!resp.isSuccessful) throw IllegalStateException("上传媒体失败：${HttpErr.message(resp.code, txt)}")
                if (finish) Diag.log("[媒体] 已上传 $name（$source/$kind）")
                return JSONObject(txt)
            }
        } catch (e: LeaseRejected) {
            throw e
        } catch (e: OffsetMismatch) {
            throw e
        } catch (e: Exception) {
            Diag.log("[媒体] 上传失败 $name（$source）：${e.message}")
            throw e
        }
    }
}