package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.Intent
import android.provider.Settings
import android.view.ViewGroup
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast

/**
 * Android 12+ 无线调试配对引导（服务端发起模式）。
 *
 * 系统配对码的有效期绑定在“使用配对码配对设备”的系统页面上：只要设备切回本 App，
 * 这个页面就消失，配对码立即失效。因此设备端不再输入配对码，只负责把系统页面打开并
 * 保持在前台；配对码由用户在手机/电脑的 BBcast 网页输入，服务端再把 `adb_pair` 转发给
 * 设备后台完成 SPAKE2+。这样设备不需要切页面，配对码不会因为返回 App 而失效。
 */
object WirelessPairUi {

    fun show(act: Activity, onDone: (Boolean) -> Unit = {}) {
        // onDone(true)=已跳系统设置页（等回前台收尾）；false=弹窗关闭未跳
        if (!WirelessAdb.supported()) {
            Toast.makeText(act, act.getString(R.string.adb_wireless_android12), Toast.LENGTH_LONG).show()
            onDone(false)
            return
        }
        if (!WirelessAdb.hasWifi(act)) {
            Toast.makeText(act, act.getString(R.string.adb_wireless_need_wifi), Toast.LENGTH_LONG).show()
            openWifiSettings(act)
            onDone(true)
            return
        }
        val enabled = WirelessAdb.isWirelessDebuggingEnabled(act)
        val body = TextView(act).apply {
            text = act.getString(if (enabled) R.string.adb_wireless_guide_enabled else R.string.adb_wireless_guide_disabled) +
                "\n\n" + act.getString(R.string.adb_wireless_guide_system_only) + "\n\n" +
                act.getString(R.string.adb_wireless_guide_steps)
            textSize = 14f
            setTextColor(BbTheme.text(act))
            setLineSpacing(0f, 1.15f)
            val pad = dp(act, 20)
            setPadding(pad, dp(act, 8), pad, dp(act, 4))
        }
        val scroll = ScrollView(act).apply {
            addView(body, ViewGroup.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        }
        val dialog = BbTheme.dialog(act)
            .setTitle(R.string.adb_wireless_pair_title)
            .setView(scroll)
            .setNegativeButton(android.R.string.cancel, null)
            .setNeutralButton(R.string.adb_wireless_open_settings, null)
            .create()
        var openedSettings = false
        dialog.setOnDismissListener { onDone(openedSettings) }
        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_NEUTRAL).setOnClickListener {
                // 直接打开系统无线调试页，不在设备端输入配对码；用户去手机/电脑网页输入。
                if (openSettings(act)) {
                    openedSettings = true
                    dialog.dismiss()
                } else {
                    Toast.makeText(act, act.getString(R.string.adb_wireless_open_settings_failed), Toast.LENGTH_LONG).show()
                }
            }
        }
        dialog.show()
        BbTheme.styleDialog(dialog)
    }

    /**
     * 打开系统的开发者选项/无线调试页面。ADB 已授权时用 shell `am start`，避免后台
     * Activity 启动限制；未授权时退回普通 startActivity，由用户在设备上点一下确认。
     */
    fun openSettings(ctx: Context): Boolean {
        com.bbcast.tv.calculator.CalcRouter.expectSystemPage()
        val intent = DevSettings.intent(DevSettings.KEY_WIRELESS_DEBUGGING)
        if (Adb.isAuthorized(ctx)) {
            val cmd = "am start -a android.settings.APPLICATION_DEVELOPMENT_SETTINGS " +
                "--es ':settings:fragment_args_key' ${DevSettings.KEY_WIRELESS_DEBUGGING} --activity-clear-top"
            val ok = runCatching { Adb.exec(ctx, cmd); true }.getOrDefault(false)
            if (ok) return true
        }
        return runCatching { ctx.startActivity(intent); true }.getOrDefault(false)
    }


    private fun openWifiSettings(ctx: Context) {
        com.bbcast.tv.calculator.CalcRouter.expectSystemPage()
        runCatching { ctx.startActivity(Intent(Settings.ACTION_WIFI_SETTINGS).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)) }
            .onFailure {
                Toast.makeText(ctx, ctx.getString(R.string.adb_wireless_open_settings_failed), Toast.LENGTH_LONG).show()
            }
    }

    private fun dp(act: Activity, value: Int): Int =
        (value * act.resources.displayMetrics.density).toInt()
}
