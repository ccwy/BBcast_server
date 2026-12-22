package com.bbcast.tv.screenrecord

/**
 * 录屏独立模块的纯分类策略（无 I/O、无 Android 依赖，可 JVM 单测）：
 * 按系统版本 × 通道 × 格式 × 声音决定能力与明确拒绝原因。
 * 通道不可用一律明确报错，不静默切换到其他通道/格式。
 */
object ScreenRecordPolicy {

    enum class Mode { DEVICE, CLIENT }
    enum class Format { MP4, GIF }
    enum class Channel { PROJECTION, ADB, ACCESSIBILITY }
    enum class AudioSource { NONE, INTERNAL, MIC }

    data class Settings(
        val mode: Mode,
        val format: Format,
        val channel: Channel,
        val sound: Boolean,
        val name: String,
    )

    data class Plan(
        val audioSource: AudioSource,
        /** GIF/帧通道目标帧间隔；MP4 投影/ADB 为 0（系统编码器帧率） */
        val frameIntervalMs: Long,
        /** 录制长边上限（像素） */
        val maxSide: Int,
    )

    sealed class Decision {
        data class Ok(val plan: Plan) : Decision()
        data class Reject(val reason: String) : Decision()
    }

    fun parse(mode: String, format: String, channel: String, sound: Boolean, name: String): Settings? {
        val m = when (mode) {
            "device" -> Mode.DEVICE
            "client" -> Mode.CLIENT
            else -> return null
        }
        val f = when (format) {
            "mp4" -> Format.MP4
            "gif" -> Format.GIF
            else -> return null
        }
        val c = when (channel) {
            "projection" -> Channel.PROJECTION
            "adb" -> Channel.ADB
            "accessibility" -> Channel.ACCESSIBILITY
            else -> return null
        }
        return Settings(m, f, c, sound, name)
    }

    fun decide(sdkInt: Int, s: Settings): Decision {
        // GIF 无音频轨道：带声音明确拒绝，不静默录成无声。
        if (s.format == Format.GIF && s.sound) {
            return Decision.Reject("GIF 无音频轨道，不能包含声音，请关闭声音或改用 MP4")
        }
        // 无障碍截屏 takeScreenshot 是 Android 11（API 30）才有的 API；
        // 以下版本无障碍通道明确不可用，不自动改走投影/ADB。
        if (s.channel == Channel.ACCESSIBILITY && sdkInt < 30) {
            return Decision.Reject("无障碍录屏需要 Android 11+（当前 SDK $sdkInt），请改用屏幕采集或 ADB 通道")
        }
        val audio = when {
            !s.sound -> AudioSource.NONE
            // 屏幕采集通道：Android 10+ 系统内录（AudioPlaybackCapture），
            // 以下版本系统不支持内录，录麦克风（设置页已明示）。
            s.channel == Channel.PROJECTION && sdkInt >= 29 -> AudioSource.INTERNAL
            else -> AudioSource.MIC
        }
        val frameIntervalMs = when {
            s.format == Format.MP4 && s.channel != Channel.ACCESSIBILITY -> 0L
            s.channel == Channel.ACCESSIBILITY -> 1100L // 系统限制两次无障碍截屏至少约 1 秒
            s.channel == Channel.ADB -> 333L           // screencap 轮询约 3fps
            else -> 200L                               // 投影 ImageReader 约 5fps
        }
        val maxSide = when {
            s.format == Format.GIF -> 480
            s.channel == Channel.ACCESSIBILITY -> 720 // 帧绘制编码，720p 足够且省电
            else -> 1280
        }
        return Decision.Ok(Plan(audio, frameIntervalMs, maxSide))
    }
}
