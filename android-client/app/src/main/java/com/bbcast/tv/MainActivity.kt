package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.content.Intent
import android.content.pm.PackageManager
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
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView

/**
 * 集中式客户端主界面。启动即拉起前台 [AgentService] 主动出站连接服务端，
 * 由服务端下发实时画面/触控/推送安装/安卓导航键/音频/定位等控制。
 * 本界面显示连接状态与权限（屏幕采集 / 安装 / 无障碍 / 麦克风 / 定位）。
 */
class MainActivity : Activity() {
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private val MP_REQ = 1001
    private val MIC_REQ = 1002
    private val LOC_REQ = 1003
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
        startForegroundService(Intent(this, AgentService::class.java))
        Diag.log("客户端界面启动")

        val dp = { v: Int -> (v * resources.displayMetrics.density).toInt() }
        val content = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            setBackgroundColor(Color.parseColor("#0B0B0D"))
            setPadding(dp(32), dp(28), dp(32), dp(28))
        }

        content.addView(TextView(this).apply {
            text = "BB Cast 客户端"
            textSize = 24f
            setTextColor(Color.parseColor("#F5F5F7"))
            gravity = Gravity.CENTER
        })
        content.addView(TextView(this).apply {
            text = "连接中心服务端 · 实时画面 / 触控 / 音频 / 定位"
            textSize = 13f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, dp(6), 0, dp(16))
        })
        domainView = TextView(this).apply {
            textSize = 13f
            setTextColor(Color.parseColor("#2997FF"))
            gravity = Gravity.CENTER
        }
        content.addView(domainView)
        statusView = TextView(this).apply {
            textSize = 19f
            setTextColor(Color.parseColor("#F5F5F7"))
            gravity = Gravity.CENTER
            setPadding(0, dp(12), 0, dp(4))
        }
        content.addView(statusView)
        deviceView = TextView(this).apply {
            textSize = 12f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(16))
        }
        content.addView(deviceView)

        content.addView(TextView(this).apply {
            text = "权限状态"
            textSize = 14f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(6))
        })
        permContainer = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            setPadding(0, 0, 0, dp(18))
        }
        content.addView(permContainer)

        val scroll = ScrollView(this).apply {
            isFillViewport = true
            setBackgroundColor(Color.parseColor("#0B0B0D"))
        }
        scroll.addView(content, FrameLayout.LayoutParams(
            FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.WRAP_CONTENT))
        setContentView(scroll)
    }

    private fun launchScreenShare() {
        Diag.log("[权限] 请求屏幕共享授权")
        val mpm = getSystemService(MediaProjectionManager::class.java)
        startActivityForResult(mpm.createScreenCaptureIntent(), MP_REQ)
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
        if (requestCode == MP_REQ) {
            if (resultCode == Activity.RESULT_OK && data != null) {
                Diag.log("[权限] 屏幕共享授权成功，启动采集服务")
                val i = Intent(this, ScreenCaptureService::class.java).apply {
                    putExtra(ScreenCaptureService.EXTRA_RESULT_CODE, resultCode)
                    putExtra(ScreenCaptureService.EXTRA_RESULT_DATA, data)
                }
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(i) else startService(i)
            } else {
                Diag.log("[权限] 屏幕共享授权被取消或拒绝")
            }
        }
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode == MIC_REQ || requestCode == LOC_REQ || requestCode == 2001) {
            for (i in permissions.indices) {
                // 授予成功由下一帧的状态对比统一记录，这里只记录被拒绝，避免重复
                if (grantResults.getOrNull(i) != PackageManager.PERMISSION_GRANTED) {
                    Diag.log("[权限] ${permLabel(permissions[i])} 未授权（用户拒绝）")
                }
            }
            render()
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

        logPermChanges()
        renderPermissions()
    }

    /** 权限快照：主界面可见期间对比前后变化并记日志，覆盖“去系统设置里开启/关闭后返回”的情况 */
    private val lastPerms = HashMap<String, Boolean>()
    private val sensitiveIds = setOf("camera", "sms", "sms_send", "call_log", "call", "contacts", "photos", "storage")

    private fun logPermChanges() {
        val now = linkedMapOf(
            "安装权限" to packageManager.canRequestPackageInstalls(),
            "无障碍" to Setup.accessibilityOn(this),
            "麦克风" to (checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED),
            "定位" to Perms.locationGranted(this),
        )
        for (p in Perms.list(this)) if (p.id in sensitiveIds) now[p.name] = p.granted
        if (lastPerms.isEmpty()) { lastPerms.putAll(now); return } // 首次只建基线，避免启动刷屏
        for ((name, granted) in now) {
            val old = lastPerms[name] ?: continue
            if (old != granted) Diag.log("[权限] $name " + if (granted) "已开启" else "已关闭")
        }
        lastPerms.clear()
        lastPerms.putAll(now)
    }

    private fun permLabel(perm: String): String = Perms.labelOf(perm)

    private fun renderPermissions() {
        permContainer.removeAllViews()

        // 屏幕采集（实时画面）
        when {
            ScreenCaptureService.running && ScreenCaptureService.capturing ->
                permContainer.addView(permButton("● 屏幕采集：正在共享（远端观看中，点击停止）", Color.parseColor("#32D74B")) {
                    Diag.log("[权限] 用户停止屏幕共享")
                    stopService(Intent(this, ScreenCaptureService::class.java)); render()
                })
            ScreenCaptureService.running ->
                permContainer.addView(permButton("● 屏幕采集：已授权，等待远端开启“实时画面”（点击停止授权）", Color.parseColor("#FF9F0A")) {
                    Diag.log("[权限] 用户停止屏幕共享授权")
                    stopService(Intent(this, ScreenCaptureService::class.java)); render()
                })
            else ->
                permContainer.addView(permButton("✗ 屏幕采集：未开启（点击授权屏幕共享）", Color.parseColor("#FF9F0A")) {
                    launchScreenShare()
                })
        }

        // 安装权限
        val canInstall = packageManager.canRequestPackageInstalls()
        if (canInstall) {
            permContainer.addView(permText("✓ 安装权限：已开启", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 安装权限：未开启（点击开启）", Color.parseColor("#FF453A")) {
                Diag.log("[权限] 打开安装未知来源设置")
                startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
            })
        }

        // 无障碍服务（坐标穿透触控 / 导航键用）
        val a11yOn = Setup.accessibilityOn(this)
        if (a11yOn) {
            permContainer.addView(permText("✓ 无障碍服务：已开启", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 无障碍服务：未开启（点击开启）", Color.parseColor("#FF9F0A")) {
                Diag.log("[权限] 打开无障碍设置")
                startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            })
        }

        // 麦克风（声音采集）
        val micOk = checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
        if (micOk) {
            permContainer.addView(permText("✓ 麦克风：已授权", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 麦克风：未授权（点击授权）", Color.parseColor("#FF9F0A")) {
                Diag.log("[权限] 请求麦克风授权")
                requestPermissions(arrayOf(Manifest.permission.RECORD_AUDIO), MIC_REQ)
            })
        }

        // 定位（定位采集）
        val locOk = checkSelfPermission(Manifest.permission.ACCESS_FINE_LOCATION) == PackageManager.PERMISSION_GRANTED
        if (locOk) {
            permContainer.addView(permText("✓ 定位：已授权", Color.parseColor("#32D74B")))
        } else {
            permContainer.addView(permButton("✗ 定位：未授权（点击授权）", Color.parseColor("#FF9F0A")) {
                Diag.log("[权限] 请求定位授权")
                requestPermissions(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION), LOC_REQ)
            })
        }

        // 敏感权限（相机 / 短信 / 通话记录 / 通讯录 / 文件存储）——本次新增
        val sensitive = Perms.list(this).filter { it.id in sensitiveIds }
        for (p in sensitive) {
            if (p.granted) permContainer.addView(permText("✓ " + p.name + "：已授权", Color.parseColor("#32D74B")))
        }
        val missing = sensitive.count { !it.granted }
        if (missing > 0) {
            permContainer.addView(permButton("✗ 敏感权限：缺 " + missing + " 项（点击授权 相机/短信/通话/通讯录/文件）", Color.parseColor("#FF9F0A")) {
                Perms.requestAll(this)
            })
        }
    }

    private fun permText(text: String, color: Int): TextView = TextView(this).apply {
        this.text = text
        textSize = 13f
        setTextColor(color)
        gravity = Gravity.CENTER
        setPadding(0, (resources.displayMetrics.density * 3).toInt(), 0, (resources.displayMetrics.density * 3).toInt())
    }

    private fun permButton(text: String, color: Int, onClick: () -> Unit): Button = Button(this).apply {
        this.text = text
        textSize = 12f
        setTextColor(color)
        setOnClickListener { onClick() }
        val lp = LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT)
        lp.topMargin = (resources.displayMetrics.density * 4).toInt()
        layoutParams = lp
    }
}
