package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.content.ComponentName
import android.content.Intent
import android.provider.Settings
import android.text.InputFilter
import android.text.InputType
import android.view.ViewGroup
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import kotlin.concurrent.thread

/**
 * Android 12+ 无线调试配对引导。
 *
 * 系统没有公开接口让普通 App 直接弹出“使用配对码配对设备”，配对码只能由系统在开发者选项里生成。
 * 所以这里不再一上来就只给一个输入框，而是把 Wi-Fi、无线调试、配对码三件事按顺序讲清楚，
 * 并让“打开设置”按钮不关闭弹窗，用户从系统设置回来可以继续输入配对码。
 */
object WirelessPairUi {
    fun show(act: Activity, onDone: () -> Unit = {}) {
        if (!WirelessAdb.supported()) {
            Toast.makeText(act, act.getString(R.string.adb_wireless_android12), Toast.LENGTH_LONG).show()
            return
        }
        val wifi = WirelessAdb.hasWifi(act)
        val enabled = WirelessAdb.isWirelessDebuggingEnabled(act)
        val status = act.getString(
            when {
                !wifi -> R.string.adb_wireless_guide_wifi_missing
                !enabled -> R.string.adb_wireless_guide_disabled
                else -> R.string.adb_wireless_guide_enabled
            }
        )
        val body = TextView(act).apply {
            text = status + "\n\n" + act.getString(R.string.adb_wireless_guide_steps)
            textSize = 14f
            setLineSpacing(0f, 1.15f)
            val pad = dp(act, 20)
            setPadding(pad, dp(act, 8), pad, dp(act, 4))
        }
        val input = EditText(act).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            filters = arrayOf(InputFilter.LengthFilter(6))
            hint = act.getString(R.string.adb_wireless_code_label)
            setSingleLine(true)
        }
        val box = LinearLayout(act).apply {
            orientation = LinearLayout.VERTICAL
            addView(body, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT))
            addView(input, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
                val pad = dp(act, 20)
                setPadding(pad, dp(act, 4), pad, 0)
            })
        }
        val scroll = ScrollView(act).apply {
            addView(box, ViewGroup.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        }
        val dialog = AlertDialog.Builder(act)
            .setTitle(R.string.adb_wireless_pair_title)
            .setView(scroll)
            .setNegativeButton(android.R.string.cancel, null)
            .setNeutralButton(if (wifi) R.string.adb_wireless_open_settings else R.string.adb_wireless_open_wifi, null)
            .setPositiveButton(R.string.adb_wireless_pair_btn, null)
            .create()
        dialog.setOnShowListener {
            // “打开设置”不关闭弹窗：用户去系统里开启无线调试、点出配对码后，回来还能直接输入。
            dialog.getButton(AlertDialog.BUTTON_NEUTRAL).setOnClickListener {
                if (WirelessAdb.hasWifi(act)) openWirelessSettings(act) else openWifiSettings(act)
            }
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
                if (!WirelessAdb.hasWifi(act)) {
                    Toast.makeText(act, act.getString(R.string.adb_wireless_need_wifi), Toast.LENGTH_LONG).show()
                    return@setOnClickListener
                }
                if (!WirelessAdb.isWirelessDebuggingEnabled(act)) {
                    Toast.makeText(act, act.getString(R.string.adb_wireless_need_enabled), Toast.LENGTH_LONG).show()
                    return@setOnClickListener
                }
                val code = input.text.toString().trim()
                if (!code.matches(Regex("\\d{6}"))) {
                    input.error = act.getString(R.string.adb_wireless_pair_code_invalid)
                    return@setOnClickListener
                }
                dialog.dismiss()
                pair(act, code, onDone)
            }
        }
        dialog.show()
    }

    private fun openWifiSettings(act: Activity) {
        runCatching { act.startActivity(Intent(Settings.ACTION_WIFI_SETTINGS)) }
            .onFailure {
                Toast.makeText(act, act.getString(R.string.adb_wireless_open_settings_failed), Toast.LENGTH_LONG).show()
            }
    }

    private fun openWirelessSettings(act: Activity) {
        // 优先尝试各家 ROM 的无线调试页；没有公开 action 时退回开发者选项。
        val intents = listOf(
            Intent("android.settings.WIRELESS_DEBUGGING"),
            Intent().setComponent(ComponentName("com.android.settings", "com.android.settings.Settings\$WirelessDebuggingActivity")),
            Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS),
        )
        for (intent in intents) {
            try {
                act.startActivity(intent)
                return
            } catch (_: Exception) {
            }
        }
        Toast.makeText(act, act.getString(R.string.adb_wireless_open_settings_failed), Toast.LENGTH_LONG).show()
    }

    private fun pair(act: Activity, code: String, onDone: () -> Unit) {
        Toast.makeText(act, act.getString(R.string.adb_wireless_pairing), Toast.LENGTH_LONG).show()
        thread {
            val msg = try {
                Adb.pairWireless(act, code)
                act.getString(R.string.adb_wireless_pair_ok)
            } catch (e: Exception) {
                val detail = if (e is KeyFailed) e.msg.text(act) else (e.message ?: e.javaClass.simpleName)
                act.getString(R.string.adb_wireless_pair_error, detail)
            }
            Diag.result("无线 ADB 配对", msg)
            act.runOnUiThread {
                Toast.makeText(act, msg, Toast.LENGTH_LONG).show()
                onDone()
            }
        }
    }

    private fun dp(act: Activity, value: Int): Int =
        (value * act.resources.displayMetrics.density).toInt()
}
