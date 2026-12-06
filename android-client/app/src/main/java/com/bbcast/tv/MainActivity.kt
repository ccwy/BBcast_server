package com.bbcast.tv

import android.app.Activity
import android.content.Intent
import android.graphics.Color
import android.os.Bundle
import android.provider.Settings
import android.text.SpannableString
import android.text.Spanned
import android.text.style.ForegroundColorSpan
import android.view.Gravity
import android.view.View
import android.view.inputmethod.InputMethodManager
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

/** 电视主界面：状态栏、扫码连接、最近推送、状态块；整屏错误和顶部提示条；“打不开怎么办”面板。 */
class MainActivity : Activity() {
    // 小屏触屏设备上整页等比缩小（Ui.fit）
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private lateinit var root: View
    private lateinit var deviceName: TextView
    private lateinit var status: TextView
    private lateinit var network: TextView
    private lateinit var clock: TextView
    private lateinit var home: LinearLayout
    private lateinit var qr: ImageView
    private lateinit var address: TextView
    private lateinit var stats: LinearLayout
    private lateinit var pushes: LinearLayout
    private lateinit var emptyPushes: View
    private lateinit var clearPushes: View
    private lateinit var error: View
    private lateinit var errorIcon: ImageView
    private lateinit var errorTitle: TextView
    private lateinit var errorReason: TextView
    private lateinit var errorPrimary: TextView
    private lateinit var errorSecondary: TextView
    private lateinit var errorThird: TextView
    private lateinit var pill: LinearLayout
    private lateinit var pillText: TextView
    private lateinit var pillAction: TextView
    private lateinit var sheet: View
    private lateinit var tips: LinearLayout

    private var shownUrl = ""
    private var accessibilityDismissed = false
    private val time = SimpleDateFormat("HH:mm", Locale.US)
    private val tick = object : Runnable {
        override fun run() {
            render()
            root.postDelayed(this, 2000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_main)
        startForegroundService(Intent(this, AgentService::class.java))
        // 第一次打开先走首次引导（权限、遥控方式）；跳过的项由主界面的状态块和提示条标出
        if (GuideActivity.needed(this)) startActivity(Intent(this, GuideActivity::class.java))
        Update.checkOnLaunch(this)

        root = findViewById(R.id.root)
        status = findViewById(R.id.status)
        network = findViewById(R.id.network)
        clock = findViewById(R.id.clock)
        home = findViewById(R.id.home)
        qr = findViewById(R.id.qr)
        address = findViewById(R.id.address)
        stats = findViewById(R.id.stats)
        pushes = findViewById(R.id.pushes)
        emptyPushes = findViewById(R.id.emptyPushes)
        clearPushes = findViewById(R.id.clearPushes)
        clearPushes.setOnClickListener { Pushes.clear() }
        Ui.scaleOnFocus(clearPushes)
        error = findViewById(R.id.error)
        errorIcon = findViewById(R.id.errorIcon)
        errorTitle = findViewById(R.id.errorTitle)
        errorReason = findViewById(R.id.errorReason)
        errorPrimary = findViewById(R.id.errorPrimary)
        errorSecondary = findViewById(R.id.errorSecondary)
        errorThird = findViewById(R.id.errorThird)
        pill = findViewById(R.id.pill)
        pillText = findViewById(R.id.pillText)
        pillAction = findViewById(R.id.pillAction)
        sheet = findViewById(R.id.sheet)
        tips = findViewById(R.id.tips)

        findViewById<TextView>(R.id.logo).text = SpannableString("BB Cast").apply {
            setSpan(ForegroundColorSpan(0xFF2997FF.toInt()), 3, 7, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
        }
        val gray = 0xFF8E8E93.toInt()
        deviceName = findViewById<TextView>(R.id.deviceName).apply {
            Ui.setLeading(this, Ui.icon(context, R.drawable.ic_tv, gray), 13f)
        }
        Ui.setLeading(network, Ui.icon(this, R.drawable.ic_wifi, gray), 13f)

        val btnHelp = findViewById<View>(R.id.btnHelp)
        val btnCheck = findViewById<View>(R.id.btnCheck)
        val sheetOk = findViewById<View>(R.id.sheetOk)
        btnHelp.setOnClickListener { openSheet() }
        btnCheck.setOnClickListener { startActivity(Intent(this, CheckActivity::class.java)) }
        val btnSettings = findViewById<View>(R.id.btnSettings)
        btnSettings.setOnClickListener { startActivity(Intent(this, SettingsActivity::class.java)) }
        sheetOk.setOnClickListener { closeSheet() }
        Ui.scaleOnFocus(btnHelp, btnSettings, btnCheck, sheetOk, errorPrimary, errorSecondary, errorThird, pillAction)
        btnHelp.requestFocus()
    }

    override fun onResume() {
        super.onResume()
        tick.run()
    }

    override fun onPause() {
        root.removeCallbacks(tick)
        super.onPause()
    }

    @Deprecated("Activity 的返回键回调")
    override fun onBackPressed() {
        if (sheet.visibility == View.VISIBLE) closeSheet() else super.onBackPressed()
    }

    private fun render() {
        val ip = Net.ip()
        val net = Net.label(this)
        val state = TvState.read(this)

        deviceName.text = state.name
        clock.text = time.format(Date())
        network.text = net
        network.visibility = if (net.isEmpty()) View.GONE else View.VISIBLE

        val serverError = AgentService.startError
        when {
            serverError != null -> {
                setStatus(getString(R.string.st_not_running), Ui.DOT_ERROR)
                val portBusy = serverError.contains("Address already in use") || serverError.contains("BindException")
                showError(
                    R.drawable.ic_plug, Ui.RED,
                    if (portBusy) getString(R.string.port_busy_title, Net.PORT) else getString(R.string.server_failed),
                    if (portBusy) getString(R.string.port_busy_reason) else serverError,
                    getString(R.string.btn_retry) to { restartServer() },
                    getString(R.string.btn_log) to { startActivity(Intent(this, CheckActivity::class.java)) },
                )
            }
            ip.isEmpty() -> {
                setStatus(getString(R.string.st_waiting_net), Ui.DOT_IDLE)
                showError(R.drawable.ic_nowifi, Ui.GRAY, getString(R.string.no_network), getString(R.string.no_network_reason),
                    getString(R.string.btn_network_settings) to { startActivity(Intent(Settings.ACTION_WIFI_SETTINGS)) })
            }
            // 增强模式连不上：整屏提示（设计稿），不自动切回标准模式，由用户选
            state.remote.error != null && !state.remote.connecting -> {
                setStatus(getString(R.string.st_enhanced_down), Ui.DOT_WARN)
                val ircc = state.remote.mode == Remote.Mode.IRCC
                showError(
                    if (ircc) R.drawable.ic_key else R.drawable.ic_plug, Ui.ORANGE,
                    getString(R.string.enhanced_fail_title, state.remote.label), getString(R.string.enhanced_fail_reason, state.remote.error),
                    getString(R.string.btn_retry) to { Remote.connect() },
                    getString(if (ircc) R.string.btn_change_key else R.string.btn_go_settings) to {
                        startActivity(SettingsActivity.page(this, if (ircc) SettingsActivity.Page.IRCC else SettingsActivity.Page.REMOTE))
                    },
                    getString(R.string.btn_use_standard) to { Remote.setMode(Remote.Mode.STANDARD) },
                )
            }
            !state.accessibilityOn && !accessibilityDismissed -> {
                setStatus(getString(R.string.st_a11y_off), Ui.DOT_WARN)
                val reason = getString(if (Setup.accessibilityCrashed(this)) R.string.pill_a11y_crashed else R.string.a11y_off_reason)
                showError(
                    R.drawable.ic_access, Ui.TEAL, getString(R.string.a11y_off_title), reason,
                    getString(R.string.btn_turn_on) to { startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS)) },
                    getString(R.string.btn_later) to { accessibilityDismissed = true; render() },
                )
            }
            else -> {
                if (state.accessibilityOn) setStatus(getString(R.string.st_running), Ui.DOT_OK) else setStatus(getString(R.string.st_a11y_off), Ui.DOT_WARN)
                showHome(ip, state)
            }
        }
    }

    private fun setStatus(text: String, color: Int) {
        status.text = text
        Ui.setLeading(status, Ui.dot(color), 7f)
    }

    /** 整屏错误（设计稿“错误状态”）：大图标 → 一句标题 → 一行原因 → 一到三个按钮，焦点默认在第一个 */
    private fun showError(icon: Int, colors: IntArray, title: String, reason: String, vararg buttons: Pair<String, () -> Unit>) {
        home.visibility = View.GONE
        pill.visibility = View.GONE
        error.visibility = View.VISIBLE
        errorIcon.setImageResource(icon)
        errorIcon.background = Ui.square(this, colors, 19f)
        errorTitle.text = title
        errorReason.text = reason
        val views = listOf(errorPrimary, errorSecondary, errorThird)
        views.forEachIndexed { i, v ->
            val b = buttons.getOrNull(i)
            v.visibility = if (b == null) View.GONE else View.VISIBLE
            if (b != null) {
                v.text = b.first
                v.setOnClickListener { b.second() }
            }
        }
        if (currentFocus?.let { it in views && it.visibility == View.VISIBLE } != true) errorPrimary.requestFocus()
    }

    private fun showHome(ip: String, state: TvState) {
        val wasHidden = home.visibility != View.VISIBLE
        error.visibility = View.GONE
        home.visibility = View.VISIBLE
        if (wasHidden) findViewById<View>(R.id.btnHelp).requestFocus()

        // 二维码带配对码：扫码进入的设备直接授权。放在 # 后面，浏览器不会把它发给服务器，也就不会进日志
        val url = "http://$ip:${Net.PORT}/#k=${Auth.pairingKey()}"
        if (url != shownUrl) {
            shownUrl = url
            qr.setImageBitmap(Ui.qr(url, Ui.dp(this, 143f)))
            address.text = SpannableString("$ip:${Net.PORT}").apply {
                setSpan(ForegroundColorSpan(0xFF2997FF.toInt()), ip.length, length, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
            }
        }

        showPushes(state.pushes.take(4))

        // 两个状态块：功能能否使用（与自检页一致）、哪些设备已连接。内容变了才重建，避免焦点所在的块每 2 秒闪一下
        val limited = state.features.filter { it.state != Checks.State.OK }.map { it.name }
        val statsKey = "$limited ${state.clients} ${state.remote}"
        if (statsKey != shownStats) {
            val focused = currentFocus?.tag
            shownStats = statsKey
            stats.removeAllViews()
            if (limited.isEmpty()) {
                addStat(R.drawable.ic_checkc, Ui.GREEN, getString(R.string.stat_all_ok), getString(R.string.stat_all_ok_sub), warn = false, tag = "features") {
                    startActivity(Intent(this, CheckActivity::class.java))
                }
            } else {
                addStat(R.drawable.ic_alertc, Ui.ORANGE, getString(R.string.stat_limited, limited.joinToString(getString(R.string.list_sep))), getString(R.string.stat_press_ok), warn = true, tag = "features") {
                    startActivity(Intent(this, CheckActivity::class.java))
                }
            }
            // 当前遥控方式和增强模式的连接状态，按 OK 进设置里的“遥控方式”
            val remote = state.remote
            addStat(
                R.drawable.ic_remote, Ui.BLUE,
                if (remote.mode == Remote.Mode.STANDARD) getString(R.string.stat_standard) else remote.label,
                getString(when {
                    remote.mode == Remote.Mode.STANDARD -> R.string.stat_remote_mode
                    remote.connecting -> R.string.stat_enhanced_connecting
                    else -> R.string.stat_enhanced_connected
                }),
                warn = false, tag = "remote",
            ) { startActivity(SettingsActivity.page(this, SettingsActivity.Page.REMOTE)) }
            addStat(
                R.drawable.ic_phone, Ui.INDIGO,
                if (state.clients.isEmpty()) getString(R.string.stat_no_clients) else getString(R.string.stat_clients, state.clients.size),
                if (state.clients.isEmpty()) getString(R.string.stat_scan_left) else state.clients.joinToString(getString(R.string.list_sep)),
                warn = false, tag = null, onClick = null,
            )
            if (focused == "features" || focused == "remote") stats.findViewWithTag<View>(focused).requestFocus()
        }

        when {
            !state.imeIsOurs -> showPill(getString(R.string.pill_ime), getString(R.string.btn_go_settings)) { pickIme() }
            !state.accessibilityOn -> showPill(
                getString(if (Setup.accessibilityCrashed(this)) R.string.pill_a11y_crashed else R.string.pill_a11y),
                getString(R.string.btn_turn_on),
            ) {
                startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            }
            // 在线升级在主界面顶部提示条集中提醒；手动检查详情见“关于”页
            else -> when (val u = Update.state) {
                is Update.State.Available -> showPill(getString(R.string.update_available, u.latest.versionName), getString(R.string.update_now)) {
                    Update.download(this)
                }
                is Update.State.Downloading -> showPill(getString(R.string.update_downloading, u.latest.versionName, u.percent), null) {}
                is Update.State.Failed -> showPill(getString(R.string.update_failed, u.reason.text(this)), getString(R.string.btn_retry)) {
                    Update.retry(this)
                }
                else -> pill.visibility = View.GONE
            }
        }
    }

    private var shownStats = ""
    private var shownPushes: List<Pushes.View>? = null

    /** 最近推送（设计稿主界面右侧）：✓ 已安装可打开、✗ 失败（副标题写原因）、进行中的写状态。内容变了才重建 */
    private fun showPushes(list: List<Pushes.View>) {
        if (list == shownPushes) return
        shownPushes = list
        val focused = currentFocus?.tag
        pushes.removeAllViews()
        emptyPushes.visibility = if (list.isEmpty()) View.VISIBLE else View.GONE
        val clearable = list.any { it.status == Pushes.Status.INSTALLED || it.status == Pushes.Status.FAILED }
        // 焦点在“清除记录”上、按完后按钮消失时，焦点回到“打不开”
        if (!clearable && clearPushes.hasFocus()) findViewById<View>(R.id.btnHelp).requestFocus()
        clearPushes.visibility = if (clearable) View.VISIBLE else View.INVISIBLE
        for (p in list) {
            val row = LinearLayout(this).apply {
                orientation = LinearLayout.HORIZONTAL
                gravity = Gravity.CENTER_VERTICAL
                setPadding(0, Ui.dp(context, 7f), 0, Ui.dp(context, 7f))
            }
            row.addView(TextView(this).apply {
                text = if (p.name.isEmpty()) "" else String(Character.toChars(p.name.codePointAt(0))).uppercase()
                textSize = 14f
                setTextColor(Color.WHITE)
                setTypeface(typeface, android.graphics.Typeface.BOLD)
                gravity = Gravity.CENTER
                background = Ui.square(context, Ui.appColors(p.name), 8f)
            }, LinearLayout.LayoutParams(Ui.dp(this, 33f), Ui.dp(this, 33f)))
            val texts = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
            texts.addView(TextView(this).apply {
                text = p.name
                textSize = 14f
                setTextColor(0xFFF5F5F7.toInt())
                typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.NORMAL)
                maxLines = 1
                ellipsize = android.text.TextUtils.TruncateAt.MIDDLE
            })
            texts.addView(TextView(this).apply {
                text = listOf(Ui.mb(p.size), Ui.day(context, p.time), p.note.ifEmpty { p.from }).joinToString(" · ")
                textSize = 10.5f
                setTextColor(if (p.status == Pushes.Status.FAILED) 0xFFFF6961.toInt() else 0xFF8E8E93.toInt())
                maxLines = 1
                ellipsize = android.text.TextUtils.TruncateAt.END
            })
            row.addView(texts, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                marginStart = Ui.dp(this@MainActivity, 10f)
                marginEnd = Ui.dp(this@MainActivity, 10f)
            })
            val icon = when (p.status) {
                Pushes.Status.INSTALLED -> if (p.action == Pushes.Action.NONE) null else Ui.icon(this, R.drawable.ic_checkc, Ui.DOT_OK)
                Pushes.Status.FAILED -> Ui.icon(this, R.drawable.ic_xc, Ui.DOT_ERROR)
                else -> Ui.icon(this, R.drawable.ic_pulse, 0xFF8E8E93.toInt())
            }
            if (icon != null) row.addView(ImageView(this).apply { setImageDrawable(icon) }, LinearLayout.LayoutParams(Ui.dp(this, 19f), Ui.dp(this, 19f)))
            if (p.action == Pushes.Action.OPEN || p.action == Pushes.Action.INSTALL) {
                val open = TextView(this, null, 0, R.style.Btn_Small).apply {
                    text = getString(if (p.action == Pushes.Action.OPEN) R.string.btn_open else R.string.btn_install)
                    tag = p.id
                    setOnClickListener {
                        val result = if (p.action == Pushes.Action.OPEN) Pushes.open(p.id) else Pushes.install(p.id)
                        Toast.makeText(context, result.text(context), Toast.LENGTH_SHORT).show()
                    }
                }
                Ui.scaleOnFocus(open)
                row.addView(open, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
                    marginStart = Ui.dp(this@MainActivity, 9f)
                })
            }
            pushes.addView(row)
        }
        if (focused is String) pushes.findViewWithTag<View?>(focused)?.requestFocus()
    }

    /** 状态块：出问题时整块变橙；有 onClick 的可以用遥控器选中 */
    private fun addStat(icon: Int, colors: IntArray, value: String, label: String, warn: Boolean, tag: String?, onClick: (() -> Unit)?) {
        val block = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setBackgroundResource(R.drawable.bg_tile)
            isActivated = warn
            setPadding(Ui.dp(context, 12f), Ui.dp(context, 11f), Ui.dp(context, 12f), Ui.dp(context, 11f))
        }
        block.addView(ImageView(this).apply {
            setImageResource(icon)
            background = Ui.square(context, colors, 8f)
            setPadding(Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f))
        }, LinearLayout.LayoutParams(Ui.dp(this, 33f), Ui.dp(this, 33f)))
        val texts = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        texts.addView(TextView(this).apply {
            text = value
            textSize = 14f
            setTextColor(0xFFF5F5F7.toInt())
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.NORMAL)
            maxLines = 1
            ellipsize = android.text.TextUtils.TruncateAt.END
        })
        texts.addView(TextView(this).apply {
            text = label
            textSize = 10.5f
            setTextColor(0xFF8E8E93.toInt())
            maxLines = 1
            ellipsize = android.text.TextUtils.TruncateAt.END
        })
        block.addView(texts, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
            marginStart = Ui.dp(this@MainActivity, 10f)
        })
        if (onClick != null) {
            block.tag = tag
            block.isFocusable = true
            block.setOnClickListener { onClick() }
            Ui.scaleOnFocus(block)
        }
        stats.addView(block, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
            if (stats.childCount > 0) marginStart = Ui.dp(this@MainActivity, 13f)
        })
    }

    /** action 为 null 时不显示按钮（如下载进度） */
    private fun showPill(text: String, action: String?, onClick: () -> Unit) {
        pill.visibility = View.VISIBLE
        pillText.text = text
        pillAction.visibility = if (action == null) View.GONE else View.VISIBLE
        pillAction.text = action
        pillAction.setOnClickListener { onClick() }
    }

    /** BB Cast 已启用时弹出系统输入法选择框；还没启用时只能去输入法设置页 */
    private fun pickIme() {
        if (Setup.imeEnabled(this)) getSystemService(InputMethodManager::class.java).showInputMethodPicker()
        else startActivity(Intent(Settings.ACTION_INPUT_METHOD_SETTINGS))
    }

    private fun restartServer() {
        stopService(Intent(this, AgentService::class.java))
        startForegroundService(Intent(this, AgentService::class.java))
        root.postDelayed({ render() }, 1000)
    }

    private fun openSheet() {
        val net = Net.label(this)
        tips.removeAllViews()
        addTip(R.drawable.ic_wifi, Ui.BLUE, getString(R.string.tip_same_wifi),
            if (net == getString(R.string.net_wired)) getString(R.string.tip_same_wifi_wired) else getString(R.string.tip_same_wifi_named, net))
        addTip(R.drawable.ic_shield, Ui.ORANGE, getString(R.string.tip_ap), getString(R.string.tip_ap_sub))
        addTip(R.drawable.ic_globe, Ui.INDIGO, getString(R.string.tip_vpn), getString(R.string.tip_vpn_sub))
        addTip(R.drawable.ic_link, Ui.GREEN, getString(R.string.tip_address), "http://${Net.ip()}:${Net.PORT}")
        sheet.visibility = View.VISIBLE
        // 面板打开时，背后的控件不能获得焦点
        home.descendantFocusability = LinearLayout.FOCUS_BLOCK_DESCENDANTS
        pill.descendantFocusability = LinearLayout.FOCUS_BLOCK_DESCENDANTS
        findViewById<View>(R.id.sheetOk).requestFocus()
    }

    private fun closeSheet() {
        sheet.visibility = View.GONE
        home.descendantFocusability = LinearLayout.FOCUS_AFTER_DESCENDANTS
        pill.descendantFocusability = LinearLayout.FOCUS_AFTER_DESCENDANTS
        findViewById<View>(R.id.btnHelp).requestFocus()
    }

    private fun addTip(icon: Int, colors: IntArray, title: String, detail: String) {
        val row = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        row.addView(ImageView(this).apply {
            setImageResource(icon)
            background = Ui.square(context, colors, 8f)
            setPadding(Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f))
        }, LinearLayout.LayoutParams(Ui.dp(this, 31f), Ui.dp(this, 31f)))
        val texts = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        texts.addView(TextView(this).apply {
            text = title
            textSize = 14f
            setTextColor(Color.WHITE)
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.NORMAL)
        })
        texts.addView(TextView(this).apply {
            text = detail
            textSize = 11f
            setTextColor(0xFF8E8E93.toInt())
        })
        row.addView(texts, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            marginStart = Ui.dp(this@MainActivity, 13f)
        })
        tips.addView(row, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            if (tips.childCount > 0) topMargin = Ui.dp(this@MainActivity, 15f)
        })
    }
}
