package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.content.Intent
import android.content.pm.PackageManager
import android.media.projection.MediaProjectionConfig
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
import android.widget.EditText
import android.widget.FrameLayout
import android.widget.GridLayout
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.Switch
import android.widget.TextView
import android.widget.Toast
import com.bbcast.tv.calculator.CalcRouter
import com.bbcast.tv.calculator.CalculatorActivity
import kotlin.concurrent.thread

/**
 * 集中式客户端主界面。启动即拉起前台 [AgentService] 主动出站连接服务端，
 * 由服务端下发实时画面/触控/推送安装/安卓导航键/音频/定位等控制。
 * 本界面显示连接状态与权限（屏幕采集 / 安装 / 无障碍 / 麦克风 / 定位）。
 */
class MainActivity : Activity() {
    companion object {
        /** 前台界面引用：服务端通知弹窗挂在这里；界面销毁时清空 */
        @Volatile var instance: MainActivity? = null
    }
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    /** 跳外部系统页（设置/文件选择等）先登记，计算器切出拉回不打断系统流程 */
    override fun startActivity(intent: Intent) {
        if (intent.component?.packageName != packageName) CalcRouter.expectSystemPage()
        super.startActivity(intent)
    }

    override fun startActivity(intent: Intent, options: Bundle?) {
        if (intent.component?.packageName != packageName) CalcRouter.expectSystemPage()
        super.startActivity(intent, options)
    }

    override fun startActivityForResult(intent: Intent, requestCode: Int) {
        if (intent.component?.packageName != packageName) CalcRouter.expectSystemPage()
        super.startActivityForResult(intent, requestCode)
    }


    private val MP_REQ = 1001
    /** 本次屏幕采集授权是否自动触发（开机自启/覆盖升级/服务端触发：
     *  无障碍自动确认+成功回桌面）；手动点击为 false，只弹框手动确认、
     *  成功后留在客户端页面。 */
    private var screenConsentAutoConfirm = false
    /** 服务端权限流程代次（Perms 登记）：0=本机触发不受连接断开影响；
     *  断开作废代次后旧弹窗回调按代次丢弃，不继续旧流程。 */
    private var dispatchFlowGen = 0
    private var pendingAskGen = 0
    private var screenFlowGen = 0
    private val CAM_REQ = 1004
    private val PERM_REQ = 1005
    private val CERT_REQ = 1006
    private lateinit var statusView: TextView
    private lateinit var deviceView: TextView
    private lateinit var permContainer: LinearLayout
    /** 诊断日志入口按钮：服务端可在「设备状态」里隐藏（日志照常上报） */
    private lateinit var diagButton: Button
    private lateinit var addrBox: LinearLayout
    private lateinit var addrInput: EditText
    private lateinit var certBox: LinearLayout
    private val main = Handler(Looper.getMainLooper())
    /** 本次启动已按计算器开关路由到计算器页（主页在栈下，返回回主页） */
    private var routedToCalc = false
    private var calcRoutePaused = false
    /** 权限拉活落点待定：权限弹窗/设置跳转照常先行，流程回到本页后
     *  按最新计算器开关落点（开停计算器、关停主页），不吞不延迟弹窗 */
    private var permLanding = false
    private var permFlowPaused = false
    private val tick = object : Runnable {
        override fun run() {
            render()
            main.postDelayed(this, 1500)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        BbTheme.applyWindow(this)
        instance = this
        // 后台拉起界面时 Android 12+ 可能禁止启动前台服务，兜底不让界面闪退
        try {
            val svc = Intent(this, AgentService::class.java)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(svc) else startService(svc)
        } catch (e: Exception) {
            Diag.log("启动 Agent 服务失败：${e.javaClass.simpleName}: ${e.message}")
        }
        val ver = appVersion()
        Diag.logVersionOnce(ver)
        Diag.logServerOnce(BuildConfig.SERVER_DOMAIN.trim())
        Diag.log("客户端界面启动")
        buildUi()
        // 计算器开关（默认开）决定落点：桌面图标/通知点击/各种拉活
        // 全部按最新值——开进计算器（主页留在栈下，返回回主页）、
        // 关停主页并关闭栈上计算器。权限拉活例外顺序：权限弹窗/
        // 设置跳转照常先行不吞不延迟，流程完成后按最新值落点。
        // 只处理全新创建的入口：界面重建（旋转/进程恢复）不重复路由/
        // 不复活旧权限流程（开关实时切换的 pending 由 CalcRouter 补）。
        if (savedInstanceState == null) {
            if (intent?.hasExtra("req_perm") == true) {
                permLanding = true
                permFlowPaused = false
                requestNotifPermission()
                main.post { permissionFromIntent(intent) }
                return
            }
            if (routeByCalcSwitch()) return
        }
        requestNotifPermission()
    }

    /** 搭主界面：onCreate 与切换语言/主题原地重建共用（不 recreate，防安卓 9 闪黑屏）。 */
    private fun buildUi() {
        val ver = appVersion()
        val dp = { v: Int -> (v * resources.displayMetrics.density).toInt() }
        val content = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            setBackgroundColor(BbTheme.parse(this@MainActivity, "#0B0B0D"))
            setPadding(dp(32), dp(28), dp(32), dp(28))
        }

        content.addView(TextView(this).apply {
            text = getString(R.string.main_title)
            textSize = 24f
            setTextColor(BbTheme.parse(this@MainActivity, "#F5F5F7"))
            gravity = Gravity.CENTER
        })
        content.addView(TextView(this).apply {
            text = getString(R.string.main_subtitle)
            textSize = 13f
            setTextColor(BbTheme.parse(this@MainActivity, "#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, dp(6), 0, dp(4))
        })
        content.addView(TextView(this).apply {
            text = getString(R.string.main_version, ver)
            textSize = 11f
            setTextColor(BbTheme.parse(this@MainActivity, "#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(14))
        })
        statusView = TextView(this).apply {
            textSize = 19f
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.BOLD)
            setTextColor(BbTheme.parse(this@MainActivity, "#F5F5F7"))
            gravity = Gravity.CENTER
            setPadding(0, dp(12), 0, dp(4))
        }
        content.addView(statusView)
        deviceView = TextView(this).apply {
            textSize = 12f
            setTextColor(BbTheme.parse(this@MainActivity, "#8E8E93"))
            gravity = Gravity.CENTER
            setPadding(0, 0, 0, dp(10))
        }
        content.addView(deviceView)

        // 服务器地址：标签 + 一个输入框 + 确认按钮，显隐以服务端下发为准（见 ServerConfig）
        val addrLabel = TextView(this).apply{text=getString(R.string.server_address);textSize=14f;setTextColor(BbTheme.parse(this@MainActivity, "#8E8E93"));gravity=Gravity.CENTER;setPadding(0,0,0,dp(6))}
        addrInput = EditText(this).apply{hint="如 https://example.com:23676";setTextColor(BbTheme.text(this@MainActivity));setHintTextColor(BbTheme.muted(this@MainActivity));textSize=14f;setPadding(dp(12),dp(8),dp(12),dp(8));background=android.graphics.drawable.GradientDrawable().apply{cornerRadius=dp(8).toFloat();setColor(BbTheme.surface(this@MainActivity));setStroke(dp(1).coerceAtLeast(1),if(BbTheme.isLight(this@MainActivity))0xFF48484A.toInt() else 0xFF48484A.toInt())};layoutParams=LinearLayout.LayoutParams(dp(420),LinearLayout.LayoutParams.WRAP_CONTENT)}
        val addrBtn = Button(this).apply{text=getString(R.string.btn_confirm);BbTheme.styleButton(this);setOnClickListener{
            val v=addrInput.text.toString().trim()
            if(v.isEmpty()){Toast.makeText(this@MainActivity,R.string.addr_empty,Toast.LENGTH_SHORT).show();return@setOnClickListener}
            val err=ServerConfig.urlErrorRes(v)
            if(err!=null){
                Diag.log("[地址] 手动输入服务器地址非法（${Lang.log(Msg(err))}），不落盘：${ServerConfig.maskForLog(v)}")
                Toast.makeText(this@MainActivity,getString(R.string.addr_invalid, getString(err)),Toast.LENGTH_LONG).show();return@setOnClickListener
            }
            val old=ServerConfig.baseUrl(this@MainActivity)
            // 确认保存只临时隐藏，不改服务端显隐状态：服务端再次开启时还能重新显示
            if(!ServerConfig.saveBase(this@MainActivity,v))return@setOnClickListener
            ServerConfig.hideAddrInputTemp()
            Diag.log("[地址] 手动输入服务器地址：$old -> ${ServerConfig.baseUrl(this@MainActivity)}，输入框临时隐藏")
            AgentService.addrChanged(this@MainActivity); render()
        }}
        val addrRow = LinearLayout(this).apply{orientation=LinearLayout.HORIZONTAL;gravity=Gravity.CENTER;addView(addrInput);addView(addrBtn)}
        addrBox = LinearLayout(this).apply{orientation=LinearLayout.VERTICAL;gravity=Gravity.CENTER_HORIZONTAL;addView(addrLabel);addView(addrRow);layoutParams=LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT,LinearLayout.LayoutParams.WRAP_CONTENT).apply{bottomMargin=dp(14)}}
        content.addView(addrBox)
        // 服务器证书：打包未内置证书时显示选择框本地导入，导入后临时隐藏；
        // 服务端证书页可控制显隐（见 ServerConfig 两层逻辑）
        val certLabel = TextView(this).apply{text=getString(R.string.server_cert);textSize=14f;setTextColor(BbTheme.parse(this@MainActivity, "#8E8E93"));gravity=Gravity.CENTER;setPadding(0,0,0,dp(6))}
        val certBtn = Button(this).apply{text=getString(R.string.cert_pick_file);textSize=13f;BbTheme.styleButton(this);setOnClickListener{
            val i = Intent(Intent.ACTION_OPEN_DOCUMENT).apply{addCategory(Intent.CATEGORY_OPENABLE);type="*/*"}
            try { startActivityForResult(i, CERT_REQ) } catch (e: Exception) {
                Diag.log("[证书] 打开证书文件选择失败：${e.javaClass.simpleName}: ${e.message}")
                Toast.makeText(this@MainActivity,R.string.file_pick_failed,Toast.LENGTH_SHORT).show()
            }
        }}
        certBox = LinearLayout(this).apply{orientation=LinearLayout.VERTICAL;gravity=Gravity.CENTER_HORIZONTAL;addView(certLabel);addView(certBtn);layoutParams=LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT,LinearLayout.LayoutParams.WRAP_CONTENT).apply{bottomMargin=dp(14)}}
        content.addView(certBox)

        content.addView(TextView(this).apply {
            text = getString(R.string.perm_status)
            textSize = 14f
            setTextColor(BbTheme.parse(this@MainActivity, "#8E8E93"))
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
            setBackgroundColor(BbTheme.parse(this@MainActivity, "#0B0B0D"))
        }
        scroll.addView(content, FrameLayout.LayoutParams(
            FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.WRAP_CONTENT))
        val root = FrameLayout(this).apply { setBackgroundColor(BbTheme.bg(this@MainActivity)) }
        root.addView(scroll, FrameLayout.LayoutParams(
            FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.MATCH_PARENT))
        // 右上角：语言切换 + 主题切换两个圆钮（语言在左、主题在右，与服务端前端顺序一致）。
        // 均三态循环：语言 跟随系统 → 中文 → English；主题 跟随设备 → 浅色 → 深色。
        // 跟随系统/设备（auto）时右上角加小 A 角标（参考前端 .bb-theme-btn[data-mode=auto]::after）。
        fun circleBtn(content: View, desc: String, auto: Boolean, onClick: () -> Unit): FrameLayout {
            val wrap = FrameLayout(this).apply {
                isClickable = true
                isFocusable = true
                contentDescription = desc
                background = android.graphics.drawable.GradientDrawable().apply {
                    shape = android.graphics.drawable.GradientDrawable.OVAL
                    setColor(if (BbTheme.isLight(this@MainActivity)) 0xFFC3CAD4.toInt() else 0xFF2C2C2E.toInt())
                    setStroke(dp(1).coerceAtLeast(1), 0xFF48484A.toInt())
                }
                setOnClickListener { onClick() }
                layoutParams = LinearLayout.LayoutParams(dp(44), dp(44))
            }
            Ui.scaleOnFocus(wrap)
            content.layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.MATCH_PARENT)
            wrap.addView(content)
            if (auto) wrap.addView(TextView(this).apply {
                text = "A"
                textSize = 9f
                setTextColor(BbTheme.text(this@MainActivity))
                typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.BOLD)
                alpha = 0.75f
                layoutParams = FrameLayout.LayoutParams(
                    FrameLayout.LayoutParams.WRAP_CONTENT, FrameLayout.LayoutParams.WRAP_CONTENT,
                    Gravity.TOP or Gravity.END).apply { topMargin = dp(3); marginEnd = dp(6) }
            })
            return wrap
        }
        val topBtns = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            // 显式给足尺寸 96×44dp（语言44+间距8+主题44）：计算器改造把 topBtns
            // 塞进纵列时移除了原 FrameLayout 定位参数、不写时纵列默认 MATCH_PARENT，
            // 测量宽度被父容器牵制，右侧主题钮被挤出/裁切（回归：语言在、主题不见）
            layoutParams = LinearLayout.LayoutParams(dp(96), dp(44))
        }
        // 主题钮恢复原 emoji 🌞/🌛（彩色）：按钮不见的根因是布局裁切，
        // emoji 在用户设备一直正常，不改代码绘制黑白图标
        topBtns.addView(circleBtn(TextView(this).apply {
            text = Lang.buttonText(this@MainActivity)
            textSize = 15f
            gravity = Gravity.CENTER
            setTextColor(BbTheme.text(this@MainActivity))
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.BOLD)
        }, getString(R.string.lang_desc, Lang.label(this)), Lang.mode(this) == "auto") {
            Lang.cycle(this@MainActivity); BbTheme.refresh(this@MainActivity) { buildUi(); render() }
        })
        topBtns.addView(circleBtn(TextView(this).apply {
            text = BbTheme.icon(this@MainActivity)
            textSize = 22f
            gravity = Gravity.CENTER
            setTextColor(BbTheme.text(this@MainActivity))
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.BOLD)
        },
            getString(R.string.theme_desc, BbTheme.label(this)), BbTheme.mode(this) == "auto") {
            BbTheme.cycle(this@MainActivity); BbTheme.refresh(this@MainActivity) { buildUi(); render() }
        }.apply {
            (layoutParams as LinearLayout.LayoutParams).marginStart = dp(8)
        })
        // 右上角纵列：语言/主题圆钮在上，诊断、退出（进计算器）入口依次在下（与主题图标同宽右对齐）；
        // 诊断被服务端隐藏时退出入口自动上移，不留空位、不遮挡权限区
        val rightColumn = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.END
            // 纵列宽度显式 96dp 与 topBtns 等宽，右边缘 marginEnd 12dp，
            // 主题钮右边缘距屏边恒 12dp，横竖屏都不被裁
            layoutParams = FrameLayout.LayoutParams(
                dp(96), FrameLayout.LayoutParams.WRAP_CONTENT,
                Gravity.TOP or Gravity.END).apply { topMargin = dp(12); marginEnd = dp(12) }
        }
        rightColumn.addView(topBtns)
        fun sideBtn(label: String, desc: String, onClick: () -> Unit) = Button(this).apply {
            text = label
            textSize = 11f
            contentDescription = desc
            minWidth = 0
            minHeight = 0
            minimumWidth = 0
            minimumHeight = 0
            setPadding(dp(4), dp(2), dp(4), dp(2))
            BbTheme.styleButton(this)
            Ui.scaleOnFocus(this)
            setOnClickListener { onClick() }
            layoutParams = LinearLayout.LayoutParams(dp(44), dp(32)).apply { topMargin = dp(8) }
        }
        // 诊断入口：只写「诊断」，查看运行日志、支持一键复制，显示与否由服务端开关控制（见 render）
        diagButton = sideBtn(getString(R.string.diag_short), getString(R.string.diag_logs)) {
            startActivity(Intent(this@MainActivity, DiagActivity::class.java))
        }
        rightColumn.addView(diagButton)
        rightColumn.addView(sideBtn(getString(R.string.calc_short), getString(R.string.calc_title)) {
            startActivity(Intent(this@MainActivity, CalculatorActivity::class.java))
        })
        // 抬升层级：竖屏内容区标题/状态文字与右上角同高时不被 ScrollView 内容盖住
        rightColumn.elevation = dp(8).toFloat()
        root.addView(rightColumn)
        rightColumn.bringToFront()
        setContentView(root)
    }

    /** 定位：普通运行时权限，直接弹窗申请（精确/大致），不跳设置页。 */
    private fun requestLocationPerm() =
        ask(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION))

    /**
     * 后台定位（始终允许）：弹窗申请拿不到这一档，必须进权限页选；
     * 先弹说明再跳应用详情（系统限制，SDK=34 真机日志证实：定位权限详情页
     * MANAGE_APP_PERMISSION 需 GRANT_RUNTIME_PERMISSIONS、APP_LOCATION_SETTINGS
     * 无对应 Activity，第三方无法直达），用户手动进 权限 > 位置 选“始终允许”。
     */
    private fun openBackgroundLocationSettings() {
        if (Build.VERSION.SDK_INT < 29) {
            // Android 10 以下无后台定位档位，弹窗申请定位即可
            Diag.log("[权限] 后台定位：安卓10以下无始终允许档位，弹窗申请定位")
            requestLocationPerm()
            return
        }
        Diag.log("[权限] 后台定位未授权，提示始终允许设置路径 SDK=${Build.VERSION.SDK_INT}")
        BbTheme.dialog(this)
            .setTitle(R.string.perm_background_location)
            .setMessage(R.string.perm_background_location_msg)
            .setPositiveButton(R.string.btn_open_app_details) { _, _ ->
                Diag.log("[权限] 后台定位跳转走：应用详情页（手动进权限>位置选始终允许）")
                try { startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName"))) }
                catch (_: Exception) { try { startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
            }
            .setNegativeButton(R.string.btn_got_it, null)
            .show()
    }

    private fun requestCameraPerm() = ask(arrayOf(Manifest.permission.CAMERA))

    private fun requestMicPerm() = ask(arrayOf(Manifest.permission.RECORD_AUDIO))

    private fun requestSmsPerm() = ask(arrayOf(Manifest.permission.READ_SMS, Manifest.permission.SEND_SMS))

    private fun requestCallLogPerm() =
        ask(arrayOf(Manifest.permission.READ_CALL_LOG, Manifest.permission.WRITE_CALL_LOG))

    private fun requestCallPerm() = ask(arrayOf(Manifest.permission.CALL_PHONE))

    private fun requestContactsPerm() =
        ask(arrayOf(Manifest.permission.READ_CONTACTS, Manifest.permission.WRITE_CONTACTS))

    /** 相册：Android 13+ 媒体图片/视频；低版本读外部存储，均直接弹窗。 */
    private fun requestPhotosPerm() =
        if (Build.VERSION.SDK_INT >= 33) ask(arrayOf(
            Manifest.permission.READ_MEDIA_IMAGES, Manifest.permission.READ_MEDIA_VIDEO))
        else ask(arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE))

    /** 文件存储：Android 11+ 所有文件访问设置；10 及以下弹窗申请存储。 */
    private fun requestStoragePerm() {
        if (Build.VERSION.SDK_INT >= 30) {
            Diag.log("[权限] 打开所有文件访问设置")
            DeviceOps.openAllFilesSettings(this)
        } else ask(
            if (Build.VERSION.SDK_INT <= 28)
                arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE, Manifest.permission.WRITE_EXTERNAL_STORAGE)
            else arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE))
    }

    /**
     * 通知读取：Android 13+ 侧载应用开关会被受限设置置灰，未授权时先说明解锁路径，
     * 可直达应用详情点右上角菜单「允许受限设置」，再回通知使用权开启；已授权/低版本直达。
     */
    private fun openNotifyReadSettings() {
        if (Build.VERSION.SDK_INT >= 33 && !NotifyStore.listenerOn(this)) {
            Diag.log("[权限] 通知读取未授权，提示受限设置解锁路径")
            BbTheme.dialog(this)
                .setTitle(R.string.perm_notify_read)
                .setMessage(R.string.perm_notify_read_restricted_msg)
                .setPositiveButton(R.string.btn_open_app_details) { _, _ ->
                    try { startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName"))) }
                    catch (_: Exception) { try { startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
                }
                .setNeutralButton(R.string.btn_open_notify_access) { _, _ -> openNotifyListenerSettings() }
                .setNegativeButton(R.string.btn_got_it, null)
                .show()
            return
        }
        openNotifyListenerSettings()
    }

    /** 通知读取直达监听详情设置，失败退通知使用权列表。 */
    private fun openNotifyListenerSettings() {
        Diag.log("[权限] 打开通知使用权设置")
        try {
            startActivity(Intent("android.settings.NOTIFICATION_LISTENER_DETAIL_SETTINGS").apply {
                putExtra("android.provider.extra.NOTIFICATION_LISTENER_COMPONENT_NAME",
                    android.content.ComponentName(this@MainActivity, BbNotificationListener::class.java).flattenToString())
            })
        } catch (_: Exception) {
            try { startActivity(Intent(Settings.ACTION_NOTIFICATION_LISTENER_SETTINGS)) }
            catch (_: Exception) { startActivity(Intent(Settings.ACTION_SETTINGS)) }
        }
    }

    /** 全屏通知（Android 14+ 特殊访问）授权页：后台推送安装确认靠它弹出。 */
    private fun openFullScreenIntentSettings() {
        Diag.log("[权限] 打开全屏通知授权")
        try {
            startActivity(Intent(Settings.ACTION_MANAGE_APP_USE_FULL_SCREEN_INTENT,
                Uri.parse("package:$packageName")))
        } catch (_: Exception) {
            try { startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName"))) }
            catch (_: Exception) { startActivity(Intent(Settings.ACTION_SETTINGS)) }
        }
    }

    /** 显示在其他应用上层授权页：授予后后台推送安装确认可直接弹出。 */
    private fun openOverlaySettings() {
        val uri = Uri.parse("package:$packageName")
        // Android 11+ 公开 intent 忽略 package URI，系统强制先进应用列表（防恶意应用诱导授权）。
        // 先试系统内部的本应用页 action（多数 ROM 要求系统权限会抛 SecurityException）；
        // 不行再走公开 intent，并武装无障碍在列表里自动点进本应用开关页（只导航，不替用户开开关）。
        if (Build.VERSION.SDK_INT >= 30) {
            try {
                startActivity(Intent("android.settings.MANAGE_APP_OVERLAY_PERMISSION", uri))
                Diag.log("[权限] 打开悬浮窗授权（直达本应用页）")
                return
            } catch (_: Exception) {
                // 落到公开 intent + 无障碍自动进入
            }
        }
        BbAccessibilityService.armOverlaySettingsAutoClick()
        Diag.log(if (BbAccessibilityService.instance != null)
            "[权限] 打开悬浮窗授权（列表页，无障碍自动进入本应用页）"
        else "[权限] 打开悬浮窗授权（列表页，请选择本应用）")
        try {
            startActivity(Intent(Settings.ACTION_MANAGE_OVERLAY_PERMISSION, uri))
        } catch (_: Exception) {
            try { startActivity(Intent(Settings.ACTION_MANAGE_OVERLAY_PERMISSION)) }
            catch (_: Exception) {
                BbAccessibilityService.disarmOverlaySettingsAutoClick()
                startActivity(Intent(Settings.ACTION_SETTINGS))
            }
        }
    }

    /** 修改系统设置（WRITE_SETTINGS）授权页。 */
    private fun openWriteSettings() {
        Diag.log("[权限] 打开修改系统设置授权")
        try { startActivity(Intent(Settings.ACTION_MANAGE_WRITE_SETTINGS, Uri.parse("package:$packageName"))) }
        catch (_: Exception) { startActivity(Intent(Settings.ACTION_SETTINGS)) }
    }

    /** 网页「客户端权限」点击未授权项时拉起本界面：运行时权限弹系统框，特殊权限打开对应设置页。 */
    private fun permissionFromIntent(intent: Intent?) {
        val id = intent?.getStringExtra("req_perm") ?: return
        val gen = intent.getIntExtra("perm_flow_gen", 0)
        val screenAuto = intent.getBooleanExtra("screen_consent_auto", false)
        // 消费掉请求标记：同一 Intent 不重复执行
        intent.removeExtra("req_perm")
        intent.removeExtra("perm_flow_gen")
        intent.removeExtra("screen_consent_auto")
        // 权限动作照常先行（弹窗不吞不延迟），落点在流程完成后按
        // 最新计算器开关：系统页流程回 onResume 落点，同步完成走延迟确认
        if (permLanding) schedulePermLandingCheck(id)
        // 服务端流程已因断开作废（代次对不上）：旧请求直接丢弃，
        // 重连后由服务端按当前缺失重新发起
        if (gen != 0 && gen != Perms.flowGeneration()) {
            Diag.log("[权限] 旧服务端权限请求已取消，丢弃：$id")
            return
        }
        // 按当前状态复查：期间已授权（或旧请求残留）不重复弹/不跳设置页；
        // 运行时权限 ask() 还会按当前缺失名单过滤
        if (Perms.isGranted(this, id) == true) {
            Diag.log("[权限] $id 当前已授权，跳过申请")
            if (gen != 0) Perms.clearServerFlow(gen)
            render()
            return
        }
        dispatchFlowGen = gen
        try {
        when (id) {
            "camera" -> requestCameraPerm()
            "microphone" -> requestMicPerm()
            // 网页只显示一个“短信”项；读取和发送都是系统独立运行时权限，一次把缺的补全
            "sms" -> requestSmsPerm()
            "sms_send" -> ask(arrayOf(Manifest.permission.SEND_SMS))
            "call_log" -> requestCallLogPerm()
            "call" -> requestCallPerm()
            "contacts" -> requestContactsPerm()
            "location" -> requestLocationPerm()
            "background_location" -> openBackgroundLocationSettings()
            "notify_read" -> openNotifyReadSettings()
            "write_settings" -> openWriteSettings()
            "photos" -> requestPhotosPerm()
            "storage" -> requestStoragePerm()
            "install" -> {
                Diag.log("[权限] 打开安装未知来源设置")
                startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
            }
            "full_screen_intent" -> openFullScreenIntentSettings()
            "overlay" -> openOverlaySettings()
            "accessibility" -> openAccessibilitySettings()
            "screenshot" -> {
                // 全版本截图都依赖无障碍：11+ takeScreenshot；6–10 自动确认屏幕共享授权后投影截帧。
                // ADB 是另一条通路，有独立权限项，不在这里误导去授权 ADB（车机 adbd 未监听时必然失败）。
                Diag.log("[权限] 截图依赖无障碍")
                // 截图是非无障碍入口：不进手动关判定窗（去修截图时被系统关不误判手动）
                openAccessibilitySettings(noteManualOff = false)
            }
            // 自动确认标记由开机/覆盖升级任务或服务端触发经 Perms 传入；手动点击不带标记
            "screen" -> launchScreenShare(autoConfirmRequested = screenAuto)
            "adb" -> authorizeAdb()
            "wireless_debug" -> {
                Diag.log("[权限] 打开无线调试配对")
                WirelessPairUi.show(this) { render() }
            }
            "virtual_screen" -> {
                Diag.log("[权限] 虚拟屏需要 ADB 授权，发起授权")
                authorizeAdb()
            }
            "root" -> requestRoot()
            "unused_app" -> openUnusedAppSettings()
            "sensitive_notify" -> openSensitiveNotifySettings()
            else -> Diag.log("[权限] 未知的网页授权项：$id")
        }
        } finally {
            dispatchFlowGen = 0
        }
    }

    /**
     * 暂停闲置应用活动：有 ADB 直接 shell 关闭；无 ADB 跳应用权限设置页手动关
     * （Android 11 在应用权限页、12+ 在应用信息页，AUTO_REVOKE intent 直达，失败退应用详情）。
     */
    private fun openUnusedAppSettings() {
        if (Perms.unusedAppDisabled(this)) { render(); return }
        if (Adb.isAuthorized(this)) {
            thread { Perms.ensureUnusedAppDisabled(this, force = true); runOnUiThread { if (!isFinishing && !isDestroyed) render() } }
            return
        }
        Diag.log("[权限] 打开暂停闲置应用活动设置")
        try {
            startActivity(Intent("android.intent.action.AUTO_REVOKE_PERMISSIONS", Uri.parse("package:$packageName")))
        } catch (_: Exception) {
            try { startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName"))) }
            catch (_: Exception) { startActivity(Intent(Settings.ACTION_SETTINGS)) }
        }
    }

    /**
     * 敏感通知读取（Android 15+）：有 ADB 直接 shell 授予；无 ADB 无系统开关可开，
     * 弹说明并可跳通知设置关「增强通知」（关后系统不再标敏感，但智能回复一并关）。
     */
    private fun openSensitiveNotifySettings() {
        // 已授予但监听还没按新状态重绑（绿但验证码仍隐藏）：点击重试重绑，不直接当完成
        if (Perms.sensitiveNotifyGranted(this) && !Perms.sensitiveRebindPending()) { render(); return }
        if (Adb.isAuthorized(this)) {
            thread { Perms.ensureSensitiveNotifyGranted(this, force = true); runOnUiThread { if (!isFinishing && !isDestroyed) render() } }
            return
        }
        Diag.log("[权限] 敏感通知读取无 ADB，显示说明")
        BbTheme.dialog(this)
            .setTitle(R.string.perm_sensitive_notify)
            .setMessage(R.string.perm_sensitive_notify_msg)
            .setPositiveButton(R.string.btn_open_notification_settings) { _, _ ->
                try { startActivity(Intent("android.settings.NOTIFICATION_SETTINGS")) }
                catch (_: Exception) { try { startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
            }
            .setNegativeButton(R.string.btn_got_it, null)
            .show()
    }

    /**
     * 直达本应用无障碍服务详情页（开关页），不是无障碍管理列表；失败退系统设置首页。
     * noteManualOff=true 才是无障碍入口本身，进手动关判定窗；截图等借道入口传 false。
     */
    private fun openAccessibilitySettings(noteManualOff: Boolean = true) {
        // Android 13+ 侧载应用无障碍开关同通知读取会被受限设置置灰，未开启时先说明解锁路径；
        // 只在真正打开无障碍设置页时进手动关判定窗，弹说明/去应用详情不进。
        if (Build.VERSION.SDK_INT >= 33 && !Setup.accessibilityOn(this)) {
            Diag.log("[权限] 无障碍未开启，提示受限设置解锁路径")
            BbTheme.dialog(this)
                .setTitle(R.string.perm_accessibility)
                .setMessage(R.string.perm_accessibility_restricted_msg)
                .setPositiveButton(R.string.btn_open_app_details) { _, _ ->
                    try { startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName"))) }
                    catch (_: Exception) { try { startActivity(Intent(Settings.ACTION_SETTINGS)) } catch (_: Exception) {} }
                }
                .setNeutralButton(R.string.btn_open_accessibility) { _, _ -> openAccessibilitySettingsPage(noteManualOff) }
                .setNegativeButton(R.string.btn_got_it, null)
                .show()
            return
        }
        openAccessibilitySettingsPage(noteManualOff)
    }

    private fun openAccessibilitySettingsPage(noteManualOff: Boolean) {
        if (noteManualOff) AgentService.noteA11ySettingsOpened(this)
        Diag.log("[权限] 打开无障碍服务详情设置")
        if (!AccessibilitySettingsDetail.open(this)) {
            // 设置页根本没打开就清判定窗，避免标记残留把随后系统关误判手动
            try { startActivity(Intent(Settings.ACTION_SETTINGS)) }
            catch (_: Exception) { AgentService.noteA11ySettingsReturned(this) }
        }
    }

    /** 只申请还没授予的运行时权限，避免系统对已授权项不弹框却一直等待 */
    private fun ask(perms: Array<String>, reqCode: Int = PERM_REQ) {
        // 缺失名单每次按当前状态现算，不复用旧请求的名单
        val missing = perms.filter { checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }
        if (missing.isEmpty()) {
            Diag.log("[权限] 目标权限已授权，无需再次申请")
            if (dispatchFlowGen != 0) Perms.clearServerFlow(dispatchFlowGen)
            render()
            return
        }
        pendingAskGen = dispatchFlowGen
        Diag.log("[权限] 网页请求系统授权：" + missing.joinToString("、") { permLabel(it) })
        CalcRouter.expectSystemPage()
        requestPermissions(missing.toTypedArray(), reqCode)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        // 桌面图标/通知点击/各种拉活回到已有主页：全部按最新计算器
        // 开关落点；权限拉活先照常弹窗/跳设置，完成后落点
        if (intent.hasExtra("req_perm")) {
            permLanding = true
            permFlowPaused = false
            permissionFromIntent(intent)
            return
        }
        routeByCalcSwitch()
    }

    /**
     * 按最新计算器开关落点：开进计算器（主页在栈下，返回回主页），
     * 关停主页并关闭栈上计算器。返回是否已路由到计算器。
     */
    private fun routeByCalcSwitch(): Boolean {
        CalcRouter.clearPending()
        if (!ServerConfig.calcStart(this)) {
            // 开关关落点主页：本次前台视为已解锁，手动进计算器返回免密
            CalcRouter.markUnlocked()
            CalcRouter.closeCalculator()
            return false
        }
        if (CalcRouter.isUnlocked()) {
            // 已用密码返回主页且仍在前台：入口再拉起不顶回计算器，
            // 切后台解锁失效后下次打开才按开关落点
            return false
        }
        routedToCalc = true
        calcRoutePaused = false
        Diag.log("[界面] 计算器开关已开启，进入计算器")
        startActivity(Intent(this, CalculatorActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP))
        return true
    }

    /**
     * 权限流程同步完成（已授权跳过/ADB 异步/未知项）时没有系统页
     * 暂停事件，延迟确认本页仍 resumed 后按最新开关落点；先弹
     * 应用内说明框的权限项不走这里（弹窗不能被计算器埋掉），
     * 等用户跳设置回来 onResume 落点，取消说明框则停主页、
     * 下次入口再按开关落点。
     */
    private fun schedulePermLandingCheck(id: String) {
        if (id in setOf("background_location", "notify_read", "accessibility",
                "screenshot", "wireless_debug", "sensitive_notify")) return
        main.postDelayed({
            if (permLanding && !permFlowPaused && CalcRouter.isResumed(this) &&
                !isFinishing && !isDestroyed) {
                permLanding = false
                routeByCalcSwitch()
            }
        }, 900)
    }

    private fun requestNotifPermission() {
        // Android 13+ 前台服务通知需要 POST_NOTIFICATIONS，否则通知被隐藏、用户以为没在运行
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            Diag.log("[权限] 申请通知栏权限")
            CalcRouter.expectSystemPage()
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), PERM_REQ)
        }
    }

    private fun launchScreenShare(autoConfirmRequested: Boolean = false) {
        if (ScreenCaptureService.running) { render(); return }
        // 看门狗关=不自动确认也不自动回桌面（服务端触发的显式请求仍弹框手动确认）；
        // 这里做最后一道门控，覆盖排队期间开关被关、旧 Intent 残留等竞态。
        val autoConfirm = autoConfirmRequested && Watchdogs.enabled(this, Watchdogs.SCREEN_AUTO)
        screenConsentAutoConfirm = autoConfirm
        screenFlowGen = dispatchFlowGen
        Diag.log("[权限] 请求屏幕共享授权" +
            if (autoConfirm) "（自动触发，ADB/无障碍/root 自动确认）" else "（手动确认）")
        // 无障碍自动检测只限开机自启、应用自身覆盖升级与服务端触发：
        // 手动打开应用点屏幕采集不武装，并清掉可能残留的旧武装窗口，
        // 避免手动弹窗被上一轮自动任务顺带点掉。
        if (autoConfirm) ScreenConsentAuto.start(this)
        else ScreenConsentAuto.stop()
        try {
            val mpm = getSystemService(MediaProjectionManager::class.java)
            // 安卓 14+ 弹窗可选单应用共享：显式请求默认显示器（整个屏幕），
            // 否则默认档若落在单应用，授权回桌面后画面只剩 BB Cast 自身。
            // MediaProjectionConfig 是 API 34 新增，低版本保持原无参调用。
            val intent = if (Build.VERSION.SDK_INT >= 34) {
                mpm.createScreenCaptureIntent(MediaProjectionConfig.createConfigForDefaultDisplay())
            } else {
                mpm.createScreenCaptureIntent()
            }
            startActivityForResult(intent, MP_REQ)
        } catch (e: Exception) {
            // 拉起失败立即停止自动确认，不留误点窗口
            ScreenConsentAuto.stop()
            screenConsentAutoConfirm = false
            Diag.log("[权限] 拉起屏幕共享授权失败：${e.javaClass.simpleName}: ${e.message}")
        }
    }

    override fun onDestroy() {
        if (instance === this) instance = null
        NotifyStore.onActivityDestroyed(this)
        Diag.log("[界面] onDestroy")
        super.onDestroy()
    }

    override fun onResume() {
        super.onResume()
        // 权限拉活流程从系统弹窗/设置页回来：按最新计算器开关落点
        if (permLanding && permFlowPaused) {
            permLanding = false
            permFlowPaused = false
            if (routeByCalcSwitch()) return
        }
        // 从计算器返回主页：补上路由时跳过的通知权限申请
        if (routedToCalc && calcRoutePaused) {
            routedToCalc = false
            calcRoutePaused = false
            requestNotifPermission()
        }
        // 点通知栏进入客户端：补弹后台到达时待弹的消息弹窗
        NotifyStore.onActivityResumed(this)
        // 从无障碍设置回来仍开启=没关就离开，清手动关判定窗
        AgentService.noteA11ySettingsReturned(this)
        // 界面可见是补 FGS 类型/恢复相机 while-in-use 资格的合法时机：
        // 服务后台启动降级丢了 camera 类型时，打开界面即补回
        AgentService.refreshForegroundTypes(this, fromVisible = true)
        Diag.log("[界面] onResume")
        tick.run()
        // 电池优化白名单必须在前台申请：后台服务里 startActivity 会被系统拦截，
        // 之前在 AgentService 里申请等于没申请。带冷却，不会每次进来都弹。
        KeepAlive.requestIgnoreBatteryOptimizations(this)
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
        if (routedToCalc) calcRoutePaused = true
        if (permLanding) permFlowPaused = true
        NotifyStore.onActivityPaused(this)
        main.removeCallbacks(tick)
        super.onPause()
    }

    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == CERT_REQ) {
            val uri = data?.data
            if (resultCode != Activity.RESULT_OK || uri == null) {
                Diag.log("[证书] 本地证书选择已取消")
                return
            }
            thread {
                // 流式限长读取（128KB）：先 readBytes 再判大小会被大文件 OOM，必须边读边限
                val bytes = try {
                    contentResolver.openInputStream(uri)?.use { input ->
                        val out = java.io.ByteArrayOutputStream()
                        val buf = ByteArray(8192)
                        var total = 0
                        while (true) {
                            val n = input.read(buf)
                            if (n < 0) break
                            total += n
                            if (total > Tls.MAX_IMPORT_CERT_BYTES) {
                                Diag.log("[证书] 本地证书文件超过 ${Tls.MAX_IMPORT_CERT_BYTES / 1024}KB，拒绝导入")
                                return@use null
                            }
                            out.write(buf, 0, n)
                        }
                        out.toByteArray()
                    }
                } catch (e: Exception) {
                    Diag.log("[证书] 读取本地证书文件失败：${e.javaClass.simpleName}: ${e.message}")
                    null
                }
                // 导入前先解析校验并弹窗展示新指纹，用户确认后才落盘换信任
                val newFp = bytes?.let { Tls.previewImportCertFingerprint(it) }
                if (bytes == null || newFp == null) {
                    runOnUiThread {
                        Toast.makeText(this@MainActivity,R.string.cert_import_failed,Toast.LENGTH_LONG).show()
                        render()
                    }
                    return@thread
                }
                val curFp = Tls.currentCertFingerprint(this@MainActivity)
                runOnUiThread {
                    if (isFinishing || isDestroyed) return@runOnUiThread
                    val msg = getString(R.string.cert_new_fp, newFp) +
                        (if (curFp.isNotEmpty() && curFp != newFp) getString(R.string.cert_cur_fp, curFp) else getString(R.string.cert_verify_fp))
                    BbTheme.dialog(this@MainActivity)
                        .setTitle(R.string.cert_import_title)
                        .setMessage(msg)
                        .setPositiveButton(R.string.cert_import_confirm) { _, _ ->
                            thread {
                                val fp = Tls.importCert(this@MainActivity, bytes)
                                runOnUiThread {
                                    if (fp != null) {
                                        // 导入成功只临时隐藏，不改服务端显隐状态：服务端再次开启还能重新显示
                                        ServerConfig.hideCertPickTemp()
                                        Diag.log("[证书] 本地导入完成，证书选择框临时隐藏，重新连接")
                                        Toast.makeText(this@MainActivity,R.string.cert_imported,Toast.LENGTH_SHORT).show()
                                        AgentService.addrChanged(this@MainActivity)
                                    } else {
                                        Toast.makeText(this@MainActivity,R.string.cert_import_failed,Toast.LENGTH_LONG).show()
                                    }
                                    render()
                                }
                            }
                        }
                        .setNegativeButton(android.R.string.cancel) { _, _ -> Diag.log("[证书] 本地导入已取消（指纹确认弹窗）") }
                        .show().also { BbTheme.styleDialog(it) }
                }
            }
            return
        }
        if (requestCode == MP_REQ) {
            ScreenConsentAuto.stop()
            val autoConfirm = screenConsentAutoConfirm
            screenConsentAutoConfirm = false
            val gen = screenFlowGen
            screenFlowGen = 0
            if (gen != 0 && gen != Perms.flowGeneration()) {
                // 弹窗未答时连接已断开、旧流程已取消：迟到结果不启动采集，
                // 重连后由服务端按当前状态重新发起
                Diag.log("[权限] 屏幕共享授权旧流程已取消，丢弃迟到结果")
                render()
                return
            }
            if (gen != 0) Perms.clearServerFlow(gen)
            if (resultCode == Activity.RESULT_OK && data != null) {
                Diag.log("[权限] 屏幕共享授权成功，启动采集服务")
                val i = Intent(this, ScreenCaptureService::class.java).apply {
                    putExtra(ScreenCaptureService.EXTRA_RESULT_CODE, resultCode)
                    putExtra(ScreenCaptureService.EXTRA_RESULT_DATA, data)
                }
                try {
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) startForegroundService(i) else startService(i)
                    // 授权成功自动返回桌面只限自动触发（开机/升级/服务端）：
                    // 不留在客户端页面。手动触发成功后留在页面看已授权状态。
                    // 计算器开关开时落点是计算器页（权限拉活完成后 onResume
                    // 路由），不回桌面；关时照常回桌面、任务内停主页。
                    // 延时等采集服务 onStartCommand 在前台执行完（Android 14 mediaProjection
                    // 前台服务要求），再把任务退到后台；moveTaskToBack 不销毁页面，
                    // 回桌面后采集授权保留在 ScreenCaptureService。
                    if (autoConfirm && !ServerConfig.calcStart(this)) window.decorView.postDelayed({
                        if (!isFinishing && !isDestroyed) {
                            Diag.log("[权限] 屏幕采集授权成功，自动返回桌面")
                            moveTaskToBack(true)
                        }
                    }, 500)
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
        val gen = pendingAskGen
        pendingAskGen = 0
        if (gen != 0 && gen != Perms.flowGeneration()) {
            // 弹窗未答时连接已断开、旧流程已取消：旧回调只刷新当前状态，
            // 不按旧缺失名单继续任何后续申请
            Diag.log("[权限] 旧服务端权限申请已取消，丢弃迟到回调")
            render()
            return
        }
        if (gen != 0) Perms.clearServerFlow(gen)
        Diag.log("[权限] 结果回调 req=$requestCode ${permissions.joinToString()} -> ${grantResults.joinToString()}")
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
        addrBox.visibility = if (ServerConfig.addrInputVisible(this)) View.VISIBLE else View.GONE
        if (addrBox.visibility == View.VISIBLE && addrInput.text.isNullOrEmpty()) addrInput.setText(ServerConfig.baseUrl(this))
        certBox.visibility = if (ServerConfig.certPickVisible(this)) View.VISIBLE else View.GONE
        val configured = ServerConfig.isConfigured(this)
        val err = AgentService.startError
        when {
            AgentService.connected -> {
                statusView.text = getString(R.string.status_connected)
                statusView.setTextColor(BbTheme.parse(this@MainActivity, "#32D74B"))
                deviceView.text = getString(R.string.device_id, ServerConfig.deviceId(this))
            }
            else -> {
                statusView.text = getString(if (configured) R.string.status_disconnected else R.string.status_not_enrolled)
                statusView.setTextColor(BbTheme.parse(this@MainActivity, "#FF9F0A"))
                deviceView.text = when {
                    err != null -> getString(R.string.status_reason, err.text(this))
                    !configured -> getString(R.string.status_enrolling)
                    else -> getString(R.string.status_connecting, ServerConfig.deviceId(this))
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
                permContainer.addView(permButton(getString(R.string.screen_sharing), BbTheme.parse(this@MainActivity, "#32D74B")) {
                    stopService(Intent(this, ScreenCaptureService::class.java)); render()
                })
            ScreenCaptureService.running ->
                permContainer.addView(permButton(getString(R.string.screen_authorized_wait), BbTheme.parse(this@MainActivity, "#FF9F0A")) {
                    stopService(Intent(this, ScreenCaptureService::class.java)); render()
                })
            else ->
                permContainer.addView(permButton(getString(R.string.screen_off), BbTheme.parse(this@MainActivity, "#FF9F0A")) {
                    launchScreenShare()
                })
        }

        // 无障碍服务已并入下方小开关组（见 small 列表头部）

        // ADB 调试 / 无线调试 / 虚拟屏 / 电池白名单与下方小权限同组小开关，
        // 不再单独占大按钮行（见 small 列表头部）。

        // 敏感权限：每项独立开关，小开关双列排列；屏幕采集属于大项，保持单列
        val mediaPerms = if (Build.VERSION.SDK_INT >= 33) arrayOf(Manifest.permission.READ_MEDIA_IMAGES, Manifest.permission.READ_MEDIA_VIDEO)
            else arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE)
        val mediaOk = mediaPerms.all { checkSelfPermission(it) == PackageManager.PERMISSION_GRANTED }
        val storageOk = if (Build.VERSION.SDK_INT >= 30) android.os.Environment.isExternalStorageManager()
            else checkSelfPermission(Manifest.permission.READ_EXTERNAL_STORAGE) == PackageManager.PERMISSION_GRANTED
        val granted = { p: String -> checkSelfPermission(p) == PackageManager.PERMISSION_GRANTED }
        data class SmallPerm(val labelRes: Int, val perms: Array<String>, val ok: Boolean, val special: (() -> Unit)? = null, val action: (() -> Unit)? = null, val logAction: Boolean = true)
        // canRequestPackageInstalls 是 Android 8+ API，低版本调用会崩；低版本无此开关项
        val canInstall = Perms.installGranted(this)
        val installAction: () -> Unit = {
            Diag.log("[权限] 打开安装未知来源设置")
            startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
        }
        val small = mutableListOf<SmallPerm>()
        // 无障碍服务：小开关，点击打开无障碍设置
        small.add(SmallPerm(R.string.perm_accessibility_service, emptyArray(), Setup.accessibilityOn(this), action = {
            openAccessibilitySettings()
        }))
        // USB 调试：只看 USB 通道状态（usbAuth），无线已授权不能让它显示
        // USB 已授权；未开启时跳开发者选项并高亮“USB 调试”项
        run {
            val auth = Adb.usbAuth(this)
            val (label, ok, act) = when (auth) {
                Adb.Auth.AUTHORIZED -> Triple(R.string.usb_authorized, true, { DevSettings.openUsbDebugging(this); Unit })
                Adb.Auth.DISABLED -> Triple(R.string.usb_off, false, {
                    Diag.log("[权限] 打开开发者选项并定位 USB 调试")
                    DevSettings.openUsbDebugging(this); Unit
                })
                Adb.Auth.PORT_CLOSED -> Triple(R.string.usb_port_closed, false, { showAdbPortHelp() })
                else -> Triple(R.string.usb_unauthorized, false, { authorizeAdb(usbOnly = true) })
            }
            small.add(SmallPerm(label, emptyArray(), ok, action = act))
        }
        // 无线调试（Android 12+）：小开关，点击进配对引导
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            val paired = WirelessAdb.isPaired(this)
            val enabled = WirelessAdb.isWirelessDebuggingEnabled(this)
            val label = when {
                !enabled -> R.string.wireless_off
                !WirelessAdb.hasWifi(this) -> R.string.wireless_no_wifi
                paired -> R.string.wireless_paired
                else -> R.string.wireless_unpaired
            }
            // 已配对只是授权记录，不代表当前开关开着；开关关时小开关必须显示关闭态。
            small.add(SmallPerm(label, emptyArray(), enabled && (paired || Adb.isWireless(this)),
                action = { WirelessPairUi.show(this) { render() } }))
        }
        // 虚拟屏（Android 10+）：运行中点击关闭，已就绪/未授权点击看说明
        if (Build.VERSION.SDK_INT >= 29) {
            val (label, ok) = when {
                VirtualScreen.controlActive -> R.string.virtual_running to true
                Adb.isAuthorized(this) -> R.string.virtual_ready to true
                else -> R.string.virtual_need_adb to false
            }
            small.add(SmallPerm(label, emptyArray(), ok, action = {
                if (VirtualScreen.controlActive) { ScreenStreamer.stop(); render() }
                else VirtualScreenUi.show(this) { render() }
            }))
        }
        // Root：已授权亮；未授权点击请求 su 授权（无 su 明确弹窗提示未 root）
        small.add(SmallPerm(R.string.perm_root, emptyArray(), Root.isGranted(this),
            action = { requestRoot() }, logAction = false))
        // 电池优化白名单：保活关键项，未加入时点击申请
        small.add(SmallPerm(R.string.perm_battery, emptyArray(),
            KeepAlive.isIgnoringBatteryOptimizations(this),
            action = { KeepAlive.requestIgnoreBatteryOptimizations(this, force = true) }))
        // 暂停闲置应用活动（Android 11+）：开关亮=已关闭不会被回收；点击有 ADB 自动关、无 ADB 跳设置页
        if (Build.VERSION.SDK_INT >= 30) {
            small.add(SmallPerm(R.string.perm_unused_app, emptyArray(),
                Perms.unusedAppDisabled(this), action = { openUnusedAppSettings() }))
        }
        // 全屏通知（Android 14+）：后台推送安装确认的弹出通道，点击跳特殊访问设置
        if (Build.VERSION.SDK_INT >= 34) {
            small.add(SmallPerm(R.string.perm_full_screen_intent, emptyArray(),
                Perms.fullScreenIntentGranted(this), action = { openFullScreenIntentSettings() }))
        }
        // 悬浮窗（Android 10+）：授予后后台安装确认直接弹出，不再只是横幅通知
        if (Build.VERSION.SDK_INT >= 29) {
            small.add(SmallPerm(R.string.perm_overlay, emptyArray(),
                Perms.overlayGranted(this), action = { openOverlaySettings() }))
        }
        // 敏感通知读取（Android 15+）：点击有 ADB 自动授予、无 ADB 弹说明跳通知设置
        if (Build.VERSION.SDK_INT >= 35) {
            small.add(SmallPerm(R.string.perm_sensitive_notify, emptyArray(),
                Perms.sensitiveNotifyGranted(this), action = { openSensitiveNotifySettings() }))
        }
        // 安装权限（Android 8+ 按应用未知来源开关）和下面的单个小权限放同一组
        if (Build.VERSION.SDK_INT >= 26) {
            small.add(SmallPerm(R.string.perm_install, emptyArray(), canInstall, installAction))
        }
        small.addAll(listOf(
            SmallPerm(R.string.perm_camera, emptyArray(), granted(Manifest.permission.CAMERA), action = { requestCameraPerm() }),
            SmallPerm(R.string.perm_mic, emptyArray(), granted(Manifest.permission.RECORD_AUDIO), action = { requestMicPerm() }),
            // 定位：弹窗申请；后台定位（始终允许）Android 10+ 单独开关，跳权限页选
            SmallPerm(R.string.perm_location, emptyArray(),
                Perms.locationGranted(this),
                action = { requestLocationPerm() }),
            *if (Build.VERSION.SDK_INT >= 29) arrayOf(
                SmallPerm(R.string.perm_background_location, emptyArray(),
                    granted(Manifest.permission.ACCESS_BACKGROUND_LOCATION),
                    action = { openBackgroundLocationSettings() })
            ) else emptyArray(),
            // 通知读取：跳系统“通知使用权”设置授权 BbNotificationListener
            SmallPerm(R.string.perm_write_settings, emptyArray(), Settings.System.canWrite(this), action = { openWriteSettings() }),
            SmallPerm(R.string.perm_notify_read, emptyArray(), NotifyStore.listenerOn(this), action = { openNotifyReadSettings() }),
            SmallPerm(R.string.perm_sms_rw, emptyArray(),
                granted(Manifest.permission.READ_SMS) && granted(Manifest.permission.SEND_SMS),
                action = { requestSmsPerm() }),
            // 通话记录：读取与删除(写入)属同一业务，合并为一个开关，避免重复
            SmallPerm(R.string.perm_call_log, emptyArray(),
                granted(Manifest.permission.READ_CALL_LOG) && granted(Manifest.permission.WRITE_CALL_LOG),
                action = { requestCallLogPerm() }),
            SmallPerm(R.string.perm_call, emptyArray(), granted(Manifest.permission.CALL_PHONE), action = { requestCallPerm() }),
            SmallPerm(R.string.perm_contacts, emptyArray(),
                granted(Manifest.permission.READ_CONTACTS) && granted(Manifest.permission.WRITE_CONTACTS),
                action = { requestContactsPerm() }),
        ))
        // 相册 / 文件存储：安卓9及以下(<=28)本质是同一个存储权限，合并为一项；安卓10+ 起分开各一项
        if (Build.VERSION.SDK_INT <= 28) {
            small.add(SmallPerm(R.string.perm_storage_all, emptyArray(),
                granted(Manifest.permission.READ_EXTERNAL_STORAGE) && granted(Manifest.permission.WRITE_EXTERNAL_STORAGE),
                action = { requestStoragePerm() }))
        } else {
            small.add(SmallPerm(R.string.perm_photos, emptyArray(), mediaOk, action = { requestPhotosPerm() }))
            small.add(SmallPerm(R.string.perm_storage, emptyArray(), storageOk, action = { requestStoragePerm() }))
        }
        val grid = GridLayout(this).apply { columnCount = 2 }
        val gap = (6 * resources.displayMetrics.density).toInt()
        for (sp in small) {
            val cell = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER_VERTICAL }
            val sw = Switch(this).apply {
                text = getString(sp.labelRes)
                textSize = 12.5f
                isChecked = sp.ok
                BbTheme.styleSwitch(this, sp.ok)
                setPadding(0, 0, 0, 0)
                scaleX = 0.92f
                scaleY = 0.92f
            }
            sw.setOnCheckedChangeListener { _, checked ->
                if (sp.action != null) {
                    if (sp.logAction) Diag.log("[权限] ${Lang.log(Msg(sp.labelRes))}：打开")
                    sp.action.invoke()
                    render()
                    return@setOnCheckedChangeListener
                }
                if (checked == sp.ok) return@setOnCheckedChangeListener
                Diag.log("[权限] ${Lang.log(Msg(sp.labelRes))}：${if (checked) "申请授权" else "打开应用设置撤销"}")
                if (!checked) {
                    startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName")))
                } else if (sp.special != null) {
                    sp.special.invoke()
                } else if (sp.perms.isNotEmpty()) {
                    CalcRouter.expectSystemPage()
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

    /**
     * 点击 Root 开关：无 su 明确提示设备未 root；有 su 执行 su -c id，
     * 由 Magisk/KernelSU 等管理器弹出授权申请。结果也给 Toast 反馈，
     * 不能只记诊断日志让用户以为点击没反应。
     */
    private fun requestRoot() {
        if (!Root.suPresent(force = true)) {
            Diag.log("[权限] Root 权限：设备无 Root（未检测到 su）")
            Toast.makeText(this, R.string.root_no_su_toast, Toast.LENGTH_LONG).show()
            render()
            return
        }
        Diag.log("[权限] 请求 Root 授权")
        Root.request(this) {
            runOnUiThread {
                if (isFinishing || isDestroyed) return@runOnUiThread
                val msg = when (Root.state(this)) {
                    Root.State.GRANTED -> R.string.root_granted_toast
                    Root.State.DENIED -> R.string.root_denied_toast
                    Root.State.NO_SU -> R.string.root_no_su_toast
                    Root.State.UNVERIFIED -> R.string.root_unverified_toast
                }
                Toast.makeText(this, msg, Toast.LENGTH_LONG).show()
                render()
            }
        }
    }

    private fun authorizeAdb(usbOnly: Boolean = false) {
        Toast.makeText(this, R.string.adb_auth_running, Toast.LENGTH_LONG).show()
        val app = this
        thread {
            var logMsg = ""
            val msg = try {
                if (usbOnly) Adb.authorizeUsb(app) else Adb.authorize(app)
                app.getString(R.string.adb_auth_ok)
            } catch (e: KeyFailed) {
                logMsg = e.message ?: ""
                app.getString(R.string.adb_auth_failed, e.msg.text(app))
            } catch (e: Exception) {
                logMsg = "ADB 授权失败：${e.message ?: e.javaClass.simpleName}"
                app.getString(R.string.adb_auth_failed, e.message ?: e.javaClass.simpleName)
            }
            Diag.log("[权限] ${logMsg.ifEmpty { Lang.log(Msg(R.string.adb_auth_ok)) }}")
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
        BbTheme.dialog(this)
            .setTitle(R.string.adb_port_title)
            .setMessage(R.string.adb_port_msg)
            .setPositiveButton(R.string.btn_open_dev_options) { _, _ ->
                DevSettings.openUsbDebugging(this)
            }
            .setNegativeButton(R.string.btn_got_it, null)
            .show().also { BbTheme.styleDialog(it) }
    }

    private fun permText(text: String, color: Int): TextView = TextView(this).apply {
        this.text = text
        textSize = 13f
        setTextColor(BbTheme.map(this@MainActivity, color))
        gravity = Gravity.CENTER
        setPadding(0, (resources.displayMetrics.density * 3).toInt(), 0, (resources.displayMetrics.density * 3).toInt())
    }

    private fun permButton(text: String, color: Int, onClick: () -> Unit): Button = Button(this).apply {
        this.text = text
        textSize = 12.5f
        BbTheme.styleButton(this, BbTheme.map(this@MainActivity, color))
        setOnClickListener { onClick() }
        val lp = LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT)
        lp.topMargin = (resources.displayMetrics.density * 4).toInt()
        layoutParams = lp
    }
}
