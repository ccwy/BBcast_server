package com.bbcast.tv

import android.app.Activity
import android.content.Intent
import android.os.Build
import android.provider.Settings
import android.view.Gravity
import android.view.View
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import kotlin.concurrent.thread

/**
 * 选择遥控方式面板：标准、增强两张卡片（● 可用、◐ 部分可用），
 * 增强里选 IP 控制或 ADB 调试；下方状态行、说明和“重试”等按钮。设置页和首次引导共用。
 * openIrcc：打开“IP 控制”设置（填密钥）。状态变化时由所在界面调用 render。
 */
class RemotePane(private val act: Activity, parent: LinearLayout, private val openIrcc: () -> Unit) {
    private val modeViews = mutableMapOf<Remote.Mode, View>()
    private val enhancedCard: LinearLayout
    private val status: TextView
    private lateinit var adbStatus: TextView
    private val help: TextView
    private val actions: LinearLayout
    private val second: TextView
    private lateinit var adbAuth: TextView
    private lateinit var adbPair: TextView

    init {
        val row = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
        val scenes = listOf(R.string.scene_home, R.string.scene_apps, R.string.scene_player, R.string.scene_dialogs, R.string.scene_settings).map { act.getString(it) }
        val standard = card(Ui.GRAY, act.getString(R.string.mode_standard), act.getString(R.string.rm_standard_sub),
            scenes.zip(listOf(true, true, false, false, true))).apply {
            isFocusable = true
            tag = "mode/STANDARD"
            setOnClickListener { Remote.setMode(Remote.Mode.STANDARD) }
            Ui.scaleOnFocus(this)
        }
        modeViews[Remote.Mode.STANDARD] = standard
        enhancedCard = card(Ui.BLUE, act.getString(R.string.rm_enhanced), act.getString(R.string.rm_enhanced_sub), scenes.map { it to true })
        // 增强模式的通道：索尼可选 IP 控制（推荐）或 ADB，其他品牌仅提供 ADB
        val segments = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER }
        for (m in listOfNotNull(if (Remote.sony) Remote.Mode.IRCC else null, Remote.Mode.ADB)) {
            val b = TextView(act, null, 0, R.style.Btn_Small).apply {
                text = if (m == Remote.Mode.IRCC) act.getString(R.string.rm_recommended, act.getString(m.label)) else act.getString(m.label)
                tag = "mode/$m"
                setOnClickListener { Remote.setMode(m) }
            }
            Ui.scaleOnFocus(b)
            modeViews[m] = b
            segments.addView(b, Ui.wrap(act, start = if (segments.childCount > 0) 8f else 0f))
        }
        enhancedCard.addView(segments, Ui.wrap(act, top = 14f))
        row.addView(standard, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 1f))
        row.addView(enhancedCard, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 1f).apply { marginStart = Ui.dp(act, 13f) })
        // 撑满整行：卡片内容短时（如韩文）两张卡片也一样宽
        parent.addView(row, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            topMargin = Ui.dp(act, 15f)
        })

        status = statusView(act)
        parent.addView(status, Ui.wrap(act, top = 17f))
        adbStatus = Ui.text(act, "", 11f, 0xFF8E8E93.toInt())
        parent.addView(adbStatus, Ui.wrap(act, top = 6f))
        help = Ui.text(act, "", 11f, 0xFF8E8E93.toInt())
        parent.addView(help, Ui.wrap(act, top = 5f))
        second = Ui.button(act, "") {
            if (Remote.mode() == Remote.Mode.IRCC) openIrcc() else act.startActivity(Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS))
        }
        actions = LinearLayout(act).apply {
            orientation = LinearLayout.HORIZONTAL
            addView(Ui.button(act, act.getString(R.string.btn_retry)) { Remote.connect() }.apply { tag = "retry" })
            addView(second, Ui.wrap(act, start = 10f))
            adbAuth = Ui.button(act, act.getString(R.string.adb_auth_btn)) { authorizeAdb() }
            addView(adbAuth, Ui.wrap(act, start = 10f))
            adbPair = Ui.button(act, act.getString(R.string.adb_wireless_entry_btn)) {
                WirelessPairUi.show(act) { render(); if (Adb.isAuthorized(act)) Remote.connect() }
            }
            addView(adbPair, Ui.wrap(act, start = 10f))
        }
        parent.addView(actions, Ui.wrap(act, top = 13f))
    }

    fun render() {
        val mode = Remote.mode()
        enhancedCard.isActivated = mode != Remote.Mode.STANDARD
        for ((m, v) in modeViews) v.isActivated = m == mode
        showStatus(status)
        help.text = act.getString(when (mode) {
            Remote.Mode.STANDARD -> R.string.rm_help_standard
            Remote.Mode.IRCC -> R.string.rm_help_ircc
            Remote.Mode.ADB -> R.string.rm_help_adb
        })
        actions.visibility = if (mode == Remote.Mode.STANDARD) View.GONE else View.VISIBLE
        second.text = act.getString(if (mode == Remote.Mode.IRCC) R.string.rm_ircc_settings else R.string.rm_dev_options)
        val adbMode = mode == Remote.Mode.ADB
        adbStatus.visibility = if (adbMode) View.VISIBLE else View.GONE
        if (adbMode) adbStatus.text = act.getString(R.string.adb_perm_name) + "：" + Adb.statusText(act)
        val needAuth = adbMode && !Adb.isAuthorized(act)
        adbAuth.visibility = if (needAuth) View.VISIBLE else View.GONE
        // 已授权经典 5555 但还没做无线配对时也要保留入口
        adbPair.visibility = if (adbMode && Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && !WirelessAdb.isPaired(act)) View.VISIBLE else View.GONE
    }

    /** 触发一次 ADB 连接：电视上会弹“允许 USB 调试吗”，用户确认后缓存为已授权。 */
    private fun authorizeAdb() {
        Toast.makeText(act, act.getString(R.string.adb_auth_running), Toast.LENGTH_LONG).show()
        thread {
            val result = try {
                Adb.authorize(act)
                act.getString(R.string.adb_auth_ok)
            } catch (e: Exception) {
                act.getString(R.string.adb_auth_failed, e.message ?: e.toString())
            }
            Diag.result("ADB 授权", result)
            act.runOnUiThread {
                Toast.makeText(act, result, Toast.LENGTH_LONG).show()
                adbStatus.text = act.getString(R.string.adb_perm_name) + "：" + Adb.statusText(act)
                val need = !Adb.isAuthorized(act)
                adbAuth.visibility = if (need) View.VISIBLE else View.GONE
                adbPair.visibility = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && !WirelessAdb.isPaired(act)) View.VISIBLE else View.GONE
                // 授权成功后同步增强模式状态；失败时保留 Remote 的错误说明
                if (!need) Remote.connect()
            }
        }
    }

    private fun card(colors: IntArray, title: String, subtitle: String, scenes: List<Pair<String, Boolean>>): LinearLayout {
        val c = LinearLayout(act).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            setBackgroundResource(R.drawable.bg_card)
            setPadding(Ui.dp(act, 15f), Ui.dp(act, 17f), Ui.dp(act, 15f), Ui.dp(act, 15f))
        }
        c.addView(ImageView(act).apply {
            setImageResource(R.drawable.ic_remote)
            background = Ui.square(act, colors, 12f)
            setPadding(Ui.dp(act, 10f), Ui.dp(act, 10f), Ui.dp(act, 10f), Ui.dp(act, 10f))
        }, LinearLayout.LayoutParams(Ui.dp(act, 44f), Ui.dp(act, 44f)))
        c.addView(Ui.text(act, title, 16f, 0xFFF5F5F7.toInt(), bold = true), Ui.wrap(act, top = 9f))
        c.addView(Ui.text(act, subtitle, 10.5f, 0xFF8E8E93.toInt()), Ui.wrap(act, top = 2f))
        val row = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER }
        for ((name, full) in scenes) {
            row.addView(Ui.text(act, name, 10.5f, 0xFFC7C7CC.toInt()).apply {
                compoundDrawablePadding = Ui.dp(act, 4f)
                Ui.setLeading(this, Ui.dot(if (full) Ui.DOT_OK else Ui.DOT_WARN), 7f)
            }, Ui.wrap(act, start = if (row.childCount > 0) 8f else 0f))
        }
        c.addView(row, Ui.wrap(act, top = 12f))
        return c
    }

    companion object {
        fun statusView(act: Activity) = Ui.text(act, "", 12f, 0xFFF5F5F7.toInt(), medium = true).apply { compoundDrawablePadding = Ui.dp(act, 6f) }

        /** 状态行：当前方式和增强模式的连接状态（“IP 控制”设置页也用） */
        fun showStatus(view: TextView) {
            val mode = Remote.mode()
            val error = Remote.error
            val ctx = view.context
            val label = ctx.getString(mode.label)
            val (dot, line) = when {
                mode == Remote.Mode.STANDARD -> Ui.DOT_OK to ctx.getString(R.string.rm_st_standard)
                Remote.connecting -> Ui.DOT_IDLE to ctx.getString(R.string.rm_st_connecting, label)
                error != null -> Ui.DOT_WARN to ctx.getString(R.string.rm_st_failed, label, error.text(ctx))
                else -> Ui.DOT_OK to ctx.getString(R.string.rm_st_connected, label, Remote.connectMs)
            }
            // 变了才改，避免每秒重绘
            if (line == view.text.toString()) return
            view.text = line
            Ui.setLeading(view, Ui.dot(dot), 7f)
        }
    }
}
