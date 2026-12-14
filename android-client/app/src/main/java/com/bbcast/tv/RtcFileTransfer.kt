package com.bbcast.tv

import android.content.Context
import com.bbcast.tv.rtc.RtcSession
import org.json.JSONObject
import java.io.File
import java.io.BufferedInputStream
import java.io.BufferedOutputStream
import java.io.FileInputStream
import java.io.FileOutputStream
import java.util.UUID
import java.util.concurrent.Executors

/**
 * 文件管理上传/下载的 RTC DataChannel 协议（浏览器优先走 RTC，失败回退服务端中转）。
 *
 * 控制 JSON 与二进制分片同走有序可靠的 `file` 通道，finish 不会越过数据先到：
 * - 上传：浏览器发 file_upload_start{id,dir,name,size} -> 设备回 file_upload_ready，
 *   浏览器发二进制分片，设备每落盘 4MB 回 file_upload_ack{received}（只作进度/看门狗），
 *   浏览器发 file_upload_finish -> 设备校验大小、fsync、原子改名后回 file_upload_done{size}；
 * - 下载：浏览器发 file_download_start{id,path} -> 设备回 file_download_meta{name,size} 后流式发分片，
 *   设备发完回 file_download_done{size}；
 *
 * 背压只靠 DataChannel bufferedAmount：SCTP 本身有序可靠、自带接收窗口流控，
 * 再叠应用 ack 窗口（且 ack 绑对端落盘）等于双重流控，吞吐被 RTT+落盘延迟卡住，
 * 实测比服务端中转慢数倍。不算 SHA-256：DTLS 已逐包做完整性校验，浏览器也只验大小，
 * 热路径上逐片哈希是纯开销。
 * - 任一端失败回 file_error{id,reason}；链路断开/被新连接顶掉时 [reset] 清理临时文件、不留半成品。
 *
 * 安全约束与中转路径一致：文件名 basename 校验、目标目录 canonical、同目录临时文件原子改名、
 * 下载要求所有文件访问权限。同一时间只允许一个传输（浏览器串行发起）。
 */
class RtcFileTransfer(private val ctx: Context) {
    // 文件消息串行处理保序；下载发送另起线程，避免阻塞 ack 处理。
    private val io = Executors.newSingleThreadExecutor { r ->
        Thread(r, "bbcast-rtc-file").apply { isDaemon = true }
    }
    private val lock = Any()

    private var upload: Upload? = null
    private var download: Download? = null

    private class Upload(
        val id: String,
        val target: File,
        val tmp: File,
        val size: Long,
        val fos: FileOutputStream,
    ) {
        val startedAt = System.currentTimeMillis()
        // 缓冲写：逐分片直写 FileOutputStream 每片一次 syscall，大分片+缓冲降低固定开销。
        val out = BufferedOutputStream(fos, BUFFER_BYTES)
        var received = 0L
        var acked = 0L
    }

    private class Download(val id: String, val file: File, val chunkBytes: Int) {
        @Volatile var cancelled = false
        val startedAt = System.currentTimeMillis()
    }

    fun onMessage(text: String?, bytes: ByteArray?) {
        io.execute {
            var msgId = ""
            try {
                if (bytes != null) onUploadChunk(bytes)
                else if (text != null) {
                    val m = JSONObject(text)
                    msgId = m.optString("id")
                    onText(m)
                }
            } catch (e: Exception) {
                val id = msgId.ifEmpty { synchronized(lock) { upload?.id ?: download?.id ?: "" } }
                Diag.log("[文件] RTC 传输失败：${e.message ?: e.javaClass.simpleName}")
                abortLocked()
                if (id.isNotEmpty()) sendError(id, e.message ?: "传输失败")
            }
        }
    }

    /** 链路断开/被顶掉：取消进行中的传输，删除上传临时文件。 */
    fun reset() {
        io.execute {
            val had = synchronized(lock) { upload != null || download != null }
            abortLocked()
            if (had) Diag.log("[文件] RTC 链路断开，传输已取消")
        }
    }

    private fun onText(m: JSONObject) {
        when (m.optString("type")) {
            "file_upload_start" -> startUpload(m)
            "file_upload_finish" -> finishUpload(m.optString("id"))
            "file_download_start" -> startDownload(m)
            // ack 只作进度/看门狗，发送背压靠 bufferedAmount，不再按 ack 窗口阻塞。
            "file_download_ack" -> Unit
            "file_cancel" -> {
                // 浏览器主动取消：停下载/删上传临时文件。ID 对不上（过期取消）不误杀新传输。
                val cid = m.optString("id")
                val cur = synchronized(lock) { upload?.id ?: download?.id }
                if (cur != null && (cid.isEmpty() || cid == cur)) {
                    abortLocked()
                    Diag.log("[文件] RTC 传输已取消")
                }
            }
            else -> Diag.log("[文件] 忽略未知 RTC 文件消息 type=${m.optString("type")}")
        }
    }

    private fun startUpload(m: JSONObject) {
        val id = m.optString("id")
        if (id.isEmpty()) throw IllegalStateException("缺少传输 ID")
        synchronized(lock) {
            if (upload != null || download != null) throw IllegalStateException("已有文件传输进行中")
        }
        val size = m.optLong("size", -1)
        if (size < 0) throw IllegalStateException("文件大小无效")
        // 与下载/列表同门槛：无所有文件访问权限直接明确报错，不裸写临时文件抛 Permission denied，
        // 也不回退中转（中转同一目录同样写不了）。
        DeviceOps.requireAllFilesWrite(ctx)
        val baseName = DeviceOps.safeBaseName(m.optString("name"))
        val targetDir = DeviceOps.uploadTargetDir(m.optString("dir"))
        val target = File(targetDir, baseName)
        val tmp = File(targetDir, ".bbcast-tmp-" + UUID.randomUUID().toString())
        val up = Upload(id, target, tmp, size, DeviceOps.openUploadTmp(tmp))
        synchronized(lock) { upload = up }
        Diag.log("[文件] RTC 上传开始 $target（$size 字节）")
        if (!send(JSONObject().put("type", "file_upload_ready").put("id", id))) {
            abortLocked()
            throw IllegalStateException("RTC 通道已断开")
        }
    }

    private fun onUploadChunk(bytes: ByteArray) {
        val up = synchronized(lock) { upload } ?: throw IllegalStateException("未开始上传就收到数据")
        if (up.received + bytes.size > up.size) throw IllegalStateException("收到数据超过声明大小")
        up.out.write(bytes)
        up.received += bytes.size
        if (up.received - up.acked >= ACK_BYTES || up.received == up.size) {
            up.acked = up.received
            send(JSONObject().put("type", "file_upload_ack").put("id", up.id).put("received", up.received))
        }
    }

    private fun finishUpload(id: String) {
        val up = synchronized(lock) { upload }
        if (up == null || up.id != id) throw IllegalStateException("上传状态不一致")
        if (up.received != up.size) {
            throw IllegalStateException("上传不完整：${up.received}/${up.size} 字节")
        }
        up.out.flush()
        up.fos.fd.sync()
        up.out.close()
        DeviceOps.atomicMove(up.tmp, up.target)
        synchronized(lock) { if (upload === up) upload = null }
        Diag.log("[文件] RTC 上传完成 ${up.target}（${up.received} 字节，${speedText(up.received, up.startedAt)}）")
        send(
            JSONObject().put("type", "file_upload_done").put("id", id)
                .put("size", up.received).put("path", up.target.absolutePath),
        )
    }

    private fun startDownload(m: JSONObject) {
        val id = m.optString("id")
        if (id.isEmpty()) throw IllegalStateException("缺少传输 ID")
        synchronized(lock) {
            if (upload != null || download != null) throw IllegalStateException("已有文件传输进行中")
        }
        DeviceOps.requireAllFiles(ctx)
        val path = m.optString("path")
        if (path.isBlank()) throw IllegalStateException("缺少文件路径")
        val f = File(path)
        if (!f.isFile) throw IllegalStateException("文件不存在")
        // 分片按浏览器协商 maxMessageSize 定（16KB~256KB）：超浏览器上限的消息会被丢弃/抛错，
        // 64KB 小分片则每片固定开销压低吞吐。
        val chunkBytes = m.optInt("chunk", DEFAULT_CHUNK_BYTES).coerceIn(MIN_CHUNK_BYTES, MAX_CHUNK_BYTES)
        val d = Download(id, f, chunkBytes)
        synchronized(lock) { download = d }
        Diag.log("[文件] RTC 下载开始 ${f.absolutePath}（${f.length()} 字节，分片 $chunkBytes）")
        if (!send(
                JSONObject().put("type", "file_download_meta").put("id", id)
                    .put("name", f.name).put("size", f.length()),
            )
        ) {
            abortLocked()
            throw IllegalStateException("RTC 通道已断开")
        }
        Thread({ runDownload(d) }, "bbcast-rtc-file-dl").apply { isDaemon = true }.start()
    }

    private fun runDownload(d: Download) {
        try {
            var sent = 0L
            var sinceCheck = 0L
            // 复用同一缓冲：DataChannel.send 同步拷贝进 native 队列后才返回，
            // 每片新分配 256KB 数组只会喂 GC。尾片用长度参数免 copyOf。
            val buf = ByteArray(d.chunkBytes)
            BufferedInputStream(FileInputStream(d.file), BUFFER_BYTES).use { input ->
                while (true) {
                    if (d.cancelled) return
                    var n = 0
                    while (n < buf.size) {
                        val r = input.read(buf, n, buf.size - n)
                        if (r < 0) break
                        n += r
                    }
                    if (n == 0) break
                    // 背压只看发送缓冲：队列保持深水位 SCTP 拥塞窗口才顶得上去；
                    // 每发 1MB 才查一次 native bufferedAmount，避免逐片 native 调用。
                    // 上限 12MB（libwebrtc 排队上限 16MB 内），等降到 8MB 再续发，不排空。
                    sinceCheck += n
                    if (sinceCheck >= CHECK_BYTES) {
                        sinceCheck = 0
                        while (!d.cancelled && RtcSession.fileBufferedAmount() >= BUFFERED_MAX_BYTES) {
                            Thread.sleep(1)
                        }
                        if (d.cancelled) return
                    }
                    if (!RtcSession.sendFileBytes(buf, n)) throw IllegalStateException("RTC 通道已断开")
                    sent += n
                }
            }
            if (d.cancelled) return
            synchronized(lock) { if (download === d) download = null }
            Diag.log("[文件] RTC 下载完成 ${d.file.absolutePath}（$sent 字节，${speedText(sent, d.startedAt)}）")
            send(
                JSONObject().put("type", "file_download_done").put("id", d.id)
                    .put("size", sent),
            )
        } catch (e: Exception) {
            if (!d.cancelled) {
                Diag.log("[文件] RTC 下载失败：${e.message ?: e.javaClass.simpleName}")
                synchronized(lock) { if (download === d) download = null }
                sendError(d.id, e.message ?: "下载失败")
            }
        }
    }

    private fun abortLocked() {
        val up: Upload?
        val d: Download?
        synchronized(lock) {
            up = upload; upload = null
            d = download; download = null
        }
        d?.cancelled = true
        if (up != null) {
            runCatching { up.out.close() }
            runCatching { up.tmp.delete() }
        }
    }

    private fun speedText(bytes: Long, startedAt: Long): String {
        val sec = (System.currentTimeMillis() - startedAt).coerceAtLeast(1) / 1000.0
        return "%.1f MB/s".format(bytes / sec / 1024 / 1024)
    }

    private fun send(m: JSONObject): Boolean = RtcSession.sendFileText(m.toString())

    private fun sendError(id: String, reason: String) {
        send(JSONObject().put("type", "file_error").put("id", id).put("reason", reason))
    }

    companion object {
        private const val DEFAULT_CHUNK_BYTES = 64 * 1024
        private const val MIN_CHUNK_BYTES = 16 * 1024
        private const val MAX_CHUNK_BYTES = 256 * 1024
        private const val BUFFER_BYTES = 1024 * 1024
        private const val ACK_BYTES = 4L * 1024 * 1024
        private const val CHECK_BYTES = 1024 * 1024L
        private const val BUFFERED_MAX_BYTES = 12L * 1024 * 1024
    }
}
