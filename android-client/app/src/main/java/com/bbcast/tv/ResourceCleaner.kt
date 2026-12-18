package com.bbcast.tv

import android.content.Context
import com.bbcast.tv.rtc.RtcSession
import java.io.File
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

/**
 * 主动资源管理：缓存文件启动清理 + 定期清理，内存缓存空闲释放。
 *
 * 磁盘：只清已知临时文件（制品下载、相机录像、相册/文件/root 中转），
 * 不碰 push/ 待安装包（Pushes 按 WAITING 记录管理）、设备录音待传
 * WAV（服务端确认落盘才删）和未知文件。启动时新进程无活动任务，
 * 已知临时文件全是上次进程被杀的孤儿，直接清；定期清理只清超过
 * 24 小时未修改的，避开进行中的长任务。
 *
 * 内存：无采集/音频/相机/录音/定位/下载/安装活动满 5 分钟后，
 * 释放挂起编码器、WebRTC 工厂、相机帧缓存、语言 Context 与对讲
 * 播放/解码通道；诊断日志、通知、推送记录等功能数据不清理。
 * 不调 System.gc()：ART 自行回收，强行 GC 只添卡顿不降 PSS。
 */
object ResourceCleaner {
    private val tempPrefixes = listOf(
        "artifact-", "bbcast-fetch-", "bbcast-root-fetch-",
        "bbcast-root-read-", "bbcast-root-write-",
    )
    private const val IDLE_RELEASE_MS = 5 * 60_000L
    private const val TEMP_MAX_AGE_MS = 24 * 3600_000L
    private const val LOG_MAX_AGE_MS = 7 * 24 * 3600_000L
    private const val CORRUPT_MAX_AGE_MS = 30 * 24 * 3600_000L

    @Volatile private var started = false
    @Volatile private var lastActiveAt = System.currentTimeMillis()
    @Volatile private var idleReleased = false

    @Synchronized
    fun start(ctx: Context) {
        if (started) return
        started = true
        val app = ctx.applicationContext
        val exec = Executors.newSingleThreadScheduledExecutor { task ->
            Thread(task, "bbcast-resource-cleaner").apply { isDaemon = true }
        }
        exec.execute { cleanDisk(app, startup = true) }
        exec.scheduleWithFixedDelay(
            { cleanDisk(app, startup = false) }, 6, 6, TimeUnit.HOURS,
        )
        exec.scheduleWithFixedDelay(
            { checkIdle() }, 60, 60, TimeUnit.SECONDS,
        )
    }

    private fun isTempFile(name: String): Boolean =
        tempPrefixes.any { name.startsWith(it) } ||
            (name.startsWith("bbcast-") && name.endsWith(".mp4"))

    private fun cleanDisk(ctx: Context, startup: Boolean) {
        val now = System.currentTimeMillis()
        var removed = 0
        var bytes = 0L
        fun sweep(dir: File?, maxAgeMs: Long, match: (String) -> Boolean) {
            dir?.listFiles()?.forEach { f ->
                if (!f.isFile || !match(f.name)) return@forEach
                if (now - f.lastModified() < maxAgeMs) return@forEach
                val size = f.length()
                if (f.delete()) {
                    removed++
                    bytes += size
                }
            }
        }
        // 启动全清已知临时文件；定期只清 24 小时未修改的孤儿。
        sweep(ctx.cacheDir, if (startup) 0 else TEMP_MAX_AGE_MS) { isTempFile(it) }
        // 引擎日志保留一周供排障，超期清理（启动不清，保留崩溃现场）。
        sweep(ctx.externalCacheDir, LOG_MAX_AGE_MS) {
            it == "bbcast_virtual.log" || it == "bbcast_audio.log"
        }
        // 推送记录损坏现场保留 30 天。
        sweep(ctx.filesDir, CORRUPT_MAX_AGE_MS) { it.startsWith("pushes.json.corrupt-") }
        // 录音 sidecar 无对应 WAV 是孤儿标记，直接清；空 WAV（只有
        // 44 字节头、无音频数据）超期清；有效待传 WAV 本体不碰，
        // 服务端确认落盘才由 DeviceRecorder 删除。
        val recDir = File(ctx.filesDir, "recordings")
        recDir.listFiles()?.forEach { f ->
            if (f.isFile && f.name.endsWith(".wav") && f.length() <= 44 &&
                now - f.lastModified() >= if (startup) 0 else TEMP_MAX_AGE_MS
            ) {
                val size = f.length()
                if (f.delete()) {
                    removed++
                    bytes += size
                    File(recDir, f.name + ".json").delete()
                }
            }
            if (f.isFile && f.name.endsWith(".wav.json") &&
                !File(recDir, f.name.removeSuffix(".json")).exists()
            ) {
                val size = f.length()
                if (f.delete()) {
                    removed++
                    bytes += size
                }
            }
        }
        if (removed > 0) {
            Diag.log("[清理] ${if (startup) "启动" else "定期"}清理缓存 $removed 个文件 ${bytes / 1024}KB")
        }
    }

    private fun hasActivity(): Boolean =
        ScreenStreamer.streaming || ScreenCaptureService.capturing ||
            VirtualScreen.active || ScreenShotMode.isRunning() ||
            AudioCapture.isRunning || DeviceRecorder.isRecording ||
            CameraStream.isStreaming() || CameraStream.isRecording() ||
            LocationCapture.active || ArtifactPuller.hasActive() ||
            Pushes.hasActiveWork()

    private fun checkIdle() {
        val now = System.currentTimeMillis()
        if (hasActivity()) {
            lastActiveAt = now
            idleReleased = false
            return
        }
        if (idleReleased || now - lastActiveAt < IDLE_RELEASE_MS) return
        idleReleased = true
        try { ScreenCaptureService.releaseIdleEncoder() } catch (_: Exception) {}
        try { RtcSession.releaseIdle() } catch (_: Exception) {}
        try { CameraStream.clearFrameCache() } catch (_: Exception) {}
        try { AacTalkDecoder.stop() } catch (_: Exception) {}
        try { AudioPlayer.stop() } catch (_: Exception) {}
        try { Lang.clearCache() } catch (_: Exception) {}
        Diag.log("[内存] 空闲释放缓存（编码器/WebRTC/帧缓存/对讲通道）")
    }
}
