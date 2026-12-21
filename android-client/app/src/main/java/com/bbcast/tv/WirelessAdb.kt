package com.bbcast.tv

import android.annotation.SuppressLint
import android.content.Context
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.net.ssl.SSLSockets
import android.os.Build
import android.provider.Settings
import dadb.AdbKeyPair
import dadb.AdbShellPacket
import dadb.AdbShellStream
import dadb.Dadb
import moe.shizuku.manager.adb.PairingContext
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.Closeable
import java.io.DataInputStream
import java.io.DataOutputStream
import java.io.File
import java.io.EOFException
import java.io.IOException
import java.math.BigInteger
import java.net.InetSocketAddress
import java.net.Socket
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.Principal
import java.security.PrivateKey
import java.security.Signature
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.interfaces.RSAPrivateCrtKey
import java.security.interfaces.RSAPublicKey
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.RSAPublicKeySpec
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLEngine
import javax.net.ssl.SSLException
import javax.net.ssl.SSLSocket
import javax.net.ssl.X509ExtendedKeyManager
import javax.net.ssl.X509TrustManager

/** 一次 ADB shell 命令的结果；exitCode 为远端 shell 的退出码。 */
internal data class AdbShellResult(val exitCode: Int, val output: String)

/** 经典 ADB / 无线 TLS ADB 的统一接口，Adb 只依赖这一层。 */
internal interface AdbTransport : Closeable {
    fun shell(command: String): AdbShellResult
    fun shellBytes(command: String): ByteArray
    fun openShell(command: String): AdbShellSink
    /** 流式喂 stdin 执行命令（pm install -S 静默安装）：边喂边收输出，
     *  cancelled 为真时中止并抛 IOException。退出码非 0 不抛，调用方看输出判定。
     *  onProgress(已喂字节, 已收输出字节) 供调用方无进展看门狗判定停滞。 */
    fun shellStdin(command: String, input: java.io.InputStream, cancelled: () -> Boolean,
                   onProgress: (Long, Long) -> Unit = { _, _ -> }): AdbShellResult
    /** 可靠安装：先把 APK 落到 shell 可读的临时文件，再经 PackageInstaller
     *  session（install-create/write/commit）从临时文件写入系统 staging。
     *  不用 pm install -S stdin 直喂——实测自身升级时 shell stdin 流停滞；
     *  也不直装临时文件路径——安卓14模拟器实测 pm install /data/local/tmp
     *  报 INSTALL_FAILED_MEDIA_UNAVAILABLE: Failed to restorecon，session
     *  staging 由安装服务建文件、上下文正确。onProgress(已落字节, 输出字节)。 */
    fun installFile(file: java.io.File, cancelled: () -> Boolean,
                    onProgress: (Long, Long) -> Unit = { _, _ -> }): AdbShellResult
    fun supportsFeature(feature: String): Boolean
}

/** Mouse 拖拽用的长连接 shell；经典通道和无线通道各自实现。 */
interface AdbShellSink : Closeable {
    fun write(text: String)
}

internal class AdbCommandException(val exitCode: Int, message: String) : IOException(message)

internal class WirelessAuthException(message: String, cause: Throwable? = null) : IOException(message, cause)

/**
 * Android 12+ 无线调试：mDNS 发现配对/连接端口，TLS + SPAKE2+ 配对，STLS 升级后执行 ADB shell。
 * 原生 SPAKE2+ 来自 Shizuku 的 adb_pairing.cpp（Apache-2.0），随 APK 打包为 libadb.so。
 */
internal object WirelessAdb {
    private const val PREF = "adb_permission"
    private const val KEY_PAIRED = "wireless_paired"
    private const val KEY_HOST = "wireless_host"
    private const val KEY_PORT = "wireless_port"
    private const val KEY_ENDPOINT_VER = "wireless_endpoint_ver"
    private const val PAIRING_SERVICE = "_adb-tls-pairing._tcp"
    private const val CONNECT_SERVICE = "_adb-tls-connect._tcp"

    fun supported(): Boolean = Build.VERSION.SDK_INT >= Build.VERSION_CODES.S

    fun isWirelessDebuggingEnabled(ctx: Context): Boolean = runCatching {
        Settings.Global.getInt(ctx.contentResolver, "adb_wifi_enabled", 0) == 1
    }.getOrDefault(false)

    /** 是否有 Wi-Fi 网络。Android 的无线调试只通过 Wi-Fi 提供，纯有线设备不会出现配对码。 */
    fun hasWifi(ctx: Context): Boolean = runCatching {
        val cm = ctx.getSystemService(ConnectivityManager::class.java) ?: return false
        cm.allNetworks.any { n ->
            cm.getNetworkCapabilities(n)?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true
        }
    }.getOrDefault(false)

    fun isPaired(ctx: Context): Boolean {
        if (!supported()) return false
        val p = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)
        return p.getBoolean(KEY_PAIRED, false) &&
            File(ctx.filesDir, "adbkey").isFile &&
            File(ctx.filesDir, "adbkey.pub").isFile
    }

    /**
     * 旧版 pair() 把配对端口误存进连接端口字段，与合法连接端口无法区分。
     * 无版本标记的存量地址一律清掉（只清地址、保留已配对），下次重新发现连接端口；
     * remember() 写入的地址带版本标记，不受影响。
     */
    private fun migrateLegacyEndpoint(ctx: Context) {
        val p = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)
        if (p.getInt(KEY_ENDPOINT_VER, 0) >= 2) return
        p.edit().remove(KEY_HOST).remove(KEY_PORT).putInt(KEY_ENDPOINT_VER, 2).apply()
    }

    fun savedHost(ctx: Context): String {
        migrateLegacyEndpoint(ctx)
        return ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY_HOST, "127.0.0.1") ?: "127.0.0.1"
    }

    fun savedPort(ctx: Context): Int {
        migrateLegacyEndpoint(ctx)
        return ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getInt(KEY_PORT, 0)
    }

    fun remember(ctx: Context, host: String, port: Int) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit()
            .putString(KEY_HOST, host)
            .putInt(KEY_PORT, port)
            .putInt(KEY_ENDPOINT_VER, 2)
            .putBoolean(KEY_PAIRED, true)
            .apply()
    }

    /** 只清连接地址、保留配对：端口轮换后重新发现，不必重新配对。认证被拒走 forget()。 */
    fun clearEndpoint(ctx: Context) {
        val p = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)
        if (!p.contains(KEY_HOST) && !p.contains(KEY_PORT)) return
        Diag.log("[ADB] 已清除无线连接地址（配对保留），下次重新发现端口")
        p.edit().remove(KEY_HOST).remove(KEY_PORT).apply()
    }

    /** 只记已配对，不写连接地址：配对端口与连接端口是两个随机端口，混存会让后续连接一直打配对端口。 */
    fun markPaired(ctx: Context) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit()
            .putBoolean(KEY_PAIRED, true)
            .apply()
    }

    fun forget(ctx: Context) {
        Diag.log("[ADB] 已清除无线配对记录")
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit()
            .remove(KEY_PAIRED).remove(KEY_HOST).remove(KEY_PORT).apply()
    }

    @android.annotation.TargetApi(Build.VERSION_CODES.S)
    fun discoverPairing(ctx: Context, timeoutMs: Long = 8_000): Endpoint? =
        discover(ctx, PAIRING_SERVICE, timeoutMs)

    /**
     * 发现本机无线调试连接端口。端口每次开关无线调试/重启/换 WiFi 都随机变，保存的旧端口必然过期。
     * 顺序：adbd 写的 service.adb.tls.port 属性（本机确切端口，先 TCP 验活防残留值）→
     * mDNS _adb-tls-connect（只认本机 IP，局域网里其他设备的无线调试不能误连，
     * 误连认证失败还会清掉自己的配对记录）。Settings 里没有现成的端口键，不要再猜。
     */
    @android.annotation.TargetApi(Build.VERSION_CODES.S)
    fun discoverConnect(ctx: Context, timeoutMs: Long = 3_000): Endpoint? {
        val propPort = tlsPortProperty()
        if (propPort > 0 && tcpConnectable("127.0.0.1", propPort)) {
            return Endpoint("127.0.0.1", propPort)
        }
        // fail-closed：本机 IP 枚举不到时只认回环，绝不放行局域网其他设备的无线调试，
        // 误连认证失败会污染自己的授权/配对状态。
        val own = ownIps(ctx)
        return discover(ctx, CONNECT_SERVICE, timeoutMs) { host -> host in own }
    }

    /** adbd 启动 TLS 服务时写的端口属性；普通 App 可能被 SELinux 挡住读不到，读不到返回 0 走 mDNS。 */
    private fun tlsPortProperty(): Int = runCatching {
        val cls = Class.forName("android.os.SystemProperties")
        cls.getMethod("getInt", String::class.java, Int::class.javaPrimitiveType)
            .invoke(null, "service.adb.tls.port", 0) as Int
    }.getOrDefault(0)

    private fun tcpConnectable(host: String, port: Int): Boolean = runCatching {
        Socket().use { it.connect(InetSocketAddress(host, port), 800) }
        true
    }.getOrDefault(false)

    /** 本机各网卡 IP，用于过滤 mDNS 里其他设备的无线调试服务。 */
    private fun ownIps(ctx: Context): Set<String> {
        val ips = mutableSetOf("127.0.0.1", "::1")
        runCatching {
            val cm = ctx.getSystemService(ConnectivityManager::class.java) ?: return@runCatching
            for (n in cm.allNetworks) {
                cm.getLinkProperties(n)?.linkAddresses?.forEach { la ->
                    la.address?.hostAddress?.substringBefore('%')?.let { ips.add(it) }
                }
            }
        }
        return ips
    }

    @android.annotation.TargetApi(Build.VERSION_CODES.S)
    private fun discover(
        ctx: Context,
        type: String,
        timeoutMs: Long,
        hostFilter: (String) -> Boolean = { true },
    ): Endpoint? {
        val nsd = ctx.getSystemService(NsdManager::class.java) ?: return null
        val latch = CountDownLatch(1)
        val result = java.util.concurrent.atomic.AtomicReference<Endpoint?>()
        val listener = object : NsdManager.DiscoveryListener {
            override fun onDiscoveryStarted(serviceType: String?) {}
            override fun onStartDiscoveryFailed(serviceType: String?, errorCode: Int) { latch.countDown() }
            override fun onStopDiscoveryFailed(serviceType: String?, errorCode: Int) {}
            override fun onDiscoveryStopped(serviceType: String?) {}
            override fun onServiceLost(serviceInfo: NsdServiceInfo?) {}
            override fun onServiceFound(serviceInfo: NsdServiceInfo?) {
                if (serviceInfo == null || result.get() != null) return
                runCatching {
                    nsd.resolveService(serviceInfo, object : NsdManager.ResolveListener {
                        override fun onResolveFailed(serviceInfo: NsdServiceInfo?, errorCode: Int) {}
                        override fun onServiceResolved(info: NsdServiceInfo?) {
                            if (info == null || info.port <= 0) return
                            val host = info.host?.hostAddress?.substringBefore('%') ?: return
                            if (!hostFilter(host)) return
                            if (result.compareAndSet(null, Endpoint(host, info.port))) latch.countDown()
                        }
                    })
                }
            }
        }
        return try {
            nsd.discoverServices(type, NsdManager.PROTOCOL_DNS_SD, listener)
            latch.await(timeoutMs, TimeUnit.MILLISECONDS)
            result.get()
        } catch (_: Exception) {
            null
        } finally {
            runCatching { nsd.stopServiceDiscovery(listener) }
        }
    }

    @android.annotation.TargetApi(Build.VERSION_CODES.S)
    fun pair(ctx: Context, code: String): Boolean {
        val endpoint = discoverPairing(ctx)
            ?: throw IOException(ctx.getString(R.string.adb_wireless_pair_service_missing))
        val key = AdbTlsKey.load(ctx)
        // adbd 的配对服务通常监听所有网卡；优先用 mDNS 解析出的地址，失败再试回环地址
        for (host in listOf(endpoint.host, "127.0.0.1").distinct()) {
            val ok = runCatching {
                WirelessPairingClient(host, endpoint.port, code, key).use { it.pair() }
            }.getOrDefault(false)
            if (ok) {
                // endpoint 是配对端口不是连接端口，只记已配对；连接端口由调用方 discoverConnect 后 remember
                markPaired(ctx)
                return true
            }
        }
        return false
    }

    @android.annotation.TargetApi(Build.VERSION_CODES.S)
    fun connect(ctx: Context, host: String, port: Int): WirelessAdbConnection {
        val key = AdbTlsKey.load(ctx)
        return WirelessAdbConnection(host, port, key).also { it.connect() }
    }

    data class Endpoint(val host: String, val port: Int)
}

/**
 * ADB 无线调试的 TLS 连接。首次连接前必须已完成 SPAKE2+ 配对；adbd 通过配对时写入的公钥识别客户端，
 * 因此客户端对 adbd 的自签证书不做 CA 校验（和 adb/Shizuku 的行为一致），只允许连接本机/本机 Wi-Fi 地址。
 */
internal class WirelessAdbConnection(
    private val host: String,
    private val port: Int,
    private val key: AdbTlsKey,
) : AdbTransport {
    private val socket = Socket()
    private var tlsSocket: SSLSocket? = null
    private lateinit var input: DataInputStream
    private lateinit var output: DataOutputStream
    private val nextLocalId = AtomicInteger(1)
    private val writeLock = Any()
    @Volatile private var connected = false
    @Volatile private var closed = false

    fun connect() {
        if (connected) return
        socket.tcpNoDelay = true
        socket.connect(InetSocketAddress(host, port), CONNECT_TIMEOUT_MS)
        socket.soTimeout = READ_TIMEOUT_MS
        input = DataInputStream(socket.getInputStream())
        output = DataOutputStream(socket.getOutputStream())

        writeMessage(A_CNXN, A_VERSION, A_MAXDATA, "host::".toByteArray() + byteArrayOf(0))
        var message = readMessage()
        if (message.command != A_STLS) {
            throw IOException("无线调试端口没有返回 STLS（可能不是 Android 12+ 无线调试端口）")
        }
        writeMessage(A_STLS, A_VERSION, 0, null)
        val ssl = key.sslContext.socketFactory.createSocket(socket, host, port, true) as SSLSocket
        tlsSocket = ssl
        ssl.soTimeout = READ_TIMEOUT_MS
        // 已收到 STLS 说明对端确是本机 adbd 无线端口；此后 TLS 握手被拒/握手后
        // 立即断开，基本就是配对已被取消（系统设置里忘记配对后 adbd 不再认
        // 本机公钥），归为认证被拒，调用方据此清本地已配对标记。超时不算被拒。
        try {
            ssl.startHandshake()
        } catch (e: SSLException) {
            throw WirelessAuthException("无线调试拒绝了已配对的 ADB 密钥，请重新配对", e)
        } catch (e: EOFException) {
            throw WirelessAuthException("无线调试拒绝了已配对的 ADB 密钥，请重新配对", e)
        }
        input = DataInputStream(ssl.getInputStream())
        output = DataOutputStream(ssl.getOutputStream())
        message = try {
            readMessage()
        } catch (e: EOFException) {
            throw WirelessAuthException("无线调试拒绝了已配对的 ADB 密钥，请重新配对", e)
        }
        if (message.command == A_AUTH) {
            throw WirelessAuthException("无线调试拒绝了已配对的 ADB 密钥，请重新配对")
        }
        if (message.command != A_CNXN) {
            throw IOException("无线 ADB 握手失败：command=${message.command}")
        }
        connected = true
    }

    override fun shell(command: String): AdbShellResult {
        val raw = requestService("shell,v2:$command")
        val frames = decodeV2(raw)
        val text = String(frames.stdout, Charsets.UTF_8) +
            String(frames.stderr, Charsets.UTF_8)
        if (frames.exitCode != 0) {
            throw AdbCommandException(frames.exitCode, text.trim())
        }
        return AdbShellResult(frames.exitCode, text)
    }

    override fun shellBytes(command: String): ByteArray {
        val raw = requestService("shell,v2:$command")
        val frames = decodeV2(raw)
        if (frames.exitCode != 0) {
            throw AdbCommandException(
                frames.exitCode,
                String(frames.stderr, Charsets.UTF_8).trim()
            )
        }
        return frames.stdout
    }

    override fun openShell(command: String): AdbShellSink {
        connect()
        val localId = nextLocalId.getAndIncrement()
        synchronized(writeLock) {
            writeMessage(A_OPEN, localId, 0, "shell:$command".toByteArray() + byteArrayOf(0))
            while (true) {
                val message = readMessage()
                if (message.arg1 != localId) continue
                if (message.command == A_OKAY) {
                    return WirelessShell(this, localId, message.arg0)
                }
                if (message.command == A_CLSE) {
                    throw IOException("无线 ADB 拒绝打开 shell:$command")
                }
            }
        }
        @Suppress("UNREACHABLE_CODE")
        throw IOException("unreachable")
    }

    override fun supportsFeature(feature: String): Boolean = true

    /** 安装期读超时开关：0=无读超时（pm 无输出多久都不杀流，靠上层
     *  喂完检测装上/取消关传输收尾），装完恢复普通有限读超时。 */
    private fun setReadTimeoutMs(ms: Int) {
        runCatching { socket.soTimeout = ms }
        runCatching { tlsSocket?.soTimeout = ms }
    }

    /**
     * 无线通道流式 stdin：shell v2 帧（id 0=stdin 数据，4=关闭 stdin），
     * ADB 流控要求每个 WRTE 等对端 OKAY 才能发下一个，等待期间顺带收
     * 输出帧。pm install 阶段无输出是常态，安装期关读超时（原 180 秒
     * 会在 pm 慢时先杀流），不按时间判定。
     */
    override fun shellStdin(
        command: String,
        input: java.io.InputStream,
        cancelled: () -> Boolean,
        onProgress: (Long, Long) -> Unit,
    ): AdbShellResult = synchronized(writeLock) {
        connect()
        setReadTimeoutMs(0)
        try {
            val localId = nextLocalId.getAndIncrement()
            writeMessage(A_OPEN, localId, 0, "shell,v2:$command".toByteArray() + byteArrayOf(0))
            var remoteId = 0
            var fedBytes = 0L
            var outBytes = 0L
            val raw = ByteArrayOutputStream()
            // 等对端接受（OKAY）；拒绝（CLSE）直接失败
            while (true) {
                val m = readMessage()
                if (m.arg1 != localId) continue
                if (m.command == A_OKAY) { remoteId = m.arg0; break }
                if (m.command == A_CLSE) throw IOException("无线 ADB 拒绝打开 shell:$command")
            }
            // 发一帧后等 OKAY，期间到达的输出帧收下并回 OKAY；对端 CLSE 返回 false
            fun sendFrame(id: Int, payload: ByteArray, off: Int, len: Int): Boolean {
                val frame = ByteBuffer.allocate(5 + len).order(ByteOrder.LITTLE_ENDIAN)
                    .put(id.toByte()).putInt(len).put(payload, off, len).array()
                writeMessage(A_WRTE, localId, remoteId, frame)
                while (true) {
                    val m = readMessage()
                    if (m.arg1 != localId) continue
                    when (m.command) {
                        A_OKAY -> return true
                        A_WRTE -> {
                            raw.write(m.payload)
                            outBytes += m.payload.size
                            onProgress(fedBytes, outBytes)
                            writeMessage(A_OKAY, localId, remoteId, null)
                        }
                        A_CLSE -> return false
                    }
                }
            }
            val buf = ByteArray(32 * 1024)
            var peerClosed = false
            while (!peerClosed) {
                if (cancelled()) {
                    runCatching { writeMessage(A_CLSE, localId, remoteId, null) }
                    throw IOException("已取消")
                }
                val n = input.read(buf)
                if (n < 0) break
                if (n == 0) continue
                // 进度只记对端已 OKAY 的字节：卡在流控确认时心跳已喂数
                // 不虚涨，能看出 pm 未消费 stdin，而不是误报已喂完。
                peerClosed = !sendFrame(0, buf, 0, n)
                if (!peerClosed) {
                    fedBytes += n
                    onProgress(fedBytes, outBytes)
                }
            }
            if (!peerClosed) {
                // 关闭 stdin 帧，之后只收输出直到对端 CLSE
                peerClosed = !sendFrame(4, buf, 0, 0)
                while (!peerClosed) {
                    val m = readMessage()
                    if (m.arg1 != localId) continue
                    when (m.command) {
                        A_WRTE -> {
                            raw.write(m.payload)
                            outBytes += m.payload.size
                            onProgress(fedBytes, outBytes)
                            writeMessage(A_OKAY, localId, remoteId, null)
                        }
                        A_CLSE -> peerClosed = true
                    }
                }
            }
            runCatching { writeMessage(A_CLSE, localId, remoteId, null) }
            val frames = decodeV2(raw.toByteArray())
            AdbShellResult(
                frames.exitCode,
                String(frames.stdout, Charsets.UTF_8) + String(frames.stderr, Charsets.UTF_8),
            )
        } finally {
            setReadTimeoutMs(READ_TIMEOUT_MS)
        }
    }

    /** 无线通道：cat 落临时文件（stdin 由 cat 消费，不直喂 pm），再 session 安装。 */
    override fun installFile(file: java.io.File, cancelled: () -> Boolean,
                             onProgress: (Long, Long) -> Unit): AdbShellResult {
        val tmp = "/data/local/tmp/bbcast-install-${System.nanoTime()}.apk"
        try {
            val cat = file.inputStream().use { shellStdin("cat > $tmp", it, cancelled, onProgress) }
            if (cat.exitCode != 0) throw IOException("ADB 落临时安装包失败：${cat.output.trim().take(200)}")
            if (cancelled()) throw IOException("已取消")
            onProgress(file.length(), 0)
            Diag.log("[推送] ADB 安装包已落临时文件，执行 session 安装")
            // session commit/pm 直装同样是安装阶段无输出常态：关读超时，
            // 不让普通 10 秒读超时杀流；取消靠上层关传输打断。
            setReadTimeoutMs(0)
            val r = adbSessionInstall({ shell(it) }, tmp, file.length(), cancelled, onProgress)
            if (!r.isRestoreconFailure() || cancelled()) return r
            // session 仍 restorecon 失败：换 pm 直装临时路径再试一次，
            // 再失败由上层回退无障碍自动确认/弹窗（已实测可用）
            Diag.log("[推送] ADB session 安装 restorecon 失败，回退 pm 直装临时文件")
            return shell("pm install -r $tmp")
        } finally {
            // 取消已关传输时不再 shell 清理，避免在已关 socket 上重连尝试
            if (!closed) runCatching { shell("rm -f $tmp") }
            setReadTimeoutMs(READ_TIMEOUT_MS)
        }
    }

    private fun requestService(destination: String): ByteArray = synchronized(writeLock) {
        connect()
        val localId = nextLocalId.getAndIncrement()
        val out = ByteArrayOutputStream()
        writeMessage(A_OPEN, localId, 0, destination.toByteArray() + byteArrayOf(0))
        var accepted = false
        while (true) {
            val message = readMessage()
            if (message.arg1 != localId) continue
            when (message.command) {
                A_OKAY -> accepted = true
                A_WRTE -> {
                    out.write(message.payload)
                    writeMessage(A_OKAY, localId, message.arg0, null)
                }
                A_CLSE -> {
                    if (!accepted) throw IOException("无线 ADB 拒绝服务：$destination")
                    writeMessage(A_CLSE, localId, message.arg0, null)
                    return out.toByteArray()
                }
                else -> throw IOException("无线 ADB 返回未知包：0x${Integer.toHexString(message.command)}")
            }
        }
        @Suppress("UNREACHABLE_CODE")
        byteArrayOf()
    }

    internal fun writeShell(localId: Int, remoteId: Int, text: String) {
        synchronized(writeLock) {
            writeMessage(A_WRTE, localId, remoteId, text.toByteArray(Charsets.UTF_8))
        }
    }

    internal fun closeShell(localId: Int, remoteId: Int) {
        synchronized(writeLock) {
            runCatching { writeMessage(A_CLSE, localId, remoteId, null) }
        }
        close()
    }

    private fun writeMessage(command: Int, arg0: Int, arg1: Int, payload: ByteArray?) {
        val bytes = payload ?: ByteArray(0)
        val header = ByteBuffer.allocate(24).order(ByteOrder.LITTLE_ENDIAN)
            .putInt(command).putInt(arg0).putInt(arg1).putInt(bytes.size)
            .putInt(bytes.checksum()).putInt(command xor -1).array()
        output.write(header)
        if (bytes.isNotEmpty()) output.write(bytes)
        output.flush()
    }

    private fun readMessage(): AdbMessage {
        val header = ByteArray(24)
        input.readFully(header)
        val b = ByteBuffer.wrap(header).order(ByteOrder.LITTLE_ENDIAN)
        val command = b.int
        val arg0 = b.int
        val arg1 = b.int
        val length = b.int
        val checksum = b.int
        val magic = b.int
        if (magic != (command xor -1) || length < 0 || length > A_MAXDATA) {
            throw IOException("无线 ADB 包头无效")
        }
        val payload = ByteArray(length)
        if (length > 0) input.readFully(payload)
        if (payload.checksum() != checksum) throw IOException("无线 ADB 载荷校验失败")
        return AdbMessage(command, arg0, arg1, payload)
    }

    private fun decodeV2(raw: ByteArray): V2Frames {
        val out = ByteArrayOutputStream()
        val err = ByteArrayOutputStream()
        var exit = 0
        val b = ByteBuffer.wrap(raw).order(ByteOrder.LITTLE_ENDIAN)
        while (b.remaining() >= 5) {
            val id = b.get().toInt() and 0xff
            val length = b.int
            if (length < 0 || length > b.remaining()) throw IOException("无线 ADB shell v2 帧无效")
            val payload = ByteArray(length).also { b.get(it) }
            when (id) {
                1 -> out.write(payload)
                2 -> err.write(payload)
                3 -> if (payload.isNotEmpty()) exit = payload[0].toInt() and 0xff
            }
        }
        return V2Frames(out.toByteArray(), err.toByteArray(), exit)
    }

    override fun close() {
        if (closed) return
        closed = true
        connected = false
        runCatching { tlsSocket?.close() }
        runCatching { socket.close() }
    }

    private data class V2Frames(val stdout: ByteArray, val stderr: ByteArray, val exitCode: Int)
    private data class AdbMessage(val command: Int, val arg0: Int, val arg1: Int, val payload: ByteArray)

    private class WirelessShell(
        private val connection: WirelessAdbConnection,
        private val localId: Int,
        private val remoteId: Int,
    ) : AdbShellSink {
        @Volatile private var closed = false
        override fun write(text: String) {
            if (closed) throw IOException("无线 shell 已关闭")
            connection.writeShell(localId, remoteId, text)
        }
        override fun close() {
            if (closed) return
            closed = true
            connection.closeShell(localId, remoteId)
        }
    }

    private companion object {
        const val A_CNXN = 0x4e584e43
        const val A_AUTH = 0x48545541
        const val A_OPEN = 0x4e45504f
        const val A_OKAY = 0x59414b4f
        const val A_CLSE = 0x45534c43
        const val A_WRTE = 0x45545257
        const val A_STLS = 0x534c5453
        const val A_VERSION = 0x01000000
        const val A_MAXDATA = 1024 * 1024
        const val CONNECT_TIMEOUT_MS = 5_000
        const val READ_TIMEOUT_MS = 10_000

        fun ByteArray.checksum(): Int {
            var sum = 0
            forEach { sum += it.toInt() and 0xff }
            return sum
        }
    }
}

/**
 * 经 PackageInstaller session 安装已落盘的临时 APK：install-write 从路径
 * 读入系统 staging（不经 shell stdin、不直装临时路径），commit 执行安装。
 * 临时文件先 chmod/restorecon/chcon 成 shell_data_file 并记 ls -Z 诊断，
 * 与 adb push 文件同口径。任一步失败 abandon session 清 staging，
 * 返回该步结果供调用方判定/回退；取消抛 IOException。
 */
internal fun adbSessionInstall(
    shell: (String) -> AdbShellResult,
    tmp: String,
    size: Long,
    cancelled: () -> Boolean,
    onProgress: (Long, Long) -> Unit,
): AdbShellResult {
    val prep = runCatching {
        shell("chmod 644 $tmp; restorecon $tmp 2>/dev/null; " +
            "chcon u:object_r:shell_data_file:s0 $tmp 2>/dev/null; ls -Z $tmp")
    }.getOrNull()
    Diag.log("[推送] ADB 临时安装包上下文：${prep?.output?.trim()?.take(200) ?: "未知"}")
    if (cancelled()) throw IOException("已取消")
    val create = shell("cmd package install-create -r -S $size")
    val sessionId = Regex("""\[(\d+)]""").find(create.output)?.groupValues?.get(1)
        ?: return create
    try {
        if (cancelled()) throw IOException("已取消")
        onProgress(size, create.output.length.toLong())
        val write = shell("cmd package install-write -S $size $sessionId base.apk $tmp")
        if (write.exitCode != 0 || write.output.contains("Failure", ignoreCase = true)) return write
        if (cancelled()) throw IOException("已取消")
        onProgress(size, (create.output.length + write.output.length).toLong())
        Diag.log("[推送] ADB session 已写入 staging，执行 install-commit")
        return shell("cmd package install-commit $sessionId")
    } finally {
        // commit 成功/失败 session 都已终结，abandon 无害；write 失败/取消靠它清 staging
        runCatching { shell("cmd package install-abandon $sessionId") }
    }
}

/** session 结果是否为 restorecon 类失败（可换官方流式路径重试）。 */
internal fun AdbShellResult.isRestoreconFailure(): Boolean =
    output.contains("restorecon", ignoreCase = true) ||
        output.contains("MEDIA_UNAVAILABLE", ignoreCase = true)

/** 把 Dadb 包装成统一 transport，经典 5555/USB tcpip 继续走这里。 */
internal class DadbTransport(private val dadb: Dadb) : AdbTransport {
    @Volatile private var closed = false
    override fun shell(command: String): AdbShellResult {
        val r = dadb.shell(command)
        return AdbShellResult(r.exitCode, r.allOutput)
    }

    override fun shellBytes(command: String): ByteArray {
        val sh = dadb.openShell(command)
        try {
            val out = ByteArrayOutputStream()
            val err = ByteArrayOutputStream()
            while (true) {
                when (val p = sh.read()) {
                    is AdbShellPacket.StdOut -> out.write(p.payload)
                    is AdbShellPacket.StdError -> err.write(p.payload)
                    is AdbShellPacket.Exit -> {
                        val code = p.payload[0].toInt() and 0xff
                        if (code != 0) {
                            throw AdbCommandException(code, String(err.toByteArray()).trim())
                        }
                        return out.toByteArray()
                    }
                }
            }
        } finally {
            runCatching { sh.close() }
        }
    }

    override fun openShell(command: String): AdbShellSink {
        val sh = dadb.openShell(command)
        return object : AdbShellSink {
            override fun write(text: String) = sh.write(text)
            override fun close() = sh.close()
        }
    }

    /** 经典通道流式 stdin：写线程喂 shell v2 stdin 帧（id 0，结束 id 4），主线程收输出。 */
    override fun shellStdin(
        command: String,
        input: java.io.InputStream,
        cancelled: () -> Boolean,
        onProgress: (Long, Long) -> Unit,
    ): AdbShellResult {
        val sh = dadb.openShell(command)
        val fedBytes = java.util.concurrent.atomic.AtomicLong(0)
        val outBytes = java.util.concurrent.atomic.AtomicLong(0)
        val writeError = java.util.concurrent.atomic.AtomicReference<Exception?>()
        val writer = kotlin.concurrent.thread {
            try {
                val buf = ByteArray(32 * 1024)
                while (true) {
                    if (cancelled()) throw IOException("已取消")
                    val n = input.read(buf)
                    if (n < 0) break
                    if (n == 0) continue
                    sh.write(0, buf.copyOf(n))
                    onProgress(fedBytes.addAndGet(n.toLong()), outBytes.get())
                }
                sh.write(4, ByteArray(0))
            } catch (e: Exception) {
                writeError.set(e)
                runCatching { sh.close() }
            }
        }
        try {
            val out = ByteArrayOutputStream()
            val err = ByteArrayOutputStream()
            var exit = 0
            while (true) {
                when (val p = sh.read()) {
                    is AdbShellPacket.StdOut -> { out.write(p.payload); onProgress(fedBytes.get(), outBytes.addAndGet(p.payload.size.toLong())) }
                    is AdbShellPacket.StdError -> { err.write(p.payload); onProgress(fedBytes.get(), outBytes.addAndGet(p.payload.size.toLong())) }
                    is AdbShellPacket.Exit -> {
                        exit = if (p.payload.isNotEmpty()) p.payload[0].toInt() and 0xff else 0
                        break
                    }
                }
            }
            writer.join(2_000)
            writeError.get()?.let { throw it }
            return AdbShellResult(
                exit,
                String(out.toByteArray(), Charsets.UTF_8) + String(err.toByteArray(), Charsets.UTF_8),
            )
        } finally {
            runCatching { sh.close() }
            writer.join(2_000)
        }
    }

    /**
     * 经典通道：dadb sync 协议 push 落临时文件（不走 shell stdin 帧），
     * 再 session 安装；push 失败或 session restorecon 失败回退 dadb 官方
     * install（abb_exec cmd package install 流式，adb install 同款路径，
     * 不是 shell stdin 直喂 pm，不回归自身升级停滞）。
     */
    override fun installFile(file: java.io.File, cancelled: () -> Boolean,
                             onProgress: (Long, Long) -> Unit): AdbShellResult {
        val tmp = "/data/local/tmp/bbcast-install-${System.nanoTime()}.apk"
        try {
            when (val r = dadb.push(file, tmp)) {
                is dadb.SyncResult.Success -> {
                    onProgress(file.length(), 0)
                    Diag.log("[推送] ADB 安装包已 push 到临时文件，执行 session 安装")
                }
                is dadb.SyncResult.Failure -> {
                    Diag.log("[推送] ADB push 临时安装包失败（${r.reason}），回退 dadb 官方 install")
                    return dadbOfficialInstall(file)
                }
            }
            if (cancelled()) throw IOException("已取消")
            val r = adbSessionInstall({ shell(it) }, tmp, file.length(), cancelled, onProgress)
            if (!r.isRestoreconFailure() || cancelled()) return r
            Diag.log("[推送] ADB session 安装 restorecon 失败，回退 dadb 官方 install")
            return dadbOfficialInstall(file)
        } finally {
            // 取消已关传输时不再 shell 清理：Dadb 会在已关 socket 后
            // 自动新建连接，无读超时下可能把取消又拖进握手等待。
            if (!closed) runCatching { dadb.shell("rm -f $tmp") }
        }
    }

    private fun dadbOfficialInstall(file: java.io.File): AdbShellResult =
        when (val ir = dadb.install(file, "-r")) {
            is dadb.InstallResult.Success -> AdbShellResult(0, "Success")
            is dadb.InstallResult.Failure -> AdbShellResult(1, "Failure [${ir.reason}]")
        }

    override fun supportsFeature(feature: String): Boolean = dadb.supportsFeature(feature)
    override fun close() {
        closed = true
        dadb.close()
    }

    /** 握手卡住时强关底层 socket 终止等待（Dadb 接口无此方法，
     *  实现类 closeConnection 公开，反射调用；失败退普通 close）。 */
    fun forceClose() {
        closed = true
        runCatching { dadb.javaClass.getMethod("closeConnection").invoke(dadb) }
        runCatching { dadb.close() }
    }
}

@android.annotation.TargetApi(Build.VERSION_CODES.S)
internal class WirelessPairingClient(
    private val host: String,
    private val port: Int,
    private val code: String,
    private val key: AdbTlsKey,
) : Closeable {
    private lateinit var input: DataInputStream
    private lateinit var output: DataOutputStream
    private var pairing: PairingContext? = null

    fun pair(): Boolean {
        Socket().use { socket ->
            socket.tcpNoDelay = true
            socket.connect(InetSocketAddress(host, port), 3_000)
            socket.soTimeout = 8_000
            val ssl = key.sslContext.socketFactory.createSocket(socket, host, port, true) as SSLSocket
            ssl.use {
                ssl.soTimeout = 8_000
                ssl.startHandshake()
                input = DataInputStream(ssl.getInputStream())
                output = DataOutputStream(ssl.getOutputStream())
                val material = SSLSockets.exportKeyingMaterial(ssl, "adb-label\u0000", null, 64)
                    ?: throw IOException("无法导出 ADB 配对 keying material")
                val password = code.toByteArray(Charsets.UTF_8) + material
                val ctx = PairingContext.create(password)
                    ?: throw IOException("无法创建 SPAKE2+ 配对上下文")
                pairing = ctx
                return try {
                    exchangeSpake2(ctx) && exchangePeerInfo(ctx)
                } finally {
                    ctx.destroy()
                    pairing = null
                }
            }
        }
    }

    private fun exchangeSpake2(ctx: PairingContext): Boolean {
        writePacket(0, ctx.msg)
        val (type, payload) = readPacket() ?: return false
        if (type != 0) return false
        return ctx.initCipher(payload)
    }

    private fun exchangePeerInfo(ctx: PairingContext): Boolean {
        val info = ByteArray(8192)
        info[0] = 0
        System.arraycopy(key.publicKeyBytes, 0, info, 1, minOf(key.publicKeyBytes.size, 8191))
        val encrypted = ctx.encrypt(info) ?: return false
        writePacket(1, encrypted)
        val (type, payload) = readPacket() ?: return false
        if (type != 1) return false
        val decrypted = ctx.decrypt(payload) ?: return false
        return decrypted.size == 8192
    }

    private fun writePacket(type: Int, payload: ByteArray) {
        val header = ByteBuffer.allocate(6).order(ByteOrder.BIG_ENDIAN)
            .put(1).put(type.toByte()).putInt(payload.size).array()
        output.write(header)
        output.write(payload)
        output.flush()
    }

    private fun readPacket(): Pair<Int, ByteArray>? {
        val header = ByteArray(6)
        input.readFully(header)
        val b = ByteBuffer.wrap(header).order(ByteOrder.BIG_ENDIAN)
        val version = b.get().toInt() and 0xff
        val type = b.get().toInt() and 0xff
        val size = b.int
        if (version != 1 || size <= 0 || size > 16384) return null
        val payload = ByteArray(size)
        input.readFully(payload)
        return type to payload
    }

    override fun close() {
        pairing?.destroy()
        pairing = null
    }
}

/**
 * ADB RSA 密钥。私钥沿用 Dadb 的 adbkey（PKCS#8 PEM），公钥文件 adbkey.pub 是 ADB 的 524 字节结构；
 * TLS 客户端证书由同一把 RSA 密钥现场生成，配对成功后 adbd 记住公钥。
 */
internal class AdbTlsKey private constructor(
    private val privateKey: RSAPrivateCrtKey,
    val publicKeyBytes: ByteArray,
) {
    val sslContext: SSLContext by lazy { createSslContext() }

    @SuppressLint("CustomX509TrustManager", "TrustAllX509TrustManager")
    private fun createSslContext(): SSLContext {
        val cert = createSelfSignedCertificate(privateKey)
        val keyManager = object : X509ExtendedKeyManager() {
            private val alias = "adb"
            override fun chooseClientAlias(keyTypes: Array<out String>?, issuers: Array<out Principal>?, socket: Socket?): String? =
                keyTypes?.firstOrNull { it == "RSA" }?.let { alias }
            override fun chooseEngineClientAlias(keyTypes: Array<out String>?, issuers: Array<out Principal>?, engine: SSLEngine?): String? =
                keyTypes?.firstOrNull { it == "RSA" }?.let { alias }
            override fun chooseServerAlias(keyType: String?, issuers: Array<out Principal>?, socket: Socket?): String? = null
            override fun chooseEngineServerAlias(keyType: String?, issuers: Array<out Principal>?, engine: SSLEngine?): String? = null
            override fun getClientAliases(keyType: String?, issuers: Array<out Principal>?): Array<String>? = null
            override fun getServerAliases(keyType: String?, issuers: Array<out Principal>?): Array<String>? = null
            override fun getCertificateChain(alias: String?): Array<X509Certificate>? =
                if (alias == this.alias) arrayOf(cert) else null
            override fun getPrivateKey(alias: String?): PrivateKey? =
                if (alias == this.alias) privateKey else null
        }
        val trust = object : X509TrustManager {
            override fun checkClientTrusted(chain: Array<out X509Certificate>?, authType: String?) {}
            override fun checkServerTrusted(chain: Array<out X509Certificate>?, authType: String?) {}
            override fun getAcceptedIssuers(): Array<X509Certificate> = emptyArray()
        }
        return SSLContext.getInstance("TLS").apply { init(arrayOf(keyManager), arrayOf(trust), null) }
    }

    private fun createSelfSignedCertificate(privateKey: RSAPrivateCrtKey): X509Certificate {
        val alg = derSequence(derOid("1.2.840.113549.1.1.11"), derNull())
        val name = derSequence(derSet(derSequence(derOid("2.5.4.3"), derUtf8String("BBcast"))))
        val validity = derSequence(
            derGeneralizedTime("20200101000000Z"),
            derGeneralizedTime("20491231235959Z")
        )
        val tbs = derSequence(
            derInteger(BigInteger.ONE), alg, name, validity, name,
            KeyFactory.getInstance("RSA")
                .generatePublic(RSAPublicKeySpec(privateKey.modulus, privateKey.publicExponent))
                .encoded
        )
        val signature = Signature.getInstance("SHA256withRSA").run {
            initSign(privateKey)
            update(tbs)
            sign()
        }
        val cert = derSequence(tbs, alg, derBitString(signature))
        return CertificateFactory.getInstance("X.509")
            .generateCertificate(ByteArrayInputStream(cert)) as X509Certificate
    }

    companion object {
        private const val KEY_BYTES = 256
        private const val KEY_WORDS = 64

        @Synchronized
        fun load(ctx: Context): AdbTlsKey {
            val priv = File(ctx.filesDir, "adbkey")
            val pub = File(ctx.filesDir, "adbkey.pub")
            if (!priv.isFile || !pub.isFile) AdbKeyPair.generate(priv, pub)
            val pem = priv.readText(Charsets.UTF_8)
                .replace("-----BEGIN PRIVATE KEY-----", "")
                .replace("-----END PRIVATE KEY-----", "")
                .replace(Regex("\\s+"), "")
            val key = KeyFactory.getInstance("RSA")
                .generatePrivate(PKCS8EncodedKeySpec(android.util.Base64.decode(pem, android.util.Base64.DEFAULT))) as? RSAPrivateCrtKey
                ?: throw IOException("本机 ADB 私钥不是 RSA CRT 格式")
            val pubBytes = runCatching {
                val text = pub.readText(Charsets.UTF_8).trim().split(Regex("\\s+")).first()
                android.util.Base64.decode(text, android.util.Base64.DEFAULT)
            }.getOrNull()?.takeIf { it.size == 524 } ?: adbPublicKeyBytes(key)
            return AdbTlsKey(key, pubBytes)
        }

        private fun adbPublicKeyBytes(key: RSAPrivateCrtKey): ByteArray {
            val publicKey = KeyFactory.getInstance("RSA")
                .generatePublic(RSAPublicKeySpec(key.modulus, key.publicExponent)) as RSAPublicKey
            val r32 = BigInteger.ZERO.setBit(32)
            val n0Inv = key.modulus.remainder(r32).modInverse(r32).negate()
            val rr = BigInteger.ZERO.setBit(KEY_WORDS * 32).modPow(BigInteger.valueOf(2), key.modulus)
            return ByteBuffer.allocate(524).order(ByteOrder.LITTLE_ENDIAN).run {
                putInt(KEY_WORDS); putInt(n0Inv.toInt())
                words(key.modulus).forEach { putInt(it) }
                words(rr).forEach { putInt(it) }
                putInt(publicKey.publicExponent.toInt())
                array()
            }
        }

        private fun words(value: BigInteger): IntArray {
            val out = IntArray(KEY_WORDS)
            val r32 = BigInteger.ZERO.setBit(32)
            var current = value
            for (i in out.indices) {
                val (q, r) = current.divideAndRemainder(r32)
                out[i] = r.toInt()
                current = q
            }
            return out
        }

        private fun derSequence(vararg v: ByteArray) = derTagged(0x30, v.concat())
        private fun derSet(vararg v: ByteArray) = derTagged(0x31, v.concat())
        private fun derNull() = byteArrayOf(0x05, 0x00)
        private fun derUtf8String(s: String) = derTagged(0x0c, s.toByteArray(Charsets.UTF_8))
        private fun derGeneralizedTime(s: String) = derTagged(0x18, s.toByteArray(Charsets.US_ASCII))
        private fun derBitString(v: ByteArray) = derTagged(0x03, byteArrayOf(0) + v)
        private fun derInteger(v: BigInteger) = derTagged(0x02, v.toByteArray())
        private fun derOid(value: String): ByteArray {
            val parts = value.split(".").map { it.toLong() }
            val body = ByteArrayOutputStream()
            body.write((parts[0] * 40 + parts[1]).toInt())
            parts.drop(2).forEach { part ->
                val stack = ArrayDeque<Byte>()
                var current = part
                stack.addFirst((current and 0x7f).toByte())
                current = current shr 7
                while (current > 0) {
                    stack.addFirst(((current and 0x7f) or 0x80).toByte())
                    current = current shr 7
                }
                stack.forEach { body.write(it.toInt()) }
            }
            return derTagged(0x06, body.toByteArray())
        }
        private fun derTagged(tag: Int, body: ByteArray) =
            byteArrayOf(tag.toByte()) + derLength(body.size) + body
        private fun derLength(length: Int): ByteArray {
            if (length < 128) return byteArrayOf(length.toByte())
            var current = length
            val bytes = ArrayDeque<Byte>()
            while (current > 0) {
                bytes.addFirst((current and 0xff).toByte())
                current = current shr 8
            }
            return byteArrayOf((0x80 or bytes.size).toByte()) + bytes.toByteArray()
        }
        private fun Array<out ByteArray>.concat(): ByteArray {
            val out = ByteArrayOutputStream()
            forEach { out.write(it) }
            return out.toByteArray()
        }
    }
}