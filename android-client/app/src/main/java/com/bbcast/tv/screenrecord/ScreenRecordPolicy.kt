package com.bbcast.tv.screenrecord

/**
 * 录屏独立模块的纯分类策略（无 I/O、无 Android 依赖，可 JVM 单测）：
 * 按系统版本 × 模式 × 通道 × 格式 × 声音决定能力与明确拒绝原因。
 * 通道不可用一律明确报错，不静默切换到其他通道/格式/模式。
 *
 * 模式只有两种：
 * - CLIENT：设备本地录成文件，停止后上传服务端。
 * - SERVER：设备实时采集编码，帧实时上传、服务端内存封装；
 *   设备端不落文件、不存相册。
 *
 * 声音分两档（soundSource，两模式三通道同口径，GIF 无声）：
 * - SHELL：shell 整机输出内录（REMOTE_SUBMIX，同实时画面 shell 档），
 *   需 Android 11+ 且 ADB 已授权，不可用明确报错不切换。
 * - SCREEN：屏幕录制内录（AudioPlaybackCapture），需 Android 10+
 *   且屏幕采集授权；以下版本明确拒绝，不拿麦克风冒充内录。
 */
object ScreenRecordPolicy {

    enum class Mode { CLIENT, SERVER }
    enum class Format { MP4, GIF }
    enum class Channel { PROJECTION, ADB, ACCESSIBILITY }
    enum class AudioSource { NONE, SHELL, SCREEN }

    /**
     * ADB 客户端 MP4 成品文件归属处理（按系统版本分类）：
     * - DIRECT：Android 10 及以下，shell 在应用外部目录新建文件，
     *   应用可直接读，停止后原地校验即可。
     * - APP_OWNED：Android 11+ 分区存储/FUSE 下，shell 新建文件
     *   归 shell 所有，应用 stat 能看到大小、打开读却可能被拒，
     *   MediaExtractor 报 "Failed to instantiate extractor"
     *   （安卓 14 实测）。须启动前由应用预创建空文件（归应用
     *   所有，shell 只截断写入），停止后 chmod 并复制到应用
     *   缓存目录再混音/上传。
     */
    enum class AdbMp4FileAccess { DIRECT, APP_OWNED }

    data class Settings(
        val mode: Mode,
        val format: Format,
        val channel: Channel,
        val soundSource: AudioSource,
        val name: String,
    )

    data class Plan(
        val audioSource: AudioSource,
        /**
         * 帧通道目标帧间隔：GIF 与帧喂编码器的 MP4（ADB 服务端模式、
         * 无障碍）用此间隔轮询/截屏；投影 MP4 与 ADB 客户端 MP4
         * （screenrecord 进程）为 0，由系统编码器帧率决定。
         */
        val frameIntervalMs: Long,
        /** 录制长边上限（像素） */
        val maxSide: Int,
        /** ADB 客户端 MP4 文件归属处理；其余组合恒 DIRECT 不使用。 */
        val adbMp4FileAccess: AdbMp4FileAccess = AdbMp4FileAccess.DIRECT,
    )

    sealed class Decision {
        data class Ok(val plan: Plan) : Decision()
        data class Reject(val reason: String) : Decision()
    }

    /**
     * soundSource=none|shell|screen；为空时兼容旧 sound 布尔
     * （true 映射 screen、false 映射 none），两者都有以 soundSource 为准。
     */
    fun parse(mode: String, format: String, channel: String,
              soundSource: String, sound: Boolean, name: String): Settings? {
        val m = when (mode) {
            "client" -> Mode.CLIENT
            "server" -> Mode.SERVER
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
        val audio = when (soundSource) {
            "none" -> AudioSource.NONE
            "shell" -> AudioSource.SHELL
            "screen" -> AudioSource.SCREEN
            "" -> if (sound) AudioSource.SCREEN else AudioSource.NONE
            else -> return null
        }
        return Settings(m, f, c, audio, name)
    }

    fun decide(sdkInt: Int, s: Settings): Decision {
        // GIF 无音频轨道：带声音明确拒绝，不静默录成无声。
        if (s.format == Format.GIF && s.soundSource != AudioSource.NONE) {
            return Decision.Reject("GIF 无音频轨道，不能包含声音，请关闭声音或改用 MP4")
        }
        // shell 整机输出 REMOTE_SUBMIX 是 Android 11+ 的能力；
        // 以下版本明确拒绝，不自动改走屏幕录制内录。ADB 是否已授权
        // 属运行时状态，模块启动前检查并明确报错（见 ScreenRecordModule）。
        if (s.soundSource == AudioSource.SHELL && sdkInt < 30) {
            return Decision.Reject(
                "shell 整机输出录屏声音需要 Android 11+（当前 SDK $sdkInt），请改选屏幕录制声音或关闭声音")
        }
        // 屏幕录制内录 AudioPlaybackCapture 是 Android 10+ 的能力；
        // 以下版本明确拒绝，不拿麦克风冒充内录、不自动改走 shell。
        if (s.soundSource == AudioSource.SCREEN && sdkInt < 29) {
            return Decision.Reject(
                "屏幕录制内录需要 Android 10+（当前 SDK $sdkInt），请改选 shell 声音或关闭声音")
        }
        // 无障碍截屏 takeScreenshot 是 Android 11（API 30）才有的 API；
        // 以下版本无障碍通道明确不可用，不自动改走投影/ADB。
        if (s.channel == Channel.ACCESSIBILITY && sdkInt < 30) {
            return Decision.Reject("无障碍录屏需要 Android 11+（当前 SDK $sdkInt），请改用屏幕采集或 ADB 通道")
        }
        // 声音档与通道无关：三通道都按所选档采集（shell 整机输出 /
        // 屏幕录制内录），通道只决定画面来源。
        val audio = s.soundSource
        val frameIntervalMs = when {
            s.channel == Channel.ACCESSIBILITY -> 1100L // 系统限制两次无障碍截屏至少约 1 秒
            // ADB screencap 轮询约 3fps：GIF 两模式与服务端 MP4 帧喂编码器都走它；
            // 客户端 MP4 用 screenrecord 进程，不轮询。
            s.channel == Channel.ADB &&
                (s.format == Format.GIF || s.mode == Mode.SERVER) -> 333L
            s.format == Format.GIF -> 200L // 投影 ImageReader 约 5fps
            else -> 0L                     // 投影 MP4 系统编码器帧率
        }
        val maxSide = when {
            s.format == Format.GIF -> 480
            s.channel == Channel.ACCESSIBILITY -> 720 // 帧绘制编码，720p 足够且省电
            else -> 1280
        }
        // 只有 ADB 客户端 MP4 是 shell 写文件；Android 11+ 分区存储
        // 须应用预创建归属文件（见 AdbMp4FileAccess），以下直读。
        val adbMp4FileAccess = if (
            s.mode == Mode.CLIENT && s.channel == Channel.ADB &&
            s.format == Format.MP4 && sdkInt >= 30
        ) AdbMp4FileAccess.APP_OWNED else AdbMp4FileAccess.DIRECT
        return Decision.Ok(Plan(audio, frameIntervalMs, maxSide, adbMp4FileAccess))
    }
}
