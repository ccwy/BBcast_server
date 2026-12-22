package com.bbcast.tv

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Point
import android.media.AudioManager
import android.os.Build
import android.provider.Settings
import android.view.KeyEvent
import android.view.WindowManager
import dadb.AdbAuthException
import dadb.AdbConnectException
import dadb.AdbKeyPair
import dadb.Dadb
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.IOException
import java.net.InetSocketAddress
import java.net.Socket
import kotlin.math.abs
import kotlin.math.roundToInt

/** 按键白名单：网页只能发这些按键，任何通道都不接受任意命令。label 用于设备顶部浮标 */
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
    // 网页输入面板的“退格”“回车”：作用于设备上获得焦点的输入框（无障碍改文本，增强模式发 ADB 按键）
    DEL(KeyEvent.KEYCODE_DEL, null, R.string.k_del),
    ENTER(KeyEvent.KEYCODE_ENTER, null, R.string.k_enter),
}

object Keys {
    /**
     * 网页按键按遥控方式分发。ADB 控制可用时，返回/主页/最近任务、音量/静音和输入面板按键优先走 ADB；
     * 否则返回/主页走无障碍全局动作，音量/静音/设备设置走系统接口。
     * 其余按键：标准模式 Android 13+ 走全局动作、更早的走焦点导航；增强模式走 IP 控制或 ADB。
     * 按键没有生效时抛 KeyFailed。
     */
    fun dispatch(ctx: Context, key: Key): String {
        fun a11y() = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
        // 虚拟屏是独立 display，必须用 ADB 的 -d 参数注入，不能走无障碍/默认屏幕。
        // 虚拟 display 没有系统 Launcher，HOME 直接拉回我们自己的虚拟桌面。
        if (VirtualScreen.controlActive) {
            if (key == Key.HOME) {
                VirtualScreen.home()
                return "虚拟屏主页"
            }
            if (key !in setOf(Key.POWER, Key.VOL_UP, Key.VOL_DOWN, Key.MUTE)) {
                return Adb.keyevent(ctx, key.code)
            }
        }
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
/**
 * shell 引擎（虚拟屏/内录）stdout 日志落点：优先应用专属外部缓存
 * （Android/data/<pkg>/cache，shell 可写、卸载时系统一并删除）；
 * 无外部存储时才退到 /data/local/tmp，并在停止/读回后删除，避免卸载残留。
 */
object EngineLog {
    fun path(ctx: Context, name: String): String {
        val dir = ctx.externalCacheDir
        if (dir != null) {
            dir.mkdirs()
            return File(dir, name).absolutePath
        }
        return "/data/local/tmp/$name"
    }

    fun isFallback(path: String): Boolean = path.startsWith("/data/local/tmp/")

    /** 清理旧版本写在 /data/local/tmp 的引擎日志残留。 */
    fun cleanupLegacy(ctx: Context, name: String) {
        runCatching { Adb.exec(ctx, "rm -f /data/local/tmp/$name") }
    }

    fun removeFallback(ctx: Context, path: String) {
        if (isFallback(path)) runCatching { Adb.exec(ctx, "rm -f '$path'") }
    }
}

object Adb {
    enum class Auth { AUTHORIZED, UNAUTHORIZED, DISABLED, PORT_CLOSED }
    /** detail 是本机文案资源；code 是给网页的稳定代码，网页按自己的语言显示，不受设备语言影响 */
    data class Status(val auth: Auth, val detail: Int, val code: String = "unknown")

    @Volatile private var transport: AdbTransport? = null
    /** 当前经典 Dadb 连接创建时的读/写超时：0=无超时安装连接，可批量
     *  复用（无线连接也记 0，靠 activePort 区分通道）；验活 8 秒/普通
     *  30 秒连接装大包会被读超时杀流，安装时仍重建一次。Dadb 公开
     *  create 不暴露写超时、默认 10 秒，安装连接须直建 DadbImpl 并把
     *  writeTimeoutMillis 设 0，否则 pm 慢消费 stdin 时写端先被杀。 */
    @Volatile private var transportReadTimeoutMs = 0
    @Volatile private var transportWriteTimeoutMs = 0L
    @Volatile private var installing = false
    private const val PORT_CACHE_MS = 5_000L
    private const val PREF = "adb_permission"
    private const val KEY_AUTHORIZED = "authorized" // 旧版全局标记，迁移后删除
    private const val KEY_AUTHORIZED_USB = "authorized_usb"
    private const val KEY_AUTHORIZED_WIRELESS = "authorized_wireless"
    private const val KEY_PORT = "port"
    private const val KEY_PORT_VER = "port_ver"

    /** ADB 两条通道：授权证据、开关、回退都按通道分开，一条被拒不污染另一条。 */
    enum class Channel { USB, WIRELESS }

    private val authLock = Any()
    @Volatile private var lastAuthorizedUsb: Boolean? = null
    @Volatile private var lastAuthorizedWireless: Boolean? = null
    @Volatile private var lastAuthError: String? = null
    @Volatile private var lastPortOk = false
    /** 状态判定用的端口通否：有已授权通道时只认已授权通道的端口，另一条未授权
     *  通道端口通不能让状态报已授权（实际连接会堵在未授权通道的弹窗等待）。 */
    @Volatile private var lastStatusPortOk = false
    @Volatile private var lastPortAt = 0L
    @Volatile private var portChecked = false
    /** USB 通道自己的 5555 端口通否：USB 小开关只认 USB 通道，不能拿无线
     *  通道的端口/授权证据冒充 USB 已授权（两开关分开）。 */
    @Volatile private var lastUsbPortChecked = false
    @Volatile private var lastUsbPortOk = false
    @Volatile private var activePort = 5555
    @Volatile private var activeHost = "127.0.0.1"
    /** 无线静默安装重连失败冷却：批量多包排队时，第一包重新发现+重连仍失败，
     *  后续包在冷却内直接回退，不逐包 mDNS 发现+连接形成重连风暴；
     *  冷却只挡安装路径，手动授权/配对不受影响，任一无线连接成功即清。 */
    @Volatile private var wirelessInstallBlockedUntil = 0L
    @Volatile private var lastWirelessInstallError: String? = null

    private fun prefs(ctx: Context) = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)

    /** 普通命令可复用的存量连接：无读超时的经典安装连接只服务安装，
     *  普通命令复用会因命令挂起无限等（且持锁堵后续 ADB），非安装期
     *  先关掉它、由调用方按普通有限读超时重连；无线安装后已恢复有限
     *  读超时，可直接复用。 */
    private fun existingNormalTransport(): AdbTransport? {
        val existing = transport ?: return null
        if (!installing && activePort == 5555 &&
            (transportReadTimeoutMs == 0 || transportWriteTimeoutMs == 0L)) {
            runCatching { existing.close() }
            transport = null
            return null
        }
        return existing
    }

    /**
     * 授权结果按通道持久化：只有该通道真实连接/shell 成功（noteSuccess）才写 true，
     * 只有该通道认证被明确拒绝才写 false；开关变化、配对标记、端口可连都不写。
     * 无线配对被撤销只清无线证据，USB 密钥仍有效时状态不被连带打成未授权，反之亦然。
     * 系统侧撤销授权要等下次该通道连接被拒才感知，这是只读状态查询不建连的固有边界。
     */
    private fun writeAuthorized(ctx: Context, channel: Channel, ok: Boolean) {
        synchronized(authLock) {
            migrateLegacyAuthorizedLocked(ctx)
            when (channel) {
                Channel.USB -> lastAuthorizedUsb = ok
                Channel.WIRELESS -> lastAuthorizedWireless = ok
            }
            prefs(ctx).edit()
                .putBoolean(
                    if (channel == Channel.USB) KEY_AUTHORIZED_USB else KEY_AUTHORIZED_WIRELESS, ok,
                )
                .apply()
        }
    }

    private fun readAuthorized(ctx: Context, channel: Channel): Boolean = synchronized(authLock) {
        migrateLegacyAuthorizedLocked(ctx)
        when (channel) {
            Channel.USB -> lastAuthorizedUsb
                ?: prefs(ctx).getBoolean(KEY_AUTHORIZED_USB, false).also { lastAuthorizedUsb = it }
            Channel.WIRELESS -> lastAuthorizedWireless
                ?: prefs(ctx).getBoolean(KEY_AUTHORIZED_WIRELESS, false).also { lastAuthorizedWireless = it }
        }
    }

    /**
     * 旧版只有一个全局 authorized，分不清证据来自哪条通道。迁移时两通道都记上
     * （旧值 true 至少证明一条通道通过过），随后哪条被拒就只清哪条、哪条成功就
     * 刷新哪条，证据很快收敛到真实口径；不迁移则升级后已授权设备会误报未授权。
     * 迁移后删旧键，防止某通道被清后旧值把证据重新种回来。
     */
    private fun migrateLegacyAuthorizedLocked(ctx: Context) {
        val p = prefs(ctx)
        if (!p.contains(KEY_AUTHORIZED)) return
        val legacy = p.getBoolean(KEY_AUTHORIZED, false)
        val ed = p.edit().remove(KEY_AUTHORIZED)
        if (!p.contains(KEY_AUTHORIZED_USB)) {
            ed.putBoolean(KEY_AUTHORIZED_USB, legacy)
            if (lastAuthorizedUsb == null) lastAuthorizedUsb = legacy
        }
        if (!p.contains(KEY_AUTHORIZED_WIRELESS)) {
            ed.putBoolean(KEY_AUTHORIZED_WIRELESS, legacy)
            if (lastAuthorizedWireless == null) lastAuthorizedWireless = legacy
        }
        ed.apply()
    }

    /** 当前开关开着的通道里是否有真实授权证据（关着的通道证据不算数）。 */
    private fun readAnyAuthorized(ctx: Context): Boolean =
        (debugEnabled(ctx) && readAuthorized(ctx, Channel.USB)) ||
            (wirelessReady(ctx) && readAuthorized(ctx, Channel.WIRELESS))

    /** 只读系统开关，不在这里清除授权；USB 调试关掉再打开时，原来的密钥通常仍然有效。 */
    private fun debugEnabled(ctx: Context): Boolean =
        Settings.Global.getInt(ctx.contentResolver, Settings.Global.ADB_ENABLED, 0) == 1

    /** 无线通道可用：无线调试开启且已配对。USB 调试关不影响无线 TLS 通道走 ADB。 */
    fun wirelessReady(ctx: Context): Boolean =
        WirelessAdb.supported() && WirelessAdb.isWirelessDebuggingEnabled(ctx) && WirelessAdb.isPaired(ctx)

    /** 任一 ADB 通道开关开着（USB 或已配对无线），供入口按钮显隐判定。 */
    fun anyChannelOn(ctx: Context): Boolean = debugEnabled(ctx) || wirelessReady(ctx)

    /**
     * 通道尝试顺序：开关关着的通道不试（5555 还监听也不回退、无线关了不打保存
     * 端点不做 mDNS）；有真实授权证据的通道优先，避免 USB 未授权时先堵满授权
     * 弹窗等待才轮到已授权无线；同为未授权时已配对无线在前（认证失败快、
     * 不弹框），USB 弹窗等待放最后。两通道都已授权时上次成功通道在前少折腾。
     */
    private fun channelOrder(ctx: Context, only: Channel? = null): List<Channel> {
        val available = mutableListOf<Channel>()
        if (debugEnabled(ctx)) available.add(Channel.USB)
        if (wirelessReady(ctx)) available.add(Channel.WIRELESS)
        val activeChannel = if (activePort == 5555) Channel.USB else Channel.WIRELESS
        fun rank(channel: Channel): Int = when {
            readAuthorized(ctx, channel) && channel == activeChannel -> 0
            readAuthorized(ctx, channel) -> 1
            // 同为未授权：已配对无线认证失败快、不弹框，排在 USB 弹窗等待前面，
            // 不能因 active 默认 5555 就先堵 USB。
            channel == Channel.WIRELESS -> 2
            else -> 3
        }
        return available
            .filter { only == null || it == only }
            .sortedBy { rank(it) }
    }

    /**
     * 一次性探测端口。只探开关开着的通道，按 channelOrder 选第一个 TCP 通的；
     * 已授权通道端口已通时不做无谓 mDNS 发现拖慢。只在“授权”“无线配对”
     * “看屏启动”等明确动作时调用，状态查询只读缓存。
     */
    private fun probePort(
        ctx: Context,
        discoverWireless: Boolean = false,
        discoverTimeoutMs: Long = 3_000,
    ): Boolean {
        val now = System.currentTimeMillis()
        // 缓存的 active 通道开关已被关掉时缓存作废，不能拿关着的通道报端口通
        val activeChannelOn = if (activePort == 5555) debugEnabled(ctx) else wirelessReady(ctx)
        if (portChecked && activeChannelOn && now - lastPortAt < PORT_CACHE_MS) return lastPortOk
        lastPortAt = now
        // 旧版可能把无线配对端口存进 port，与合法连接端口无法区分：无版本标记的
        // 非 5555 存量一律清掉，下次靠重新发现，不拿配对端口当连接端口打。
        var saved = prefs(ctx).getInt(KEY_PORT, 5555)
        if (prefs(ctx).getInt(KEY_PORT_VER, 0) < 2) {
            if (saved != 5555) saved = 5555
            prefs(ctx).edit().putInt(KEY_PORT, saved).putInt(KEY_PORT_VER, 2).apply()
        }
        fun tcpOk(host: String, port: Int): Boolean = try {
            Socket().use { it.connect(InetSocketAddress(host, port), 800) }
            true
        } catch (_: Exception) {
            false
        }
        val order = channelOrder(ctx)
        val wirelessOn = WirelessAdb.supported() && WirelessAdb.isWirelessDebuggingEnabled(ctx)
        val paired = WirelessAdb.isPaired(ctx)
        // 已知无线端点：保存值与内存 active（坏端点认证失败时已清，不会再排进来）
        val knownWireless = linkedSetOf<Pair<String, Int>>()
        if (WirelessAdb.savedPort(ctx) > 0) {
            knownWireless.add(WirelessAdb.savedHost(ctx) to WirelessAdb.savedPort(ctx))
        }
        if (saved != 5555) knownWireless.add(WirelessAdb.savedHost(ctx) to saved)
        if (activePort != 5555) knownWireless.add(activeHost to activePort)

        data class Candidate(val channel: Channel, val host: String, val port: Int, val open: Boolean)
        fun candidates(discovered: Pair<String, Int>?): List<Candidate> {
            val out = mutableListOf<Candidate>()
            for (channel in order) {
                when (channel) {
                    Channel.USB -> out.add(Candidate(channel, "127.0.0.1", 5555, tcpOk("127.0.0.1", 5555)))
                    Channel.WIRELESS -> {
                        // 现发现端口排在保存旧端口前面：随机端口每次开关都变，旧值多半过期
                        val endpoints = linkedSetOf<Pair<String, Int>>()
                        discovered?.let { endpoints.add(it) }
                        endpoints.addAll(knownWireless)
                        for ((host, port) in endpoints) {
                            out.add(Candidate(channel, host, port, tcpOk(host, port)))
                        }
                    }
                }
            }
            // 无线开但未配对：只在没有可连通道时发现一次，让 authorize 能报“请先配对”
            // 而不是误报端口未开；不作为可连接通道排进 order。
            if (discovered != null && Channel.WIRELESS !in order && wirelessOn && !paired) {
                out.add(
                    Candidate(
                        Channel.WIRELESS, discovered.first, discovered.second,
                        tcpOk(discovered.first, discovered.second),
                    )
                )
            }
            return out
        }
        var list = candidates(null)
        val authorizedOpen = list.any { it.open && readAuthorized(ctx, it.channel) }
        val wirelessKnownOpen = list.any { it.open && it.channel == Channel.WIRELESS }
        val anyOpen = list.any { it.open }
        val needDiscover = discoverWireless && wirelessOn && !authorizedOpen && when {
            paired -> Channel.WIRELESS in order && !wirelessKnownOpen
            else -> !anyOpen
        }
        if (needDiscover) {
            // 已有可连通道时发现只为抢优先，不必等满超时
            val timeout = if (anyOpen) minOf(discoverTimeoutMs, 3_000L) else discoverTimeoutMs
            WirelessAdb.discoverConnect(ctx, timeout)?.let { found ->
                if (paired) WirelessAdb.remember(ctx, found.host, found.port)
                list = candidates(found.host to found.port)
            }
        }
        val picked = list.firstOrNull { it.open }
        val usbCandidate = list.firstOrNull { it.channel == Channel.USB }
        lastUsbPortChecked = usbCandidate != null
        lastUsbPortOk = usbCandidate?.open == true
        lastPortOk = picked != null
        lastStatusPortOk = if (order.any { readAuthorized(ctx, it) }) {
            list.any { it.open && readAuthorized(ctx, it.channel) }
        } else {
            lastPortOk
        }
        if (picked != null) {
            activeHost = picked.host
            activePort = picked.port
            if (saved != picked.port) {
                prefs(ctx).edit().putInt(KEY_PORT, picked.port).putInt(KEY_PORT_VER, 2).apply()
            }
            if (picked.channel == Channel.WIRELESS && paired) {
                WirelessAdb.remember(ctx, picked.host, picked.port)
            }
        }
        portChecked = true
        return lastPortOk
    }

    /** 看屏启动时做一次明确探测；已经连着长连接时不再额外建连，避免打断它。 */
    fun available(ctx: Context): Boolean = anyChannelOn(ctx) && (transport != null || probePort(ctx, discoverWireless = wirelessReady(ctx)))

    /**
     * 当前授权状态。这里只读缓存，不建 socket、不改 SharedPreferences。
     * 授权只能由 probe() 或一次真实 ADB 命令的结果明确改变，避免状态查询本身造成抖动。
     */
    fun status(ctx: Context): Status {
        val debug = debugEnabled(ctx)
        val wirelessOn = WirelessAdb.supported() && WirelessAdb.isWirelessDebuggingEnabled(ctx)
        val paired = WirelessAdb.isPaired(ctx)
        val wireless = wirelessOn && paired
        val usbAuthorized = readAuthorized(ctx, Channel.USB)
        val wirelessAuthorized = readAuthorized(ctx, Channel.WIRELESS)
        val auth = classify(
            debug = debug,
            wirelessOn = wirelessOn,
            wirelessPaired = paired,
            usbAuthorized = usbAuthorized,
            wirelessAuthorized = wirelessAuthorized,
            portChecked = portChecked,
            portOk = lastStatusPortOk,
        )
        // 已授权文案按实际授权通道：只认开关开着且有证据的通道，USB 关时
        // 无线授权只能报已授权（无线），不能报已授权（USB）；两通道都有证据
        // 时按当前 active 通道报。
        val authorizedWireless = authorizedChannel(
            debug = debug, wireless = wireless,
            usbAuthorized = usbAuthorized, wirelessAuthorized = wirelessAuthorized,
            activePort = activePort,
        ) == Channel.WIRELESS
        val wirelessWaiting = wirelessOn && !paired
        // 只有无线通道开着时，端口/未授权文案不能再写 5555/USB 那一套
        val wirelessOnly = wireless && !debug
        val detail = when (auth) {
            Auth.DISABLED -> R.string.adb_perm_disabled
            Auth.AUTHORIZED -> if (authorizedWireless)
                R.string.adb_perm_authorized_wireless else R.string.adb_perm_authorized_usb
            Auth.PORT_CLOSED -> when {
                wirelessWaiting -> R.string.adb_perm_wireless
                wirelessOnly -> R.string.adb_perm_wireless_port_closed
                else -> R.string.adb_perm_port_closed
            }
            Auth.UNAUTHORIZED -> when {
                wirelessWaiting -> R.string.adb_wireless_pair_required
                wirelessOnly -> R.string.adb_perm_wireless_unverified
                activePort != 5555 -> R.string.adb_wireless_pair_hint
                else -> R.string.adb_perm_unauthorized
            }
        }
        val code = when (auth) {
            Auth.DISABLED -> "disabled"
            Auth.AUTHORIZED -> if (authorizedWireless)
                "authorized_wireless" else "authorized_usb"
            Auth.PORT_CLOSED -> when {
                wirelessWaiting -> "wireless"
                wirelessOnly -> "wireless_port_closed"
                else -> "port_closed"
            }
            Auth.UNAUTHORIZED -> when {
                wirelessWaiting -> "wireless_pair_required"
                wirelessOnly -> "wireless_unverified"
                activePort != 5555 -> "wireless_pair_hint"
                else -> "unauthorized"
            }
        }
        return Status(auth, detail, code)
    }

    /** 纯状态判定，便于单测；不碰 Android Context、不做 I/O。 */
    internal fun classify(
        debug: Boolean,
        wirelessOn: Boolean = false,
        wirelessPaired: Boolean = false,
        usbAuthorized: Boolean,
        wirelessAuthorized: Boolean = false,
        portChecked: Boolean,
        portOk: Boolean,
    ): Auth = when {
        // 两通道开关都关才算未开启；只开无线未配对不是 DISABLED，是未授权
        !debug && !wirelessOn -> Auth.DISABLED
        // 端口已探明未监听优先于授权缓存：授权过但现在连不上，不能报已授权
        portChecked && !portOk -> Auth.PORT_CLOSED
        // AUTHORIZED 只认开关开着的通道的真实授权证据（成功连接/shell 写入、
        // 该通道认证被拒清除）；只开开关、无线已配对、端口可连都不等于已授权，
        // 另一条关着的通道的证据也不算数。
        (debug && usbAuthorized) || (wirelessOn && wirelessPaired && wirelessAuthorized) ->
            Auth.AUTHORIZED
        else -> Auth.UNAUTHORIZED
    }

    /**
     * 已授权 detail 该报哪条通道：候选=开关开着且有真实授权证据的通道；
     * 只有一个候选就报它（USB 关、无线已授权必报无线），两个候选按
     * activePort 的当前通道报。无候选返回 null。
     */
    internal fun authorizedChannel(
        debug: Boolean,
        wireless: Boolean,
        usbAuthorized: Boolean,
        wirelessAuthorized: Boolean,
        activePort: Int,
    ): Channel? {
        val usb = debug && usbAuthorized
        val wifi = wireless && wirelessAuthorized
        return when {
            usb && wifi -> if (activePort == 5555) Channel.USB else Channel.WIRELESS
            wifi -> Channel.WIRELESS
            usb -> Channel.USB
            else -> null
        }
    }

    /**
     * USB 通道自己的状态（客户端 USB 调试小开关用）：只看 USB 开关、
     * USB 授权证据与 5555 端口，无线已授权不能让它显示 USB 已授权。
     */
    fun usbAuth(ctx: Context): Auth = classify(
        debug = debugEnabled(ctx),
        wirelessOn = false,
        wirelessPaired = false,
        usbAuthorized = readAuthorized(ctx, Channel.USB),
        wirelessAuthorized = false,
        portChecked = lastUsbPortChecked,
        portOk = lastUsbPortOk,
    )

    fun isAuthorized(ctx: Context): Boolean = status(ctx).auth == Auth.AUTHORIZED

    fun statusText(ctx: Context): String = ctx.getString(status(ctx).detail)

    /** 端口未监听冷却按通道分开：无线端口未监听的冷却不能挡 USB
     *  开关开启后的握手，反之亦然（双通道设备全盘共用一个冷却
     *  会互相吞触发）。 */
    @Volatile private var lastAutoUsbPortAttemptAt = 0L
    @Volatile private var lastAutoWirelessPortAttemptAt = 0L
    @Volatile private var autoUsbHandshakeAttempted = false
    /** 上次自动 USB 握手发起时刻：无障碍开启 USB 的专属路径与开关
     *  监听路径由同一次开启触发时，只握手一次，拒绝不紧接着再弹。 */
    @Volatile private var lastAutoUsbHandshakeAt = 0L
    /** 本次 USB 开启是否已被开关监听/无障碍路径认领：同一次开启
     *  只重置一次已尝试标记、只握手一轮；开关关闭时清除认领，
     *  下次关→开是新的一次开启，拒绝后重拨开关可重试。 */
    @Volatile private var usbOpeningClaimed = false
    @Volatile private var autoWirelessHandshakeAttempted = false
    /** 自动握手统一运行门：autoAuthorize 与 authorizeAfterUsbEnabled
     *  共用，先到者握手，后到者等待/跳过，不双握手双弹窗。 */
    private val autoAuthorizeRunning = java.util.concurrent.atomic.AtomicBoolean(false)
    /** root 补 ADB 授权进行中计数：它写 adb_enabled=1 会触发开关
     *  监听，但 root 路径自己写公钥重启 adbd 后直握复核，监听
     *  路径此时抢先握手会打中未加载公钥的旧 adbd 弹框，须让路。 */
    private val rootAdbProvisioning = java.util.concurrent.atomic.AtomicInteger(0)

    /**
     * 自动授权入口：按触发来源与系统版本分类走 [AdbAutoAuth] 计划，
     * 不再一条全盘路径打所有通道。连接/onResume 通用补握手两通道
     * 都试；USB 开关开启只打 USB 通道（见 onUsbDebuggingTurnedOn）。
     * 已信任静默授权，未信任 USB 弹系统授权框、无线认证失败需重新
     * 配对。实际握手按通道每一次开启只发起一次：拒绝/忽略超时后
     * 同一次开启不反复弹框，重拨开关/下次进程/手动点 ADB 项可重试；
     * 端口未监听不算握手尝试，只记该通道 5 秒冷却。
     * 本函数不持 Adb 锁：probe 工作线程要拿同一把锁，持锁 join
     * 会自堵到看门狗超时。
     */
    fun autoAuthorize(ctx: Context) =
        runAutoAuthorize(ctx, AdbAutoAuth.Trigger.CONNECT_OR_RESUME, logPortClosed = true)

    private fun usbChannelAuthorized(ctx: Context): Boolean =
        debugEnabled(ctx) && readAuthorized(ctx, Channel.USB)

    private fun runAutoAuthorize(
        ctx: Context,
        trigger: AdbAutoAuth.Trigger,
        logPortClosed: Boolean,
    ) {
        val plan = AdbAutoAuth.plan(Build.VERSION.SDK_INT, trigger)
        // USB 调试看门狗关=不自动尝试 ADB 授权（前台 onResume 也不弹
        // 授权框）；手动点「授权 ADB」走 authorize()，不受此门控。
        if (plan.respectWatchdog && !Watchdogs.enabled(ctx, Watchdogs.USB_DEBUG)) return
        if (plan.targets.none { channel ->
                when (channel) {
                    Channel.USB -> debugEnabled(ctx)
                    Channel.WIRELESS -> wirelessReady(ctx)
                }
            }) return
        fun satisfied(): Boolean = AdbAutoAuth.alreadySatisfied(
            plan,
            usbAuthorized = usbChannelAuthorized(ctx),
            usbPortOk = lastUsbPortOk,
            wirelessAuthorized = wirelessReady(ctx) && readAuthorized(ctx, Channel.WIRELESS),
            wirelessPortOk = lastPortOk && activePort != 5555,
        )
        if (satisfied()) return
        fun pendingChannels(): List<Channel> = channelOrder(ctx).filter { channel ->
            channel in plan.targets && when (channel) {
                Channel.USB -> !autoUsbHandshakeAttempted
                Channel.WIRELESS -> !autoWirelessHandshakeAttempted
            }
        }
        if (pendingChannels().isEmpty()) return
        // 统一运行门只做串行化、不吞明确触发：通用补握手等首路完成
        // 即返回；明确 USB 开启等首路完成后复核，未授权未尝试则
        // 接手握手，不因并发被静默丢弃。
        while (!autoAuthorizeRunning.compareAndSet(false, true)) {
            val deadline = System.currentTimeMillis() + 45_000L
            try {
                while (autoAuthorizeRunning.get() && System.currentTimeMillis() < deadline) {
                    Thread.sleep(200)
                }
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
                return
            }
            if (trigger == AdbAutoAuth.Trigger.CONNECT_OR_RESUME) return
            if (satisfied() || pendingChannels().isEmpty()) return
        }
        try {
            // 拿到运行权后复核：并发触发时另一路可能刚完成握手
            if (satisfied()) return
            // 逐目标通道握手：已授权通道优先静默成功即停；某通道
            // 端口未监听不消耗其本次机会，另一目标通道照常试。
            for (channel in pendingChannels()) {
                val name = if (channel == Channel.USB) "USB" else "无线"
                val cooldownAt = when (channel) {
                    Channel.USB -> lastAutoUsbPortAttemptAt
                    Channel.WIRELESS -> lastAutoWirelessPortAttemptAt
                }
                if (System.currentTimeMillis() - cooldownAt < 5_000L) continue
                portChecked = false
                lastUsbPortChecked = false
                lastPortAt = 0L
                val anyOpen = probePort(ctx, discoverWireless = channel == Channel.WIRELESS)
                // 成功判定按通道：无线已授权不能让 USB 目标计划提前
                // 返回、USB 仍未授权却当作完成。
                val channelAuthorized = when (channel) {
                    Channel.USB -> usbChannelAuthorized(ctx) && lastUsbPortOk
                    Channel.WIRELESS -> wirelessReady(ctx) &&
                        readAuthorized(ctx, Channel.WIRELESS) && lastPortOk && activePort != 5555
                }
                if (channelAuthorized) return
                val channelOpen = anyOpen && when (channel) {
                    Channel.USB -> lastUsbPortOk
                    Channel.WIRELESS -> lastPortOk && activePort != 5555
                }
                if (!channelOpen) {
                    when (channel) {
                        Channel.USB -> lastAutoUsbPortAttemptAt = System.currentTimeMillis()
                        Channel.WIRELESS ->
                            lastAutoWirelessPortAttemptAt = System.currentTimeMillis()
                    }
                    // 开关开启后的等待重试只记首轮，末轮由调用方汇总，
                    // 不每 6 秒刷一条端口未监听
                    if (logPortClosed) {
                        Diag.log("[ADB] 自动授权：$name 通道端口未监听，跳过握手（5 秒后可重试）")
                    }
                    continue
                }
                when (channel) {
                    Channel.USB -> {
                        autoUsbHandshakeAttempted = true
                        lastAutoUsbHandshakeAt = System.currentTimeMillis()
                    }
                    Channel.WIRELESS -> autoWirelessHandshakeAttempted = true
                }
                Diag.log("[ADB] 自动授权握手发起（$name 通道，已信任静默，未信任弹系统授权框）")
                try {
                    probe(ctx, 20_000, only = channel)
                    when (channel) {
                        Channel.USB -> lastAutoUsbPortAttemptAt = 0L
                        Channel.WIRELESS -> lastAutoWirelessPortAttemptAt = 0L
                    }
                    Diag.log("[ADB] 自动授权成功（$name 通道）")
                    return
                } catch (e: Exception) {
                    // 用户拒绝/超时是正常分支：该通道本次开启不再自动
                    // 弹框，继续试另一目标通道；手动入口不受限制。
                    Diag.log("[ADB] 自动授权握手未成功（$name 通道）：${e.message ?: e.javaClass.simpleName}，保持未授权，本次开启该通道不再自动弹框（可手动点 ADB 权限项）")
                }
            }
        } finally {
            autoAuthorizeRunning.set(false)
        }
    }

    private val usbTurnedOnWatchRunning = java.util.concurrent.atomic.AtomicBoolean(false)
    /** 等待端口期间开关关→开又来一次开启事件：不丢弃，当前等待
     *  结束后按新的一次开启重新认领重试。 */
    @Volatile private var usbReopenPending = false

    /** USB 调试开关关闭：清除本次开启认领，下次关→开重新认领重试。 */
    fun onUsbDebuggingTurnedOff() {
        usbOpeningClaimed = false
    }

    /**
     * USB 调试开关由关变开（Agent 监听 ADB_ENABLED）：手动在系统
     * 设置里打开也立即自动发起 ADB 授权握手，不等回客户端页面
     * onResume/下次连接。按 [AdbAutoAuth] 的 USB_SWITCH_ON 计划
     * 只打 USB 通道：双通道设备无线已授权/冷却/已尝试都不掩盖
     * USB 触发；本次开启认领时重置 USB 已尝试标记，拒绝后重拨
     * 开关可重试，同一次开启内拒绝不反复弹框。看门狗关不自动
     * 尝试（手动点 ADB 权限项不受限）。开关刚开 adbd/5555 可能
     * 还没就绪，端口未监听不消耗握手机会，30 秒内每 6 秒重试；
     * 仍未监听只汇总记一条（打开 USB 调试不等于 adbd 监听
     * TCP 5555）。root 补授权写开关时让路 root 自身握手。
     */
    fun onUsbDebuggingTurnedOn(ctx: Context) {
        if (!usbTurnedOnWatchRunning.compareAndSet(false, true)) {
            usbReopenPending = true
            return
        }
        val appCtx = ctx.applicationContext
        Thread {
            try {
                if (rootAdbProvisioning.get() > 0) {
                    Diag.log("[ADB] USB 调试开启（root 补授权写入），由 root 路径握手复核，监听路径不抢先发起")
                    return@Thread
                }
                if (!Watchdogs.enabled(appCtx, Watchdogs.USB_DEBUG)) {
                    Diag.log("[ADB] 检测到 USB 调试开启，但 USB 调试看门狗关闭，不自动发起 ADB 授权（可手动点 ADB 权限项）")
                    return@Thread
                }
                // 认领本次开启：无障碍路径同次开启已认领并握手时不
                // 重置已尝试标记紧接着再弹；新的一次开启重置标记。
                val firstClaim = synchronized(this@Adb) {
                    if (usbOpeningClaimed) false else {
                        usbOpeningClaimed = true
                        // 连接补握手已抢先在本开启内握手被拒时不重置
                        // 紧接着再弹；距上次握手已久才是重拨开关重试。
                        if (!(autoUsbHandshakeAttempted &&
                                System.currentTimeMillis() - lastAutoUsbHandshakeAt < 60_000L)) {
                            autoUsbHandshakeAttempted = false
                            lastAutoUsbHandshakeAt = 0L
                            true
                        } else false
                    }
                }
                if (usbChannelAuthorized(appCtx) && lastUsbPortOk) return@Thread
                if (!firstClaim && autoUsbHandshakeAttempted) {
                    Diag.log("[ADB] USB 调试开启后自动授权：本次开启已自动握手未成功，拒绝不反复弹框（可手动点 ADB 权限项）")
                    return@Thread
                }
                val platform = AdbAutoAuth.platformClass(Build.VERSION.SDK_INT)
                Diag.log("[ADB] 检测到 USB 调试开启，自动发起 USB 通道 ADB 授权握手（SDK ${Build.VERSION.SDK_INT}，${if (platform == AdbAutoAuth.PlatformClass.DUAL_CHANNEL) "双通道" else "经典单通道"}）")
                val deadline = System.currentTimeMillis() + 30_000L
                var first = true
                while (true) {
                    if (!debugEnabled(appCtx)) {
                        Diag.log("[ADB] USB 调试已关闭，停止等待 ADB 授权握手")
                        return@Thread
                    }
                    runAutoAuthorize(
                        appCtx, AdbAutoAuth.Trigger.USB_SWITCH_ON, logPortClosed = first,
                    )
                    first = false
                    if ((usbChannelAuthorized(appCtx) && lastUsbPortOk) ||
                        autoUsbHandshakeAttempted) return@Thread
                    val remain = deadline - System.currentTimeMillis()
                    if (remain <= 0) break
                    try {
                        Thread.sleep(minOf(6_000L, remain))
                    } catch (_: InterruptedException) {
                        Thread.currentThread().interrupt()
                        return@Thread
                    }
                }
                if (debugEnabled(appCtx) && !usbChannelAuthorized(appCtx)) {
                    Diag.log("[ADB] USB 调试已开启但 ADB 端口 30 秒内未监听，未发起握手，保持未授权（需电脑执行 adb tcpip 5555 或 ROM 开启 TCP 监听，可手动点 ADB 权限项）")
                }
            } finally {
                usbTurnedOnWatchRunning.set(false)
                if (usbReopenPending) {
                    usbReopenPending = false
                    if (debugEnabled(appCtx)) onUsbDebuggingTurnedOn(appCtx)
                }
            }
        }.start()
    }

    /**
     * USB 调试开关刚打开（无障碍自动开启完成）后自动发起 ADB 授权
     * 握手：按 [AdbAutoAuth] 的 ACCESSIBILITY_USB_ON 计划只打 USB
     * 通道（authorizeUsb），无线已授权不能掩盖 USB 未授权，也不
     * 连带消耗无线机会；不受看门狗门控，与手动点 ADB 项同口径。
     * 与开关监听同一次开启靠认领+运行门只握手一次：监听路径已
     * 握手被拒时这里不紧接着再弹，明确再次点击 ADB 项（距上次
     * 自动握手已久）仍可重新发起。运行门被占时等待复核，不静默
     * 丢弃。端口未监听的失败不记已尝试，监听路径等待重试接手。
     */
    fun authorizeAfterUsbEnabled(ctx: Context) {
        if (usbChannelAuthorized(ctx) && lastUsbPortOk) return
        if (autoUsbHandshakeAttempted &&
            System.currentTimeMillis() - lastAutoUsbHandshakeAt < 60_000L) {
            Diag.log("[ADB] USB 调试开启后自动授权：本次开启已自动握手未成功，拒绝不反复弹框（可手动点 ADB 权限项）")
            return
        }
        // 认领本次开启，防开关监听迟到时重置已尝试标记再弹一轮
        synchronized(this@Adb) { usbOpeningClaimed = true }
        val appCtx = ctx.applicationContext
        Thread {
            // 运行门串行化：等并发握手完成再复核，未授权未尝试才接手
            while (!autoAuthorizeRunning.compareAndSet(false, true)) {
                val deadline = System.currentTimeMillis() + 45_000L
                try {
                    while (autoAuthorizeRunning.get() &&
                        System.currentTimeMillis() < deadline) {
                        Thread.sleep(200)
                    }
                } catch (_: InterruptedException) {
                    Thread.currentThread().interrupt()
                    return@Thread
                }
                if ((usbChannelAuthorized(appCtx) && lastUsbPortOk) ||
                    (autoUsbHandshakeAttempted &&
                        System.currentTimeMillis() - lastAutoUsbHandshakeAt < 60_000L)) {
                    return@Thread
                }
            }
            try {
                Diag.log("[ADB] USB 调试已开启，自动发起 USB 通道 ADB 授权握手（同手动 USB 授权路径）")
                authorizeUsb(appCtx)
                autoUsbHandshakeAttempted = true
                lastAutoUsbHandshakeAt = System.currentTimeMillis()
                Diag.log("[ADB] USB 调试开启后自动授权握手成功")
            } catch (e: Exception) {
                // 端口未监听（KeyFailed）不算握手尝试，不挡监听路径
                // 等 adbd 就绪后重试；真握手拒绝/超时记已尝试不反复
                if (e !is KeyFailed) {
                    autoUsbHandshakeAttempted = true
                    lastAutoUsbHandshakeAt = System.currentTimeMillis()
                }
                Diag.log("[ADB] USB 调试开启后自动授权握手未成功：${e.message ?: e.javaClass.simpleName}，保持未授权可手动点 ADB 权限项")
            } finally {
                autoAuthorizeRunning.set(false)
            }
        }.start()
    }

    /** 用户主动点“授权 ADB”：经典 5555 走 Dadb；Android 12+ 未配对时提示走无线配对。 */
    fun authorize(ctx: Context): Status {
        val wirelessOn = WirelessAdb.supported() && WirelessAdb.isWirelessDebuggingEnabled(ctx)
        if (!debugEnabled(ctx) && !wirelessOn) throw KeyFailed(Msg(R.string.adb_debug_off))
        portChecked = false
        lastUsbPortChecked = false
        lastPortAt = 0
        // 明确动作给足发现时间：mDNS 解析本机服务在部分 ROM 上超过 3 秒是常事
        if (!probePort(ctx, discoverWireless = true, discoverTimeoutMs = 8_000)) {
            Diag.log(
                "[ADB] 授权探测失败：USB调试=${if (debugEnabled(ctx)) "开" else "关"} " +
                    "无线调试=${if (WirelessAdb.isWirelessDebuggingEnabled(ctx)) "开" else "关"} " +
                    "已配对=${if (WirelessAdb.isPaired(ctx)) "是" else "否"}，未发现可连的 ADB 端口"
            )
            // 已配对却找不到连接端口，多半是当前 WiFi 还没点“允许在此网络使用无线调试”
            // （此时 adbd 不启动 TLS 服务、不广播 mDNS），不能再提示“请先配对”误导用户。
            throw KeyFailed(
                Msg(
                    when {
                        WirelessAdb.isPaired(ctx) -> R.string.adb_wireless_connect_failed
                        Build.VERSION.SDK_INT >= 30 -> R.string.adb_wireless_pair_hint
                        else -> R.string.remote_adb_port_closed
                    }
                )
            )
        }
        if (WirelessAdb.supported() && activePort != 5555 && !WirelessAdb.isPaired(ctx)) {
            throw KeyFailed(Msg(R.string.adb_wireless_pair_required))
        }
        try {
            probe(ctx, 15_000)
        } catch (e: Exception) {
            if (WirelessAdb.supported() && activePort != 5555 && !WirelessAdb.isPaired(ctx)) {
                throw KeyFailed(Msg(R.string.adb_wireless_pair_required))
            }
            throw e
        }
        return status(ctx)
    }

    /**
     * 用户点客户端「USB调试」小开关授权：只验 USB 通道。无线已授权时走
     * 通用 authorize() 会被无线成功掩盖，USB 仍未授权却报成功。
     */
    fun authorizeUsb(ctx: Context): Status {
        if (!debugEnabled(ctx)) throw KeyFailed(Msg(R.string.adb_debug_off))
        portChecked = false
        lastUsbPortChecked = false
        lastPortAt = 0
        probePort(ctx, discoverWireless = false)
        if (usbAuth(ctx) == Auth.PORT_CLOSED) {
            throw KeyFailed(Msg(R.string.remote_adb_port_closed))
        }
        probe(ctx, 15_000, only = Channel.USB)
        return status(ctx)
    }

    /**
     * Android 12+ 无线调试配对：调用方先在系统“无线调试 › 使用配对码配对设备”里取 6 位码。
     * 配对成功后自动发现 _adb-tls-connect 端口并握手一次。
     */
    fun pairWireless(ctx: Context, code: String): Status {
        if (!WirelessAdb.supported()) throw KeyFailed(Msg(R.string.adb_wireless_android12))
        // 配对走无线通道本身，不要求 USB 调试开着
        val ok = WirelessAdb.pair(ctx, code)
        if (!ok) throw KeyFailed(Msg(R.string.adb_wireless_pair_failed))
        val endpoint = WirelessAdb.discoverConnect(ctx, 8_000)
        if (endpoint != null) {
            activeHost = endpoint.host
            activePort = endpoint.port
            WirelessAdb.remember(ctx, endpoint.host, endpoint.port)
        }
        // 发现不到连接端口时不要拿保存值兜底：旧值可能是配对端口或上次的随机端口，
        // probePort 会再发现一轮，仍找不到就明确报连接端口未发现（配对本身已成功）。
        portChecked = false
        lastPortAt = 0
        if (!probePort(ctx, discoverWireless = true, discoverTimeoutMs = 8_000)) {
            throw KeyFailed(Msg(R.string.adb_wireless_connect_failed))
        }
        // 配对后只验无线通道：USB 已授权时若走 USB 成功，无线证据仍是未验证，
        // 状态会误报已授权（USB）掩盖无线其实连不上。
        probe(ctx, 15_000, only = Channel.WIRELESS)
        return status(ctx)
    }

    /**
     * 清无线坏端点：持久化地址、内存 active、保存端口一起清，只清持久化的话
     * 下次 connectWireless 仍优先打内存里的坏端点，清了等于没清。配对保留。
     */
    private fun clearWirelessEndpoint(ctx: Context) {
        WirelessAdb.clearEndpoint(ctx)
        if (activePort != 5555) {
            activeHost = "127.0.0.1"
            activePort = 5555
        }
        prefs(ctx).edit().putInt(KEY_PORT, 5555).putInt(KEY_PORT_VER, 2).apply()
        portChecked = false
        lastPortAt = 0L
    }

    /**
     * 某通道认证被明确拒绝：只清该通道证据，不污染另一通道。
     * 无线被拒说明系统侧配对已不存在（取消配对/忘记设备后 adbd 不再认本机
     * 公钥，本地 isPaired 只是标记、无系统接口可查），必须连已配对标记一起
     * 清掉，否则界面一直显示已配对。端点打错的极端情况若重新发现后连上，
     * remember() 会把标记写回。
     */
    private fun recordAuthFailure(ctx: Context, channel: Channel, e: Exception) {
        writeAuthorized(ctx, channel, false)
        lastAuthError = e.message ?: e.javaClass.simpleName
        if (channel == Channel.WIRELESS) {
            WirelessAdb.forget(ctx)
            clearWirelessEndpoint(ctx)
        }
    }

    /** 认证被明确拒绝才撤销该通道“已授权”；连接超时、socket 断开、命令失败都不能当成撤销。 */
    private fun noteFailure(ctx: Context, e: Exception) {
        transport?.close()
        transport = null
        val message = e.message ?: e.javaClass.simpleName
        when (e) {
            is WirelessAuthException -> {
                recordAuthFailure(ctx, Channel.WIRELESS, e)
                portChecked = true
                lastPortOk = true
                lastStatusPortOk = true
            }
            is AdbAuthException -> {
                recordAuthFailure(ctx, Channel.USB, e)
                portChecked = true
                lastPortOk = true
                lastStatusPortOk = true
                lastUsbPortChecked = true
                lastUsbPortOk = true
            }
            is AdbConnectException -> if (message.contains("Failed to connect")) {
                portChecked = true
                lastPortOk = false
                lastStatusPortOk = false
                if (activePort == 5555) {
                    lastUsbPortChecked = true
                    lastUsbPortOk = false
                }
            }
            // 命令退出码、shell 流被拒、超时、socket 断开：只断开连接，不碰授权状态
            else -> Unit
        }
    }

    /** 连接层瞬时断开（reset/EOF/超时/拒绝）：可重新发现端口重连重试；
     *  认证被拒、命令非 0 退出、取消都不算，重连无意义。 */
    private fun isTransientConnectionFailure(e: Exception): Boolean {
        if (e is WirelessAuthException || e is AdbAuthException || e is AdbCommandException) return false
        if (e !is IOException) return false
        val m = e.message ?: return true
        return !m.contains("已取消")
    }

    /** 一次真实连接/命令成功，说明当前通道端口和密钥都有效；只写该通道证据。 */
    private fun noteSuccess(ctx: Context) {
        val channel = if (activePort == 5555) Channel.USB else Channel.WIRELESS
        if (channel == Channel.WIRELESS) {
            wirelessInstallBlockedUntil = 0L
            lastWirelessInstallError = null
        }
        if (!readAuthorized(ctx, channel) || lastAuthError != null) {
            writeAuthorized(ctx, channel, true)
            lastAuthError = null
        }
        portChecked = true
        lastPortOk = true
        lastStatusPortOk = true
        if (channel == Channel.USB) {
            lastUsbPortChecked = true
            lastUsbPortOk = true
        }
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
        val cmd = when {
            VirtualScreen.controlActive && target != null -> "am start --display ${VirtualScreen.inputDisplayId} -n $target"
            VirtualScreen.controlActive -> "am start --display ${VirtualScreen.inputDisplayId} -a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p $safe"
            target != null -> "am start -n $target"
            else -> "monkey -p $safe -c android.intent.category.LAUNCHER 1"
        }
        return run(ctx, cmd)
    }

    /** 通过 ADB 强制停止应用（等价于系统“强行停止”，会结束进程和前台界面）。 */
    fun forceStop(ctx: Context, pkg: String): String = run(ctx, "am force-stop ${safePackage(pkg)}")

    /** 当前 ADB 是否走非 5555 的无线调试端口（用于网页显示采集方式）。开关已关时旧 activePort 不算当前无线通道。 */
    fun isWireless(ctx: Context): Boolean = activePort != 5555 &&
        WirelessAdb.isWirelessDebuggingEnabled(ctx) && WirelessAdb.isPaired(ctx)

    /** 读取当前前台包名（无障碍不可用时用于应用列表的“运行中”判断）；ADB 未授权返回 null。 */
    fun foregroundPackage(ctx: Context): String? {
        if (!isAuthorized(ctx)) return null
        return try {
            val t = existingNormalTransport() ?: connect(ctx)
            val out = t.shell("dumpsys activity activities").output
            noteSuccess(ctx)
            Regex("(?:mResumedActivity|topResumedActivity)[^\\n]*?\\s([A-Za-z0-9_.]+)/")
                .find(out)?.groupValues?.getOrNull(1)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            null
        }
    }

    fun keyevent(ctx: Context, code: Int) =
        run(ctx, "${inputBin()} ${displayArg()}keyevent $code")

    fun tap(ctx: Context, x: Int, y: Int) =
        run(ctx, "${inputBin()} ${displayArg()}tap $x $y")

    /** 通过系统剪贴板 + ADB 粘贴键注入任意文字；作为输入法不可用时的兜底。 */
    fun pasteText(ctx: Context, text: String): Boolean {
        if (text.isEmpty()) return true
        val cm = ctx.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText("BBcast", text))
        // 给系统一点时间把 ClipData 同步到输入法/焦点窗口，再发粘贴键。
        try { Thread.sleep(120) } catch (_: InterruptedException) { Thread.currentThread().interrupt() }
        keyevent(ctx, KeyEvent.KEYCODE_PASTE)
        return true
    }

    /** 通过 ADB input text 注入文字。仅作无障碍失败后的兜底；中文/复杂字符不一定被系统 KeyCharacterMap 接受。 */
    fun inputText(ctx: Context, text: String): Boolean {
        if (text.isEmpty()) return true
        // input text 用 %s 表示空格；换行在 shell 命令里按空格处理，避免一条命令被拆成多行。
        val oneLine = text.replace("\r\n", "\n").replace('\n', ' ')
        val arg = oneLine.replace(" ", "%s").replace("'", "'\\''")
        run(ctx, "${inputBin()} ${displayArg()}text '$arg'")
        return true
    }

    fun swipe(ctx: Context, x1: Int, y1: Int, x2: Int, y2: Int, ms: Int) =
        run(ctx, "${inputBin()} ${displayArg()}swipe $x1 $y1 $x2 $y2 $ms")

    /** 打开长连接 shell 流用于按住拖拽连续坐标事件（仅由 Mouse 写入固定整数坐标） */
    @Synchronized
    fun openShell(ctx: Context): AdbShellSink {
        val t = existingNormalTransport() ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        return try {
            t.openShell("sh").also { noteSuccess(ctx) }
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }

    /** 强行停止或进程异常退出会导致无障碍被关闭或标为 Crashed；已授权 ADB 时自动恢复（保留其他已开启的服务） */
    fun enableAccessibility(ctx: Context): String {
        // 移除自身 sleep 期间 setting 必为关闭：置 restoring 标记让看门狗 tick
        // 跳过手动关判定，防自恢复被误判手动关（与 AgentService 写设置路径同理）。
        // 移除/写回在一条 shell 命令内完成，中间无判定，不存在先移除再判定的问题。
        val prevRestoring = AgentService.restoringAccessibility
        AgentService.restoringAccessibility = true
        try {
            val me = "${ctx.packageName}/.BbAccessibilityService"
            val full = "${ctx.packageName}/${BbAccessibilityService::class.java.name}"
            val others = Settings.Secure.getString(ctx.contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES)
                ?.takeUnless { it == "null" }?.split(':')?.filter { it.isNotBlank() && it != me && it != full } ?: emptyList()
            val withMe = (others + me).joinToString(":")
            // 设置列表里已有本服务却仍需开启恢复时（如 Crashed services），只写相同值不会触发重绑，先移除再重新写回
            if (Setup.accessibilitySettingOn(ctx)) {
                val withoutMe = if (others.isEmpty()) "null" else others.joinToString(":")
                return run(ctx, "pm grant ${ctx.packageName} android.permission.WRITE_SECURE_SETTINGS; settings put secure enabled_accessibility_services '$withoutMe' && sleep 1 && settings put secure enabled_accessibility_services '$withMe' && settings put secure accessibility_enabled 1")
            }
            return run(ctx, "pm grant ${ctx.packageName} android.permission.WRITE_SECURE_SETTINGS; settings put secure enabled_accessibility_services '$withMe' && settings put secure accessibility_enabled 1")
        } finally {
            AgentService.restoringAccessibility = prevRestoring
        }
    }

    /**
     * 增强模式连接：只握手（读设备特性），不执行命令；没授权时设备上会弹
     * “允许调试吗”。总超时看门狗：握手放工作线程，超过 timeoutMs+20 秒
     * （无线发现/双通道回退预留）未返回即记日志、强关连接、放弃等待抛
     * 超时——Dadb 读超时只管单次 socket 读，adbd 反复发 AUTH/队列等待
     * 时可能长时间不返回，实测卡 adb_unauthorized 3 分钟无后续日志，
     * 且持 Adb 锁堵住后续所有 ADB 操作。放弃后工作线程若最终成功仍
     * noteSuccess 记真实证据，不误报。
     */
    fun probe(ctx: Context, timeoutMs: Int = 30_000, only: Channel? = null) {
        if (channelOrder(ctx, only).isEmpty()) throw KeyFailed(Msg(R.string.adb_debug_off))
        Diag.log("[ADB] 授权握手开始（超时 ${timeoutMs / 1000} 秒）")
        val error = java.util.concurrent.atomic.AtomicReference<Exception?>(null)
        val worker = Thread {
            synchronized(this) {
                transport?.close()
                transport = null
                try {
                    connect(ctx, timeoutMs, only).supportsFeature("shell_v2")
                    noteSuccess(ctx)
                } catch (e: Exception) {
                    noteFailure(ctx, e)
                    error.set(e)
                }
            }
        }.apply { isDaemon = true; name = "adb-probe"; start() }
        worker.join(timeoutMs + 20_000L)
        if (worker.isAlive) {
            Diag.log("[ADB] 授权握手等待超时 ${(timeoutMs + 20_000) / 1000} 秒，终止本次连接，不再无限等待")
            (transport as? DadbTransport)?.forceClose() ?: runCatching { transport?.close() }
            transport = null
            worker.interrupt()
            worker.join(2_000)
            if (worker.isAlive) {
                Diag.log("[ADB] 授权握手线程未退出，已放弃本次等待（连接已强关，后续可重试）")
            }
            throw IOException("ADB 授权握手超时，已终止本次连接")
        }
        error.get()?.let { throw it }
        Diag.log("[ADB] 授权握手成功")
        // ADB 权限刚获取：通知 Agent 按屏幕采集自动化看门狗开关跑
        // 一次自动授权（开跑一次、关忽略）。自动/手动/无线配对/root
        // 写公钥各授权路径都汇到 probe 成功这一处，不逐路径漏触发；
        // 已授权的普通 shell 命令不走 probe，不会反复触发。
        AgentService.notifyScreenAutoChannelReady(ctx, "ADB授权")
    }

    /**
     * root 补 ADB 授权：一键授权 root 阶段调用。写 adb_enabled=1、把
     * 本机 adbkey.pub 公钥去重写入 /data/misc/adb/adb_keys（属主
     * system:shell、0640、restorecon 修 SELinux），重启 adbd
     * （带 service.adb.tcp.port=5555）加载新公钥，再走自动 ADB
     * 握手复核：公钥被接受则静默记已授权，未被接受首次弹系统
     * 授权框属正常 ADB 自动授权。root 本身仍只走已授权 su、
     * 零弹窗（调用方门控）。
     * 此前 root 直授 30 条剩余 0，但 ADB 调试仍未授权、直写 USB
     * 成功后报 adb_unauthorized——公钥没进 adb_keys，adbd 不认。
     */
    fun ensureAuthorizedByRoot(ctx: Context, rootExec: (String) -> Boolean): Boolean {
        // 进行中标记：脚本写 adb_enabled=1 触发开关监听时，监听
        // 路径据此让路，不抢在公钥写入/adbd 重启前握手弹框
        rootAdbProvisioning.incrementAndGet()
        try {
            return ensureAuthorizedByRootInternal(ctx, rootExec)
        } finally {
            rootAdbProvisioning.decrementAndGet()
        }
    }

    private fun ensureAuthorizedByRootInternal(ctx: Context, rootExec: (String) -> Boolean): Boolean {
        // 只认 USB 通道自己的授权：无线已授权不能掩盖 USB 未授权，
        // 否则双通道设备 root 写公钥被跳过、USB 永远补不上。
        if (usbChannelAuthorized(ctx) && lastUsbPortOk) {
            Diag.log("[ADB] root 补授权：USB 通道 ADB 已授权，跳过")
            return true
        }
        val priv = File(ctx.filesDir, "adbkey")
        val pub = File(ctx.filesDir, "adbkey.pub")
        if (!priv.isFile || !pub.isFile) {
            runCatching { AdbKeyPair.generate(priv, pub) }
        }
        val key = runCatching {
            pub.readText(Charsets.UTF_8).trim().split(Regex("\\s+")).first()
        }.getOrNull()
        if (key.isNullOrEmpty() || !key.matches(Regex("[A-Za-z0-9+/=]+")) || key.length < 100) {
            Diag.log("[ADB] root 补授权失败：本机 adbkey.pub 公钥不可用")
            return false
        }
        // 每步独立退出码、任一步失败整脚本非零：此前全程 `;` 串联
        // 只认末条退出码，中间写失败也报已写入（安卓 9 实测仍弹窗，
        // 无从判读哪步坏）。末尾复核公钥确在文件内、adb_enabled
        // 确为 1，复核不过同样非零，不假报已写入。
        // SELinux 类型必须是 adb_keys_file（file_contexts
        // /data/misc/adb(/.*)? 即此型，adbd.te 只许 adbd 读此型）：
        // 此前兜底 chcon 写 adb_data_file，那是 /data/adb 的类型，
        // user 版 adbd 无权读，restorecon 一旦失败兜底反而把文件
        // 改成 adbd 读不了的类型仍弹窗；安卓 14 restorecon 成功
        // 没走兜底，所以 14 能成、9 不行。
        val script = "settings put global adb_enabled 1 || exit 11; " +
            "mkdir -p /data/misc/adb || exit 12; " +
            "touch /data/misc/adb/adb_keys || exit 13; " +
            // 旧文件末行无换行时直接 append 会把公钥拼到上一行尾，
            // adbd 解析不到本机公钥仍弹授权框：先补换行再去重追加
            "if [ -s /data/misc/adb/adb_keys ] && [ -n \"\$(tail -c 1 /data/misc/adb/adb_keys)\" ]; " +
            "then echo >> /data/misc/adb/adb_keys || exit 14; fi; " +
            "grep -Fq '$key' /data/misc/adb/adb_keys || " +
            "echo '$key bbcast@android' >> /data/misc/adb/adb_keys || exit 15; " +
            "chown system:shell /data/misc/adb /data/misc/adb/adb_keys || exit 16; " +
            "chmod 750 /data/misc/adb || exit 17; " +
            "chmod 640 /data/misc/adb/adb_keys || exit 18; " +
            "restorecon /data/misc/adb /data/misc/adb/adb_keys 2>/dev/null || " +
            "chcon u:object_r:adb_keys_file:s0 /data/misc/adb /data/misc/adb/adb_keys || exit 19; " +
            "grep -Fq '$key' /data/misc/adb/adb_keys || exit 20; " +
            "[ \"\$(settings get global adb_enabled)\" = \"1\" ] || exit 21"
        if (!rootExec(script)) {
            Diag.log("[ADB] root 补授权失败：写 adb_enabled/adb_keys 未成功")
            return false
        }
        // 公钥刚写入：此前自动握手被拒的本进程一次标记作废，
        // adbd 加载新公钥后允许再自动握手一次（静默或首次弹框）。
        autoUsbHandshakeAttempted = false
        autoWirelessHandshakeAttempted = false
        lastAutoUsbPortAttemptAt = 0L
        lastAutoWirelessPortAttemptAt = 0L
        // 认领本次开启：开关监听已让路，迟到回调也不能重置标记再弹
        synchronized(this@Adb) { usbOpeningClaimed = true }
        Diag.log("[ADB] root 已写 adb_enabled 与 adb_keys 公钥（去重），重启 adbd 加载")
        fun tcpUp(): Boolean = try {
            Socket().use { it.connect(InetSocketAddress("127.0.0.1", 5555), 800) }
            true
        } catch (_: Exception) { false }
        fun waitPort(wantUp: Boolean, timeoutMs: Long): Boolean {
            val deadline = System.currentTimeMillis() + timeoutMs
            while (System.currentTimeMillis() < deadline) {
                if (tcpUp() == wantUp) return true
                Thread.sleep(300)
            }
            return tcpUp() == wantUp
        }
        // 重启前先记端口通否：重启后必须等旧 adbd 先断、再等新
        // adbd 通。此前只等通，旧 adbd 还没停时端口本来就通，
        // 第一握打中未加载新公钥的旧 adbd 弹授权框挂满超时，
        // 弹窗点了允许也不能证明写公钥生效（安卓 9 重启慢更明显）。
        val wasUp = tcpUp()
        if (!rootExec("setprop service.adb.tcp.port 5555 || exit 22; " +
                "setprop ctl.restart adbd || exit 23")) {
            Diag.log("[ADB] root 重启 adbd 命令未成功，公钥已写入，下次自动/手动 ADB 握手生效")
            return false
        }
        if (wasUp && !waitPort(wantUp = false, timeoutMs = 5_000)) {
            // 5 秒端口没断：ctl.restart 没真重启（旧 adbd 还在），
            // 改 stop/start 再试一轮，仍不断也继续等通后握手，
            // 握手结果说了算，不在这里假判失败。
            Diag.log("[ADB] root 重启 adbd 后 5555 端口 5 秒未断，旧 adbd 可能未重启，改 stop/start 再试")
            rootExec("setprop ctl.stop adbd")
            if (waitPort(wantUp = false, timeoutMs = 5_000)) {
                rootExec("setprop service.adb.tcp.port 5555; setprop ctl.start adbd")
            } else {
                Diag.log("[ADB] stop adbd 后端口仍未断，继续等监听后握手复核")
            }
        }
        val portUp = waitPort(wantUp = true, timeoutMs = 10_000)
        Diag.log("[ADB] root 补 ADB 授权公钥已写入，adbd 重启后 5555 端口" +
            (if (portUp) "已监听，直接握手复核" else "10 秒未监听"))
        if (!portUp) return false
        // 新 adbd 刚监听时公钥表可能还没加载完，稍等再握，
        // 免第一握又打中未就绪状态弹框。
        Thread.sleep(500)
        // 不能走 autoAuthorize：它受 USB 调试看门狗/每进程一次/冷却
        // 门控，手动一键授权时看门狗关就静默跳过、根本没握手，随后
        // adb 项走无障碍触发系统授权弹窗等满超时（真机日志同秒返回
        // 无握手记录）。root 已写公钥，这里直握 USB 通道复核：
        // 公钥被 adbd 接受即静默成功记已授权，不弹窗；adbd 重启后
        // 刚监听时可能还没加载完公钥，失败间隔重试共 3 次。
        var lastError: Exception? = null
        for (attempt in 1..3) {
            try {
                portChecked = false
                lastUsbPortChecked = false
                lastPortAt = 0L
                probe(ctx, 10_000, only = Channel.USB)
                autoUsbHandshakeAttempted = true
                Diag.log("[ADB] root 写公钥后握手成功，ADB 已授权（静默，无弹窗）")
                return true
            } catch (e: Exception) {
                lastError = e
                Diag.log("[ADB] root 写公钥后握手第 $attempt 次未成功：${e.message ?: e.javaClass.simpleName}")
                if (attempt < 3) Thread.sleep(2_000)
            }
        }
        Diag.log("[ADB] root 写公钥后握手仍未成功：${lastError?.message ?: "未知"}，保持未授权")
        return usbChannelAuthorized(ctx)
    }

    /**
     * 虚拟屏必须用 `input` 而不是 `cmd input`：`cmd input` 对 `-d` 的解析随版本不同，
     * 实测 Android 14 上会把 `-d <id>` 当成未知子命令并静默返回 0，表现是所有文字
     * （包括数字）都“发送成功但没有填进去”。`input` 明确支持 `input -d <id> text`。
     */
    private fun inputBin(): String =
        if (VirtualScreen.controlActive) "input" else if (cmdInput) "cmd input" else "input"

    /** 给虚拟屏注入输入时使用的 display 参数；普通模式为空，保持原命令完全不变。 */
    private fun displayArg(): String =
        if (VirtualScreen.controlActive) "-d ${VirtualScreen.inputDisplayId} " else ""

    /** 执行一条 shell 命令并返回原始输出（虚拟屏引擎启动等需要读输出的场景）。 */
    @Synchronized
    fun exec(ctx: Context, cmd: String): String {
        val t = existingNormalTransport() ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        return try {
            val r = t.shell(cmd)
            noteSuccess(ctx)
            if (r.exitCode != 0) throw KeyFailed(Msg(R.string.adb_exit_code, r.exitCode, r.output.trim()))
            r.output
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }

    /** 安装前短超时验活：授权证据过期时快速失败回退，不堵队列等授权弹窗。
     *  存量长连接已断（无线端口轮换/adbd 重启后 shell 直接 Connection reset）
     *  不是授权失效：关掉旧连接，重新发现端口重连重试一次，再失败才回退。 */
    @Synchronized
    internal fun verifyForInstall(ctx: Context) {
        val existing = transport
        if (existing != null && activePort == 5555 &&
            transportReadTimeoutMs == 0 && transportWriteTimeoutMs == 0L) {
            // 批量复用的无超时安装连接不能再 echo 验活：adbd 若已挂，
            // 无读超时会无限卡在验活且日志停在上一包。直接进安装阶段，
            // 阶段心跳能看出卡点，连接真断由 installApk 重连重试一次。
            Diag.log("[推送] ADB 静默安装阶段：复用已授权经典安装连接，跳过验活直接喂包")
            return
        }
        if (existing != null) {
            Diag.log("[推送] ADB 静默安装阶段：验活存量连接（通道=" +
                (if (activePort == 5555) "经典5555" else "无线$activePort") + "）")
            try {
                existing.shell("echo ok")
                noteSuccess(ctx)
                Diag.log("[推送] ADB 静默安装阶段：验活成功")
                return
            } catch (e: Exception) {
                noteFailure(ctx, e)
                if (!isTransientConnectionFailure(e)) throw e
                Diag.log("[ADB] 安装前验活连接已断（${e.message ?: e.javaClass.simpleName}），重新发现端口重连重试一次")
            }
        }
        Diag.log("[推送] ADB 静默安装阶段：建立短超时连接验活（防授权失效卡授权弹窗）")
        val t = try {
            connect(ctx, 8_000, forInstall = true)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        try {
            t.shell("echo ok")
            noteSuccess(ctx)
            Diag.log("[推送] ADB 静默安装阶段：验活成功")
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }

    /** 取消安装时关传输打断阻塞读（喂包/安装阶段都可中断）；非安装期不动连接。
     *  安装连接无读超时，取消只能靠关传输收尾，经典通道强关底层 socket。 */
    internal fun cancelInstall() {
        if (!installing) return
        (transport as? DadbTransport)?.forceClose() ?: runCatching { transport?.close() }
    }

    /**
     * ADB 静默安装：不弹确认框、不用 root（shell 本身有静默安装能力）。
     * 经典 5555 走 sync push 落临时文件 + PackageInstaller session
     * （install-create/write/commit），stdin `pm install -r -S` 只作
     * session 明确 Failure 时的兜底；无线走 shell v2 stdin 流式、
     * session 兜底。经典改序原因：Dadb 的 AdbStream sink 写 WRTE
     * 不等对端 OKAY 流控确认（jar 字节码证实，sink flush 直接
     * writeWrite），整包灌进 adbd 队列；无线实现每帧等 OKAY。
     * 安卓 9 批量实测首包 Success、同秒第二包复用连接喂完 48 秒
     * 无输出，换新连接/等 pm 自然退出都复现，重连重试同秒
     * Success——pm 本身不慢，卡在 stdin 灌包流状态。sync 服务端
     * 直接落文件、session write 从文件读入 staging，不经 shell
     * stdin 管道喂 pm。调用前须已确认 isAuthorized，未授权直接
     * 连接会弹授权框堵住安装队列。
     *
     * 不按时间判定成功/失败：看门狗每 2 秒检测目标版本是否已在本次
     * 尝试期间真装上（alreadyInstalled，版本对上且 lastUpdateTime
     * 推进），检测到记成功证据但等 pm 自然退出释放安装锁，不关传输杀 pm（杀 pm 后下一包排安装锁喂完无输出）。经典/无线安装连接
     * 均无读/写超时（原经典读 90 秒/无线读 180 秒、Dadb 默认写
     * 10 秒、喂包无进展 45 秒都会在 pm 慢消费/慢安装时先杀流；
     * 安卓 9 批量 20MB 包实测开始后 2 分钟无输出，旧日志只有
     * 「开始」看不出卡点）。看门狗每 15 秒打一条阶段心跳：通道、
     * 阶段（打开 shell/喂包/已喂完等 pm/session 兜底）、已喂/总
     * 字节、输出字节、已等待与无进展秒数，卡住能直接看出卡在哪；
     * 心跳只是诊断，不触发回退。取消靠关传输打断阻塞读。
     *
     * 连接层瞬时断开（无线 Connection reset 等，实测间歇出现、有的包能
     * 装成功）不直接回退：重新发现端口重连后整包重试一次，再失败才回退
     * 无障碍/root/弹窗。断开前 pm 可能已装完只是 Success 输出没回来：
     * 重试前先问 alreadyInstalled（上层按本次尝试期间更新时间推进判定，
     * 同版本预装不算），已装上直接按成功返回不重复装。批量多包复用
     * 同一条无线长连接（见 installApkOnce），中途断连重连后继续装后续
     * 包；重连仍失败后有冷却，后续包不逐包发现，任一包成功清冷却。
     * 经典 5555 同理：首包以无读/写超时建的安装连接批量复用，不再
     * 每包关连接重连（安卓 9 实测首包成功、后续包关旧连新后喂满
     * 无输出超时）；只有验活/普通有限超时连接才在首包重建一次。
     */
    @Synchronized
    internal fun installApk(
        ctx: Context,
        file: java.io.File,
        cancelled: () -> Boolean,
        alreadyInstalled: () -> Boolean = { false },
    ): AdbShellResult {
        return try {
            installApkOnce(ctx, file, cancelled, alreadyInstalled, reconnectRetry = false)
        } catch (e: Exception) {
            if (cancelled() || !isTransientConnectionFailure(e)) throw e
            if (alreadyInstalled()) {
                Diag.log("[推送] ADB 静默安装连接断开，但目标版本已在本次尝试期间装上，不重复安装")
                return AdbShellResult(0, "Success")
            }
            Diag.log("[推送] ADB 静默安装连接断开（${e.message ?: e.javaClass.simpleName}），重新发现端口重连重试一次")
            try {
                installApkOnce(ctx, file, cancelled, alreadyInstalled, reconnectRetry = true)
            } catch (e2: Exception) {
                // 重试途中又断且已装上：同样不回退弹窗冒充未装
                if (!cancelled() && isTransientConnectionFailure(e2) && alreadyInstalled()) {
                    Diag.log("[推送] ADB 静默安装重连重试连接断开，但目标版本已装上，不重复安装")
                    return AdbShellResult(0, "Success")
                }
                throw e2
            }
        }
    }

    @Synchronized
    private fun installApkOnce(
        ctx: Context,
        file: java.io.File,
        cancelled: () -> Boolean,
        alreadyInstalled: () -> Boolean,
        reconnectRetry: Boolean,
    ): AdbShellResult {
        installing = true
        val total = file.length()
        val fed = java.util.concurrent.atomic.AtomicLong(0)
        val out = java.util.concurrent.atomic.AtomicLong(0)
        val startedAt = System.currentTimeMillis()
        val lastProgressAt = java.util.concurrent.atomic.AtomicLong(startedAt)
        val stage = java.util.concurrent.atomic.AtomicReference("建立/复用连接")
        val installedDetected = java.util.concurrent.atomic.AtomicBoolean(false)
        val done = java.util.concurrent.atomic.AtomicBoolean(false)
        try {
            // 批量多包共用连接：无线长连接 shellStdin 自行关/恢复读超时，
            // 装完连接仍可用，下一包直接复用不逐包重连；经典 Dadb 连接的
            // 读/写超时在创建时定死，验活 8 秒/普通 30 秒连接装大包会被
            // 超时杀流，首包关掉以无读/写超时（0）新建，之后批量复用
            // 这条安装连接，不再每包关旧连新。复用的连接若已断，喂包抛
            // Connection reset 后由 installApk 重连重试一次。
            val existing = transport
            val reused = existing != null && !reconnectRetry &&
                (activePort != 5555 ||
                    (transportReadTimeoutMs == 0 && transportWriteTimeoutMs == 0L))
            val t = if (reused) {
                existing!!
            } else {
                existing?.close()
                transport = null
                Diag.log("[推送] ADB 静默安装阶段：新建无读/写超时安装连接" +
                    if (reconnectRetry) "（断连重连重试）" else "（首包/存量连接超时口径不符）")
                try {
                    connect(ctx, 0, forInstall = true, bypassInstallCooldown = reconnectRetry)
                } catch (e: Exception) {
                    noteFailure(ctx, e)
                    throw e
                }
            }
            val channel = if (activePort == 5555) "经典5555" else "无线$activePort"
            // 经典 Dadb stdin 灌包不等 OKAY 流控，批量第二包喂完无
            // 输出实测复现；经典主走 sync push+session，无线每帧等
            // OKAY 保持 stdin 主路径。阶段文案按实际路径，心跳能
            // 分清卡 push、session commit 还是 stdin 喂包。
            val classic = t is DadbTransport
            stage.set(if (classic) "sync push 落临时文件" else "打开 shell 并喂包")
            Diag.log("[推送] ADB 静默安装开始（通道=$channel，" +
                (if (classic) "sync push+session 安装" else "stdin 流式 pm install -S") +
                "，$total 字节${if (reused) "，复用连接" else "，新建连接"}）")
            val watchdog = kotlin.concurrent.thread(isDaemon = true, name = "bbcast-adb-install-watchdog") {
                var lastHeartbeatAt = startedAt
                while (!done.get()) {
                    // finally 里 interrupt 唤醒退出是正常收尾：不捕获会以
                    // InterruptedException 未捕获异常杀进程，安装失败还没
                    // 回退无障碍/root/弹窗就崩（MEDIA_UNAVAILABLE 实测）
                    try { Thread.sleep(2_000) } catch (_: InterruptedException) { break }
                    if (done.get()) break
                    if (cancelled()) {
                        // 安装连接无读/写超时，阻塞读/写只能靠关传输
                        // 打断（Pushes 取消也会关，这里兜住只置标记的
                        // 取消路径），否则取消后一直等 pm 输出。
                        Diag.log("[推送] ADB 静默安装已取消（阶段=${stage.get()}，" +
                            "已喂 ${fed.get()}/$total 字节、输出 ${out.get()} 字节），关传输打断")
                        runCatching { t.close() }
                        break
                    }
                    // 全程检测实际装上：喂包中 pm 已装完但输出/流控未回来、
                    // 已喂完等 pm、session 兜底都认，不靠时间判定。
                    // 检测到装上只记成功证据，绝不关传输杀 pm：安卓 9
                    // 包可见/lastUpdateTime 推进时 dexopt 与 PMS 安装锁
                    // 可能还没释放，关传输杀掉 pm 客户端后立刻装下一包，
                    // 下一包 commit 排在安装锁后喂完几十秒无输出（批量
                    // 首包成功、第二包必卡实测）。等 pm 自然退出释放
                    // 安装锁再收尾，下一包才开始；心跳继续报等待阶段。
                    if (!installedDetected.get() &&
                        runCatching { alreadyInstalled() }.getOrDefault(false)) {
                        installedDetected.set(true)
                        Diag.log("[推送] ADB 静默安装已检测到目标版本装上（更新时间已变化，" +
                            "阶段=${stage.get()}，已喂 ${fed.get()}/$total 字节、输出 ${out.get()} 字节），" +
                            "等待 pm 自然退出释放安装锁，不关传输")
                    }
                    val now = System.currentTimeMillis()
                    if (now - lastHeartbeatAt >= ADB_INSTALL_HEARTBEAT_MS) {
                        lastHeartbeatAt = now
                        val phase = when {
                            installedDetected.get() -> "目标版本已装上，等待 pm 退出释放安装锁"
                            stage.get().contains("sync push") && fed.get() >= total ->
                                "session 安装（install-write/commit）"
                            stage.get().contains("session") ||
                                stage.get().contains("sync push") -> stage.get()
                            fed.get() >= total && out.get() == 0L -> "已喂完，等待 pm 安装结果（无输出）"
                            fed.get() >= total -> "已喂完，已收到输出，等待 pm 退出"
                            fed.get() == 0L -> "等待 shell/pm 开始消费 stdin"
                            else -> "喂包中，等待 pm 消费 stdin"
                        }
                        Diag.log("[推送] ADB 静默安装进行中：通道=$channel，阶段=$phase，" +
                            "已喂 ${fed.get()}/$total 字节、输出 ${out.get()} 字节，" +
                            "已等待 ${(now - startedAt) / 1000} 秒、无进展 ${(now - lastProgressAt.get()) / 1000} 秒")
                    }
                }
            }
            return try {
                val progress: (Long, Long) -> Unit = { f, o ->
                    if (f != fed.get() || o != out.get()) {
                        fed.set(f); out.set(o)
                        lastProgressAt.set(System.currentTimeMillis())
                    }
                }
                // 经典主走 sync push+session（避 Dadb stdin 灌包不等
                // OKAY，安卓 9 批量第二包喂完无输出）；无线 stdin
                // 每帧等 OKAY 保持主路径。主路径明确 Failure 时换
                // 另一条兜底；慢安装不按时间杀流，阶段心跳报卡点、
                // 检测装上等 pm/commit 自然退出收尾。
                var r = if (classic) {
                    t.installFile(file, cancelled, progress)
                } else {
                    file.inputStream().use {
                        t.shellStdin("pm install -r -S $total", it, cancelled, progress)
                    }
                }
                if (installedDetected.get() && !cancelled()) {
                    // pm 已自然退出、安装锁已释放；连接未被关，批量
                    // 下一包可复用。pm 输出即使迟到/为 Failure，检测
                    // 到本次更新时间推进已是装上证据。
                    noteSuccess(ctx)
                    return AdbShellResult(0, "Success")
                }
                Diag.log("[推送] ADB 静默安装阶段：${if (classic) "session" else "pm"} 已退出 exit=${r.exitCode}，" +
                    "已喂 ${fed.get()}/$total 字节、输出 ${out.get()} 字节，" +
                    "耗时 ${(System.currentTimeMillis() - startedAt) / 1000} 秒")
                if (!cancelled() && r.output.contains("Failure", ignoreCase = true)) {
                    if (classic) {
                        Diag.log("[推送] ADB session 安装失败（${r.output.trim().take(160)}），回退 stdin 流式安装")
                        stage.set("stdin 兜底（pm install -S）")
                        fed.set(0); out.set(0)
                        lastProgressAt.set(System.currentTimeMillis())
                        r = file.inputStream().use {
                            t.shellStdin("pm install -r -S $total", it, cancelled, progress)
                        }
                        Diag.log("[推送] ADB 静默安装阶段：stdin 兜底已退出 exit=${r.exitCode}，" +
                            "已喂 ${fed.get()}/$total 字节、输出 ${out.get()} 字节")
                    } else {
                        Diag.log("[推送] ADB stdin 安装失败（${r.output.trim().take(160)}），回退临时文件 session 安装")
                        stage.set("session 兜底（落临时文件/install-write/commit）")
                        fed.set(0); out.set(0)
                        lastProgressAt.set(System.currentTimeMillis())
                        r = t.installFile(file, cancelled, progress)
                        Diag.log("[推送] ADB 静默安装阶段：session 兜底已退出 exit=${r.exitCode}，" +
                            "已落 ${fed.get()}/$total 字节、输出 ${out.get()} 字节")
                    }
                }
                if (cancelled()) throw IOException("已取消")
                noteSuccess(ctx)
                r
            } catch (e: Exception) {
                if (installedDetected.get() && !cancelled()) {
                    // 已检测到真装上，pm 退出前连接异常不是安装失败
                    transport = null
                    noteSuccess(ctx)
                    return AdbShellResult(0, "Success")
                }
                Diag.log("[推送] ADB 静默安装中断：通道=$channel，阶段=${stage.get()}，" +
                    "已喂 ${fed.get()}/$total 字节、输出 ${out.get()} 字节，" +
                    "已等待 ${(System.currentTimeMillis() - startedAt) / 1000} 秒，" +
                    "原因=${e.message ?: e.javaClass.simpleName}")
                // 取消关传输的异常不记授权失败
                if (!cancelled()) noteFailure(ctx, e) else { transport = null }
                throw e
            } finally {
                done.set(true)
                watchdog.interrupt()
            }
        } finally {
            installing = false
        }
    }

    /** ADB 安装阶段心跳间隔：只打诊断日志，不作成功/失败判定。 */
    private const val ADB_INSTALL_HEARTBEAT_MS = 15_000L
    private const val WIRELESS_INSTALL_RECONNECT_COOLDOWN_MS = 30_000L

    /** 执行失败时断开，下次重新连接；连接异常原样抛出，由调用方换成原因 */
    @Synchronized
    private fun run(ctx: Context, cmd: String): String {
        val t = existingNormalTransport() ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        val r = try {
            t.shell(cmd)
        } catch (e: AdbCommandException) {
            noteFailure(ctx, e)
            throw KeyFailed(Msg(R.string.adb_exit_code, e.exitCode, e.message ?: ""))
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        noteSuccess(ctx)
        if (r.exitCode != 0) throw KeyFailed(Msg(R.string.adb_exit_code, r.exitCode, r.output.trim()))
        return Lang.log(R.string.adb_done)
    }

    /**
     * ADB 截图（Android 10 及以下、或无障碍不可用时的回退方案）：
     * 通过 shell v2 直接执行 `screencap -p`，从 StdOut 读取原始 PNG 字节；
     * 不落临时文件、不做 base64/od 文本转码，避免大图在 shell 文本层膨胀。
     * 经典 5555 和 Android 12+ 无线 TLS 通道都走同一入口。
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
        val t = existingNormalTransport() ?: try {
            connect(ctx)
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
        try {
            val bytes = t.shellBytes("screencap -p")
            noteSuccess(ctx)
            return bytes
        } catch (e: AdbCommandException) {
            noteFailure(ctx, e)
            throw KeyFailed(Msg(R.string.adb_exit_code, e.exitCode, e.message ?: ""))
        } catch (e: Exception) {
            noteFailure(ctx, e)
            throw e
        }
    }
    /**
     * 通过 ADB 设置绝对媒体音量。
     *
     * 优先走音量键（KEYCODE_VOLUME_UP/DOWN）：它和网页音量键走同一条 ADB 通道，
     * 在模拟器/设备盒子上比 `media volume` 稳，也不受 `media` 命令在 Android 7 及以下缺失的影响。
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
        if (VirtualScreen.controlActive) return VirtualScreen.touchSize(ctx)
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

    /**
     * motionevent 命令串：虚拟屏必须用 `input -d`（`cmd input -d` 在
     * Android 14 上被当未知子命令静默返回 0，点击/拖动全无反应，见 inputBin）。
     */
    fun motionCommand(action: String, x: Int, y: Int): String =
        "${inputBin()} ${displayArg()}motionevent $action $x $y\n"

    /** 流式触控（Android 13+ motionevent）：归一化坐标写长连接 shell，与 Mouse 拖拽同格式。 */
    fun writeMotionNormalized(ctx: Context, shell: AdbShellSink, action: String, nx: Double, ny: Double) {
        val (w, h) = displaySize(ctx)
        val (x, y) = point(nx, ny, w, h)
        shell.write(motionCommand(action, x, y))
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

    /**
     * 连接 ADB：按 channelOrder 逐通道尝试交叉回退——开关关着的通道不试
     * （USB 关不打 5555、无线关不打保存端点/不做 mDNS），有授权证据的通道
     * 优先（USB 未授权的弹窗等待不堵已授权无线），某通道认证被拒只清该
     * 通道证据后继续试下一条。only 非空时只试该通道（配对后验无线用）。
     * forInstall 为静默安装路径：无线重连刚失败在冷却内时跳过无线通道
     * 直接回退（批量多包不逐包发现）；bypassInstallCooldown 是本包的
     * 指定重试，不受冷却挡。
     */
    @Synchronized
    private fun connect(
        ctx: Context,
        readTimeoutMs: Int = 30_000,
        only: Channel? = null,
        forInstall: Boolean = false,
        bypassInstallCooldown: Boolean = false,
    ): AdbTransport {
        fun tryWireless(host: String, port: Int): AdbTransport {
            var last: Exception? = null
            for (h in listOf(host, "127.0.0.1").distinct()) {
                try {
                    return WirelessAdb.connect(ctx, h, port).also {
                        activeHost = h
                        activePort = port
                        transport = it
                        transportReadTimeoutMs = 0
                        transportWriteTimeoutMs = 0L
                        wirelessInstallBlockedUntil = 0L
                        lastWirelessInstallError = null
                    }
                } catch (e: Exception) {
                    last = e
                    Diag.log("[ADB] 无线连接 $h:$port 失败：${e.message ?: e.javaClass.simpleName}")
                }
            }
            transport = null
            throw last ?: IOException("无线 ADB 连接失败")
        }

        /** 无线通道整段尝试：已知地址 → 失败清坏端点重新发现再试；认证被拒清配对标记。 */
        fun connectWireless(): AdbTransport {
            var endpoint: Pair<String, Int>? = when {
                activePort != 5555 -> activeHost to activePort
                WirelessAdb.savedPort(ctx) > 0 -> WirelessAdb.savedHost(ctx) to WirelessAdb.savedPort(ctx)
                else -> WirelessAdb.discoverConnect(ctx, 5_000)?.let { it.host to it.port }
            }
            var last: Exception? = null
            // 最多两轮：第一轮已知/现发现地址，失败后清坏端点（含内存 active）
            // 重新发现一轮再试——认证失败发现到不同端点才重试（坏端点可能只是
            // 打错了端口/服务），发现回同一端点说明真是被拒，不再重复打；
            // Connection reset 等瞬时断开则不同：adbd TLS 监听可能刚重启、
            // 端口没变只是连接被重置，发现回同一端点也要重连重试一次，
            // 发现不到也拿原端点重试一次，不能清完地址就直接判不可用。
            for (round in 0..1) {
                val ep = endpoint ?: break
                try {
                    // remember 记实际连上的 host（tryWireless 可能回退 127.0.0.1），
                    // 记原 LAN host 下次会先打旧地址再回退。
                    return tryWireless(ep.first, ep.second).also {
                        WirelessAdb.remember(ctx, activeHost, ep.second)
                    }
                } catch (e: Exception) {
                    last = e
                    if (e is WirelessAuthException) recordAuthFailure(ctx, Channel.WIRELESS, e)
                    else clearWirelessEndpoint(ctx)
                    if (round == 1) break
                    val found = WirelessAdb.discoverConnect(ctx, 5_000)
                    val same = found != null && found.host == ep.first && found.port == ep.second
                    when {
                        found != null && !same -> {
                            Diag.log("[ADB] 无线端点已变化，重新发现 ${found.host}:${found.port} 后重试")
                            endpoint = found.host to found.port
                        }
                        isTransientConnectionFailure(e) -> {
                            Diag.log(
                                "[ADB] 无线连接瞬时断开，重新发现" +
                                    (if (same) "同一端点 ${ep.first}:${ep.second}" else "未发现新端点，拿原端点 ${ep.first}:${ep.second}") +
                                    "后重连重试一次"
                            )
                            endpoint = ep
                        }
                        else -> break
                    }
                }
            }
            val failure = last ?: IOException("未发现无线调试连接端口")
            // 安装路径整段重连仍失败：记冷却，批量后续包直接回退不逐包
            // 发现+连接；认证被拒已清配对（wirelessReady 变 false）不记，
            // 手动重新配对/授权走非安装路径不受冷却影响。
            if (forInstall && wirelessReady(ctx) && isTransientConnectionFailure(failure)) {
                wirelessInstallBlockedUntil =
                    System.currentTimeMillis() + WIRELESS_INSTALL_RECONNECT_COOLDOWN_MS
                lastWirelessInstallError = failure.message ?: failure.javaClass.simpleName
                Diag.log("[ADB] 无线重连重试仍失败，批量安装 ${WIRELESS_INSTALL_RECONNECT_COOLDOWN_MS / 1000} 秒内不再逐包重新发现")
            }
            throw failure
        }

        fun connectUsb(): AdbTransport {
            val priv = File(ctx.filesDir, "adbkey")
            val pub = File(ctx.filesDir, "adbkey.pub")
            if (!priv.exists()) AdbKeyPair.generate(priv, pub)
            // 普通连接有限读超时：首次连接要等用户在设备上点“允许”，拒绝或
            // 没人点时报错不无限等待；安装连接传 0 无读超时，且反射建
            // DadbImpl 把默认 10 秒写超时也设 0，靠检测装上/取消关传输
            // 收尾，不被 pm 慢消费 stdin 或无输出时长杀流。Dadb.create
            // 公开入口不暴露 writeTimeoutMillis、DadbImpl 又是 internal，
            // 不能用公开入口建安装连接；反射失败明确报错不静默退回
            // 带写超时的连接冒充无超时。
            return try {
                val keyPair = AdbKeyPair.read(priv, pub)
                val d: Dadb = if (readTimeoutMs == 0) {
                    val cls = Class.forName("dadb.DadbImpl")
                    val ctor = cls.getConstructor(
                        String::class.java, Int::class.javaPrimitiveType,
                        AdbKeyPair::class.java, Int::class.javaPrimitiveType,
                        Int::class.javaPrimitiveType, Boolean::class.javaPrimitiveType,
                        Long::class.javaPrimitiveType,
                    )
                    ctor.newInstance("127.0.0.1", 5555, keyPair, 3000, 0, false, 0L) as Dadb
                } else {
                    Dadb.create("127.0.0.1", 5555, keyPair, 3000, readTimeoutMs)
                }
                DadbTransport(d).also {
                    activeHost = "127.0.0.1"
                    activePort = 5555
                    transport = it
                    transportReadTimeoutMs = readTimeoutMs
                    transportWriteTimeoutMs = if (readTimeoutMs == 0) 0L else 10_000L
                }
            } catch (e: Exception) {
                transport = null
                Diag.log("[ADB] 连接 127.0.0.1:5555 失败：${e.message ?: e.javaClass.simpleName}")
                throw e
            }
        }

        val order = channelOrder(ctx, only)
        if (order.isEmpty()) throw KeyFailed(Msg(R.string.adb_debug_off))
        val errors = mutableListOf<Exception>()
        for ((index, channel) in order.withIndex()) {
            try {
                // 批量安装冷却门：无线刚重新发现+重连仍失败，后续包跳过
                // 无线通道直接回退（USB 通道照常试），不逐包发现风暴；
                // 本包指定重试 bypass，不被自己刚记的冷却挡住。
                if (channel == Channel.WIRELESS && forInstall && !bypassInstallCooldown &&
                    System.currentTimeMillis() < wirelessInstallBlockedUntil
                ) {
                    throw IOException(
                        "无线 ADB 重连刚失败（${lastWirelessInstallError ?: "连接失败"}），" +
                            "批量安装冷却中暂不重新发现"
                    )
                }
                return when (channel) {
                    Channel.USB -> connectUsb()
                    Channel.WIRELESS -> connectWireless()
                }
            } catch (e: Exception) {
                // 认证被拒只清该通道证据（无线在 connectWireless 内已清含配对标记），
                // 另一通道证据保留；成功回退时状态不被先失败的通道污染。
                if (channel == Channel.USB && e is AdbAuthException) {
                    recordAuthFailure(ctx, Channel.USB, e)
                }
                errors.add(e)
                if (index < order.lastIndex) {
                    Diag.log(
                        "[ADB] ${if (channel == Channel.WIRELESS) "无线" else "USB"}通道失败，" +
                            "回退${if (order[index + 1] == Channel.WIRELESS) "无线" else "USB"}通道"
                    )
                }
            }
        }
        // 两通道都失败时优先抛认证拒绝：授权证据确实失效，状态应变未授权；
        // 只抛端口不通会把“被拒”误报成“端口未监听”。
        throw errors.firstOrNull { it is AdbAuthException || it is WirelessAuthException }
            ?: errors.lastOrNull() ?: IOException("ADB 连接失败")
    }
}
