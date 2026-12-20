package com.bbcast.tv

import android.content.Context
import android.os.Build
import android.util.DisplayMetrics
import android.view.WindowManager
import org.json.JSONObject
import java.io.DataInputStream
import java.io.DataOutputStream
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.security.SecureRandom
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread

/**
 * 虚拟屏客户端：通过本机 ADB 以 shell 身份启动 [com.bbcast.tv.virtual.VirtualEngine]，
 * 由引擎创建独立 VirtualDisplay 并硬件编码 H.264，这里接收编码帧后复用现有 WS 视频链路。
 *
 * 为什么必须走 shell：普通应用只能用 MediaProjection 镜像默认屏幕；要创建可承载其他
 * 应用的独立公共显示，需要 shell/root 才能调用 DisplayManager.createVirtualDisplay。
 */
object VirtualScreen {
    // 每次启动分配一个空闲端口，避免固定 47831 在旧引擎还没完全退出时被占用。
    @Volatile private var port = 0

    @Volatile var active = false
        private set
    @Volatile var displayId = -1
        private set
    /** 最近一次成功创建的虚拟 display。控制 socket 短暂异常时仍可用它给 ADB 注入输入。 */
    @Volatile var inputDisplayId = -1
        private set
    @Volatile var width = 0
        private set
    @Volatile var height = 0
        private set

    private var socket: Socket? = null
    private var appCtx: Context? = null
    private var logPath: String = ""
    private var out: DataOutputStream? = null
    private var reader: Thread? = null
    private var token: String = ""
    @Volatile private var generation = 0
    private var textLatch: CountDownLatch? = null
    private var textOk = false

    /** 是否仍有虚拟 display 可接收输入（不要求控制 socket 当前可用）。 */
    val controlActive: Boolean get() = inputDisplayId > 0

    fun supported(ctx: Context): Boolean =
        Build.VERSION.SDK_INT >= 29 && Adb.isAuthorized(ctx)

    fun status(ctx: Context): String = when {
        active -> ctx.getString(R.string.vs_running, "${width}x${height}")
        Build.VERSION.SDK_INT < 29 -> ctx.getString(R.string.vs_need_android10_short)
        !Adb.isAuthorized(ctx) -> ctx.getString(R.string.vs_need_adb_auth)
        else -> ctx.getString(R.string.vs_available)
    }

    /** 启动虚拟屏；调用前应已停止屏幕采集/看屏。失败抛异常给网页显示原因。 */
    @Synchronized
    fun start(ctx: Context, fps: Int = 30): Boolean {
        stop()
        if (Build.VERSION.SDK_INT < 29) {
            throw IllegalStateException("虚拟屏需要 Android 10 及以上")
        }
        if (!Adb.isAuthorized(ctx)) {
            throw IllegalStateException("虚拟屏需要先在客户端授权 ADB 调试")
        }
        appCtx = ctx.applicationContext
        logPath = EngineLog.path(ctx, "bbcast_virtual.log")
        EngineLog.cleanupLegacy(ctx, "bbcast_virtual.log")
        val spec = screenSpec(ctx)
        val size = spec.first
        val dpi = spec.second
        val f = fps.coerceIn(5, 60)
        token = randomToken()
        port = freePort()
        generation++
        val gen = generation

        Diag.log("[虚拟屏] 启动引擎 ${size.first}x${size.second}@${dpi}dpi ${f}fps port=$port")
        Adb.exec(ctx, startCommand(ctx, size.first, size.second, dpi, f, port))
        // 引擎未监听时重试等待；整轮仍拒绝说明引擎没起来，读引擎日志并重拉一次
        var last: Exception? = null
        for (round in 0..1) {
        if (round == 1) {
            val elog = runCatching { Adb.exec(ctx, "tail -n 20 '$logPath' 2>/dev/null") }.getOrDefault("")
            Diag.log("[虚拟屏] 引擎未就绪，日志：" + elog.trim().takeLast(500).ifEmpty { "无" })
            Diag.log("[虚拟屏] 重新启动引擎")
            killEngine(ctx)
            Adb.exec(ctx, startCommand(ctx, size.first, size.second, dpi, f, port))
        }

        // 注意：引擎端口尚未监听时，connect 会立即返回 ECONNREFUSED（而不是等满 700ms），
        // 所以原 14 次 × 250ms 实际只等 ~3.5s；慢设备上 app_process 起引擎常来不及 → 偶发启动失败。
        // 放宽到最多 ~40 次 × 300ms（约 12s+），给引擎绑定端口留足时间。
        for (i in 0 until 40) {
            if (gen != generation) return false
            // 引擎进程已死就别等满 12 秒：提前进下一轮读日志重拉
            if (i > 0 && i % 10 == 0) {
                val alive = runCatching {
                    Adb.exec(ctx, "pidof bbcast_virtual >/dev/null 2>&1 && echo ALIVE || echo DEAD")
                        .contains("ALIVE")
                }.getOrDefault(true)
                if (!alive) {
                    Diag.log("[虚拟屏] 引擎进程已退出，提前重拉")
                    break
                }
            }
            var probe: Socket? = null
            try {
                val s = Socket()
                probe = s
                s.tcpNoDelay = true
                s.connect(InetSocketAddress("127.0.0.1", port), 700)
                // 引擎可能已经 accept 但还在创建编码器；没有读超时会一直卡住，
                // 导致设备命令线程和网页请求一起挂死。
                s.soTimeout = 1500
                val o = DataOutputStream(s.getOutputStream())
                o.writeByte(0)
                o.writeUTF(token)
                o.flush()
                val input = DataInputStream(s.getInputStream())
                val p = readPacket(input) ?: throw IllegalStateException("虚拟屏引擎没有返回握手")
                if (p.type != 9) throw IllegalStateException("虚拟屏握手类型错误")
                val hello = JSONObject(String(p.data, Charsets.UTF_8))
                displayId = hello.optInt("displayId", -1)
                inputDisplayId = displayId
                width = hello.optInt("width", size.first)
                height = hello.optInt("height", size.second)
                if (displayId <= 0) throw IllegalStateException("虚拟屏创建失败（displayId=$displayId）")
                s.soTimeout = 0
                socket = s
                out = o
                probe = null
                active = true
                reader = thread(name = "bb-virtual-reader", isDaemon = true) { readLoop(input, gen) }
                Diag.log("[虚拟屏] 已就绪 display=${displayId} ${width}x${height}")
                return true
            } catch (e: Exception) {
                last = e
                // 关键：握手失败时 probe 还没有赋给 socket，必须关掉本地连接，
                // 否则引擎的单客户端 accept 会一直被这条半开连接占住，重开必失败。
                try { probe?.close() } catch (_: Exception) {}
                try { socket?.close() } catch (_: Exception) {}
                socket = null
                out = null
                try { Thread.sleep(300) } catch (_: InterruptedException) { Thread.currentThread().interrupt(); break }
            }
        }
        }
        stop()
        killEngine(ctx)
        throw IllegalStateException("虚拟屏启动失败：${last?.message ?: "引擎未响应"}")
    }

    @Synchronized
    fun stop() {
        generation++
        val wasActive = active
        active = false
        displayId = -1
        inputDisplayId = -1
        width = 0
        height = 0
        try { out?.write("QUIT\n".toByteArray()); out?.flush() } catch (_: Exception) {}
        try { socket?.close() } catch (_: Exception) {}
        val r = reader
        socket = null
        out = null
        reader = null
        port = 0
        // 给引擎一点时间执行 shutdown（释放 VirtualDisplay/MediaCodec），
        // 不要立刻 SIGKILL，否则下次启动会遇到编码器资源未释放。
        try { r?.join(800) } catch (_: InterruptedException) {}
        appCtx?.let { EngineLog.removeFallback(it, logPath) }
        if (wasActive) Diag.log("[虚拟屏] 已关闭")
    }

    /**
     * 通过引擎进程（shell 身份）写入文字。引擎用 UiAutomation 只找本虚拟屏上真正获得焦点的
     * 输入框，ACTION_SET_TEXT 支持中文/emoji，不切换默认输入法。
     */
    @Synchronized
    fun text(value: String): Boolean {
        if (!active || value.isEmpty()) return false
        val latch = CountDownLatch(1)
        textLatch = latch
        textOk = false
        val b64 = android.util.Base64.encodeToString(value.toByteArray(Charsets.UTF_8), android.util.Base64.NO_WRAP)
        if (!command("TEXT $b64")) {
            textLatch = null
            return false
        }
        return try {
            latch.await(3000, TimeUnit.MILLISECONDS) && textOk
        } catch (_: InterruptedException) {
            false
        } finally {
            textLatch = null
        }
    }

    fun setFps(fps: Int) = command("FPS ${fps.coerceIn(5, 60)}")

    fun requestKeyFrame() = command("KEYFRAME")

    fun openApp(component: String): Boolean {
        if (!component.matches(Regex("[A-Za-z0-9_.$/]+"))) return false
        return command("LAUNCH $component")
    }

    fun home() = command("HOME")

    fun touchSize(ctx: Context): Pair<Int, Int> =
        if (controlActive && width > 0 && height > 0) width to height else screenSpec(ctx).first

    private fun command(line: String): Boolean {
        if (!active) return false
        return try {
            synchronized(this) {
                out?.write((line + "\n").toByteArray())
                out?.flush()
            }
            true
        } catch (e: Exception) {
            Diag.log("[虚拟屏] 指令失败：${e.javaClass.simpleName}: ${e.message}")
            false
        }
    }

    private fun readLoop(input: DataInputStream, gen: Int) {
        try {
            while (active && gen == generation) {
                val p = readPacket(input) ?: break
                when (p.type) {
                    3 -> {
                        val cfg = JSONObject(String(p.data, Charsets.UTF_8))
                        val codec = cfg.optString("codec", "avc1.42E01F")
                        val sps = cfg.optString("sps", "")
                        ScreenStreamer.setConfig(codec, sps)
                    }
                    10 -> try {
                        val j = JSONObject(String(p.data, Charsets.UTF_8))
                        if (j.optString("cmd") == "text" && j.has("ok")) {
                            textOk = j.optBoolean("ok", false)
                            textLatch?.countDown()
                        }
                    } catch (_: Exception) {}
                    8 -> Diag.log("[虚拟屏] " + String(p.data, Charsets.UTF_8))
                    1 -> try {
                        ScreenStreamer.emit(p.data, (p.flags and 1) != 0)
                    } catch (e: Exception) {
                        // 编码帧发送失败不能结束控制 socket；否则虚拟屏还在，点击却报未连接。
                        Diag.log("[虚拟屏] 帧发送失败：${e.message}")
                    }
                }
            }
        } catch (e: Exception) {
            if (active) Diag.log("[虚拟屏] 读取结束：${e.message}")
        } finally {
            if (gen == generation && active) {
                Diag.log("[虚拟屏] 引擎已断开")
                active = false
                // 故意保留 inputDisplayId/width/height：控制 socket 先断、display 还在时，
                // 网页触控仍可通过 ADB -d 注入；真正 stop() 时才清空。
                ScreenStreamer.onVirtualEnded()
            }
        }
    }

    private data class Packet(val type: Int, val flags: Int, val data: ByteArray)

    private fun readPacket(input: DataInputStream): Packet? {
        val type = try { input.readUnsignedByte() } catch (_: Exception) { return null }
        val flags = input.readUnsignedByte()
        val len = input.readInt()
        if (len < 0 || len > 4 * 1024 * 1024) throw IllegalStateException("虚拟屏帧长度异常：$len")
        val data = ByteArray(len)
        input.readFully(data)
        return Packet(type, flags, data)
    }

    /**
     * 虚拟屏尺寸/密度必须成比例缩放：
     * 1080x2400@420dpi 是 411x914dp；如果只把分辨率压到 720x1600 却仍用 420dpi，
     * 逻辑尺寸会变成 274x609dp，应用会被整体放大、挤成一团，投到网页舞台就是“没缩放对”。
     * 因此这里保持设备当前横竖方向，按长边上限等比缩分辨率，并把 dpi 同比例缩小。
     */
    private fun screenSpec(ctx: Context): Pair<Pair<Int, Int>, Int> {
        val wm = ctx.getSystemService(WindowManager::class.java)
        val bounds = if (Build.VERSION.SDK_INT >= 30) wm.maximumWindowMetrics.bounds
        else {
            val p = android.graphics.Point()
            @Suppress("DEPRECATION")
            wm.defaultDisplay.getRealSize(p)
            android.graphics.Rect(0, 0, p.x, p.y)
        }
        var w = bounds.width().coerceAtLeast(320)
        var h = bounds.height().coerceAtLeast(320)
        val baseDpi = ctx.resources.displayMetrics.densityDpi.coerceIn(120, 640)
        val maxSide = 1600
        var scale = 1f
        if (maxOf(w, h) > maxSide) scale = maxSide.toFloat() / maxOf(w, h)
        w = ((w * scale).toInt() / 2) * 2
        h = ((h * scale).toInt() / 2) * 2
        val dpi = (baseDpi * scale).toInt().coerceIn(120, 640)
        return (w.coerceAtLeast(320) to h.coerceAtLeast(320)) to dpi
    }

    private fun freePort(): Int =
        ServerSocket(0, 1, InetAddress.getByName("127.0.0.1")).use { it.localPort }

    private fun killEngine(ctx: Context) {
        runCatching {
            Adb.exec(ctx, "for p in \$(pidof bbcast_virtual 2>/dev/null); do kill -9 \$p 2>/dev/null; done")
        }
    }

    private fun randomToken(): String {
        val bytes = ByteArray(16)
        SecureRandom().nextBytes(bytes)
        return bytes.joinToString("") { "%02x".format(it.toInt() and 0xff) }
    }

    private fun startCommand(ctx: Context, w: Int, h: Int, dpi: Int, fps: Int, port: Int): String {
        val apk = ctx.applicationInfo.sourceDir.replace("'", "'\\''")
        val uid = ctx.applicationInfo.uid
        val pkg = ctx.packageName
        val main = "com.bbcast.tv.virtual.VirtualEngine"
        val inner = "CLASSPATH='$apk' app_process /system/bin --nice-name=bbcast_virtual $main $uid $w $h $dpi '$token' '$pkg' $fps $port"
        // 先等旧引擎收到 QUIT 后自行退出；超过 4 秒才强杀，避免刚启动就被 SIGKILL
        // 导致 VirtualDisplay/MediaCodec 资源没释放。再等进程真正消失后启动新引擎。
        return "i=0; while pidof bbcast_virtual >/dev/null 2>&1 && [ \$i -lt 4 ]; do sleep 1; i=\$((i+1)); done; " +
            "for p in \$(pidof bbcast_virtual 2>/dev/null); do kill \$p 2>/dev/null; done; " +
            "i=0; while pidof bbcast_virtual >/dev/null 2>&1 && [ \$i -lt 3 ]; do sleep 1; i=\$((i+1)); done; " +
            "for p in \$(pidof bbcast_virtual 2>/dev/null); do kill -9 \$p 2>/dev/null; done; " +
            "(setsid sh -c \"echo virtual-engine-start; $inner\" </dev/null >'$logPath' 2>&1 &); " +
            "sleep 0.6; pidof bbcast_virtual || true"
    }
}
