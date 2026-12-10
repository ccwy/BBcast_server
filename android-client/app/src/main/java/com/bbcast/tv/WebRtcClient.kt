package com.bbcast.tv

import android.content.Context
import org.json.JSONObject

/**
 * WebRTC 已从客户端移除：实时画面统一走 MediaProjection → MediaCodec H.264 → WebSocket。
 * 保留这个极小的信令入口，只负责在浏览器发 hello 时立即回 unavailable，
 * 让前端马上回退到 WS 中继，而不是等到超时。
 */
object WebRtcClient {
    fun onSignal(ctx: Context, data: JSONObject) {
        when (data.optString("kind")) {
            "hello" -> sendUnavailable("客户端已移除 WebRTC，实时画面使用 WS 中继")
            // answer/ice/bye 在没有 PeerConnection 时没有意义，直接忽略
            else -> {}
        }
    }

    private fun sendUnavailable(reason: String) {
        try {
            AgentService.currentClient?.sendRtc(JSONObject().put("kind", "unavailable").put("reason", reason))
        } catch (e: Exception) {
            Diag.log("sendRtc(unavailable) 失败: ${e.message}")
        }
        Diag.log("WebRTC 不可用：$reason")
    }
}