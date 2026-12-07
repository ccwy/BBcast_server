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
 * 每个阶段通过 WebSocket 向服务端回报 push_status，让服务端掌控推送全生命周期。
 * 安装前检查 REQUEST_INSTALL_PACKAGES 权限，缺少时直接回报 FAILED，不浪费带宽下载。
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
        pushId: String = "",
    ) {
        thread {
            // 前置检查：安装权限
            if (!ctx.packageManager.canRequestPackageInstalls()) {
                val reason = "缺少安装权限，请在设置中开启「安装未知来源应用」"
                Diag.log("制品推送失败：$reason ($artifactId)")
                if (pushId.isNotEmpty()) {
                    client.sendPushStatus(pushId, "FAILED", reason)
                }
                return@thread
            }

            // 阶段 1：开始下载
            if (pushId.isNotEmpty()) {
                client.sendPushStatus(pushId, "DOWNLOADING")
            }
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
                    // 阶段 2：下载完成
                    if (pushId.isNotEmpty()) {
                        client.sendPushStatus(pushId, "DOWNLOADED")
                    }
                    // 阶段 3：开始安装
                    if (pushId.isNotEmpty()) {
                        client.sendPushStatus(pushId, "INSTALLING")
                    }
                    Pushes.acceptDownloaded(artifactId, name.ifEmpty { "update.apk" }, "server", tmp)
                    // 阶段 4：安装已交付（实际安装结果由系统 PackageInstaller 异步回调决定）
                    if (pushId.isNotEmpty()) {
                        client.sendPushStatus(pushId, "INSTALLED")
                    }
                }
            } catch (e: Exception) {
                Diag.log("制品下载失败：$e")
                // 阶段 5：失败回报
                if (pushId.isNotEmpty()) {
                    client.sendPushStatus(pushId, "FAILED", e.message)
                }
            }
        }
    }
}
