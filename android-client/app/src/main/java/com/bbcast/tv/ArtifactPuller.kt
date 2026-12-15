package com.bbcast.tv

import android.content.Context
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
        silent: Boolean = false,
    ) {
        thread {
            // 前置检查：安装权限（静默安装走 root/系统权限，不依赖「安装未知来源应用」开关；
            // 设备有 root 时自动静默，同样不要求该开关）
            if (!silent && !Pushes.rootMayBeAvailable() && !ctx.packageManager.canRequestPackageInstalls()) {
                val reason = "缺少安装权限，请在设置中开启「安装未知来源应用」"
                Diag.log("制品推送失败：$reason ($artifactId)")
                if (pushId.isNotEmpty()) {
                    client.sendPushStatus(pushId, "FAILED", reason)
                }
                return@thread
            }

            // 阶段 1：开始下载
            Diag.log("[推送] 开始下载 $name（预期 ${size / 1024}KB）")
            if (pushId.isNotEmpty()) {
                client.sendPushStatus(pushId, "DOWNLOADING")
            }
            try {
                val (ts, sig) = client.dlAuth(artifactId)
                val req = Request.Builder()
                    .url(baseUrl.trimEnd('/') + url)
                    .header("X-BB-Device", deviceId)
                    .header("X-BB-Ts", ts)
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
                            var loaded = 0L
                            var lastReportAt = System.currentTimeMillis()
                            var lastReportBytes = 0L
                            while (true) {
                                val n = input.read(buf)
                                if (n < 0) break
                                md.update(buf, 0, n)
                                out.write(buf, 0, n)
                                loaded += n
                                // 每 500ms 回报已下载字节与实时速度，网页状态跟着变。
                                val now = System.currentTimeMillis()
                                if (pushId.isNotEmpty() && now - lastReportAt >= 500) {
                                    val speed = (loaded - lastReportBytes) * 1000 / (now - lastReportAt)
                                    client.sendPushProgress(pushId, loaded, speed)
                                    lastReportAt = now
                                    lastReportBytes = loaded
                                }
                            }
                            if (pushId.isNotEmpty() && loaded > 0) {
                                client.sendPushProgress(pushId, loaded, 0)
                            }
                        }
                    }
                    val got = md.digest().joinToString("") { "%02x".format(it) }
                    if (!got.equals(sha256, ignoreCase = true)) {
                        tmp.delete()
                        throw IOException("sha256 不一致：$got != $sha256")
                    }
                    Diag.log("[推送] 下载完成且 sha256 校验通过：$name（${tmp.length() / 1024}KB）")
                    // 阶段 2：下载完成
                    if (pushId.isNotEmpty()) {
                        client.sendPushStatus(pushId, "DOWNLOADED")
                    }
                    // 记录 id 与服务端推送 id 保持一致，安装阶段与真实结果由 Pushes 通过 reporter 回报
                    try {
                        Pushes.acceptDownloaded(pushId.ifEmpty { artifactId }, name.ifEmpty { "update.apk" }, "server", tmp, silent)
                    } finally {
                        tmp.delete()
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
