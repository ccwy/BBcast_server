package com.bbcast.tv

import android.app.Activity
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import kotlin.concurrent.thread
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject

/**
 * 入网：输入服务端地址与一次性入网码，生成设备 Ed25519 密钥，
 * POST /api/enroll 得到 deviceId 后保存并启动 AgentService。
 */
class EnrollActivity : Activity() {
    private lateinit var baseUrlInput: EditText
    private lateinit var codeInput: EditText
    private lateinit var status: TextView
    private val main = Handler(Looper.getMainLooper())

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val pad = (16 * resources.displayMetrics.density).toInt()
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(pad, pad, pad, pad)
            gravity = Gravity.CENTER_HORIZONTAL
        }

        root.addView(TextView(this).apply {
            text = "接入 BB Cast 中心服务端"
            textSize = 20f
        })

        baseUrlInput = EditText(this).apply {
            hint = "服务端地址，如 https://1.2.3.4:8443 或 https://[2001:db8::1]:8443"
            setText(ServerConfig.baseUrl(this@EnrollActivity))
            setSingleLine()
        }
        root.addView(baseUrlInput, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT))

        codeInput = EditText(this).apply {
            hint = "一次性入网码"
            setSingleLine()
        }
        root.addView(codeInput, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT))

        status = TextView(this).apply { text = "" }
        root.addView(status)

        root.addView(Button(this).apply {
            text = "入网"
            setOnClickListener { enroll() }
        })

        setContentView(root)
    }

    private fun enroll() {
        val base = ServerConfig.normalizeUrl(baseUrlInput.text.toString())
        val code = codeInput.text.toString().trim()
        if (base.isEmpty() || code.isEmpty()) {
            status.text = "请填写服务端地址与入网码"
            return
        }
        status.text = "正在入网…"
        thread {
            try {
                val pub = AgentKey.rawPublicBase64(this)
                val payload = JSONObject()
                    .put("code", code)
                    .put("pubKey", pub)
                    .put("name", TvState.tvName(this))
                    .put("model", android.os.Build.MODEL)
                    .put("sdk", android.os.Build.VERSION.SDK_INT)
                val req = Request.Builder()
                    .url("$base/api/enroll")
                    .post(payload.toString().toRequestBody("application/json".toMediaType()))
                    .build()
                Tls.client(this).newCall(req).execute().use { resp ->
                    val body = resp.body?.string().orEmpty()
                    if (!resp.isSuccessful) throw RuntimeException("HTTP ${resp.code}: $body")
                    val deviceId = JSONObject(body).getString("deviceId")
                    ServerConfig.save(this, base, deviceId)
                    Diag.log("入网成功，deviceId=$deviceId")
                    Diag.setVisible(this, false)
                    main.post {
                        Toast.makeText(this, "入网成功", Toast.LENGTH_SHORT).show()
                        startForegroundService(android.content.Intent(this, AgentService::class.java))
                        finish()
                    }
                }
            } catch (e: Exception) {
                Diag.log("入网失败：${e.message}")
                Diag.setVisible(this, true) // 入网失败：显示诊断入口，方便导出日志
                main.post { status.text = "入网失败：${e.message}" }
            }
        }
    }
}
