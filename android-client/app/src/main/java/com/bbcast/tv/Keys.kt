package com.bbcast.tv

import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.media.AudioManager
import android.os.Build
import android.provider.Settings
import android.util.Base64
import android.view.KeyEvent
import dadb.AdbKeyPair
import dadb.Dadb
import java.io.ByteArrayOutputStream
import java.io.File
import java.net.InetSocketAddress
import java.net.Socket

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
     * 网页按键按遥控方式分发。两种方式共用：返回、主页走无障碍全局动作；音量、静音、电视设置走系统接口；
     * 输入面板的退格、回车主走无障碍（改写当前焦点输入框的文本 / 发回车），增强模式下直接发 ADB 按键。
     * 其余按键：标准模式 Android 13+ 走全局动作、更早的走焦点导航；增强模式走 IP 控制或 ADB。
     * 按键没有生效时抛 KeyFailed。
     */
    fun dispatch(ctx: Context, key: Key): String {
        fun a11y() = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
        return when (key) {
            Key.BACK, Key.HOME, Key.RECENTS -> a11y().globalAction(key)
            Key.VOL_UP, Key.VOL_DOWN, Key.MUTE, Key.SETTINGS -> system(ctx, key)
            Key.DEL, Key.ENTER ->
                if (Remote.mode() != Remote.Mode.STANDARD) Adb.keyevent(ctx, key.code)
                else a11y().editKey(key == Key.ENTER)
            else -> when {
                Remote.mode() != Remote.Mode.STANDARD -> Remote.send(key)
                key == Key.POWER -> a11y().globalAction(key)
                Build.VERSION.SDK_INT >= 33 -> a11y().globalAction(key)
                else -> a11y().focusNavigate(key)
            }
        }
    }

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
    private var dadb: Dadb? = null

    /** ADB 调试已开且本机 5555 端口在监听；只做轻量探测，不触发授权弹窗。 */
    fun available(ctx: Context): Boolean {
        if (Settings.Global.getInt(ctx.contentResolver, Settings.Global.ADB_ENABLED, 0) != 1) return false
        return try {
            Socket().use { it.connect(InetSocketAddress("127.0.0.1", 5555), 500) }
            true
        } catch (_: Exception) {
            false
        }
    }

    /** Android 13+ 支持 cmd input 直调系统服务；Android 9–12 上 cmd input 无实现且静默返回退出码 0，必须调 input */
    private val cmdInput get() = Build.VERSION.SDK_INT >= 33

    fun keyevent(ctx: Context, code: Int) = run(ctx, if (cmdInput) "cmd input keyevent $code" else "input keyevent $code")

    fun tap(ctx: Context, x: Int, y: Int) = run(ctx, if (cmdInput) "cmd input tap $x $y" else "input tap $x $y")

    fun swipe(ctx: Context, x1: Int, y1: Int, x2: Int, y2: Int, ms: Int) =
        run(ctx, if (cmdInput) "cmd input swipe $x1 $y1 $x2 $y2 $ms" else "input swipe $x1 $y1 $x2 $y2 $ms")

    /** 打开长连接 shell 流用于按住拖拽连续坐标事件（仅由 Mouse 写入固定整数坐标） */
    @Synchronized
    fun openShell(ctx: Context): dadb.AdbShellStream {
        val d = dadb ?: connect(ctx)
        return try {
            d.openShell("sh")
        } catch (e: Exception) {
            d.close()
            dadb = null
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
    fun probe(ctx: Context) {
        if (Settings.Global.getInt(ctx.contentResolver, Settings.Global.ADB_ENABLED, 0) != 1) throw KeyFailed(Msg(R.string.adb_debug_off))
        dadb?.close()
        dadb = null
        try {
            connect(ctx).supportsFeature("shell_v2")
        } catch (e: Exception) {
            dadb?.close()
            dadb = null
            throw e
        }
    }

    /** 执行失败时断开，下次重新连接；连接异常原样抛出，由调用方换成原因 */
    @Synchronized
    private fun run(ctx: Context, cmd: String): String {
        val d = dadb ?: connect(ctx)
        val r = try {
            d.shell(cmd)
        } catch (e: Exception) {
            d.close()
            dadb = null
            throw e
        }
        if (r.exitCode != 0) throw KeyFailed(Msg(R.string.adb_exit_code, r.exitCode, r.allOutput.trim()))
        return Lang.log(R.string.adb_done)
    }

    /**
     * ADB 截图（Android 10 及以下、或无障碍不可用时的回退方案）：
     * 1. screencap 写 PNG 到 /data/local/tmp/
     * 2. 优先 base64 读回；Android 6 的 toybox 没有 base64，退回 od 十六进制读回
     * 3. 解码为 Bitmap 再压缩成 JPEG，与无障碍截图接口返回格式一致
     * 需要 ADB 已连接（127.0.0.1:5555），即设备已开启 USB 调试并授权。
     */
    @Synchronized
    fun screenshot(ctx: Context): ByteArray {
        val tmpPath = "/data/local/tmp/bbcast_screen.png"
        run(ctx, "screencap -p $tmpPath")
        val pngBytes = try {
            val b64 = runCatching { shellOutput(ctx, "base64 $tmpPath") }.getOrNull()
            val decoded = b64?.takeIf { it.isNotBlank() }
                ?.let { runCatching { Base64.decode(it, Base64.DEFAULT) }.getOrNull() }
            if (decoded != null && decoded.isNotEmpty()) decoded
            else hexToBytes(shellOutput(ctx, "od -An -v -tx1 $tmpPath"))
        } finally {
            try { run(ctx, "rm -f $tmpPath") } catch (_: Exception) {}
        }
        if (pngBytes.isEmpty()) throw IllegalStateException("截图数据为空")
        val bmp = BitmapFactory.decodeByteArray(pngBytes, 0, pngBytes.size)
            ?: throw IllegalStateException("无法解码截图 PNG")
        return try {
            ByteArrayOutputStream().also { bmp.compress(Bitmap.CompressFormat.JPEG, 80, it) }.toByteArray()
        } finally {
            bmp.recycle()
        }
    }

    /** od -An -v -tx1 输出转字节；忽略空白/换行，两个十六进制字符一字节。 */
    private fun hexToBytes(text: String): ByteArray {
        val out = ByteArrayOutputStream()
        var hi = -1
        for (ch in text) {
            val v = Character.digit(ch, 16)
            if (v < 0) continue
            if (hi < 0) hi = v else { out.write((hi shl 4) or v); hi = -1 }
        }
        if (hi >= 0) throw IllegalStateException("截图十六进制数据不完整")
        return out.toByteArray()
    }

    /** 执行 shell 命令并返回全部输出（run() 只返回日志，这里需要拿到 stdout） */
    @Synchronized
    private fun shellOutput(ctx: Context, cmd: String): String {
        val d = dadb ?: connect(ctx)
        val r = try {
            d.shell(cmd)
        } catch (e: Exception) {
            d.close()
            dadb = null
            throw e
        }
        if (r.exitCode != 0) throw KeyFailed(Msg(R.string.adb_exit_code, r.exitCode, r.allOutput.trim()))
        return r.allOutput.trim()
    }

    private fun connect(ctx: Context): Dadb {
        val priv = File(ctx.filesDir, "adbkey")
        val pub = File(ctx.filesDir, "adbkey.pub")
        if (!priv.exists()) AdbKeyPair.generate(priv, pub)
        // 读超时 30 秒：首次连接要等用户在电视上点“允许”；拒绝或没人点时报错，不无限等待
        return try {
            Dadb.create("127.0.0.1", 5555, AdbKeyPair.read(priv, pub), 3000, 30_000).also { dadb = it }
        } catch (e: Exception) {
            dadb = null
            Diag.log("[ADB] 连接 127.0.0.1:5555 失败：${e.message ?: e.javaClass.simpleName}")
            throw e
        }
    }
}
