package com.bbcast.tv

import android.content.Context
import org.json.JSONObject
import java.io.DataInputStream
import java.io.DataOutputStream
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.security.SecureRandom

/**
 * shell 身份整机输出内录引擎（AudioEngine，REMOTE_SUBMIX）客户端：
 * 实时画面声音与录屏 shell 声音档共用同一机制——经 ADB 拉起
 * app_process 引擎、本地 socket 握手、逐包读 PCM16 单声道。
 * mode=output-speaker 不屏蔽外放（回放扬声器），output-mute 屏蔽。
 * 引擎为单客户端进程：open 会先杀掉旧 bbcast_audio 进程，
 * 调用方须先确认没有其他功能正在用它，不静默抢占。
 */
class ShellAudioEngine private constructor(
    private val ctx: Context,
    private val socket: Socket,
    private val out: DataOutputStream,
    private val input: DataInputStream,
    val sampleRate: Int,
    val mode: String,
    val logPath: String,
) {
    /** 读下一包 PCM16 单声道；引擎日志包就地记录，EOF/异常返回 null。 */
    fun readPcm(): ByteArray? {
        while (true) {
            val p = try {
                readPacket(input)
            } catch (e: Exception) {
                Diag.log("[音频引擎] 读取结束：${e.message}")
                return null
            } ?: return null
            when (p.type) {
                1 -> return p.data
                8 -> Diag.log("[音频引擎] " + String(p.data, Charsets.UTF_8))
                else -> {}
            }
        }
    }

    /** 发 QUIT 并关 socket，引擎随之退出并恢复外放路由。 */
    fun close() {
        try { out.write('Q'.code); out.flush() } catch (_: Exception) {}
        try { socket.close() } catch (_: Exception) {}
    }

    /** open 失败：reason 为稳定失败码，调用方按各自口径明确报错，不切换声音源。 */
    class OpenException(val reason: String) : Exception(reason)

    companion object {
        /**
         * 拉起引擎并握手。logName 为引擎日志文件名（EngineLog 路径），
         * logPrefix 为诊断日志前缀。失败抛 [OpenException]，
         * reason 与实时画面既有失败码同口径。
         */
        fun open(ctx: Context, mode: String, logName: String, logPrefix: String): ShellAudioEngine {
            val logPath = EngineLog.path(ctx, logName)
            EngineLog.cleanupLegacy(ctx, logName)
            val port = freePort()
            val token = randomToken()
            val apk = ctx.applicationInfo.sourceDir.replace("'", "'\\''")
            val uid = ctx.applicationInfo.uid
            val inner = "CLASSPATH='$apk' app_process /system/bin --nice-name=bbcast_audio com.bbcast.tv.virtual.AudioEngine $port '$token' $uid $mode"
            Diag.log("$logPrefix 启动音频引擎 port=$port")
            try {
                // 先清理旧引擎，再后台拉起（与虚拟屏引擎同套路）
                Adb.exec(ctx, "for p in \$(pidof bbcast_audio 2>/dev/null); do kill \$p 2>/dev/null; done; " +
                    "(setsid sh -c \"$inner\" </dev/null >'$logPath' 2>&1 &); sleep 0.4")
            } catch (e: Exception) {
                Diag.log("$logPrefix 引擎启动命令失败：${e.message}")
                throw OpenException("shell_exec_failed")
            }

            var lastConnectError: Exception? = null
            for (attempt in 0 until 20) {
                val s = Socket()
                try {
                    s.connect(InetSocketAddress("127.0.0.1", port), 700)
                } catch (e: Exception) {
                    // 引擎还没 bind 时连接被拒属正常，继续等；这不是最终失败原因。
                    lastConnectError = e
                    try { s.close() } catch (_: Exception) {}
                    try {
                        Thread.sleep(250)
                    } catch (_: InterruptedException) {
                        Thread.currentThread().interrupt()
                        break
                    }
                    continue
                }
                // 已连上：引擎是单客户端，这次连接即被消费。握手成败都是最终结果，
                // 不能再重试——重试只会得到 ECONNREFUSED 并掩盖真正的握手错误。
                try {
                    s.tcpNoDelay = true
                    s.soTimeout = 6000
                    val o = DataOutputStream(s.getOutputStream())
                    o.writeByte(0); o.writeUTF(token); o.flush()
                    val input = DataInputStream(s.getInputStream())
                    while (true) {
                        val p = readPacket(input)
                            ?: throw IllegalStateException("音频引擎握手中断（EOF）")
                        when (p.type) {
                            8 -> Diag.log("[音频引擎] " + String(p.data, Charsets.UTF_8))
                            9 -> {
                                val hello = JSONObject(String(p.data, Charsets.UTF_8))
                                if (!hello.optBoolean("ok", false)) {
                                    val reason = hello.optString("reason", "unknown")
                                    val detail = hello.optString("detail", "")
                                    Diag.log("$logPrefix 引擎采集失败 reason=$reason detail=$detail")
                                    try { s.close() } catch (_: Exception) {}
                                    fetchEngineLog(ctx, logPath)
                                    throw OpenException(shellReason(mode, reason))
                                }
                                val sr = hello.optInt("sampleRate", 48000)
                                    .let { if (it in 8000..48000) it else 48000 }
                                val channels = hello.optInt("channels", 1)
                                if (channels != 1) {
                                    Diag.log("$logPrefix 引擎声道数异常 channels=$channels，按单声道处理")
                                }
                                s.soTimeout = 0
                                Diag.log("$logPrefix 引擎就绪 sr=$sr port=$port" +
                                    if (mode == "output-mute") "（已屏蔽物理外放）" else "（回放扬声器，不屏蔽外放）")
                                return ShellAudioEngine(
                                    ctx.applicationContext, s, o, input, sr, mode, logPath)
                            }
                            else -> throw IllegalStateException("音频握手类型错误 type=${p.type}")
                        }
                    }
                } catch (e: OpenException) {
                    throw e
                } catch (e: Exception) {
                    Diag.log("$logPrefix 握手失败：${e.javaClass.simpleName}: ${e.message}")
                    try { s.close() } catch (_: Exception) {}
                    fetchEngineLog(ctx, logPath)
                    throw OpenException("shell_handshake_failed")
                }
            }
            Diag.log("$logPrefix 引擎未监听端口：${lastConnectError?.message}")
            fetchEngineLog(ctx, logPath)
            throw OpenException("shell_engine_not_started")
        }

        /** 引擎 hello 的失败码映射为对外稳定的 reason。 */
        private fun shellReason(mode: String, reason: String): String = when (reason) {
            "no_permission" -> "shell_no_permission"
            "record_not_initialized" -> "shell_record_not_initialized"
            "record_start_failed" -> "shell_record_start_failed"
            else -> "shell_${mode}_failed"
        }

        /** 失败时把引擎日志尾部读回来，否则引擎日志写了也没人看。 */
        private fun fetchEngineLog(ctx: Context, logPath: String) {
            try {
                val tail = Adb.exec(ctx, "tail -n 40 '$logPath' 2>/dev/null || true").trim()
                if (tail.isNotEmpty()) {
                    Diag.log("[音频引擎日志] " + tail.takeLast(4000).replace("\n", "\n[音频引擎日志] "))
                }
            } catch (_: Exception) {
            }
        }

        private data class Packet(val type: Int, val flags: Int, val data: ByteArray)

        private fun readPacket(input: DataInputStream): Packet? {
            val type = try { input.readUnsignedByte() } catch (_: Exception) { return null }
            val flags = input.readUnsignedByte()
            val len = input.readInt()
            if (len < 0 || len > 4 * 1024 * 1024) throw IllegalStateException("音频帧长度异常：$len")
            val data = ByteArray(len)
            input.readFully(data)
            return Packet(type, flags, data)
        }

        private fun freePort(): Int =
            ServerSocket(0, 1, InetAddress.getByName("127.0.0.1")).use { it.localPort }

        private fun randomToken(): String {
            val b = ByteArray(16); SecureRandom().nextBytes(b)
            return b.joinToString("") { "%02x".format(it.toInt() and 0xff) }
        }
    }
}
