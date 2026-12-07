package com.bbcast.tv

import android.content.Context
import android.os.Build
import android.util.Base64
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.json.JSONObject

/**
 * 把服务端下发的 cmd.op 映射到现有设备能力模块。
 * 这是原 ServerService.routes() 里各接口逻辑的“消息处理”版本。
 */
object CommandRouter {

    suspend fun handle(ctx: Context, client: AgentClient, op: String, args: JSONObject): Pair<Boolean, JSONObject> {
        return try {
            when (op) {
                "key" -> {
                    val key = Key.valueOf(args.getString("key"))
                    val result = withContext(Dispatchers.IO) { Keys.dispatch(ctx, key) }
                    true to JSONObject().put("result", result)
                }
                "text" -> {
                    val msg = withContext(Dispatchers.Main) {
                        val ime = BbIme.instance ?: throw KeyFailed(Msg(R.string.ime_not_current))
                        ime.text(args.optString("text"), args.optBoolean("composing"))
                    }
                    true to JSONObject().put("result", msg.text(Lang.ctx(ctx, Lang.app(ctx))))
                }
                "text_clear" -> {
                    val msg = withContext(Dispatchers.Main) {
                        val ime = BbIme.instance ?: throw KeyFailed(Msg(R.string.ime_not_current))
                        ime.clearAll()
                    }
                    true to JSONObject().put("result", msg.text(Lang.ctx(ctx, Lang.app(ctx))))
                }
                "remote_retry" -> {
                    Remote.connect()
                    true to JSONObject()
                }
                "remote_standard" -> {
                    Remote.setMode(Remote.Mode.STANDARD)
                    true to JSONObject()
                }
                "screenshot" -> {
                    // Android 11+ (API 30)：无障碍 takeScreenshot()
                    // Android 9 及以下：ADB screencap 回退（需要 USB 调试已开启并授权）
                    val jpg = if (Build.VERSION.SDK_INT >= 30) {
                        val a11y = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
                        a11y.screenshot()
                    } else {
                        Adb.screenshot(ctx)
                    }
                    true to JSONObject().put("jpegBase64", Base64.encodeToString(jpg, Base64.NO_WRAP))
                }
                "screen_start" -> {
                    val fps = args.optInt("fps", 24).coerceIn(5, 60)
                    ScreenStreamer.start(ctx, client, fps)
                    true to JSONObject().put("fps", fps)
                }
                "screen_stop" -> {
                    ScreenStreamer.stop()
                    true to JSONObject()
                }
                "screen_keyframe" -> {
                    ScreenStreamer.requestKeyFrame()
                    true to JSONObject()
                }
                "touch" -> {
                    val a11y = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
                    val a = args.optString("a")
                    val ok = when (a) {
                        "tap" -> a11y.remoteTap(args.optDouble("x"), args.optDouble("y"))
                        "long" -> a11y.remoteLongPress(args.optDouble("x"), args.optDouble("y"))
                        "swipe" -> a11y.remoteSwipe(args.optDouble("x"), args.optDouble("y"), args.optDouble("x2"), args.optDouble("y2"), args.optInt("ms", 200))
                        "scroll" -> a11y.remoteScroll(args.optDouble("x"), args.optDouble("y"), args.optDouble("dy"))
                        else -> false
                    }
                    true to JSONObject().put("result", ok)
                }
                "audio_start" -> {
                    val src = args.optString("source", "mic")
                    val started = AudioCapture.start(ctx, client, src)
                    true to JSONObject().put("started", started).put("source", src)
                }
                "audio_stop" -> {
                    AudioCapture.stop()
                    true to JSONObject()
                }
                "diag" -> true to JSONObject().put("json", Checks.export(ctx))
                "show_prompt" -> {
                    val a11y = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
                    val allowed = a11y.prompt(
                        R.drawable.ic_pkg, Ui.INDIGO,
                        args.optString("title", "BB Cast"),
                        args.optString("detail", ""),
                        args.optString("yes", "允许"),
                    )
                    true to JSONObject().put("allowed", allowed == true)
                }
                "push_install" -> {
                    val msg = withContext(Dispatchers.Main) { Pushes.install(args.optString("artifactId")) }
                    true to JSONObject().put("result", msg.text(Lang.ctx(ctx, Lang.app(ctx))))
                }
                "push_open" -> {
                    val msg = withContext(Dispatchers.Main) { Pushes.open(args.optString("artifactId")) }
                    true to JSONObject().put("result", msg.text(Lang.ctx(ctx, Lang.app(ctx))))
                }
                "pushes_clear" -> {
                    Pushes.clear()
                    true to JSONObject()
                }
                else -> false to JSONObject().put("reason", "unknown op: $op")
            }
        } catch (e: KeyFailed) {
            false to JSONObject().put("reason", e.msg.text(Lang.ctx(ctx, Lang.app(ctx))))
        } catch (e: Exception) {
            false to JSONObject().put("reason", e.message ?: e.toString())
        }
    }
}
