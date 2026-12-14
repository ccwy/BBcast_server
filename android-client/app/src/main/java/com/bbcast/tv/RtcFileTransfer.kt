package com.bbcast.tv

import android.content.Context
import com.bbcast.tv.rtc.RtcSession
import org.json.JSONObject
import java.io.File
import java.io.BufferedInputStream
import java.io.BufferedOutputStream
import java.io.FileInputStream
import java.io.FileOutputStream
import java.security.MessageDigest
import java.util.UUID
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicLong

/**
 * 文件管理上传/下载的 RTC DataChannel 协议（浏览器优先走 RTC，失败回退服务端中转）。
 *
 * 控制 JSON 与二进制分片同走有序可靠的 `file` 通道，finish 不会越过数据先到：
 * - 上传：浏览器发 file_upload_start{id,dir,name,size} -> 设备回 file_upload_ready，
 *   浏览器发二进制分片，设备每落盘 1MB 回 file_upload_ack{received} 做 16MB 窗口背压，
 *   浏览器发 file_upload_finish -> 设备校验大小、fsync、原子改名后回 file_upload_done{size,sha256}；
 * - 下载：浏览器发 file_download_start{id,path} -> 设备回 file_download_meta{name,size} 后流式发分片，
 *   浏览器回 file_download_ack{received} 做窗口背压，设备发完回 file_download_done{size,sha256}；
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
        val digest: MessageDigest,
    ) {
        // 缓冲写：逐分片直写 FileOutputStream 每片一次 syscall，大分片+缓冲降低固定开销。
        val out = BufferedOutputStream(fos, BUFFER_BYTES)
        var received = 0L
        var acked = 0L
    }

    private class Download(val id: String, val file: File, val chunkBytes: Int) {
        @Volatile var cancelled = false
        val acked = AtomicLong(0)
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
            "file_download_ack" -> {
                val d = synchronized(lock) { download }
                if (d != null && d.id == m.optString("id")) {
                    d.acked.set(m.optLong("received", 0))
                }
            }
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
        val up = Upload(id, target, tmp, size, DeviceOps.openUploadTmp(tmp), MessageDigest.getInstance("SHA-256"))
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
        up.digest.update(bytes)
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
        val sha = up.digest.digest().joinToString("") { "%02x".format(it) }
        Diag.log("[文件] RTC 上传完成 ${up.target}（${up.received} 字节）")
        send(
            JSONObject().put("type", "file_upload_done").put("id", id)
                .put("size", up.received).put("sha256", sha).put("path", up.target.absolutePath),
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
        Diag.log("[文件] RTC 下载开始 ${f.absolutePath}（${f.length()} 字节）")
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
            val digest = MessageDigest.getInstance("SHA-256")
            var sent = 0L
            BufferedInputStream(FileInputStream(d.file), BUFFER_BYTES).use { input ->
                while (true) {
                    if (d.cancelled) return
                    // 每片新数组直接发送，免去读缓冲再 copyOf 的二次拷贝。
                    val buf = ByteArray(d.chunkBytes)
                    var n = 0
                    while (n < buf.size) {
                        val r = input.read(buf, n, buf.size - n)
                        if (r < 0) break
                        n += r
                    }
                    if (n == 0) break
                    // 窗口背压：未确认字节超 ack 窗口、或 SCTP 发送缓冲超上限就等浏览器落盘确认。
                    // ack 窗口 16MB（RTT 100ms 上限 160MB/s），发送缓冲上限 8MB 防内存膨胀。
                    while (!d.cancelled &&
                        (sent - d.acked.get() >= WINDOW_BYTES ||
                            RtcSession.fileBufferedAmount() >= BUFFERED_MAX_BYTES)
                    ) {
                        Thread.sleep(5)
                    }
                    if (d.cancelled) return
                    val chunk = if (n == buf.size) buf else buf.copyOf(n)
                    if (!RtcSession.sendFileBytes(chunk)) throw IllegalStateException("RTC 通道已断开")
                    digest.update(chunk)
                    sent += n
                }
            }
            if (d.cancelled) return
            synchronized(lock) { if (download === d) download = null }
            val sha = digest.digest().joinToString("") { "%02x".format(it) }
            Diag.log("[文件] RTC 下载完成 ${d.file.absolutePath}（$sent 字节）")
            send(
                JSONObject().put("type", "file_download_done").put("id", d.id)
                    .put("size", sent).put("sha256", sha),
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

    private fun send(m: JSONObject): Boolean = RtcSession.sendFileText(m.toString())

    private fun sendError(id: String, reason: String) {
        send(JSONObject().put("type", "file_error").put("id", id).put("reason", reason))
    }

    companion object {
        private const val DEFAULT_CHUNK_BYTES = 64 * 1024
        private const val MIN_CHUNK_BYTES = 16 * 1024
        private const val MAX_CHUNK_BYTES = 256 * 1024
        private const val BUFFER_BYTES = 256 * 1024
        private const val ACK_BYTES = 1024 * 1024L
        private const val WINDOW_BYTES = 16L * 1024 * 1024
        private const val BUFFERED_MAX_BYTES = 8L * 1024 * 1024
    }
}
