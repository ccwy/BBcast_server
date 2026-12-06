package com.bbcast.tv

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.Network
import android.os.Build
import android.os.IBinder
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import org.json.JSONObject

/**
 * 前台服务：持有到中心服务端的出站 WebSocket。
 * 负责指数退避重连、心跳、网络变化重连；开机由 BootReceiver 拉起。
 */
class AgentService : Service() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private var client: AgentClient? = null
    private var heartbeat: Job? = null
    private var reconnect: Job? = null
    @Volatile private var backoffMs = 1000L

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(NotificationChannel(CHANNEL, "BB Cast Agent", NotificationManager.IMPORTANCE_LOW))
        val n = Notification.Builder(this, CHANNEL)
            .setContentTitle(getString(R.string.notif_running))
            .setSmallIcon(R.mipmap.ic_launcher)
            .build()
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(1, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(1, n)
        }
        connect()
        StatePublisher.start(this, { client }, scope)
        registerNetwork()
        restoreAccessibility()
    }

    private fun connect() {
        if (!ServerConfig.isConfigured(this)) {
            startError = "尚未入网：请先在“接入电视”里输入入网码"
            connected = false
            Diag.result("Agent", startError!!)
            return
        }
        val c = AgentClient(
            applicationContext,
            { ServerConfig.baseUrl(this) },
            { ServerConfig.deviceId(this) },
            object : AgentClient.Listener {
                override fun onOpen() {
                    backoffMs = 1000L
                    startError = null
                    connected = true
                    Diag.result("Agent", "已连接中心服务端")
                }

                override fun onCommand(op: String, args: JSONObject, reqId: String) {
                    scope.launch {
                        val (ok, data) = CommandRouter.handle(this@AgentService, op, args)
                        client?.sendResult(reqId, ok, data)
                    }
                }

                override fun onArtifact(artifactId: String, url: String, sha256: String, size: Long, name: String) {
                    val c2 = client ?: return
                    ArtifactPuller.pull(this@AgentService, c2, ServerConfig.baseUrl(this@AgentService), ServerConfig.deviceId(this@AgentService), artifactId, url, sha256, size, name)
                }

                override fun onClosed(reason: String) {
                    connected = false
                    Diag.log("Agent 连接断开：$reason")
                    scheduleReconnect()
                }
            },
        )
        client = c
        c.connect()
        heartbeat?.cancel()
        heartbeat = scope.launch {
            while (isActive) {
                delay(15_000)
                client?.takeIf { it.isConnected() }?.sendHeartbeat()
            }
        }
    }

    private fun scheduleReconnect() {
        if (reconnect?.isActive == true) return
        reconnect = scope.launch {
            val wait = backoffMs
            backoffMs = (backoffMs * 2).coerceAtMost(30_000L)
            Diag.log("${wait}ms 后重连中心服务端")
            delay(wait)
            runCatching { client?.close() }
            connect()
        }
    }

    private fun registerNetwork() {
        val cm = getSystemService(ConnectivityManager::class.java)
        cm.registerDefaultNetworkCallback(object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                if (client?.isConnected() != true) {
                    backoffMs = 1000L
                    reconnect?.cancel()
                    connect()
                }
            }
        })
    }

    private fun restoreAccessibility() {
        if (Setup.accessibilityOn(this) || restoringAccessibility) return
        if (!getSharedPreferences("bbcast", MODE_PRIVATE).getBoolean("accessibilityEver", false)) return
        restoringAccessibility = true
        Thread {
            try {
                Diag.result("自动恢复无障碍", Adb.enableAccessibility(this))
            } catch (e: Exception) {
                Diag.result("自动恢复无障碍", "失败：$e")
            } finally {
                restoringAccessibility = false
            }
        }.start()
    }

    override fun onDestroy() {
        StatePublisher.stop()
        heartbeat?.cancel()
        reconnect?.cancel()
        client?.close()
        client = null
        scope.cancel()
        super.onDestroy()
    }

    companion object {
        private const val CHANNEL = "agent"

        /** 连接/启动失败原因，主界面据此显示 */
        @Volatile var startError: String? = null

        /** 是否已连上中心服务端（供主界面显示） */
        @Volatile var connected: Boolean = false

        /** 正在用 ADB 恢复无障碍时为 true，主界面这段时间不显示“无障碍已关闭” */
        @Volatile var restoringAccessibility = false
    }
}

/** 服务端地址与设备 ID 的持久化配置 */
object ServerConfig {
    private const val PREF = "agent"
    private const val KEY_BASE = "baseUrl"
    private const val KEY_DEVICE = "deviceId"

    /** 服务端基础地址：优先已保存值，否则回退到打包注入的 BuildConfig.SERVER_DOMAIN；自动补 https:// 前缀 */
    fun baseUrl(ctx: Context): String {
        val stored = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY_BASE, "") ?: ""
        val raw = stored.ifBlank { BuildConfig.SERVER_DOMAIN }
        val t = raw.trim().trimEnd('/')
        if (t.isEmpty()) return ""
        return if (t.startsWith("http://") || t.startsWith("https://")) t else "https://$t"
    }

    fun deviceId(ctx: Context): String = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).getString(KEY_DEVICE, "") ?: ""

    fun isConfigured(ctx: Context): Boolean = baseUrl(ctx).isNotEmpty() && deviceId(ctx).isNotEmpty()

    fun save(ctx: Context, baseUrl: String, deviceId: String) {
        ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE).edit()
            .putString(KEY_BASE, baseUrl.trimEnd('/'))
            .putString(KEY_DEVICE, deviceId)
            .apply()
    }
}
