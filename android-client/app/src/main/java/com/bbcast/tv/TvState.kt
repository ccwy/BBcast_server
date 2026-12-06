package com.bbcast.tv

import android.content.Context
import android.media.AudioManager
import android.provider.Settings
import org.json.JSONArray
import org.json.JSONObject

/** 电视当前状态：主界面显示它，网页通过 WebSocket 收到它。文字按 read 传入的 Context 的语言生成（网页用网页的语言） */
data class TvState(
    /** 电视名称（网页顶部、电脑版电视列表） */
    val name: String,
    /** BB Cast 版本号（网页底部） */
    val version: String,
    val imeIsOurs: Boolean,
    /** 当前默认输入法的名称，用于“输入法被换成了 xxx” */
    val imeName: String,
    val accessibilityOn: Boolean,
    /** 媒体音量 0–100 和是否静音（网页遥控面板的音量条） */
    val volume: Int,
    val muted: Boolean,
    /** 四项核心功能能否使用（与自检页上方一致），网页据此提示哪些功能暂不可用 */
    val features: List<FeatureStatus>,
    /** 已连接网页的设备描述，如“iPhone · Safari” */
    val clients: List<String>,
    /** 推送记录（最新的 20 条），主界面“最近推送”和网页上传页都显示 */
    val pushes: List<Pushes.View>,
    /** 电视上的输入框（BbIme.Input）：网页据此提示“电视正在等待输入”、自动切到输入面板、显示输入框里的文字 */
    val input: BbIme.Input,
    /** 输入框回车键的文字，按 read 的语言 */
    val inputAction: String,
    /** 遥控方式和增强模式的连接状态：电视主界面、网页顶部的“标准 / 增强”和“增强模式未连接” */
    val remote: RemoteStatus,
    /** 局域网里其他装了 BB Cast 的电视（网页的电视列表，点了跳到那台电视的地址） */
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
        .put("imeIsOurs", imeIsOurs)
        .put("imeName", imeName)
        .put("accessibilityOn", accessibilityOn)
        .put("volume", volume)
        .put("muted", muted)
        .put("features", JSONArray(features.map { JSONObject().put("id", it.id).put("name", it.name).put("state", it.state.name).put("note", it.note) }))
        .put("clients", clients.size)
        .put("clientNames", JSONArray(clients))
        .put("pushes", JSONArray(pushes.map { it.json() }))
        .put("input", JSONObject().put("active", input.active).put("password", input.password).put("action", inputAction)
            .put("text", input.text).put("session", input.session))
        .put("remote", JSONObject().put("mode", remote.mode.name).put("label", remote.label)
            .put("connecting", remote.connecting).put("error", remote.error ?: ""))
        .put("peers", JSONArray(peers.map { JSONObject().put("name", it.name).put("url", it.url) }))

    companion object {
        /** 设备名没设置过时系统返回空，用型号代替 */
        fun tvName(ctx: Context): String =
            Settings.Global.getString(ctx.contentResolver, Settings.Global.DEVICE_NAME)?.also { Privacy.note(it) } ?: android.os.Build.MODEL

        fun read(ctx: Context): TvState {
            val pkg = ctx.packageName
            val imeIsOurs = Setup.imeIsOurs(ctx)
            val imeName = Setup.imeName(ctx)
            // 正在用 ADB 自动恢复无障碍时按“已开启”算，避免恢复的那一秒闪出“无障碍已关闭”
            val accessibilityOn = Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility
            val audio = ctx.getSystemService(AudioManager::class.java)
            val volume = audio.getStreamVolume(AudioManager.STREAM_MUSIC) * 100 / audio.getStreamMaxVolume(AudioManager.STREAM_MUSIC)
            val input = BbIme.instance?.input ?: BbIme.Input(false, false, Msg(R.string.raw, ""), "", 0)
            val features = Checks.features(ctx).map { FeatureStatus(it.id, it.name, it.state, it.note) }
            return TvState(
                tvName(ctx), ctx.packageManager.getPackageInfo(pkg, 0).versionName!!, imeIsOurs, imeName, accessibilityOn,
                volume, audio.isStreamMute(AudioManager.STREAM_MUSIC), features, Clients.names(), Pushes.views(ctx),
                input, input.action.text(ctx),
                RemoteStatus(Remote.mode(), ctx.getString(Remote.mode().label), Remote.connecting, Remote.error?.text(ctx)),
                emptyList(),
            )
        }
    }
}
