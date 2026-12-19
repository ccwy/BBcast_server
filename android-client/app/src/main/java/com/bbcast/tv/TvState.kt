package com.bbcast.tv

import android.content.Context
import android.media.AudioManager
import android.provider.Settings
import com.bbcast.tv.rtc.RtcSession
import org.json.JSONArray
import org.json.JSONObject

/** 设备当前状态：主界面显示它，网页通过 WebSocket 收到它。文字按 read 传入的 Context 的语言生成（网页用网页的语言） */
data class TvState(
    /** 设备名称（网页顶部、电脑版设备列表） */
    val name: String,
    /** BB Cast 版本号（网页底部） */
    val version: String,
    val accessibilityOn: Boolean,
    /** 无障碍服务实例是否已绑定可实际执行触控/三键；宽限/恢复中 accessibilityOn 可为 true 但这里为 false */
    val accessibilityReady: Boolean,
    /** 当前画面采集方式：screen / virtual / adb / wireless_adb / a11y / none（网页实时画面状态栏显示） */
    val capture: String,
    /** 媒体音量 0–100 和是否静音（网页遥控面板的音量条） */
    val volume: Int,
    val muted: Boolean,
    /** 四项核心功能能否使用（与自检页上方一致），网页据此提示哪些功能暂不可用 */
    val features: List<FeatureStatus>,
    /** 已连接网页的设备描述，如“iPhone · Safari” */
    val clients: List<String>,
    /** 推送记录（最新的 20 条），主界面“最近推送”和网页上传页都显示 */
    val pushes: List<Pushes.View>,
    /** 遥控方式和增强模式的连接状态：设备主界面、网页顶部的“标准 / 增强”和“增强模式未连接” */
    val remote: RemoteStatus,
    /** 局域网里其他装了 BB Cast 的设备（网页的设备列表，点了跳到那台设备的地址） */
    val peers: List<Peer>,
) {
    data class Peer(val name: String, val url: String)

    data class FeatureStatus(val id: String, val name: String, val state: Checks.State, val note: String)

    data class RemoteStatus(val mode: Remote.Mode, val label: String, val connecting: Boolean, val error: String?)

    fun json(): JSONObject = JSONObject()
        .put("type", "state")
        .put("name", name)
        .put("version", version)
        // 安卓 API 级别：网页据此区分“不支持截屏”（安卓 11 以下）和“暂不能截屏”（无障碍没开）
        .put("sdk", android.os.Build.VERSION.SDK_INT)
        .put("accessibilityOn", accessibilityOn)
        .put("accessibilityReady", accessibilityReady)
        .put("capture", capture)
        .put("transport", when {
            RtcSession.videoActive() -> "rtc"
            ScreenStreamer.streaming -> "ws"
            else -> "none"
        })
        .put("volume", volume)
        .put("muted", muted)
        .put("features", JSONArray(features.map { JSONObject().put("id", it.id).put("name", it.name).put("state", it.state.name).put("note", it.note) }))
        .put("clients", clients.size)
        .put("clientNames", JSONArray(clients))
        .put("pushes", JSONArray(pushes.map { it.json() }))
        .put("remote", JSONObject().put("mode", remote.mode.name).put("label", remote.label)
            .put("connecting", remote.connecting).put("error", remote.error ?: ""))
        .put("peers", JSONArray(peers.map { JSONObject().put("name", it.name).put("url", it.url) }))

    companion object {
        private const val PREF = "bbcast"
        private const val KEY_DEVICE_NAME = "deviceName"

        /**
         * 设备名称：服务端数据库为真值，cfg/cmd 下发后保存到 SharedPreferences 并上报确认；
         * 未同步过时用系统设备名，系统没设置过用型号代替。
         */
        fun tvName(ctx: Context): String {
            val saved = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)
                .getString(KEY_DEVICE_NAME, null)?.trim().orEmpty()
            if (saved.isNotEmpty()) return saved.also { Privacy.note(it) }
            return Settings.Global.getString(ctx.contentResolver, Settings.Global.DEVICE_NAME)
                ?.trim()?.takeIf { it.isNotEmpty() }?.also { Privacy.note(it) }
                ?: android.os.Build.MODEL
        }

        /** 保存服务端下发的设备名称并回读确认；有 WRITE_SECURE_SETTINGS 时同步系统设备名。 */
        fun setDeviceName(ctx: Context, raw: String): String {
            val name = raw.trim()
            require(name.isNotEmpty() && name.length <= 64) { "设备名无效（1-64 字符）" }
            val prefs = ctx.getSharedPreferences(PREF, Context.MODE_PRIVATE)
            check(prefs.edit().putString(KEY_DEVICE_NAME, name).commit()) { "设备名称保存失败" }
            check(prefs.getString(KEY_DEVICE_NAME, null) == name) { "设备名称保存后回读不一致" }
            // 系统设备名是加分项：无 shell 授予的 WRITE_SECURE_SETTINGS 时不让整个改名失败，
            // 客户端保存值已是 BBcast 上报/显示的名称；有权限则一并改系统名。
            runCatching {
                if (ctx.checkSelfPermission(android.Manifest.permission.WRITE_SECURE_SETTINGS) ==
                    android.content.pm.PackageManager.PERMISSION_GRANTED
                ) {
                    Settings.Global.putString(ctx.contentResolver, Settings.Global.DEVICE_NAME, name)
                }
            }
            Privacy.note(name)
            return name
        }

        fun read(ctx: Context): TvState {
            val pkg = ctx.packageName
            // 正在用 ADB 自动恢复无障碍时按“已开启”算，避免恢复的那一秒闪出“无障碍已关闭”
            val accessibilityOn = Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility
            val audio = ctx.getSystemService(AudioManager::class.java)
            val volume = audio.getStreamVolume(AudioManager.STREAM_MUSIC) * 100 / audio.getStreamMaxVolume(AudioManager.STREAM_MUSIC)
            val features = Checks.features(ctx).map { FeatureStatus(it.id, it.name, it.state, it.note) }
            val capture = when {
                // 控制 socket 短暂断开但 display 还在时仍上报虚拟屏，避免网页把触控切回默认屏。
                VirtualScreen.controlActive -> "virtual"
                ScreenStreamer.streaming -> "screen"
                ScreenShotMode.isRunning() -> ScreenShotMode.backend()
                else -> "none"
            }
            return TvState(
                tvName(ctx), ctx.packageManager.getPackageInfo(pkg, 0).versionName!!, accessibilityOn,
                BbAccessibilityService.instance != null, capture,
                volume, audio.isStreamMute(AudioManager.STREAM_MUSIC), features, Clients.names(), Pushes.views(ctx),
                RemoteStatus(Remote.mode(), ctx.getString(Remote.mode().label), Remote.connecting, Remote.error?.text(ctx)),
                emptyList(),
            )
        }
    }
}
