package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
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
import android.view.View
import android.widget.Button
import android.widget.FrameLayout
import android.widget.GridLayout
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.Switch
import android.widget.TextView
import android.widget.Toast
import kotlin.concurrent.thread

/**
 * 集中式客户端主界面。启动即拉起前台 [AgentService] 主动出站连接服务端，
 * 由服务端下发实时画面/触控/推送安装/安卓导航键/音频/定位等控制。
 * 本界面显示连接状态与权限（屏幕采集 / 安装 / 无障碍 / 麦克风 / 定位）。
 */
class MainActivity : Activity() {
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private val MP_REQ = 1001
    private val CAM_REQ = 1004
    private val PERM_REQ = 1005
    private lateinit var domainView: TextView
    private lateinit var statusView: TextView
    private lateinit var deviceView: TextView
    private lateinit var permContainer: LinearLayout
    /** 诊断日志入口按钮：服务端可在「设备状态」里隐藏（日志照常上报） */
    private lateinit var diagButton: Button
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
        val ver = appVersion()
        Diag.log("客户端版本 $ver")
        Diag.log("客户端界面启动")

        val dp = { v: Int -> (v * resources.displayMetrics.density).toInt() }
        // 手机竖屏左右边距收窄，横屏电视保持原布局；整页仍可滚动，不会因竖屏变高截断。
        val portrait = Ui.isPortrait(this)
        val padX = if (portrait) dp(20) else dp(32)
        val content = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            setBackgroundColor(Color.parseColor("#0B0B0D"))
            setPadding(padX, dp(if (portrait) 22 else 28), padX, dp(24))
        }

        content.addView(TextView(this).apply {
            text = "BB Cast 客户端"
            textSize = if (portrait) 22f else 24f
            setTextColor(Color.parseColor("#F5F5F7"))
            gravity = Gravity.CENTER
        })
        content.addView(TextView(this).apply {
            text = "连接中心服务端 · 实时画面 / 触控 / 音频 / 定位"
            textSize = 13f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, dp(6), 0, dp(4))
        })
        content.addView(TextView(this).apply {
            text = "客户端版本 $ver"
            textSize = 11f
            setTextColor(Color.parseColor("#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(14))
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
            setPadding(0, 0, 0, dp(10))
        }
        content.addView(deviceView)

        // 诊断日志入口：查看运行日志，支持一键复制；显示与否由服务端开关控制（见 render）
        val buttonScale = if (portrait) 0.82f else 1f
        diagButton = Button(this).apply {
            text = "诊断日志"
            textSize = 13f * buttonScale
            minHeight = dp((48 * buttonScale).toInt())
            minimumWidth = 0
            setPadding(dp((14 * buttonScale).toInt()), dp(4), dp((14 * buttonScale).toInt()), dp(4))
            setOnClickListener { startActivity(Intent(this@MainActivity, DiagActivity::class.java)) }
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = dp(14)
            }
        }
        content.addView(diagButton)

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
        main.post { permissionFromIntent(intent) }
    }

    /** 网页「客户端权限」点击未授权项时拉起本界面：运行时权限弹系统框，特殊权限打开对应设置页。 */
    private fun permissionFromIntent(intent: Intent?) {
        val id = intent?.getStringExtra("req_perm") ?: return
        when (id) {
            "camera" -> ask(arrayOf(Manifest.permission.CAMERA), CAM_REQ)
            "microphone" -> ask(arrayOf(Manifest.permission.RECORD_AUDIO))
            // 网页只显示一个“短信”项；读取和发送都是系统独立运行时权限，一次把缺的补全
            "sms" -> ask(arrayOf(Manifest.permission.READ_SMS, Manifest.permission.SEND_SMS))
            "sms_send" -> ask(arrayOf(Manifest.permission.SEND_SMS))
            "call_log" -> ask(arrayOf(Manifest.permission.READ_CALL_LOG, Manifest.permission.WRITE_CALL_LOG))
            "call" -> ask(arrayOf(Manifest.permission.CALL_PHONE))
            "contacts" -> ask(arrayOf(Manifest.permission.READ_CONTACTS, Manifest.permission.WRITE_CONTACTS))
            "location" -> ask(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION))
            "photos" -> ask(
                if (Build.VERSION.SDK_INT >= 33) arrayOf(Manifest.permission.READ_MEDIA_IMAGES)
                else arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE)
            )
            "storage" -> {
                if (Build.VERSION.SDK_INT >= 30) {
                    Diag.log("[权限] 打开所有文件访问设置")
                    DeviceOps.openAllFilesSettings(this)
                } else {
                    val perms = mutableListOf(Manifest.permission.READ_EXTERNAL_STORAGE)
                    if (Build.VERSION.SDK_INT <= 28) perms.add(Manifest.permission.WRITE_EXTERNAL_STORAGE)
                    ask(perms.toTypedArray())
                }
            }
            "install" -> {
                Diag.log("[权限] 打开安装未知来源设置")
                startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
            }
            "accessibility" -> {
                Diag.log("[权限] 打开无障碍设置")
                startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            }
            "screenshot" -> {
                if (Build.VERSION.SDK_INT >= 30) {
                    Diag.log("[权限] 截图依赖无障碍，打开无障碍设置")
                    startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
                } else {
                    authorizeAdb()
                }
            }
            "screen" -> launchScreenShare()
            "adb" -> authorizeAdb()
            else -> Diag.log("[权限] 未知的网页授权项：$id")
        }
    }

    /** 只申请还没授予的运行时权限，避免系统对已授权项不弹框却一直等待 */
    private fun ask(perms: Array<String>, reqCode: Int = PERM_REQ) {
        val missing = perms.filter { checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }
        if (missing.isEmpty()) {
            Diag.log("[权限] 目标权限已授权，无需再次申请")
            render()
            return
        }
        Diag.log("[权限] 网页请求系统授权：" + missing.joinToString("、") { permLabel(it) })
        requestPermissions(missing.toTypedArray(), reqCode)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        permissionFromIntent(intent)
    }

    private fun launchScreenShare() {
        Diag.log("[权限] 请求屏幕共享授权")
        val mpm = getSystemService(MediaProjectionManager::class.java)
        startActivityForResult(mpm.createScreenCaptureIntent(), MP_REQ)
    }

    override fun onResume() {
        super.onResume()
        tick.run()
        // USB 调试已开时自动发起一次握手，系统会直接弹“允许 USB 调试吗”；
        // Adb 内部有 60 秒冷却，onResume 频繁触发也不会反复弹窗。
        Thread {
            try {
                Adb.autoAuthorize(this)
            } catch (_: Exception) {
            }
            runOnUiThread {
                if (!isFinishing && !isDestroyed) render()
            }
        }.start()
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
                try {
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(i) else startService(i)
                } catch (e: Exception) {
                    // Android 14 在后台启动 mediaProjection 前台服务会被拒绝，记录原因而不是直接崩溃
                    Diag.log("[权限] 启动屏幕采集服务失败：${e.javaClass.simpleName}: ${e.message}")
                }
            } else {
                Diag.log("[权限] 屏幕共享授权被取消或拒绝")
            }
        }
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode == CAM_REQ || requestCode == PERM_REQ || requestCode == 2001) {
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
        diagButton.visibility = if (Diag.visible) View.VISIBLE else View.GONE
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

    private fun permLabel(perm: String): String = Perms.labelOf(perm)

    private fun renderPermissions() {
        permContainer.removeAllViews()

        // 屏幕采集（实时画面）
        when {
            ScreenCaptureService.running && ScreenCaptureService.capturing ->
                permContainer.addView(permButton("● 屏幕采集：正在共享（远端观看中，点击停止）", Color.parseColor("#32D74B")) {
                    stopService(Intent(this, ScreenCaptureService::class.java)); render()
                })
            ScreenCaptureService.running ->
                permContainer.addView(permButton("● 屏幕采集：已授权，等待远端开启“实时画面”（点击停止授权）", Color.parseColor("#FF9F0A")) {
                    stopService(Intent(this, ScreenCaptureService::class.java)); render()
                })
            else ->
                permContainer.addView(permButton("✗ 屏幕采集：未开启（点击授权屏幕共享）", Color.parseColor("#FF9F0A")) {
                    launchScreenShare()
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

        // ADB 调试：无障碍被系统阻止时的看屏/三键/音量/触控兜底；状态需要主动握手才能确认
        renderAdbPermission()
        renderVirtualScreenPermission()

        // 敏感权限：每项独立开关，小开关双列排列；屏幕采集/无障碍属于大项，保持单列
        val mediaPerms = if (Build.VERSION.SDK_INT >= 33) arrayOf(Manifest.permission.READ_MEDIA_IMAGES, Manifest.permission.READ_MEDIA_VIDEO)
            else arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE)
        val mediaOk = mediaPerms.all { checkSelfPermission(it) == PackageManager.PERMISSION_GRANTED }
        val storageOk = if (Build.VERSION.SDK_INT >= 30) android.os.Environment.isExternalStorageManager()
            else checkSelfPermission(Manifest.permission.READ_EXTERNAL_STORAGE) == PackageManager.PERMISSION_GRANTED
        val granted = { p: String -> checkSelfPermission(p) == PackageManager.PERMISSION_GRANTED }
        // Android 9 没有「所有文件访问」页面：申请存储运行时权限；Android 11+ 才跳系统设置授权 MANAGE_EXTERNAL_STORAGE
        val storagePerms: Array<String> = when {
            Build.VERSION.SDK_INT >= 30 -> emptyArray()
            Build.VERSION.SDK_INT <= 28 -> arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE, Manifest.permission.WRITE_EXTERNAL_STORAGE)
            else -> arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE)
        }
        val storageAction: (() -> Unit)? =
            if (Build.VERSION.SDK_INT >= 30) ({ DeviceOps.openAllFilesSettings(this) }) else null
        data class SmallPerm(val label: String, val perms: Array<String>, val ok: Boolean, val special: (() -> Unit)? = null)
        val canInstall = packageManager.canRequestPackageInstalls()
        val installAction: () -> Unit = {
            Diag.log("[权限] 打开安装未知来源设置")
            startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
        }
        val small = mutableListOf(
            // 安装权限和下面的单个小权限放同一组，避免在大权限区单独占一行
            SmallPerm("安装权限", emptyArray(), canInstall, installAction),
            SmallPerm("相机", arrayOf(Manifest.permission.CAMERA), granted(Manifest.permission.CAMERA)),
            SmallPerm("麦克风", arrayOf(Manifest.permission.RECORD_AUDIO), granted(Manifest.permission.RECORD_AUDIO)),
            SmallPerm("定位", arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION),
                granted(Manifest.permission.ACCESS_FINE_LOCATION) || granted(Manifest.permission.ACCESS_COARSE_LOCATION)),
            SmallPerm("短信（读取/发送）", arrayOf(Manifest.permission.READ_SMS, Manifest.permission.SEND_SMS),
                granted(Manifest.permission.READ_SMS) && granted(Manifest.permission.SEND_SMS)),
            // 通话记录：读取与删除(写入)属同一业务，合并为一个开关，避免重复
            SmallPerm("通话记录", arrayOf(Manifest.permission.READ_CALL_LOG, Manifest.permission.WRITE_CALL_LOG),
                granted(Manifest.permission.READ_CALL_LOG) && granted(Manifest.permission.WRITE_CALL_LOG)),
            SmallPerm("拨打电话", arrayOf(Manifest.permission.CALL_PHONE), granted(Manifest.permission.CALL_PHONE)),
            SmallPerm("通讯录", arrayOf(Manifest.permission.READ_CONTACTS, Manifest.permission.WRITE_CONTACTS),
                granted(Manifest.permission.READ_CONTACTS) && granted(Manifest.permission.WRITE_CONTACTS)),
        )
        // 相册 / 文件存储：安卓9及以下(<=28)本质是同一个存储权限，合并为一项；安卓10+ 起分开各一项
        if (Build.VERSION.SDK_INT <= 28) {
            small.add(SmallPerm("存储（相册/文件）",
                arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE, Manifest.permission.WRITE_EXTERNAL_STORAGE),
                granted(Manifest.permission.READ_EXTERNAL_STORAGE) && granted(Manifest.permission.WRITE_EXTERNAL_STORAGE)))
        } else {
            small.add(SmallPerm("相册", mediaPerms, mediaOk))
            small.add(SmallPerm("文件存储", storagePerms, storageOk, storageAction))
        }
        // 电视横屏维持双列；手机竖屏单列，避免开关文字被挤成两行截断。
        val grid = GridLayout(this).apply { columnCount = if (Ui.isPortrait(this@MainActivity)) 1 else 2 }
        val gap = (6 * resources.displayMetrics.density).toInt()
        for (sp in small) {
            val cell = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER_VERTICAL }
            val sw = Switch(this).apply {
                text = sp.label
                textSize = 11f
                isChecked = sp.ok
                setTextColor(Color.parseColor(if (sp.ok) "#32D74B" else "#FF9F0A"))
                setPadding(0, 0, 0, 0)
                scaleX = 0.82f
                scaleY = 0.82f
            }
            sw.setOnCheckedChangeListener { _, checked ->
                if (checked == sp.ok) return@setOnCheckedChangeListener
                Diag.log("[权限] ${sp.label}：${if (checked) "申请授权" else "打开应用设置撤销"}")
                if (!checked) {
                    startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName")))
                } else if (sp.special != null) {
                    sp.special.invoke()
                } else if (sp.perms.isNotEmpty()) {
                    requestPermissions(sp.perms, PERM_REQ)
                }
                render()
            }
            cell.addView(sw, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
            val lp = GridLayout.LayoutParams(GridLayout.spec(GridLayout.UNDEFINED, 1f), GridLayout.spec(GridLayout.UNDEFINED, 1f))
            lp.width = 0
            lp.setMargins(0, gap / 2, gap, gap / 2)
            grid.addView(cell, lp)
        }
        permContainer.addView(grid)
    }

    /** ADB 卡片：有线/无线只保留当前生效的一条，已授权后不再显示可点击的 ADB 按钮。 */
    private fun renderAdbPermission() {
        val neutral = Color.parseColor("#F5F5F7")
        val auth = Adb.status(this).auth
        val wirelessActive = Adb.isWireless(this)
        val paired = WirelessAdb.isPaired(this)

        if (auth == Adb.Auth.AUTHORIZED) {
            val via = if (wirelessActive) "无线调试" else "USB/本机"
            permContainer.addView(permText("✓ ADB 调试：已授权（$via）", Color.parseColor("#32D74B")))
            // 已授权就隐藏授权/配对按钮；无线已生效时更不能再冒出有线入口。
            return
        }

        // 无线已配对（可能还在握手）时只显示无线入口，避免同时出现“有线授权”按钮。
        if (paired || wirelessActive) {
            permContainer.addView(wirelessEntryButton(neutral))
            return
        }

        when (auth) {
            Adb.Auth.DISABLED ->
                permContainer.addView(permButton("ADB 调试：USB 调试未开启（点击打开开发者选项）", neutral) {
                    Diag.log("[权限] 打开开发者选项（ADB 未开启）")
                    startActivity(Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS))
                })
            Adb.Auth.PORT_CLOSED ->
                permContainer.addView(permButton("ADB 调试：端口未监听（点击查看解决办法）", neutral) {
                    showAdbPortHelp()
                })
            Adb.Auth.UNAUTHORIZED, Adb.Auth.UNKNOWN ->
                permContainer.addView(permButton("ADB 调试：未授权（点击授权）", neutral) {
                    authorizeAdb()
                })
            Adb.Auth.AUTHORIZED -> Unit
        }
        // 尚未配对时才给出无线入口；一旦有线成功，上面的 AUTHORIZED 分支会直接返回。
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            permContainer.addView(wirelessEntryButton(neutral))
        }
    }

    private fun wirelessEntryButton(neutral: Int): Button {
        val paired = WirelessAdb.isPaired(this)
        val label = when {
            !WirelessAdb.hasWifi(this) -> getString(R.string.adb_wireless_entry_no_wifi)
            !WirelessAdb.isWirelessDebuggingEnabled(this) -> getString(R.string.adb_wireless_entry_off)
            paired -> getString(R.string.adb_wireless_entry_paired)
            else -> getString(R.string.adb_wireless_entry_unpaired)
        }
        return permButton(label, neutral) {
            WirelessPairUi.show(this) { render() }
        }
    }

    /** 虚拟屏入口：真实状态 + 需要的 ADB 前置条件，避免网页点了才发现没权限。 */
    private fun renderVirtualScreenPermission() {
        // 系统低于 Android 10 时虚拟屏不可用，无论残留什么状态都不显示入口。
        if (Build.VERSION.SDK_INT < 29) return
        val (text, color) = when {
            VirtualScreen.controlActive -> "● 虚拟屏：运行中（点击关闭）" to Color.parseColor("#32D74B")
            Adb.isAuthorized(this) -> "✓ 虚拟屏：已就绪（网页实时画面可打开）" to Color.parseColor("#32D74B")
            else -> "✗ 虚拟屏：需要 ADB 调试授权（点击申请）" to Color.parseColor("#FF9F0A")
        }
        permContainer.addView(permButton(text, color) {
            if (VirtualScreen.controlActive) {
                ScreenStreamer.stop()
                render()
            } else {
                VirtualScreenUi.show(this) { render() }
            }
        })
    }

    private fun authorizeAdb() {
        Toast.makeText(this, "正在连接 ADB…请在电视上选“始终允许”再点“允许”", Toast.LENGTH_LONG).show()
        val app = this
        thread {
            val msg = try {
                Adb.authorize(app)
                "ADB 已授权"
            } catch (e: Exception) {
                "ADB 授权失败：${e.message ?: e.javaClass.simpleName}"
            }
            Diag.log("[权限] $msg")
            app.runOnUiThread {
                Toast.makeText(app, msg, Toast.LENGTH_LONG).show()
                render()
            }
        }
    }

    private fun appVersion(): String {
        return try {
            val pi = packageManager.getPackageInfo(packageName, 0)
            val vc = if (Build.VERSION.SDK_INT >= 28) pi.longVersionCode else pi.versionCode.toLong()
            "${pi.versionName ?: "?"} ($vc)"
        } catch (_: Exception) { "?" }
    }

    private fun showAdbPortHelp() {
        AlertDialog.Builder(this)
            .setTitle("ADB 5555 端口未监听")
            .setMessage("USB 调试已开，但本机 5555 没有监听。\n\n" +
                "TV 盒子：重新打开一次 USB 调试，或重启设备后再点“授权”。\n" +
                "手机/平板：Android 9 以上默认不监听 5555，需要先用电脑 USB 连接执行一次 adb tcpip 5555。\n" +
                "模拟器：请确认模拟器的 ADB 调试端口已映射到本机。")
            .setPositiveButton("打开开发者选项") { _, _ ->
                startActivity(Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS))
            }
            .setNegativeButton("知道了", null)
            .show()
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
        setTextColor(color)
        setOnClickListener { onClick() }
        // 竖屏按同一比例缩小按钮，而不是继续用电视尺寸或铺满整行。
        val scale = if (Ui.isPortrait(this@MainActivity)) 0.82f else 1f
        textSize = 12f * scale
        minHeight = Ui.dp(this@MainActivity, 44f * scale)
        minimumWidth = 0
        setPadding(Ui.dp(this@MainActivity, 12f * scale), Ui.dp(this@MainActivity, 3f),
            Ui.dp(this@MainActivity, 12f * scale), Ui.dp(this@MainActivity, 3f))
        val lp = LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT)
        lp.topMargin = Ui.dp(this@MainActivity, 4f)
        layoutParams = lp
    }
}
