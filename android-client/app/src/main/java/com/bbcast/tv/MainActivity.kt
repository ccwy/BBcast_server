package com.bbcast.tv

import android.app.Activity
import android.content.Intent
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.graphics.Color
import android.net.Uri
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.provider.Settings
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
 * 只负责显示「与中心服务端的连接状态」和「本机权限状态」，并提供"接入 / 重新入网"的入口。
 */
class MainActivity : Activity() {
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private val MP_REQ = 1001
    private lateinit var domainView: TextView
    private lateinit var statusView: TextView
    private lateinit var deviceView: TextView
    private lateinit var permContainer: LinearLayout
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

        // 权限状态区域
        root.addView(TextView(this).apply {
            text = "权限状态"
            textSize = 14f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(8))
        })
        permContainer = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(28))
        }
        root.addView(permContainer)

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

        root.addView(Button(this).apply {
            text = "开启屏幕共享（实时画面）"
            setOnClickListener {
                val mpm = getSystemService(MediaProjectionManager::class.java)
                startActivityForResult(mpm.createScreenCaptureIntent(), MP_REQ)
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

    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == MP_REQ && resultCode == Activity.RESULT_OK && data != null) {
            val i = Intent(this, ScreenCaptureService::class.java).apply {
                putExtra(ScreenCaptureService.EXTRA_RESULT_CODE, resultCode)
                putExtra(ScreenCaptureService.EXTRA_RESULT_DATA, data)
            }
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(i) else startService(i)
        }
    }

    private fun render() {
        val domain = BuildConfig.SERVER_DOMAIN.trim()
        domainView.text = if (domain.isEmpty()) "服务端域名：未内置" else "服务端：$domain"

        val configured = ServerConfig.isConfigured(this)
        val err = AgentService.startError
        when {
            AgentService.connected -> {
                statusView.text = "● 已连接服务端"
                statusView.setTextColor(Color.parseColor("#32D74B"))
                deviceView.text = "设备ID：${ServerConfig.deviceId(this)}"
            }
            else -> {
                statusView.text = if (configured) "○ 未连接" else "● 未接入"
                statusView.setTextColor(Color.parseColor("#FF9F0A"))
                deviceView.text = when {
                    err != null -> "原因：$err"
                    !configured -> "正在自动入网…（长时间未连接请检查网络/域名）"
                    else -> "正在连接…（设备ID：${ServerConfig.deviceId(this)}）"
                }
            }
        }

        renderPermissions()
    }

    /** 渲染权限状态：已开启的显示绿色文字，缺少的显示可点击按钮直接跳设置页 */
    private fun renderPermissions() {
        permContainer.removeAllViews()
        val dp = { v: Int -> (v * resources.displayMetrics.density).toInt() }

        // 安装权限
        val canInstall = packageManager.canRequestPackageInstalls()
        if (canInstall) {
            permContainer.addView(permText("✓ 安装权限：已开启", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 安装权限：未开启（点击开启）", Color.parseColor("#FF453A")) {
                startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
            })
        }

        // 无障碍服务
        val a11yOn = Setup.accessibilityOn(this)
        if (a11yOn) {
            permContainer.addView(permText("✓ 无障碍服务：已开启", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 无障碍服务：未开启（点击开启）", Color.parseColor("#FF9F0A")) {
                startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            })
        }

        // 输入法
        val imeIsOurs = Setup.imeIsOurs(this)
        if (imeIsOurs) {
            permContainer.addView(permText("✓ 输入法：已设为默认", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 输入法：未设为默认（点击设置）", Color.parseColor("#FF9F0A")) {
                startActivity(Intent(Settings.ACTION_INPUT_METHOD_SETTINGS))
            })
        }
    }

    private fun permText(text: String, color: Int): TextView = TextView(this).apply {
        this.text = text
        textSize = 13f
        setTextColor(color)
        gravity = Gravity.CENTER
        setPadding(0, resources.displayMetrics.density.toInt() * 3, 0, resources.displayMetrics.density.toInt() * 3)
    }

    private fun permButton(text: String, color: Int, onClick: () -> Unit): Button = Button(this).apply {
        this.text = text
        textSize = 12f
        setTextColor(color)
        setOnClickListener { onClick() }
        val lp = LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT)
        lp.topMargin = resources.displayMetrics.density.toInt() * 4
        layoutParams = lp
    }
}
