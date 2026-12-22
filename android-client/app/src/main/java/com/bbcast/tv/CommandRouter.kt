package com.bbcast.tv

import android.content.Context
import com.bbcast.tv.rtc.RtcSession
import com.bbcast.tv.screenrecord.ScreenRecordModule
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.json.JSONObject

/**
 * 把服务端下发的 cmd.op 映射到设备能力模块。
 * 保留：实时画面采集(screen_*)、坐标穿透触控(touch)、推送安装(push_*)、
 *       安卓导航键(key)、音频采集(audio_*)、定位采集(location_*)。
 */
object CommandRouter {
    private fun optNumbers(args: JSONObject): List<String> {
        val arr = args.optJSONArray("numbers")
        val out = ArrayList<String>()
        if (arr != null) for (i in 0 until arr.length()) out.add(arr.optString(i))
        val single = args.optString("number")
        if (single.isNotEmpty()) out.add(single)
        return out
    }


    /** 只在设备音量实际变化时记录，避免相同值反复刷屏 */
    private var lastVolumeLogged = -1

    suspend fun handle(ctx: Context, client: AgentClient, op: String, args: JSONObject): Pair<Boolean, JSONObject> {
        // touch/音量/音频播放/只读轮询（如 notify_list 每5秒）调用频繁，不逐条记录，
        // 避免刷屏把关键日志挤出缓冲区；失败仍在下方记录
        val quiet = op == "touch" || op == "volume_set" || op == "audio_play" ||
            op.endsWith("_list") || op == "diag_dump" || op == "notify_settings"
        val started = System.currentTimeMillis()
        val uploadLease = MediaUploader.leaseFrom(args, op)
        val result: Pair<Boolean, JSONObject> = try {
            when (op) {
                "screen_start" -> {
                    val fps = args.optInt("fps", 24).coerceIn(5, 60)
                    ScreenShotMode.stop() // 视频模式与看屏(截屏)模式互斥
                    try {
                        ScreenStreamer.start(ctx, client, fps)
                        true to JSONObject().put("fps", fps)
                    } catch (e: Exception) {
                        // MediaProjection 不可用（低版本/授权被拒/编码管线失败）时，
                        // 只要无障碍或 ADB 截屏可用，就自动退到低频 JPEG 看屏，而不是整页报错。
                        try { ScreenStreamer.stop() } catch (_: Exception) {}
                        val backend = ScreenShotMode.start(ctx, client)
                        Diag.log("[看屏] 实时画面不可用，已自动回退截屏：$backend（${e.message}）")
                        true to JSONObject().put("mode", "shot").put("backend", backend)
                    }
                }
                "screen_virtual_start" -> {
                    // 虚拟屏：shell 引擎创建独立显示并硬编 H.264，和屏幕采集/看屏互斥
                    val fps = args.optInt("fps", 30).coerceIn(5, 60)
                    ScreenShotMode.stop()
                    // 虚拟屏引擎只编码画面；音频由 AudioCapture 独立采集，不能在这里停掉麦克风。
                    if (AudioCapture.isRunning) {
                        Diag.log("[虚拟屏] 音频继续独立采集 source=${AudioCapture.source}")
                    }
                    try {
                        ScreenStreamer.startVirtual(ctx, client, fps)
                        true to JSONObject().put("mode", "virtual").put("fps", fps)
                    } catch (e: Exception) {
                        ScreenStreamer.stop()
                        Diag.log("[虚拟屏] 启动失败：${e.message}")
                        false to JSONObject().put("reason", e.message ?: "virtual_start_failed")
                    }
                }
                "screen_virtual_stop" -> {
                    ScreenStreamer.stop()
                    true to JSONObject()
                }
                "screen_stop" -> {
                    ScreenStreamer.stop()
                    ScreenShotMode.stop()
                    AudioCapture.stop()
                    true to JSONObject()
                }
                "screen_fps" -> {
                    // 运行时重配帧率（前端 15/24/30/45/60 档切换，不重启采集）
                    val fps = args.optInt("fps", 24).coerceIn(5, 60)
                    ScreenStreamer.setFps(fps)
                    true to JSONObject().put("fps", fps)
                }
                "screen_keyframe" -> {
                    ScreenStreamer.requestKeyFrame()
                    true to JSONObject()
                }
                "screen_video_route" -> {
                    // 服务端权威切路由（多浏览器共享强制 WS）：不能只靠先开的
                    // A 前端经 RTC ctl 发 video_route，A 标签页冻结/ctl 丢失时
                    // 帧仍只进 A 的 DataChannel，B 永远等不到第一帧。
                    RtcSession.setVideoRoute(args.optString("route") == "rtc")
                    ScreenStreamer.requestKeyFrame()
                    true to JSONObject()
                }
                "screen_shot_start" -> {
                    // 看屏模式（Android 11+ 无障碍截屏；6–10 无障碍自动确认授权后投影截帧，或 ADB 截屏）
                    ScreenStreamer.stop()
                    val st = ScreenShotMode.start(ctx, client)
                    true to JSONObject().put("mode", "shot").put("status", st)
                }
                "screen_shot_stop" -> {
                    ScreenShotMode.stop()
                    true to JSONObject()
                }
                "screenshot" -> {
                    // 设备端真截屏（无障碍/ADB），与拍照一致走二进制分片上传到媒体库（source=screenshot），
                    // 服务端落到 <data>/media/screenshots/。这里只回传 {id,name,url} 元数据，不再 base64。
                    val bytes = ScreenShotMode.captureOnce(ctx)
                    val name = "截图-" + System.currentTimeMillis() + ".jpg"
                    val meta = withContext(Dispatchers.IO) {
                        MediaUploader.upload(client, bytes, name, "photo", "screenshot", "jpg", uploadLease)
                    }
                    true to meta
                }
                "device_power" -> {
                    val action = args.optString("action")
                    val cmd = when (action) {
                        "reboot" -> "reboot"
                        "shutdown" -> "svc power shutdown || setprop sys.powerctl shutdown"
                        else -> throw IllegalArgumentException("unknown action")
                    }
                    Diag.log("[电源] 网页请求${if (action == "reboot") "重启" else "关机"}，执行 shell 指令")
                    withContext(Dispatchers.IO) { Adb.exec(ctx, cmd) }
                    true to JSONObject().put("action", action)
                }
                "adb_auth" -> {
                    // 网页“授权 ADB”：未开启/端口未监听时后台握手必
                    // 失败且设备无弹窗，改走权限申请当前页弹窗/跳开
                    // 发者选项（与客户端内点击一致）；其余主动握手
                    // 一次触发“允许 USB 调试”，状态随 state 上报
                    val auth = Adb.status(ctx).auth
                    if (auth == Adb.Auth.DISABLED || auth == Adb.Auth.PORT_CLOSED) {
                        val ok = Perms.request(ctx, "adb")
                        Diag.log("[ADB] 网页请求授权：状态=$auth，转当前页弹窗处理")
                        if (ok) true to JSONObject().put("requested", "adb")
                        else false to JSONObject().put("reason", "adb popup failed")
                    } else {
                        val st = withContext(Dispatchers.IO) { Adb.authorize(ctx) }
                        Diag.log("[ADB] 网页请求授权：${st.auth}")
                        true to JSONObject().put("auth", st.auth.name).put("detail", ctx.getString(st.detail))
                    }
                }
                "adb_pair_prepare" -> {
                    // 服务端发起配对：只打开并停留在系统无线调试页，设备端不再输入配对码。
                    val opened = withContext(Dispatchers.IO) { WirelessPairUi.openSettings(ctx) }
                    Diag.log("[ADB] 网页请求打开无线调试设置：" + if (opened) "已打开" else "打开失败")
                    if (opened) true to JSONObject().put("opened", true)
                    else false to JSONObject().put("reason", "adb_wireless_open_settings_failed")
                }
                "adb_pair" -> {
                    // Android 12+ 无线调试配对：网页输入系统弹窗里的 6 位码，设备端完成 TLS/SPAKE2+
                    val code = args.optString("code").trim()
                    if (!code.matches(Regex("\\d{6}"))) {
                        false to JSONObject().put("reason", "adb_wireless_pair_code_invalid")
                    } else {
                        val st = withContext(Dispatchers.IO) { Adb.pairWireless(ctx, code) }
                        Diag.log("[ADB] 网页请求无线配对：${st.auth}")
                        true to JSONObject().put("auth", st.auth.name).put("detail", ctx.getString(st.detail))
                    }
                }
                "perm_request" -> {
                    // 网页客户端权限列表点击未授权项：拉起客户端界面弹系统授权框/打开设置页。
                    // 这里只负责发起，授权结果由客户端下一次 state 帧的 perms 回传。
                    val id = args.optString("id")
                    val ok = Perms.request(ctx, id)
                    if (!ok) false to JSONObject().put("reason", "unsupported permission: $id")
                    else true to JSONObject().put("requested", id)
                }
                "perm_grant_all" -> {
                    // 实时画面权限卡一键授权：手动触发，不受看门狗
                    // adbGrant 开关控制，root 已授权时走 root 静默。
                    if (Perms.grantAllAsync(ctx, "网页一键授权", force = true)) {
                        true to JSONObject().put("requested", "perm_grant_all")
                            .put("running", true).put("seq", Perms.grantAllSeq())
                    } else {
                        false to JSONObject().put("reason", "perm_grant_all_running")
                    }
                }
                "perm_grant_all_cancel" -> {
                    // 网页取消一键授权：客户端停任务并上报结束帧解锁。
                    val cancelled = Perms.cancelGrantAll(ctx)
                    true to JSONObject().put("cancelled", cancelled)
                        .put("running", Perms.grantAllRunning())
                        .put("seq", Perms.grantAllSeq())
                }
                "touch" -> {
                    // 画面穿透：ADB 控制可用时优先走 ADB 坐标注入，不依赖无障碍；
                    // 只有无障碍可用且 ADB 不在控制模式时才走 GestureDescription。
                    val a = args.optString("a")
                    val nx = args.optDouble("x")
                    val ny = args.optDouble("y")
                    val adbTouch = when {
                        // 虚拟屏永远走本机 ADB；不要再被“增强模式”的连接状态拦住。
                        VirtualScreen.controlActive -> true
                        Remote.mode() == Remote.Mode.ADB -> {
                            if (Remote.connecting) throw KeyFailed(Msg(R.string.remote_connecting))
                            Remote.error?.let { throw KeyFailed(Msg(R.string.remote_down, it)) }
                            true
                        }
                        else -> Adb.controlActive(ctx)
                    }
                    val ok = if (a == "down" || a == "move" || a == "up" || a == "cancel") {
                        // 流式触控：长按后拖动；通道能力选择在 TouchStream 内
                        TouchStream.handle(ctx, a, nx, ny, adbTouch)
                    } else if (adbTouch) {
                        when (a) {
                            "tap" -> { Adb.tapNormalized(ctx, nx, ny); true }
                            "long" -> { Adb.longPressNormalized(ctx, nx, ny); true }
                            "swipe" -> {
                                Adb.swipeNormalized(ctx, nx, ny, args.optDouble("x2"), args.optDouble("y2"), args.optInt("ms", 200))
                                true
                            }
                            "scroll" -> { Adb.scrollNormalized(ctx, nx, ny, args.optDouble("dy")); true }
                            else -> false
                        }
                    } else {
                        val a11y = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
                        when (a) {
                            "tap" -> a11y.remoteTap(nx, ny)
                            "long" -> a11y.remoteLongPress(nx, ny)
                            "swipe" -> a11y.remoteSwipe(nx, ny, args.optDouble("x2"), args.optDouble("y2"), args.optInt("ms", 200))
                            "scroll" -> a11y.remoteScroll(nx, ny, args.optDouble("dy"))
                            else -> false
                        }
                    }
                    true to JSONObject().put("result", ok)
                }
                "key" -> {
                    val key = Key.valueOf(args.getString("key"))
                    val result = withContext(Dispatchers.IO) { Keys.dispatch(ctx, key) }
                    Diag.log("[按键] $key -> $result")
                    true to JSONObject().put("result", result)
                }
                "text_set" -> {
                    // 远程填字：
                    // 1) 虚拟屏必须交给 shell 引擎，用本 display 上真正获得焦点的 editor 做
                    //    ACTION_SET_TEXT；这条路不依赖默认输入法，中文/数字/英文一致。
                    // 2) 物理屏仍优先无障碍 SET_TEXT。
                    // 3) 最后才回退 ADB input text（仅 ASCII）或剪贴板粘贴。
                    val value = args.optString("text")
                    val virtual = VirtualScreen.controlActive
                    var via = "a11y"
                    var ok = false

                    if (virtual) {
                        via = "virtual"
                        ok = try {
                            withContext(Dispatchers.IO) { VirtualScreen.text(value) }
                        } catch (e: Exception) {
                            Diag.log("[远程输入] 虚拟屏填字失败：${e.message}")
                            false
                        }
                    } else {
                        val a11y = BbAccessibilityService.instance
                        if (a11y != null) {
                            ok = withContext(Dispatchers.Main) { a11y.setFocusedText(value) }
                        }
                    }

                    if (!ok && Adb.isAuthorized(ctx)) {
                        val nonAscii = value.any { it.code > 127 }
                        if (!nonAscii) {
                            via = "adb"
                            ok = try {
                                withContext(Dispatchers.IO) { Adb.inputText(ctx, value) }
                            } catch (e: Exception) {
                                Diag.log("[远程输入] adb 失败：${e.message}")
                                false
                            }
                        }
                        if (!ok && nonAscii) {
                            via = "adb-clip"
                            ok = try {
                                withContext(Dispatchers.IO) { Adb.pasteText(ctx, value) }
                            } catch (e: Exception) {
                                Diag.log("[远程输入] 剪贴板兜底失败：${e.message}")
                                false
                            }
                        }
                    }

                    if (!ok) {
                        if (virtual) throw KeyFailed(Msg(R.string.input_adb_failed))
                        val a11y = BbAccessibilityService.instance
                        if (a11y == null && !Adb.isAuthorized(ctx)) throw KeyFailed(Msg(R.string.a11y_off))
                        if (a11y == null) throw KeyFailed(Msg(R.string.input_adb_failed))
                        val target = a11y.lastTargetClass
                        throw KeyFailed(
                            when {
                                target.isNotEmpty() -> Msg(R.string.input_write_denied, target)
                                a11y.lastDiag.isNotEmpty() -> Msg(R.string.no_input_field_diag, a11y.lastDiag)
                                else -> Msg(R.string.no_input_field)
                            }
                        )
                    }
                    Diag.log("[远程输入] 写入成功 via=$via chars=${value.length}")
                    true to JSONObject().put("result", "ok").put("via", via)
                }
                "audio_start" -> {
                    val src = args.optString("source", "mic")
                    val forceWs = args.optBoolean("forceWs", false)
                    val aac = args.optBoolean("aac", false)
                    val status = AudioCapture.start(ctx, client, src, forceWs, aac)
                    Diag.log("[音频] 开启（来源：$src）-> $status，实际来源：${AudioCapture.source}")
                    true to JSONObject().put("started", status == "ok").put("source", src)
                        .put("actualSource", if (status == "ok") AudioCapture.source else "")
                        .put("reason", status)
                }
                "audio_stop" -> {
                    AudioCapture.stop()
                    Diag.log("[音频] 已关闭")
                    true to JSONObject()
                }
                "rec_start" -> {
                    val name = args.optString("name", "")
                    val status = DeviceRecorder.start(ctx, name)
                    Diag.log("[录音] 设备端开始 -> $status")
                    true to JSONObject().put("started", status == "ok").put("reason", status).put("name", name)
                }
                "rec_stop" -> {
                    val res = withContext(Dispatchers.IO) { DeviceRecorder.stopAndUpload(ctx, client, uploadLease) }
                    val ok = res.optBoolean("ok", false)
                    Diag.log("[录音] 设备端停止上传 -> " + (if (ok) "ok" else res.optString("reason")))
                    ok to res
                }
                "audio_play" -> {
                    val b64 = args.optString("pcm", "")
                    if (b64.isEmpty()) {
                        false to JSONObject().put("reason", "empty_pcm")
                    } else {
                        try {
                            val pcm = android.util.Base64.decode(b64, android.util.Base64.NO_WRAP)
                            AudioPlayer.write(pcm)
                            true to JSONObject()
                        } catch (e: Exception) {
                            false to JSONObject().put("reason", e.message ?: "audio_play_failed")
                        }
                    }
                }
                "audio_play_stop" -> {
                    AacTalkDecoder.stop()
                    AudioPlayer.stop()
                    Diag.log("[通话] 已停止设备扬声器播放")
                    true to JSONObject()
                }
                "volume_set" -> {
                    // 设置设备媒体音量（0-100）。实时画面期间由网页底部音量滑块控制。
                    // ADB 通道下优先走 media volume，命令不生效时 Adb.setVolume 会回退 AudioManager。
                    val percent = args.optInt("percent", 50).coerceIn(0, 100)
                    val now = Adb.setVolume(ctx, percent)
                    if (now != lastVolumeLogged) {
                        lastVolumeLogged = now
                        Diag.log("[音量] 设为 $percent%，设备回报 $now%")
                    }
                    true to JSONObject().put("volume", now)
                }
                "location_start" -> {
                    val ok = LocationCapture.start(ctx, client)
                    true to JSONObject().put("ok", ok)
                }
                "location_stop" -> {
                    LocationCapture.stop()
                    true to JSONObject()
                }
                "device_rename" -> {
                    // 网页改名同步设备端：同步落盘并回读后才确认，服务端据此生效/退回旧名。
                    val name = TvState.setDeviceName(ctx, args.optString("name"))
                    Diag.log("[设置] 设备名称已修改：$name")
                    withContext(Dispatchers.Default) { StatePublisher.publishNow(ctx, client) }
                    true to JSONObject().put("name", name)
                }
                "boot_autostart" -> {
                    // 远程开关开机自启：写 SharedPreferences，并立即上报一次状态让网页即时回显
                    val on = AutoStart.set(ctx, args.optBoolean("on", true))
                    Diag.log("[设置] 开机自启 " + if (on) "已开启" else "已关闭")
                    withContext(Dispatchers.Default) { StatePublisher.publishNow(ctx, client) }
                    true to JSONObject().put("autoStart", on)
                }
                "show_prompt" -> {
                    val a11y = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
                    val allowed = a11y.prompt(
                        R.drawable.ic_pkg, Ui.INDIGO,
                        args.optString("title", "BB Cast"),
                        args.optString("detail", ""),
                        args.optString("yes", "允许"),
                    )
                    Diag.log("[弹窗] 设备端确认弹窗结果：" + if (allowed == true) "已允许" else "未允许")
                    true to JSONObject().put("allowed", allowed == true)
                }
                "push_install" -> {
                    val msg = withContext(Dispatchers.Main) { Pushes.install(args.optString("pushId", args.optString("artifactId"))) }
                    true to JSONObject().put("result", msg.text(Lang.ctx(ctx, Lang.app(ctx))))
                }
                "push_open" -> {
                    // ADB 启动可能涉及 socket/握手，不能放在主线程；startActivity 允许从后台线程调用。
                    val msg = withContext(Dispatchers.IO) { Pushes.open(args.optString("pushId", args.optString("artifactId"))) }
                    true to JSONObject().put("result", msg.text(Lang.ctx(ctx, Lang.app(ctx))))
                }
                "push_cancel" -> {
                    // 网页取消（含上线重发补偿）：停下载立即执行，停待安装
                    // 入 Pushes 有序队列与 sync_done 保持帧序，幂等
                    ArtifactPuller.cancel(args.optString("pushId"))
                    Pushes.enqueueServerOp(op, args.optString("pushId"))
                    true to JSONObject()
                }
                "push_delete" -> {
                    ArtifactPuller.cancel(args.optString("pushId"), deleted = true)
                    Pushes.enqueueServerOp(op, args.optString("pushId"))
                    true to JSONObject()
                }
                "push_sync_done" -> {
                    // 上线取消/删除补偿发完，放行重启恢复扣住的 WAITING。
                    // 与取消/删除同入有序队列，放行不跑到补偿前面
                    Pushes.enqueueServerOp(op, "")
                    true to JSONObject()
                }
                "pushes_clear" -> {
                    Pushes.clear()
                    true to JSONObject()
                }
                "camera_photo" -> {
                    // 拍照复用已打开的相机，拍完自动恢复预览，避免模拟器重新申请相机失败。
                    val bytes = withContext(Dispatchers.IO) { CameraStream.takePhoto(ctx) }
                    val name = "camera-" + System.currentTimeMillis() + ".jpg"
                    val meta = withContext(Dispatchers.IO) {
                        MediaUploader.upload(client, bytes, name, "photo", "camera", "jpg", uploadLease)
                    }
                    true to meta
                }
                "camera_preview_start" -> {
                    val facing = if (args.optString("facing") == "front") "front" else "back"
                    CameraStream.startPreview(ctx, client, args.optInt("fps", 4), facing)
                    true to JSONObject().put("fps", args.optInt("fps", 4)).put("facing", facing)
                }
                "camera_preview_stop" -> {
                    CameraStream.stopPreview()
                    true to JSONObject()
                }
                "camera_record_start" -> {
                    CameraStream.startRecording(ctx)
                    true to JSONObject()
                }
                "camera_record_stop" -> {
                    val meta = withContext(Dispatchers.IO) { CameraStream.stopRecording(ctx, client, uploadLease) }
                    true to meta
                }
                // 录屏独立模块（screenrecord 包）：此处只薄路由，不混实现。
                "screen_record_start" -> {
                    true to ScreenRecordModule.start(ctx, client, args)
                }
                "screen_record_stop" -> {
                    true to ScreenRecordModule.stop(ctx, client, uploadLease)
                }
                "screen_record_status" -> {
                    true to ScreenRecordModule.statusJson()
                }
                "notify_list" -> {
                    true to JSONObject()
                        .put("items", NotifyStore.list(args.optInt("limit", 100)))
                        .put("listenerOn", NotifyStore.listenerOn(ctx))
                }
                "notify_clear" -> {
                    // 经监听服务取消系统通知栏通知并清已读列表，日志在 clearList 内
                    true to withContext(Dispatchers.IO) { NotifyStore.clearList(ctx, args.optString("key")) }
                }
                "notify_show" -> {
                    // 服务端发送通知：可选弹窗/通知栏，客户端不保存，关闭即消失
                    NotifyStore.show(ctx, args.optString("id"), args.optString("title"),
                        args.optString("body"), args.optBoolean("popup", true), args.optBoolean("bar", true))
                    true to JSONObject().put("id", args.optString("id"))
                }
                "notify_settings" -> {
                    // 实时设置：服务端修改允许复制/允许关闭，客户端保存后弹窗立即按新设置
                    NotifyStore.saveSettings(ctx, args.optBoolean("allowCopy", true), args.optBoolean("allowClose", true))
                    true to NotifyStore.settingsJson(ctx)
                }
                "notify_close" -> {
                    NotifyStore.close(ctx, args.optString("id"))
                    true to JSONObject()
                }
                "sms_list" -> {
                    val arr = withContext(Dispatchers.IO) { DeviceOps.smsList(ctx, args.optInt("limit", 30)) }
                    true to JSONObject().put("items", arr)
                }
                "calls_list" -> {
                    val arr = withContext(Dispatchers.IO) { DeviceOps.callsList(ctx, args.optInt("limit", 30)) }
                    true to JSONObject().put("items", arr)
                }
                "contacts_list" -> {
                    val arr = withContext(Dispatchers.IO) { DeviceOps.contactsList(ctx, args.optInt("limit", 50)) }
                    true to JSONObject().put("items", arr)
                }
                "contacts_add" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.contactsAdd(ctx, args.optString("name"), optNumbers(args))
                    }
                    true to obj
                }
                "contacts_edit" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.contactsEdit(ctx, args.optLong("id"), args.optString("name"), optNumbers(args))
                    }
                    true to obj
                }
                "contacts_delete" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.contactsDelete(ctx, args.optLong("id"), args.optString("name"), args.optString("number"))
                    }
                    true to obj
                }
                "files_list" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.filesList(ctx, args.optString("path", ""), args.optInt("limit", 100)) }
                    true to obj
                }
                "files_read" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.fileRead(ctx, args.optString("path")) }
                    true to obj
                }
                "files_fetch" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.filesFetch(ctx, client, args.optString("path"), uploadLease) }
                    true to obj
                }
                "files_write_url" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.filesWriteUrl(ctx, client, args.optString("dir"), args.optString("name"), args.optString("url"), args.optString("artifactId"), args.optString("sha256"))
                    }
                    true to obj
                }
                "files_rename" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.filesRename(ctx, args.optString("path"), args.optString("name"))
                    }
                    true to obj
                }
                "files_delete" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.filesDelete(ctx, args.optString("path"))
                    }
                    true to obj
                }
                "files_paste" -> {
                    val arr = args.optJSONArray("paths")
                    val paths = ArrayList<String>()
                    if (arr != null) for (i in 0 until arr.length()) {
                        val p = arr.optString(i)
                        if (p.isNotEmpty()) paths.add(p)
                    }
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.filesPaste(ctx, args.optString("mode"), paths, args.optString("dest"))
                    }
                    true to obj
                }
                "gallery_list" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.galleryList(ctx, args.optInt("limit", 60)) }
                    true to obj
                }
                "gallery_thumb" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.galleryThumbUpload(ctx, client, args.optLong("id"), args.optBoolean("video", false), args.optInt("max", 480), uploadLease, args.optString("volume"))
                    }
                    true to obj
                }
                "gallery_fetch" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.galleryFetch(ctx, client, args.optLong("id"), args.optBoolean("video", false), uploadLease, args.optString("volume"))
                    }
                    true to obj
                }
                "gallery_delete" -> {
                    val obj = withContext(Dispatchers.IO) {
                        DeviceOps.galleryDelete(ctx, args.optLong("id"), args.optBoolean("video", false), args.optString("volume"))
                    }
                    true to obj
                }
                "files_permission" -> {
                    val obj = withContext(Dispatchers.Main) { DeviceOps.openAllFilesSettings(ctx) }
                    true to obj
                }
                "sms_send" -> {
                    withContext(Dispatchers.IO) {
                        DeviceOps.smsSend(ctx, args.optString("number"), args.optString("body"))
                    }
                    true to JSONObject().put("result", "ok")
                }
                "sms_delete" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.smsDelete(ctx, args.optLong("id")) }
                    true to obj
                }
                "calls_delete" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.callsDelete(ctx, args.optLong("id")) }
                    true to obj
                }
                "app_uninstall" -> {
                    val pkgs = args.optJSONArray("packages")
                    val obj = withContext(Dispatchers.IO) {
                        if (pkgs != null && pkgs.length() > 0) DeviceOps.appUninstallBatch(ctx, pkgs)
                        else DeviceOps.appUninstall(ctx, args.optString("package"))
                    }
                    true to obj
                }
                "self_uninstall" -> {
                    // 删除设备下发：立即确认接收，本地异步走卸载链
                    //（成功时进程被杀，无法回报终态）。
                    true to DeviceOps.selfUninstall(ctx)
                }
                "app_permissions" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.appPermissions(ctx, args.optString("package")) }
                    true to obj
                }
                "apps_list" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.appsList(ctx, args.optInt("limit", 200)) }
                    true to obj
                }
                "app_open" -> {
                    val obj = withContext(Dispatchers.Main) { DeviceOps.appOpen(ctx, args.optString("package")) }
                    true to obj
                }
                "app_close" -> {
                    val obj = withContext(Dispatchers.IO) { DeviceOps.appClose(ctx, args.optString("package")) }
                    true to obj
                }
                // 崩溃排查：crash.txt 只有 Java 崩溃才有；diag.log 是逐条落盘的，native 崩溃也能看到最后几步。
                "diag_dump" -> true to JSONObject()
                    .put("crash", Diag.lastCrash().takeLast(16000))
                    .put("journal", Diag.lastJournal(16000))
                // 直接抓本机 logcat（优先走已授权的无线 ADB，失败再尝试应用内 logcat）。
                "diag_logcat" -> {
                    val raw = withContext(Dispatchers.IO) {
                        runCatching { Adb.exec(ctx, "logcat -d -v threadtime -t 2500") }
                            .getOrElse { adbErr ->
                                runCatching { readLogcat() }
                                    .getOrElse { "ADB 失败：${adbErr.message}" }
                            }
                    }
                    if (args.optBoolean("full", false)) {
                        return true to JSONObject().put("log", raw.takeLast(200000))
                    }
                    val keep = raw.lineSequence().filter { line ->
                        line.contains("bbcast", true) || line.contains("AndroidRuntime", true) ||
                            line.contains("DEBUG", true) || line.contains("libc", true) ||
                            line.contains("tombstone", true) || line.contains("FATAL", true) ||
                            line.contains("Fatal", true) || line.contains("Check failed", true) ||
                            line.contains("libjingle", true) || line.contains("jni_zero", true) ||
                            line.contains("webrtc", true) || line.contains("Abort message", true) ||
                            line.contains("BBcastRtc", true)
                    }.joinToString("\n")
                    true to JSONObject().put("log", keep.takeLast(120000))
                }
                else -> false to JSONObject().put("reason", "unknown op: $op")
            }
        } catch (e: KeyFailed) {
            val reason = e.msg.text(Lang.ctx(ctx, Lang.app(ctx)))
            Diag.log("[指令失败] $op：$reason")
            false to JSONObject().put("reason", reason)
        } catch (e: Exception) {
            val reason = e.message ?: e.toString()
            Diag.log("[指令失败] $op：$reason")
            false to JSONObject().put("reason", reason)
        }
        return result
    }

    /** 应用内直接执行 logcat：无线 ADB 不可用时仍能拿到本进程崩溃栈。 */
    private fun readLogcat(): String {
        val p = ProcessBuilder("logcat", "-d", "-v", "threadtime", "-t", "2500")
            .redirectErrorStream(true)
            .start()
        return try {
            p.inputStream.bufferedReader().use { it.readText() }
        } finally {
            runCatching { p.waitFor() }
            runCatching { p.destroy() }
        }
    }

    /** 指令参数摘要：只记录排查需要的字段，避免 base64 等大字段进日志 */
    private fun cmdDetail(op: String, args: JSONObject): String = when (op) {
        "files_list" -> " path=" + args.optString("path", "/")
        "files_read", "files_fetch", "files_delete" -> " path=" + args.optString("path")
        "files_write_url" -> " " + args.optString("dir", "/") + "/" + args.optString("name") +
            " append=" + args.optBoolean("append") + " finish=" + args.optBoolean("finish")
        "files_rename" -> " " + args.optString("path") + " -> " + args.optString("name")
        "files_paste" -> " " + args.optString("mode") + " " + (args.optJSONArray("paths")?.length() ?: 0) + " 项 -> " + args.optString("dest")
        "gallery_list" -> " limit=" + args.optInt("limit")
        "gallery_fetch", "gallery_delete", "gallery_thumb" -> " id=" + args.optLong("id") + " video=" + args.optBoolean("video") + " volume=" + args.optString("volume")
        "contacts_add", "contacts_edit", "contacts_delete" -> " " + args.optString("name") + " " + args.optString("number")
        "sms_send" -> " " + args.optString("number") + " len=" + args.optString("body").length
        "sms_delete", "calls_delete" -> " id=" + args.optLong("id")
        "app_uninstall" -> " " + (args.optJSONArray("packages")?.let { it.length().toString() + " 项" }
            ?: args.optString("package"))
        "app_open", "app_close" -> " " + args.optString("package")
        "push_install", "push_open" -> " " + args.optString("artifactId")
        "camera_preview_start" -> " fps=" + args.optInt("fps")
        else -> ""
    }
}
