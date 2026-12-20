package com.bbcast.tv

import android.content.Context
import android.os.SystemClock
import dadb.AdbConnectException
import java.net.ConnectException
import kotlin.concurrent.thread

/**
 * 遥控方式：标准，或增强（索尼 IP 控制 / 本机 ADB）。
 * 增强模式连不上时不自动退回标准模式：按键直接失败，设备和网页显示原因，提供“重试”或“用标准模式”。
 */
object Remote {
    enum class Mode(val label: Int) { STANDARD(R.string.mode_standard), IRCC(R.string.mode_ircc), ADB(R.string.mode_adb) }

    private lateinit var app: Context

    /** 增强模式正在连接（ADB 首次连接要等用户在设备上点允许，最多 30 秒） */
    @Volatile var connecting = false
        private set

    /** 增强模式连不上的原因；null 表示已连上（或标准模式） */
    @Volatile var error: Msg? = null
        private set

    /** 最近一次连接用了多久（设置页“已连接 · 38 ms”） */
    @Volatile var connectMs = 0L
        private set

    fun init(ctx: Context) {
        app = ctx
    }

    fun mode(): Mode = Mode.valueOf(prefs().getString("remoteMode", Mode.STANDARD.name)!!)

    fun setMode(mode: Mode) {
        Mouse.close()
        prefs().edit().putString("remoteMode", mode.name).apply()
        Diag.log("遥控方式改为 ${Lang.log(mode.label)}")
        error = null
        connecting = false
        connect()
        changed()
    }

    /** 索尼才有 IP 控制；其他品牌增强模式只能用 ADB */
    val sony = android.os.Build.MANUFACTURER.equals("Sony", ignoreCase = true)

    /**
     * 连接增强模式的通道。attempts > 1 只用于服务刚启动时：开机后 IP 控制、adbd 可能还没起来（端口连不上），每 15 秒重试一次（假设，未实测开机时序）。
     */
    fun connect(attempts: Int = 1) {
        val mode = mode()
        val run = ++generation
        if (mode == Mode.STANDARD) return
        connecting = true
        changed()
        thread {
            for (i in 1..attempts) {
                val start = SystemClock.elapsedRealtime()
                var notUp = false
                val result = try {
                    if (mode == Mode.IRCC) Ircc.probe(app) else Adb.probe(app)
                    null
                } catch (e: Exception) {
                    notUp = e is ConnectException
                    reason(mode, e)
                }
                // 等待期间用户换了方式或点了重试：这次的结果作废（模拟器实测：切回标准后，迟到的 ADB 失败把主界面变成了“标准连不上”）
                if (run != generation) return@thread
                error = result
                connectMs = SystemClock.elapsedRealtime() - start
                Diag.result("增强模式", "${Lang.log(mode.label)}：${result?.let { Lang.log(it) } ?: "已连接 · $connectMs ms"}")
                // 只有端口还没开（服务没起来）才重试；授权框没人点、密钥不对之类重试也没用，ADB 还会一遍遍弹授权框（模拟器实测）
                if (!notUp || i == attempts) break
                try { Thread.sleep(15_000) } catch (_: InterruptedException) { break }
                if (run != generation) return@thread
            }
            connecting = false
            changed()
        }
    }

    /** 每次换方式或重新连接加一；后台连接结束时据此判断结果是否还有效 */
    @Volatile private var generation = 0

    /** 增强模式发键：没连上时直接失败，不尝试别的通道 */
    fun send(key: Key): String {
        if (connecting) throw KeyFailed(Msg(R.string.remote_connecting))
        error?.let { throw KeyFailed(Msg(R.string.remote_down, it)) }
        val mode = mode()
        return try {
            if (mode == Mode.IRCC) Ircc.send(app, key) else Adb.keyevent(app, key.code)
        } catch (e: KeyFailed) {
            throw e
        } catch (e: Exception) {
            error = reason(mode, e)
            Diag.result("增强模式", "${Lang.log(mode.label)}：${Lang.log(error!!)}")
            changed()
            throw KeyFailed(Msg(R.string.remote_down, error!!))
        }
    }

    /** ADB 通道中途断开时同步标记增强模式错误并广播，与 send 保持一致 */
    fun adbFailed(e: Exception): KeyFailed {
        if (e is KeyFailed) return e
        error = reason(Mode.ADB, e)
        Diag.result("增强模式", "${Lang.log(Mode.ADB.label)}：${Lang.log(error!!)}")
        changed()
        return KeyFailed(Msg(R.string.remote_down, error!!))
    }

    /** 把连接异常换成用户能照着做的一句话；认不出的保留原文 */
    private fun reason(mode: Mode, e: Exception): Msg = when {
        e is KeyFailed -> e.msg
        mode == Mode.IRCC && e is ConnectException -> Msg(R.string.remote_ircc_off)
        // 索尼密钥不对时返回 403（资料如此，假设，待索尼实测）
        mode == Mode.IRCC && (e.message ?: "").contains("403") -> Msg(R.string.remote_ircc_bad_key)
        // dadb 两种情况都报 AdbConnectException，只能看原文（模拟器实测）：
        // 授权框 30 秒没人点 → “Connection handshake failed”；端口没开 → “Failed to connect to 127.0.0.1:5555”。
        // 手机、平板类设备默认不开网络调试端口（安卓 9 模拟器实测），要在电脑上执行一次 adb tcpip 5555，重启后失效
        mode == Mode.ADB && e is AdbConnectException && (e.message ?: "").contains("handshake") -> Msg(R.string.remote_adb_not_allowed)
        mode == Mode.ADB && (e is ConnectException || e is AdbConnectException) -> Msg(R.string.remote_adb_port_closed)
        else -> Msg(R.string.raw, e.toString())
    }

    private fun changed() = Clients.broadcast()

    private fun prefs() = app.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
}

/** 按键没有生效：通道不可用，或当前画面不接受这个键。网页按它的语言显示原因，而不是点了没反应；message 进日志，用中文（Lang.log） */
class KeyFailed(val msg: Msg) : Exception() {
    override val message: String get() = Lang.log(msg)
}
