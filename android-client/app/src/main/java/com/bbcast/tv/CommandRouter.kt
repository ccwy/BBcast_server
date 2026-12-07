package com.bbcast.tv

import android.content.Context
import android.util.Base64
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.json.JSONObject

/**
 * 把服务端下发的 cmd.op 映射到现有设备能力模块。
 * 这是原 ServerService.routes() 里各接口逻辑的“消息处理”版本。
 */
object CommandRouter {

    suspend fun handle(ctx: Context, op: String, args: JSONObject): Pair<Boolean, JSONObject> {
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
                    val a11y = BbAccessibilityService.instance ?: throw KeyFailed(Msg(R.string.a11y_off))
                    val jpg = a11y.screenshot()
                    true to JSONObject().put("jpegBase64", Base64.encodeToString(jpg, Base64.NO_WRAP))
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
