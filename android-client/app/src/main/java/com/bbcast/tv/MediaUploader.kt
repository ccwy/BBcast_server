package com.bbcast.tv

import android.util.Base64
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody.Companion.asRequestBody
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject
import java.net.URLEncoder
import java.security.MessageDigest
import java.util.concurrent.TimeUnit

/**
 * 把设备上的媒体（相机照片/录像、相册按需抓取）直传到中心服务端媒体库。
 * 鉴权：用设备长期 Ed25519 私钥对 body 的 SHA-256 签名（与 /dl 下载鉴权同源，无需登录态）。
 */
object MediaUploader {

    fun upload(c: AgentClient, bytes: ByteArray, name: String, kind: String, source: String, ext: String): JSONObject {
        val digest = MessageDigest.getInstance("SHA-256").digest(bytes)
        return post(c, digest, name, kind, source, ext, bytes.toRequestBody("application/octet-stream".toMediaType()))
    }

    /** 从磁盘文件流式上传，避免把整段视频读进内存。 */
    fun uploadFile(c: AgentClient, file: java.io.File, name: String, kind: String, source: String, ext: String): JSONObject {
        val md = MessageDigest.getInstance("SHA-256")
        file.inputStream().use { input ->
            val buf = ByteArray(256 * 1024)
            while (true) {
                val n = input.read(buf)
                if (n <= 0) break
                md.update(buf, 0, n)
            }
        }
        return post(c, md.digest(), name, kind, source, ext, file.asRequestBody("application/octet-stream".toMediaType()))
    }

    private fun post(
        c: AgentClient, digest: ByteArray, name: String, kind: String, source: String, ext: String,
        body: okhttp3.RequestBody,
    ): JSONObject {
        val sig = c.sign(digest)
        val safeName = URLEncoder.encode(name, "UTF-8")
        val url = c.serverBaseUrl() + "/api/media/device?name=" + safeName +
            "&kind=" + URLEncoder.encode(kind, "UTF-8") +
            "&source=" + URLEncoder.encode(source, "UTF-8") +
            "&ext=" + URLEncoder.encode(ext, "UTF-8")
        val req = Request.Builder()
            .url(url)
            .header("X-BB-Device", c.deviceId())
            .header("X-BB-Sig", Base64.encodeToString(sig, Base64.NO_WRAP))
            .post(body)
            .build()
        val http = c.httpClient().newBuilder()
            .writeTimeout(600, TimeUnit.SECONDS)
            .readTimeout(600, TimeUnit.SECONDS)
            .build()
        try {
            http.newCall(req).execute().use { resp ->
                val txt = resp.body?.string().orEmpty()
                if (!resp.isSuccessful) throw IllegalStateException("上传媒体失败 HTTP ${resp.code}: $txt")
                Diag.log("[媒体] 已上传 $name（$source/$kind）")
                return JSONObject(txt)
            }
        } catch (e: Exception) {
            Diag.log("[媒体] 上传失败 $name（$source）：${e.message}")
            throw e
        }
    }
}
