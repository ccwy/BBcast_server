package com.bbcast.tv

import android.content.Context
import android.util.Base64
import okhttp3.Request
import java.io.File
import java.io.IOException
import java.security.MessageDigest
import kotlin.concurrent.thread

/**
 * 收到 `{t:"artifact"}` 后按 /dl/{id} 拉取制品：校验 sha256 通过后交给 Pushes 安装。
 * 下载与校验都在后台线程，不阻塞 WebSocket 读循环。
 */
object ArtifactPuller {
    fun pull(
        ctx: Context,
        client: AgentClient,
        baseUrl: String,
        deviceId: String,
        artifactId: String,
        url: String,
        sha256: String,
        size: Long,
        name: String,
    ) {
        thread {
            try {
                val sig = Base64.encodeToString(client.sign(artifactId.toByteArray()), Base64.NO_WRAP)
                val req = Request.Builder()
                    .url(baseUrl.trimEnd('/') + url)
                    .header("X-BB-Device", deviceId)
                    .header("X-BB-Sig", sig)
                    .build()
                client.httpClient().newCall(req).execute().use { resp ->
                    if (!resp.isSuccessful) throw IOException("HTTP ${resp.code}")
                    val body = resp.body ?: throw IOException("empty body")
                    val tmp = File.createTempFile("artifact-", ".apk", ctx.cacheDir)
                    val md = MessageDigest.getInstance("SHA-256")
                    body.byteStream().use { input ->
                        tmp.outputStream().use { out ->
                            val buf = ByteArray(256 * 1024)
                            while (true) {
                                val n = input.read(buf)
                                if (n < 0) break
                                md.update(buf, 0, n)
                                out.write(buf, 0, n)
                            }
                        }
                    }
                    val got = md.digest().joinToString("") { "%02x".format(it) }
                    if (!got.equals(sha256, ignoreCase = true)) {
                        tmp.delete()
                        throw IOException("sha256 不一致：$got != $sha256")
                    }
                    Diag.log("制品下载完成：$name ($artifactId)")
                    Pushes.acceptDownloaded(name.ifEmpty { "update.apk" }, "server", tmp)
                }
            } catch (e: Exception) {
                Diag.log("制品下载失败：$e")
            }
        }
    }
}
