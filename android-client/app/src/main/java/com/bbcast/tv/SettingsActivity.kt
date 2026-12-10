package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.DialogInterface
import android.graphics.Color
import android.content.Intent
import android.os.Bundle
import android.provider.Settings
import android.text.InputType
import android.text.format.DateUtils
import android.view.Gravity
import android.view.View
import android.view.inputmethod.EditorInfo
import android.widget.EditText
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

/**
 * 设置页（设计稿“设置”）：左侧导航，右侧是当前页。
 * 遥控方式、已授权设备、IP 控制（仅索尼：开启步骤 + 密钥）、输入法（当前值 + 去切换），以及自检、重新引导两个入口。
 */
class SettingsActivity : Activity() {
    // 小屏触屏设备上整页等比缩小（Ui.fit）
    override fun attachBaseContext(base: Context) = super.attachBaseContext(Ui.fit(base))

    enum class Page { REMOTE, DEVICES, IRCC, IME, ABOUT }

    private lateinit var devices: LinearLayout
    private lateinit var nav: LinearLayout
    private lateinit var pane: LinearLayout
    private lateinit var devicesPane: View
    private var page = Page.REMOTE
    private var shown = ""

    // 状态变了只刷新这些控件，不重建整页（否则正在输入的密钥框会丢焦点）
    private var remotePane: RemotePane? = null
    private var imeStep: Setup.StepView? = null
    private var irccStatus: TextView? = null
    /** 关于页的在线升级：状态行和按钮，每秒刷新 */
    private var updateStatus: TextView? = null
    private var updateButton: TextView? = null
    private var checkButton: TextView? = null

    private val refresh = object : Runnable {
        override fun run() {
            render()
            devices.postDelayed(this, 1000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_settings)
        devices = findViewById(R.id.devices)
        nav = findViewById(R.id.nav)
        pane = findViewById(R.id.pane)
        devicesPane = findViewById(R.id.devicesPane)
        devices.setBackgroundResource(R.drawable.bg_group)

        val regenerate = findViewById<View>(R.id.regenerate)
        regenerate.setBackgroundResource(R.drawable.bg_group)
        regenerate.setOnClickListener { confirmRegenerate() }
        Ui.scaleOnFocus(regenerate)
        show(intent.getStringExtra("page")?.let { Page.valueOf(it) } ?: Page.REMOTE)
    }

    override fun onResume() {
        super.onResume()
        refresh.run()
    }

    override fun onPause() {
        devices.removeCallbacks(refresh)
        super.onPause()
    }

    private fun show(p: Page) {
        page = p
        shown = ""
        devicesPane.visibility = if (p == Page.DEVICES) View.VISIBLE else View.GONE
        pane.visibility = if (p == Page.DEVICES) View.GONE else View.VISIBLE
        pane.removeAllViews()
        remotePane = null
        imeStep = null
        irccStatus = null
        updateStatus = null
        updateButton = null
        checkButton = null
        when (p) {
            Page.REMOTE -> {
                title(getString(R.string.stat_remote_mode), getString(R.string.set_remote_sub))
                remotePane = RemotePane(this, pane) { show(Page.IRCC) }
            }
            Page.IRCC -> buildIrcc()
            Page.IME -> {
                title(getString(R.string.chk_ime), "")
                imeStep = Setup.StepView(this, pane, Setup.ime)
            }
            Page.DEVICES -> {}
            Page.ABOUT -> buildAbout()
        }
        render()
    }

    private fun title(text: String, sub: String) {
        pane.addView(Ui.text(this, text, 19f, 0xFFF5F5F7.toInt(), bold = true))
        if (sub.isNotEmpty()) pane.addView(Ui.text(this, sub, 11f, 0xFF8E8E93.toInt()), Ui.wrap(this, top = 4f))
    }

    private fun render() {
        remotePane?.render()
        imeStep?.render()
        irccStatus?.let { RemotePane.showStatus(it) }
        updateStatus?.let { showUpdate(it) }

        val list = Auth.devices()
        val imeIsOurs = Setup.ime.done(this)
        val remote = "${Remote.mode()} ${Remote.connecting} ${Remote.error} $imeIsOurs"
        // 设备、在线状态或遥控状态变了才重建导航和设备列表，避免焦点所在的按钮每秒闪一下
        val key = "$page $remote " + list.joinToString { "${it.token}${Clients.online(it.token)}" }
        if (key == shown) return
        shown = key
        val focused = currentFocus?.tag

        nav.removeAllViews()
        // IP 控制是遥控方式的子设置，紧跟其后；重新引导和关于放最后
        addNav(Page.REMOTE, R.drawable.ic_remote, Ui.BLUE, getString(R.string.stat_remote_mode), getString(if (Remote.mode() == Remote.Mode.STANDARD) R.string.mode_standard else R.string.set_enhanced))
        if (Remote.sony) addNav(Page.IRCC, R.drawable.ic_key, Ui.ORANGE, getString(R.string.mode_ircc), getString(when {
            Remote.mode() != Remote.Mode.IRCC -> R.string.st_unused
            Remote.connecting -> R.string.st_connecting
            Remote.error != null -> R.string.st_cannot_connect
            else -> R.string.st_connected
        }))
        addNav(Page.IME, R.drawable.ic_kb, Ui.GRAY, getString(R.string.chk_ime), if (imeIsOurs) "BB Cast" else getString(R.string.set_ime_not_ours))
        addNav(Page.DEVICES, R.drawable.ic_phone, Ui.INDIGO, getString(R.string.set_devices), list.size.toString())
        addNav(null, R.drawable.ic_pulse, Ui.GREEN, getString(R.string.set_check), packageManager.getPackageInfo(packageName, 0).versionName!!) {
            startActivity(Intent(this, CheckActivity::class.java))
        }
        addNav(null, R.drawable.ic_link, Ui.BLUE, getString(R.string.diag_logs), "") {
            startActivity(Intent(this, DiagActivity::class.java))
        }
        addNav(null, R.drawable.ic_help, Ui.TEAL, getString(R.string.set_reguide), "") { startActivity(Intent(this, GuideActivity::class.java)) }
        addNav(Page.ABOUT, R.drawable.ic_info, Ui.GRAY, getString(R.string.set_about), "")

        if (page == Page.DEVICES) renderDevices(list)
        // 从左侧导航按右键，先到右边页面的第一个可选控件
        val firstRight = when (page) {
            Page.DEVICES -> devices.findViewWithTag<View?>("remove/${list.firstOrNull()?.token}") ?: findViewById(R.id.regenerate)
            // 用 FOCUSABLES_ALL：触屏设备处在触摸模式时，getFocusables 只返回触摸模式下可获焦的控件，结果为空
            // 关于页没有可选的控件，这时不设，按右键原地不动
            else -> ArrayList<View>().also { pane.addFocusables(it, View.FOCUS_RIGHT, View.FOCUSABLES_ALL) }.firstOrNull()
        }
        if (firstRight != null) {
            if (firstRight.id == View.NO_ID) firstRight.id = View.generateViewId()
            for (i in 0 until nav.childCount) nav.getChildAt(i).nextFocusRightId = firstRight.id
        }

        // 重建后把焦点放回原来的控件；它已不存在（例如刚被移除的设备）时放到当前页的导航项
        // 类型写 View?：被移除的设备找不到对应按钮，返回 null（写成 View 会直接抛空指针，模拟器实测）
        val restore = focused?.let { devices.findViewWithTag<View?>(it) ?: nav.findViewWithTag<View?>(it) }
        if (restore != null) restore.requestFocus() else if (currentFocus == null) nav.findViewWithTag<View>("nav/$page").requestFocus()
    }

    /** 左侧导航项：target 是本页里的某一页；open 打开另一个界面（自检、重新引导） */
    private fun addNav(target: Page?, icon: Int, colors: IntArray, title: String, value: String, open: (() -> Unit)? = null) {
        val row = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(Ui.dp(context, 10f), Ui.dp(context, 8f), Ui.dp(context, 10f), Ui.dp(context, 8f))
            setBackgroundResource(R.drawable.bg_item)
            isFocusable = true
            tag = "nav/${target ?: title}"
            // 当前所在的页用浅底标出（设计稿 .nv.sel），获得焦点时由 bg_item 提亮
            if (target == page) foreground = android.graphics.drawable.GradientDrawable().apply {
                cornerRadius = Ui.dp(context, 10f).toFloat()
                setColor(0x14FFFFFF)
            }
            setOnClickListener { if (open != null) open() else if (target != page) show(target!!) }
        }
        row.addView(ImageView(this).apply {
            setImageResource(icon)
            background = Ui.square(context, colors, 7f)
            setPadding(Ui.dp(context, 5f), Ui.dp(context, 5f), Ui.dp(context, 5f), Ui.dp(context, 5f))
        }, LinearLayout.LayoutParams(Ui.dp(this, 25f), Ui.dp(this, 25f)))
        row.addView(Ui.text(this, title, 13f, 0xFFF5F5F7.toInt(), medium = true),
            LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply { marginStart = Ui.dp(this@SettingsActivity, 11f) })
        row.addView(Ui.text(this, value, 10.5f, 0xFF8E8E93.toInt()))
        Ui.scaleOnFocus(row)
        nav.addView(row, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            if (nav.childCount > 0) topMargin = Ui.dp(this@SettingsActivity, 3f)
        })
    }

    // ---------- IP 控制 ----------

    /** 设计稿“打开 IP 控制”：三步卡片，菜单路径按索尼安卓 12 实测；第三步直接填密钥 */
    private fun buildIrcc() {
        title(getString(R.string.ircc_title), getString(R.string.ircc_sub))
        val row = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        row.addView(step("1", getString(R.string.ircc_step1), getString(R.string.ircc_step1_path)), LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 1f))
        row.addView(step("2", getString(R.string.mode_ircc), getString(R.string.ircc_step2_path)),
            LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 1f).apply { marginStart = Ui.dp(this@SettingsActivity, 13f) })
        val third = step("3", getString(R.string.ircc_step3), getString(R.string.ircc_step3_sub))
        val psk = EditText(this).apply {
            setText(Ircc.psk(context))
            hint = getString(R.string.ircc_psk_hint)
            textSize = 17f
            letterSpacing = 0.2f
            gravity = Gravity.CENTER
            setTextColor(0xFFF5F5F7.toInt())
            setHintTextColor(0xFF636366.toInt())
            setBackgroundResource(R.drawable.bg_card)
            isActivated = true
            setPadding(Ui.dp(context, 10f), Ui.dp(context, 8f), Ui.dp(context, 10f), Ui.dp(context, 8f))
            // 按密码类输入框处理：BB Cast 键盘自动切英文，远程输入时不记录、不进“最近发送”
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_VISIBLE_PASSWORD
            imeOptions = EditorInfo.IME_ACTION_DONE
            isSingleLine = true
            tag = "psk"
        }
        // 保存密钥并切到“增强 · IP 控制”：在这一页填密钥就是要用 IP 控制
        val save = {
            Ircc.setPsk(this, psk.text.toString().trim())
            Remote.setMode(Remote.Mode.IRCC)
        }
        psk.setOnEditorActionListener { _, action, _ -> if (action == EditorInfo.IME_ACTION_DONE) save(); false }
        third.addView(psk, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            topMargin = Ui.dp(this@SettingsActivity, 10f)
        })
        row.addView(third, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 1f).apply { marginStart = Ui.dp(this@SettingsActivity, 13f) })
        pane.addView(row, Ui.wrap(this, top = 15f))
        irccStatus = RemotePane.statusView(this).also { pane.addView(it, Ui.wrap(this, top = 17f)) }
        pane.addView(LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            addView(Ui.button(this@SettingsActivity, getString(R.string.btn_tv_settings)) { startActivity(Intent(Settings.ACTION_SETTINGS)) })
            addView(Ui.button(this@SettingsActivity, getString(R.string.btn_save_connect)) { save() }, Ui.wrap(this@SettingsActivity, start = 10f))
        }, Ui.wrap(this, top = 13f))
    }

    private fun step(number: String, title: String, path: String): LinearLayout = LinearLayout(this).apply {
        orientation = LinearLayout.VERTICAL
        gravity = Gravity.CENTER_HORIZONTAL
        setBackgroundResource(R.drawable.bg_tile)
        setPadding(Ui.dp(context, 13f), Ui.dp(context, 13f), Ui.dp(context, 13f), Ui.dp(context, 15f))
        addView(Ui.text(context, number, 10.5f, 0xFF8E8E93.toInt()))
        addView(Ui.text(context, title, 14f, 0xFFF5F5F7.toInt(), bold = true), Ui.wrap(context, top = 4f))
        addView(Ui.text(context, path, 10.5f, 0xFF8E8E93.toInt()).apply { gravity = Gravity.CENTER }, Ui.wrap(context, top = 6f))
    }

    // ---------- 关于 ----------

    /** 版本、项目地址和联系作者：二维码在本机生成，不联网 */
    private fun buildAbout() {
        title(getString(R.string.set_about), "")
        pane.addView(Ui.text(this, "BB Cast", 24f, 0xFFF5F5F7.toInt(), bold = true), Ui.wrap(this, top = 13f))
        pane.addView(Ui.text(this, getString(R.string.about_version, packageManager.getPackageInfo(packageName, 0).versionName),
            12f, 0xFF8E8E93.toInt()), Ui.wrap(this, top = 2f))
        val card = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setBackgroundResource(R.drawable.bg_tile)
            setPadding(Ui.dp(context, 15f), Ui.dp(context, 15f), Ui.dp(context, 19f), Ui.dp(context, 15f))
        }
        card.addView(ImageView(this).apply {
            setImageBitmap(Ui.qr(CONTACT_URL, Ui.dp(context, 96f)))
            background = Ui.square(context, intArrayOf(Color.WHITE, Color.WHITE), 10f)
            setPadding(Ui.dp(context, 6f), Ui.dp(context, 6f), Ui.dp(context, 6f), Ui.dp(context, 6f))
        }, LinearLayout.LayoutParams(Ui.dp(this, 108f), Ui.dp(this, 108f)))
        card.addView(LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            addView(Ui.text(context, getString(R.string.about_contact), 15f, 0xFFF5F5F7.toInt(), bold = true))
            addView(Ui.text(context, "Telegram · ${CONTACT_URL.removePrefix("https://")}", 12.5f, 0xFF2997FF.toInt()), Ui.wrap(context, top = 4f))
            addView(Ui.text(context, "GitHub · ${REPO_URL.removePrefix("https://")}  ·  ${SITE_URL.removePrefix("https://")}", 12f, 0xFF2997FF.toInt()), Ui.wrap(context, top = 3f))
            addView(Ui.text(context, getString(R.string.about_contact_note), 11f, 0xFF8E8E93.toInt()), Ui.wrap(context, top = 5f))
        }, Ui.wrap(this, start = 17f))
        pane.addView(card, Ui.wrap(this, top = 19f))

        // 在线升级：当前状态、检查更新 / 更新、自动检查开关，以及网络请求说明
        updateStatus = RemotePane.statusView(this).also { pane.addView(it, Ui.wrap(this, top = 19f)) }
        val auto = Ui.button(this, "") {}
        fun showAuto() { auto.text = getString(if (Update.autoCheck(this)) R.string.update_auto_on else R.string.update_auto_off) }
        auto.setOnClickListener { Update.setAutoCheck(this, !Update.autoCheck(this)); showAuto() }
        showAuto()
        checkButton = Ui.button(this, getString(R.string.update_check)) { Update.check(this, manual = true) }
        updateButton = Ui.button(this, getString(R.string.update_now)) { Update.download(this) }
        pane.addView(LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            addView(checkButton)
            addView(updateButton, Ui.wrap(this@SettingsActivity, start = 10f))
            addView(auto, Ui.wrap(this@SettingsActivity, start = 10f))
        }, Ui.wrap(this, top = 11f))
        pane.addView(Ui.text(this, getString(R.string.update_note), 11f, 0xFF8E8E93.toInt()), Ui.wrap(this, top = 9f))
        showUpdate(updateStatus!!)
    }

    private fun showUpdate(view: TextView) {
        val u = Update.state
        val available = u is Update.State.Available
        if (!available && updateButton?.hasFocus() == true) checkButton?.requestFocus()
        updateButton?.visibility = if (available) View.VISIBLE else View.GONE
        if (u is Update.State.Idle) {
            view.visibility = View.GONE
            return
        }
        view.visibility = View.VISIBLE
        val (dot, line) = when (u) {
            Update.State.Idle -> return
            Update.State.Checking -> Ui.DOT_IDLE to getString(R.string.update_checking)
            Update.State.UpToDate -> Ui.DOT_OK to getString(R.string.update_latest)
            is Update.State.Available -> Ui.DOT_WARN to listOf(getString(R.string.update_available, u.latest.versionName), Update.notes(this, u.latest))
                .filter { it.isNotEmpty() }.joinToString(" · ")
            is Update.State.Downloading -> Ui.DOT_IDLE to getString(R.string.update_downloading, u.latest.versionName, u.percent)
            is Update.State.Failed -> Ui.DOT_ERROR to getString(R.string.update_failed, u.reason.text(this))
        }
        // 变了才改，避免每秒重绘
        if (line == view.text.toString()) return
        view.text = line
        Ui.setLeading(view, Ui.dot(dot), 7f)
    }

    // ---------- 已授权设备 ----------

    private fun renderDevices(list: List<Auth.Device>) {
        devices.removeAllViews()
        if (list.isEmpty()) {
            devices.addView(Ui.text(this, getString(R.string.dev_none), 12f, 0xFF8E8E93.toInt()).apply {
                setPadding(Ui.dp(context, 11f), Ui.dp(context, 13f), Ui.dp(context, 11f), Ui.dp(context, 13f))
            })
        }
        for (d in list) addDevice(d)
    }

    private fun addDevice(d: Auth.Device) {
        val row = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(Ui.dp(context, 11f), Ui.dp(context, 9f), Ui.dp(context, 11f), Ui.dp(context, 9f))
        }
        val computer = d.name.startsWith("Mac") || d.name.startsWith("Windows")
        row.addView(ImageView(this).apply {
            setImageResource(if (computer) R.drawable.ic_mac else R.drawable.ic_phone)
            background = Ui.square(context, intArrayOf(0xFF3A3A3C.toInt(), 0xFF1C1C1E.toInt()), 8f)
            setPadding(Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f))
        }, LinearLayout.LayoutParams(Ui.dp(this, 31f), Ui.dp(this, 31f)))
        val texts = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        texts.addView(Ui.text(this, d.name, 13.5f, 0xFFF5F5F7.toInt(), medium = true))
        texts.addView(Ui.text(this, "${getString(if (d.via == "qr") R.string.via_qr else R.string.via_tv)} · ${day(d.added)}", 10.5f, 0xFF8E8E93.toInt()))
        row.addView(texts, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply { marginStart = Ui.dp(this@SettingsActivity, 11f) })
        val online = Clients.online(d.token)
        row.addView(Ui.text(this, getString(if (online) R.string.dev_online else R.string.dev_offline), 10.5f, 0xFF8E8E93.toInt()).apply {
            compoundDrawablePadding = Ui.dp(context, 5f)
            Ui.setLeading(this, Ui.dot(if (online) Ui.DOT_OK else Ui.DOT_IDLE), 7f)
        }, LinearLayout.LayoutParams(Ui.dp(this, 58f), LinearLayout.LayoutParams.WRAP_CONTENT))
        val remove = TextView(this, null, 0, R.style.Btn_Small_Red).apply {
            text = getString(R.string.btn_remove)
            id = View.generateViewId()
            tag = "remove/${d.token}"
            setOnClickListener { Auth.remove(d.token); render() }
        }
        Ui.scaleOnFocus(remove)
        row.addView(remove)
        devices.addView(row)
    }

    private fun day(time: Long): String = when {
        DateUtils.isToday(time) -> getString(R.string.today)
        DateUtils.isToday(time + DateUtils.DAY_IN_MILLIS) -> getString(R.string.yesterday)
        else -> SimpleDateFormat(android.text.format.DateFormat.getBestDateTimePattern(Locale.getDefault(), "MMMd"), Locale.getDefault()).format(Date(time))
    }

    /** 危险操作二次确认，默认焦点在“取消”（设计稿注释） */
    private fun confirmRegenerate() {
        val dialog = AlertDialog.Builder(this, android.R.style.Theme_DeviceDefault_Dialog_Alert)
            .setTitle(getString(R.string.regen_title))
            .setMessage(getString(R.string.regen_msg))
            .setPositiveButton(getString(R.string.btn_regen)) { _, _ ->
                Auth.regenerate()
                shown = ""
                render()
            }
            .setNegativeButton(getString(R.string.btn_cancel), null)
            .show()
        dialog.getButton(DialogInterface.BUTTON_NEGATIVE).requestFocus()
    }

    companion object {
        const val CONTACT_URL = "https://t.me/me888888888888"
        const val REPO_URL = "https://github.com/imbbbbb/bb-cast"
        const val SITE_URL = "https://imbbbbb.github.io/bb-cast"

        /** 直接打开某一页：主界面状态块、整屏错误、自检页的“去修复”、首次引导 */
        fun page(ctx: Context, page: Page): Intent = Intent(ctx, SettingsActivity::class.java).putExtra("page", page.name)
    }
}
