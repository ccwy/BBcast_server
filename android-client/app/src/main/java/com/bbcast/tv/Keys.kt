package com.bbcast.tv

import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Point
import android.media.AudioManager
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.os.Build
import android.provider.Settings
import android.view.KeyEvent
import android.view.WindowManager
import dadb.AdbAuthException
import dadb.AdbConnectException
import dadb.AdbKeyPair
import dadb.AdbShellPacket
import dadb.Dadb
import java.io.ByteArrayOutputStream
import java.io.File
import java.net.InetSocketAddress
import java.net.Socket
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.math.abs
import kotlin.math.roundToInt

/** 按键白名单：网页只能发这些按键，任何通道都不接受任意命令。label 用于电视顶部浮标 */
enum class Key(val code: Int, val ircc: String?, val label: Int) {
    UP(KeyEvent.KEYCODE_DPAD_UP, "Up", R.string.k_up),
    DOWN(KeyEvent.KEYCODE_DPAD_DOWN, "Down", R.string.k_down),
    LEFT(KeyEvent.KEYCODE_DPAD_LEFT, "Left", R.string.k_left),
    RIGHT(KeyEvent.KEYCODE_DPAD_RIGHT, "Right", R.string.k_right),
    OK(KeyEvent.KEYCODE_DPAD_CENTER, "Confirm", R.string.k_ok),
    BACK(KeyEvent.KEYCODE_BACK, "Return", R.string.k_back),
    HOME(KeyEvent.KEYCODE_HOME, "Home", R.string.k_home),
    MENU(KeyEvent.KEYCODE_MENU, "Options", R.string.k_menu),
    RECENTS(KeyEvent.KEYCODE_APP_SWITCH, null, R.string.k_recents),
    // 待机：标准模式用无障碍的锁屏动作（系统让屏幕休眠），增强模式发 SLEEP 键 / 索尼的 PowerOff
    POWER(KeyEvent.KEYCODE_SLEEP, "PowerOff", R.string.k_power),
    VOL_UP(KeyEvent.KEYCODE_VOLUME_UP, "VolumeUp", R.string.k_vol_up),
    VOL_DOWN(KeyEvent.KEYCODE_VOLUME_DOWN, "VolumeDown", R.string.k_vol_down),
    MUTE(KeyEvent.KEYCODE_VOLUME_MUTE, "Mute", R.string.k_mute),
    SETTINGS(KeyEvent.KEYCODE_SETTINGS, null, R.string.k_settings),
    // 网页输入面板的“退格”“回车”：作用于电视上获得焦点的输入框（无障碍改文本，增强模式发 ADB 按键）
    DEL(KeyEvent.KEYCODE_DEL, null, R.string.k_del),
    ENTER(KeyEvent.KEYCODE_ENTER, null, R.string.k_enter),
}

object Keys {
    /**
     * 网页按键按遥控方式分发。ADB 控制可用时，返回/主页/最近任务、音量/静音和输入面板按键优先走 ADB；
     * 否则返回/主页走无障碍全局动作，音量/静音/电视设置走系统接口。
     * 其余按键：标准模式 Android 13+ 走全局动作、更早的走焦点导航；增强模式走 IP 控制或 ADB。
     * 按键没有生效时抛 KeyFailed。
     */
    fun dispatch(ctx: Context, key: Key): String {
        fun a11y() = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
        return when (key) {
            // 三键优先走 ADB：无障碍被系统阻止时，返回/主页/最近任务仍然可用
            Key.BACK, Key.HOME, Key.RECENTS ->
                if (Adb.controlActive(ctx)) adbKey(ctx, key) else a11y().globalAction(key)
            // 音量键在 ADB 通道下用 keyevent，避免依赖无障碍；设置键仍走系统接口
            Key.VOL_UP, Key.VOL_DOWN, Key.MUTE ->
                if (Adb.controlActive(ctx)) adbKey(ctx, key) else system(ctx, key)
            Key.SETTINGS -> system(ctx, key)
            Key.DEL, Key.ENTER ->
                if (Adb.controlActive(ctx)) adbKey(ctx, key)
                else a11y().editKey(key == Key.ENTER)
            else -> when {
                Remote.mode() != Remote.Mode.STANDARD -> Remote.send(key)
                key == Key.POWER -> a11y().globalAction(key)
                Build.VERSION.SDK_INT >= 33 -> a11y().globalAction(key)
                else -> a11y().focusNavigate(key)
            }
        }
    }

    /** ADB 模式下交给 Remote 维护连接错误；标准模式但无障碍不可用时直接走本机 ADB。 */
    private fun adbKey(ctx: Context, key: Key): String =
        if (Remote.mode() == Remote.Mode.ADB) Remote.send(key) else Adb.keyevent(ctx, key.code)

    /** 不需要注入的按键直接调系统接口 */
    private fun system(ctx: Context, key: Key): String {
        val audio = ctx.getSystemService(AudioManager::class.java)
        when (key) {
            Key.VOL_UP -> audio.adjustStreamVolume(AudioManager.STREAM_MUSIC, AudioManager.ADJUST_RAISE, AudioManager.FLAG_SHOW_UI)
            Key.VOL_DOWN -> audio.adjustStreamVolume(AudioManager.STREAM_MUSIC, AudioManager.ADJUST_LOWER, AudioManager.FLAG_SHOW_UI)
            Key.MUTE -> audio.adjustStreamVolume(AudioManager.STREAM_MUSIC, AudioManager.ADJUST_TOGGLE_MUTE, AudioManager.FLAG_SHOW_UI)
            Key.SETTINGS -> ctx.startActivity(Intent(Settings.ACTION_SETTINGS).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
            else -> throw KeyFailed(Msg(R.string.key_no_system_api, key.name))
        }
        return "已调用系统接口"
    }
}

/** 通道 C：本机 ADB（127.0.0.1:5555），只执行固定命令：input keyevent / tap / swipe / motionevent、恢复无障碍 */
object Adb {
    enum class Auth { AUTHORIZED, UNAUTHORIZED, DISABLED, PORT_CLOSED, UNKNOWN }
    data class Status(val auth: Auth, val detail: Int)

    private var dadb: Dadb? = null
    private const val PORT_CACHE_MS = 5_000L
    private const val PREF = "adb_permission"
    private const val KEY_AUTHORIZED = "authorized"
    private const val KEY_PORT = "port"

    @Volatile private var lastAuthorized = false
    @Volatile private var lastAuthError: String? = null
    @Volatile private var lastPortOk = false
    @Volatile private var lastPortAt = 0L
    @Volatile private var portChecked = false
    @Volatile private var activePort = 5555

    private fun prefs(ctx: Context) = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)

    /** 授权结果持久化：只有明确认证成功/失败才改；USB 调试开关变化不清除。 */
    private fun writeAuthorized(ctx: Context, ok: Boolean) {
        lastAuthorized = ok
        prefs(ctx).edit().putBoolean(KEY_AUTHORIZED, ok).apply()
    }

    private fun readAuthorized(ctx: Context): Boolean {
        if (!lastAuthorized) lastAuthorized = prefs(ctx).getBoolean(KEY_AUTHORIZED, false)
        return lastAuthorized
    }

    /** 只读系统开关，不在这里清除授权；USB 调试关掉再打开时，原来的密钥通常仍然有效。 */
    private fun debugEnabled(ctx: Context): Boolean =
        Settings.Global.getInt(ctx.contentResolver, Settings.Global.ADB_ENABLED, 0) == 1

    /**
     * 一次性探测 5555 是否在监听。只在“授权”“看屏启动”等明确动作时调用。
     *
     * 不能放进 status()：状态面板每 2 秒刷新一次，如果每次都在 5555 上新建/关闭 socket，
     * 部分模拟器和电视盒子的 adbd 会踢掉已有的 Dadb 长连接，随后命令失败又把授权写成 false，
     * 表现就是“ADB 已开启 → 过几秒又已关闭”的循环。
     */
    private fun probePort(ctx: Context, discoverWireless: Boolean = false): Boolean {
        val now = System.currentTimeMillis()
        if (portChecked && now - lastPortAt < PORT_CACHE_MS) return lastPortOk
        lastPortAt = now
        // Android 11+ 的“无线调试”默认不再使用 5555，而是随机端口（并走 TLS 配对）。
        // 这里通过 mDNS 发现 _adb-tls-connect/_adb 服务端口，能连上就复用；连不上则保留 5555。
        // 只有用户主动点“授权 ADB”时才做 mDNS（最多 ~3 秒），状态查询/看屏判断不阻塞 UI。
        val ports = linkedSetOf(5555)
        val saved = prefs(ctx).getInt(KEY_PORT, 5555)
        if (saved != 5555) ports.add(saved)
        if (activePort != 5555) ports.add(activePort)
        if (discoverWireless && Build.VERSION.SDK_INT >= 30) wirelessPort(ctx)?.let { ports.add(it) }
        lastPortOk = false
        for (port in ports) {
            try {
                Socket().use { it.connect(InetSocketAddress("127.0.0.1", port), 800) }
                activePort = port
                if (saved != port) prefs(ctx).edit().putInt(KEY_PORT, port).apply()
                lastPortOk = true
                break
            } catch (_: Exception) {}
        }
        portChecked = true
        return lastPortOk
    }

    /** 从 Android 无线调试的 mDNS 广播里取随机端口；找不到时返回 null。 */
    private fun wirelessPort(ctx: Context): Int? {
        val nsd = ctx.getSystemService(NsdManager::class.java) ?: return null
        for (type in listOf("_adb-tls-connect._tcp", "_adb._tcp")) {
            val latch = CountDownLatch(1)
            val found = java.util.concurrent.atomic.AtomicInteger(0)
            val listener = object : NsdManager.DiscoveryListener {
                override fun onDiscoveryStarted(serviceType: String?) {}
                override fun onStartDiscoveryFailed(serviceType: String?, errorCode: Int) { latch.countDown() }
                override fun onStopDiscoveryFailed(serviceType: String?, errorCode: Int) {}
                override fun onDiscoveryStopped(serviceType: String?) {}
                override fun onServiceLost(serviceInfo: NsdServiceInfo?) {}
                override fun onServiceFound(serviceInfo: NsdServiceInfo?) {
                    if (serviceInfo == null || found.get() > 0) return
                    try {
                        nsd.resolveService(serviceInfo, object : NsdManager.ResolveListener {
                            override fun onResolveFailed(serviceInfo: NsdServiceInfo?, errorCode: Int) {}
                            override fun onServiceResolved(info: NsdServiceInfo?) {
                                if (info != null && info.port > 0 && found.compareAndSet(0, info.port)) {
                                    latch.countDown()
                                }
                            }
                        })
                    } catch (_: Exception) {}
                }
            }
            try {
                nsd.discoverServices(type, NsdManager.PROTOCOL_DNS_SD, listener)
                latch.await(1500, TimeUnit.MILLISECONDS)
            } catch (_: Exception) {
            } finally {
                try { nsd.stopServiceDiscovery(listener) } catch (_: Exception) {}
            }
            if (found.get() > 0) return found.get()
        }
        return null
    }

    /** 看屏启动时做一次明确探测；已经连着 Dadb 长连接时不再额外建连，避免打断它。 */
    fun available(ctx: Context): Boolean = debugEnabled(ctx) && (dadb != null || probePort(ctx))

    /**
     * 当前授权状态。这里只读缓存，不建 socket、不改 SharedPreferences。
     * 授权只能由 probe() 或一次真实 ADB 命令的结果明确改变，避免状态查询本身造成抖动。
     */
    fun status(ctx: Context): Status {
        val auth = classify(
            debug = debugEnabled(ctx),
            authorized = readAuthorized(ctx),
            portChecked = portChecked,
            portOk = lastPortOk,
            hasAuthError = lastAuthError != null,
        )
        val detail = when (auth) {
            Auth.DISABLED -> R.string.adb_perm_disabled
            Auth.AUTHORIZED -> R.string.adb_perm_authorized
            Auth.PORT_CLOSED -> if (Build.VERSION.SDK_INT >= 30) R.string.adb_perm_wireless else R.string.adb_perm_port_closed
            Auth.UNAUTHORIZED ->
                if (Build.VERSION.SDK_INT >= 30 && activePort != 5555) R.string.adb_wireless_pair_hint
                else R.string.adb_perm_unauthorized
            Auth.UNKNOWN -> R.string.adb_perm_unknown
        }
        return Status(auth, detail)
    }

    /** 纯状态判定，便于单测；不碰 Android Context、不做 I/O。 */
    internal fun classify(
        debug: Boolean,
        authorized: Boolean,
        portChecked: Boolean,
        portOk: Boolean,
        hasAuthError: Boolean,
    ): Auth = when {
        !debug -> Auth.DISABLED
        authorized && (!portChecked || portOk) -> Auth.AUTHORIZED
        portChecked && !portOk -> Auth.PORT_CLOSED
        hasAuthError -> Auth.UNAUTHORIZED
        else -> Auth.UNKNOWN
    }

    fun isAuthorized(ctx: Context): Boolean = status(ctx).auth == Auth.AUTHORIZED

    fun statusText(ctx: Context): String = ctx.getString(status(ctx).detail)

    /** 用户主动点“授权 ADB”时调用：连接一次，触发系统授权框；成功后缓存为已授权。 */
    fun authorize(ctx: Context): Status {
        if (!debugEnabled(ctx)) throw KeyFailed(Msg(R.string.adb_debug_off))
        // 用户主动授权时强制重新探测，避免 5 秒缓存挡住刚打开的端口
        portChecked = false
        lastPortAt = 0
        if (!probePort(ctx, discoverWireless = true)) {
            throw KeyFailed(Msg(if (Build.VERSION.SDK_INT >= 30) R.string.adb_wireless_pair_hint else R.string.remote_adb_port_closed))
        }
        try {
            probe(ctx, 15_000) // 网页指令 20 秒超时，留出返回余量
        } catch (e: Exception) {
            // Android 11+ 的无线调试端口使用 TLS 配对，Dadb 只实现了经典 ADB 协议；
            // 端口能发现但握手失败时给用户明确提示，不要显示成普通的“端口未监听”。
            if (Build.VERSION.SDK_INT >= 30 && activePort != 5555) {
                throw KeyFailed(Msg(R.string.adb_wireless_pair_hint))
            }
            throw e
        }
        return status(ctx)
    }

    /** 认证被明确拒绝才撤销“已授权”；连接超时、socket 断开、命令失败都不能当成撤销。 */
    private fun noteFailure(ctx: Context, e: Exception) {
        dadb?.close()
        dadb = null
        val message = e.message ?: e.javaClass.simpleName
        when {
            e is AdbAuthException -> {
                writeAuthorized(ctx, false)
                lastAuthError = message
                // 认证失败说明端口是通的，只是密钥没被接受
                portChecked = true
                lastPortOk = true
            }
            e is AdbConnectException && message.contains("Failed to connect") -> {
                portChecked = true
                lastPortOk = false
            }
            // 命令退出码、shell 流被拒、超时、socket 断开：只断开连接，不碰授权状态
            else -> Unit
        }
    }

    /** 一次真实连接/命令成功，说明端口和密钥都有效；写回状态供后续只读查询。 */
    private fun noteSuccess(ctx: Context) {
        if (!readAuthorized(ctx) || lastAuthError != null) {
            writeAuthorized(ctx, true)
            lastAuthError = null
        }
        portChecked = true
        lastPortOk = true
        lastPortAt = System.currentTimeMillis()
    }

    /** ADB 是否是当前实际控制通道：选了增强 ADB，或无障碍不可用但 ADB 已授权。 */
    fun controlActive(ctx: Context): Boolean =
        Remote.mode() == Remote.Mode.ADB ||
            (BbAccessibilityService.instance == null && isAuthorized(ctx))

    /** Android 13+ 支持 cmd input 直调系统服务；Android 9–12 上 cmd input 无实现且静默返回退出码 0，必须调 input */
    private val cmdInput get() = Build.VERSION.SDK_INT >= 33

    private fun safePackage(pkg: String): String {
        if (!pkg.matches(Regex("[A-Za-z0-9_.]+"))) throw IllegalArgumentException("非法包名")
        return pkg
    }

    /**
     * 通过 ADB 启动应用。ADB 已授权时比后台 startActivity 可靠：
     * Android 10+ 对后台启动 Activity 有限制，网页点“打开”时 startActivity 可能静默失败。
     * component 由 PackageManager 返回的启动 Intent 提供，只允许包名/类名安全字符。
     */
    fun launchApp(ctx: Context, pkg: String, component: String? = null): String {
        val safe = safePackage(pkg)
        val target = component?.takeIf { it.matches(Regex("[A-Za-z0-9_.$/]+")) }
        val cmd = if (target != null) "am start -n $target" else "monkey -p $safe -c android.intent.category.LAUNCHER 1"
        return run(ctx, cmd)
    }

    /** 通过 ADB 强制停止应用（等价于系统“强行停止”，会结束进程和前台界面）。 */
    fun forceStop(ctx: Context, pkg: String): String = run(ctx, "am force-stop ${safePackage(pkg)}")

    /** 当前 ADB 是否走非 5555 的无线调试端口（用于网页显示采集方式）。 */
    fun isWireless(ctx: Context): Boolean = activePort != 5555

    /** 读取当前前台包名（无障碍不可用时用于应用列表的“运行中”判断）；ADB 未授权返回 null。 */
    fun foregroundPackage(ctx: Context): String? {
        if (!isAuthorized(ctx)) return null
        return try {
            val d = dadb ?: connect(ctx)
            val out = d.shell("dumpsys activity activities").allOutput
            noteSuccess(ctx)
            Regex("(?:mResumedActivity|topResumedActivity)[^\\n]*?\\s([A-Za-z0-9_.]+)/")
                .find(out)?.groupValues?.getOrNull(1)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            null
        }
    }

    fun keyevent(ctx: Context, code: Int) = run(ctx, if (cmdInput) "cmd input keyevent $code" else "input keyevent $code")

    fun tap(ctx: Context, x: Int, y: Int) = run(ctx, if (cmdInput) "cmd input tap $x $y" else "input tap $x $y")

    fun swipe(ctx: Context, x1: Int, y1: Int, x2: Int, y2: Int, ms: Int) =
        run(ctx, if (cmdInput) "cmd input swipe $x1 $y1 $x2 $y2 $ms" else "input swipe $x1 $y1 $x2 $y2 $ms")

    /** 打开长连接 shell 流用于按住拖拽连续坐标事件（仅由 Mouse 写入固定整数坐标） */
    @Synchronized
    fun openShell(ctx: Context): dadb.AdbShellStream {
        val d = dadb ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        return try {
            d.openShell("sh")
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }

    /** 强行停止或进程异常退出会导致无障碍被关闭或标为 Crashed；已授权 ADB 时自动恢复（保留其他已开启的服务） */
    fun enableAccessibility(ctx: Context): String {
        val me = "${ctx.packageName}/.BbAccessibilityService"
        val full = "${ctx.packageName}/${BbAccessibilityService::class.java.name}"
        val others = Settings.Secure.getString(ctx.contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES)
            ?.takeUnless { it == "null" }?.split(':')?.filter { it.isNotBlank() && it != me && it != full } ?: emptyList()
        val withMe = (others + me).joinToString(":")
        // 设置列表里已有本服务却仍需开启恢复时（如 Crashed services），只写相同值不会触发重绑，先移除再重新写回
        if (Setup.accessibilitySettingOn(ctx)) {
            val withoutMe = if (others.isEmpty()) "null" else others.joinToString(":")
            return run(ctx, "settings put secure enabled_accessibility_services '$withoutMe' && sleep 1 && settings put secure enabled_accessibility_services '$withMe' && settings put secure accessibility_enabled 1")
        }
        return run(ctx, "settings put secure enabled_accessibility_services '$withMe' && settings put secure accessibility_enabled 1")
    }

    /** 增强模式连接：只握手（读设备特性），不执行命令；没授权时电视上会弹“允许调试吗”，最多等 30 秒 */
    @Synchronized
    fun probe(ctx: Context, timeoutMs: Int = 30_000) {
        if (Settings.Global.getInt(ctx.contentResolver, Settings.Global.ADB_ENABLED, 0) != 1) throw KeyFailed(Msg(R.string.adb_debug_off))
        dadb?.close()
        dadb = null
        try {
            connect(ctx, timeoutMs).supportsFeature("shell_v2")
            noteSuccess(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }

    /** 执行失败时断开，下次重新连接；连接异常原样抛出，由调用方换成原因 */
    @Synchronized
    private fun run(ctx: Context, cmd: String): String {
        val d = dadb ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        val r = try {
            d.shell(cmd)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        noteSuccess(ctx)
        if (r.exitCode != 0) throw KeyFailed(Msg(R.string.adb_exit_code, r.exitCode, r.allOutput.trim()))
        return Lang.log(R.string.adb_done)
    }

    /**
     * ADB 截图（Android 10 及以下、或无障碍不可用时的回退方案）：
     * 通过 shell v2 直接执行 `screencap -p`，从 StdOut 读取原始 PNG 字节；
     * 不落临时文件、不做 base64/od 文本转码，避免大图在 shell 文本层膨胀。
     * 需要 ADB 已连接（127.0.0.1:5555），即设备已开启 USB 调试并授权。
     */
    @Synchronized
    fun screenshot(ctx: Context): ByteArray {
        val pngBytes = screencapRaw(ctx)
        if (pngBytes.isEmpty()) throw IllegalStateException("截图数据为空")
        val bmp = BitmapFactory.decodeByteArray(pngBytes, 0, pngBytes.size)
            ?: throw IllegalStateException("无法解码截图 PNG")
        return try {
            ByteArrayOutputStream().also { bmp.compress(Bitmap.CompressFormat.JPEG, 80, it) }.toByteArray()
        } finally {
            bmp.recycle()
        }
    }

    /** 执行 `screencap -p` 并从 shell v2 的 StdOut 读原始 PNG；非 0 退出码转成可读错误。 */
    private fun screencapRaw(ctx: Context): ByteArray {
        val d = dadb ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        try {
            val sh = d.openShell("screencap -p")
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
                                throw KeyFailed(Msg(R.string.adb_exit_code, code, String(err.toByteArray()).trim()))
                            }
                            noteSuccess(ctx)
                            return out.toByteArray()
                        }
                    }
                }
            } finally {
                sh.close()
            }
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }

    /**
     * 通过 ADB 设置绝对媒体音量。
     *
     * 优先走音量键（KEYCODE_VOLUME_UP/DOWN）：它和网页音量键走同一条 ADB 通道，
     * 在模拟器/电视盒子上比 `media volume` 稳，也不受 `media` 命令在 Android 7 及以下缺失的影响。
     * 只有步数过大或按键无效时，才退回 `media volume`，最后再用本机 AudioManager 兜底。
     */
    fun setVolume(ctx: Context, percent: Int): Int {
        val am = ctx.getSystemService(Context.AUDIO_SERVICE) as android.media.AudioManager
        val max = am.getStreamMaxVolume(android.media.AudioManager.STREAM_MUSIC).coerceAtLeast(1)
        val target = Math.round(percent.coerceIn(0, 100) * max / 100.0).toInt()
        val before = am.getStreamVolume(android.media.AudioManager.STREAM_MUSIC)
        // 没有 ADB 授权时不要尝试连接 5555：否则标准模式下每次拖滑块都要等一次连接超时
        val adb = Adb.isAuthorized(ctx) || (Adb.controlActive(ctx) && !Remote.connecting)

        // ADB 模式/无障碍不可用：先用按键把音量推到目标值，避免依赖 media 命令
        if (adb && before != target) {
            try {
                volumeKeySteps(before, target)?.let { (code, steps) ->
                    runVolumeKeys(ctx, code, steps)
                }
            } catch (_: Exception) {
                // 按键失败不在这里报错，下面继续走 media / AudioManager 兜底
            }
        }

        var now = am.getStreamVolume(android.media.AudioManager.STREAM_MUSIC)
        // 步数过大、按键被系统策略吞掉，或 ADB 不在控制模式时，再尝试绝对设置
        if (adb && now != target) {
            try {
                run(ctx, "media volume --stream 3 --set $target")
            } catch (_: Exception) {
                try { run(ctx, "cmd media_session volume --stream 3 --set $target") } catch (_: Exception) {}
            }
            now = am.getStreamVolume(android.media.AudioManager.STREAM_MUSIC)
        }

        // 标准模式下无障碍正常、但本机 AudioManager 仍被 ROM 忽略时，ADB 已授权就用按键兜底
        if (adb && now != target) {
            try {
                volumeKeySteps(now, target)?.let { (code, steps) ->
                    runVolumeKeys(ctx, code, steps)
                }
            } catch (_: Exception) {}
            now = am.getStreamVolume(android.media.AudioManager.STREAM_MUSIC)
        }

        // ADB 命令失败或被 ROM 忽略时，保证滑块仍然生效
        if (now != target) {
            am.setStreamVolume(android.media.AudioManager.STREAM_MUSIC, target, 0)
            now = am.getStreamVolume(android.media.AudioManager.STREAM_MUSIC)
        }
        return now * 100 / max
    }

    /** 纯计算：从 current 到 target 需要发哪个音量键、几次。便于单测，不碰 Android Context。 */
    internal fun volumeKeySteps(current: Int, target: Int): Pair<Int, Int>? {
        val delta = target - current
        if (delta == 0) return null
        val code = if (delta > 0) KeyEvent.KEYCODE_VOLUME_UP else KeyEvent.KEYCODE_VOLUME_DOWN
        return code to abs(delta)
    }

    /** 一次 shell 里连发多个音量键；步数过大时交给 media 命令，避免拉起过多 input 进程。 */
    private fun runVolumeKeys(ctx: Context, code: Int, steps: Int) {
        if (steps <= 0) return
        if (steps > 30) throw IllegalStateException("volume step too large: $steps")
        val prefix = if (cmdInput) "cmd input keyevent" else "input keyevent"
        val cmd = (1..steps).joinToString("; ") { "$prefix $code" }
        run(ctx, cmd)
    }

    /** 归一化坐标 -> ADB 当前显示坐标；与无障碍 GestureDescription 使用同一套屏幕尺寸。 */
    private fun displaySize(ctx: Context): Pair<Int, Int> {
        val wm = ctx.getSystemService(WindowManager::class.java)
        return if (Build.VERSION.SDK_INT >= 30) {
            val b = wm.maximumWindowMetrics.bounds
            b.width().coerceAtLeast(1) to b.height().coerceAtLeast(1)
        } else {
            @Suppress("DEPRECATION")
            Point().also { wm.defaultDisplay.getRealSize(it) }.let { it.x.coerceAtLeast(1) to it.y.coerceAtLeast(1) }
        }
    }

    private fun point(nx: Double, ny: Double, w: Int, h: Int): Pair<Int, Int> =
        (nx.coerceIn(0.0, 1.0) * (w - 1)).roundToInt() to
            (ny.coerceIn(0.0, 1.0) * (h - 1)).roundToInt()

    fun tapNormalized(ctx: Context, nx: Double, ny: Double): String {
        val (w, h) = displaySize(ctx)
        val (x, y) = point(nx, ny, w, h)
        return tap(ctx, x, y)
    }

    fun longPressNormalized(ctx: Context, nx: Double, ny: Double): String {
        val (w, h) = displaySize(ctx)
        val (x, y) = point(nx, ny, w, h)
        // 同点滑动 650ms 等价于长按，兼容没有 motionevent 的低版本
        return swipe(ctx, x, y, x, y, 650)
    }

    fun swipeNormalized(ctx: Context, nx1: Double, ny1: Double, nx2: Double, ny2: Double, ms: Int): String {
        val (w, h) = displaySize(ctx)
        val (x1, y1) = point(nx1, ny1, w, h)
        val (x2, y2) = point(nx2, ny2, w, h)
        return swipe(ctx, x1, y1, x2, y2, ms)
    }

    /** 滚轮：dy>0 向下滚，与无障碍 remoteScroll 的方向保持一致。 */
    fun scrollNormalized(ctx: Context, nx: Double, ny: Double, dy: Double): String {
        if (dy == 0.0) return ""
        val (w, h) = displaySize(ctx)
        val (cx, cy) = point(nx, ny, w, h)
        val frac = (abs(dy) / 600.0).coerceIn(0.15, 0.6)
        val dist = (h * frac).toFloat()
        val dir = if (dy > 0) 1f else -1f
        val y1 = (cy + dir * dist / 2f).coerceIn(0f, (h - 1).toFloat()).roundToInt()
        val y2 = (cy - dir * dist / 2f).coerceIn(0f, (h - 1).toFloat()).roundToInt()
        return swipe(ctx, cx, y1, cx, y2, 150)
    }

    private fun connect(ctx: Context, readTimeoutMs: Int = 30_000): Dadb {
        val priv = File(ctx.filesDir, "adbkey")
        val pub = File(ctx.filesDir, "adbkey.pub")
        if (!priv.exists()) AdbKeyPair.generate(priv, pub)
        // 读超时 30 秒：首次连接要等用户在电视上点“允许”；拒绝或没人点时报错，不无限等待
        return try {
            Dadb.create("127.0.0.1", activePort, AdbKeyPair.read(priv, pub), 3000, readTimeoutMs).also { dadb = it }
        } catch (e: Exception) {
            dadb = null
            Diag.log("[ADB] 连接 127.0.0.1:$activePort 失败：${e.message ?: e.javaClass.simpleName}")
            throw e
        }
    }
}
