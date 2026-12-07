package com.bbcast.tv

import android.app.Activity
import android.content.Intent
import android.graphics.Color
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.widget.Button
import android.widget.LinearLayout
import android.widget.TextView

/**
 * 集中式客户端主界面。
 *
 * 这是一个「连接中心服务端」的客户端：启动即拉起前台 [AgentService] 主动出站连接服务端，
 * 由服务端通过 WebSocket 下发遥控 / 输入 / 推送安装等指令，设备能力（无障碍、输入法、本机 ADB、截屏、安装）
 * 由 CommandRouter 在本地执行。
 *
 * 注意：本界面**不再内置任何 HTTP 服务**（没有端口 6688、没有局域网配对二维码），
 * 只负责显示「与中心服务端的连接状态」，并提供“接入 / 重新入网”的入口。
 */
class MainActivity : Activity() {
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private lateinit var domainView: TextView
    private lateinit var statusView: TextView
    private lateinit var deviceView: TextView
    private val main = Handler(Looper.getMainLooper())
    private val tick = object : Runnable {
        override fun run() {
            render()
            main.postDelayed(this, 1500)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        // 拉起前台 Agent 服务（连接到中心服务端）
        startForegroundService(Intent(this, AgentService::class.java))

        val dp = { v: Int -> (v * resources.displayMetrics.density).toInt() }
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER
            setBackgroundColor(Color.parseColor("#0B0B0D"))
            setPadding(dp(40), dp(40), dp(40), dp(40))
        }
        root.addView(TextView(this).apply {
            text = "BB Cast 客户端"
            textSize = 26f
            setTextColor(Color.parseColor("#F5F5F7"))
            gravity = Gravity.CENTER
        })
        root.addView(TextView(this).apply {
            text = "连接中心服务端 · 远程遥控 / 推送安装"
            textSize = 13f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, dp(8), 0, dp(28))
        })
        domainView = TextView(this).apply {
            textSize = 13f
            setTextColor(Color.parseColor("#2997FF"))
            gravity = Gravity.CENTER
        }
        root.addView(domainView)
        statusView = TextView(this).apply {
            textSize = 20f
            setTextColor(Color.parseColor("#F5F5F7"))
            gravity = Gravity.CENTER
            setPadding(0, dp(18), 0, dp(6))
        }
        root.addView(statusView)
        deviceView = TextView(this).apply {
            textSize = 12f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(28))
        }
        root.addView(deviceView)

        root.addView(Button(this).apply {
            text = "接入 / 重新入网"
            setOnClickListener {
                // 清除设备ID后重启 Agent 触发自动入网（无需入网码）
                ServerConfig.clearDevice(this@MainActivity)
                stopService(Intent(this@MainActivity, AgentService::class.java))
                main.postDelayed({
                    startForegroundService(Intent(this@MainActivity, AgentService::class.java))
                    render()
                }, 400)
            }
        }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT))
        root.addView(Button(this).apply {
            text = "重连服务端"
            setOnClickListener {
                startForegroundService(Intent(this@MainActivity, AgentService::class.java))
                render()
            }
        }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply { topMargin = dp(12) })

        setContentView(root)
    }

    override fun onResume() {
        super.onResume()
        tick.run()
    }

    override fun onPause() {
        main.removeCallbacks(tick)
        super.onPause()
    }

    private fun render() {
        val domain = BuildConfig.SERVER_DOMAIN.trim()
        domainView.text =
            if (domain.isEmpty()) "服务端域名：未内置（请在入网页手动填写）"
            else "服务端：$domain"

        val configured = ServerConfig.isConfigured(this)
        when {
            !configured -> {
                statusView.text = "● 未接入"
                statusView.setTextColor(Color.parseColor("#FF9F0A"))
                deviceView.text = "请点“接入 / 重新入网”，输入服务端控制台生成的一次性入网码"
            }
            AgentService.connected -> {
                statusView.text = "● 已连接服务端"
                statusView.setTextColor(Color.parseColor("#32D74B"))
                deviceView.text = "设备ID：${ServerConfig.deviceId(this)}"
            }
            else -> {
                statusView.text = "○ 未连接"
                statusView.setTextColor(Color.parseColor("#FF9F0A"))
                val err = AgentService.startError
                deviceView.text =
                    if (err != null) "原因：$err"
                    else "正在连接…（设备ID：${ServerConfig.deviceId(this)}）"
            }
        }
    }
}
