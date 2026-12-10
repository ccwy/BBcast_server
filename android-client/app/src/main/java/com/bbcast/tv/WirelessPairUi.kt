package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.text.InputFilter
import android.text.InputType
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.Toast
import kotlin.concurrent.thread

/** Android 12+ 无线调试配对码输入框；设备端设置页和网页权限入口共用。 */
object WirelessPairUi {
    fun show(act: Activity, onDone: () -> Unit = {}) {
        val input = EditText(act).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            filters = arrayOf(InputFilter.LengthFilter(6))
            hint = act.getString(R.string.adb_wireless_pair_code_hint)
            setSingleLine(true)
        }
        val box = LinearLayout(act).apply {
            orientation = LinearLayout.VERTICAL
            val pad = (16 * act.resources.displayMetrics.density).toInt()
            setPadding(pad, pad / 2, pad, 0)
            addView(input)
        }
        val dialog = AlertDialog.Builder(act)
            .setTitle(R.string.adb_wireless_pair_title)
            .setMessage(R.string.adb_wireless_pair_help)
            .setView(box)
            .setNegativeButton(android.R.string.cancel, null)
            .setPositiveButton(R.string.adb_wireless_pair_btn, null)
            .create()
        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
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

    private fun pair(act: Activity, code: String, onDone: () -> Unit) {
        Toast.makeText(act, act.getString(R.string.adb_wireless_pairing), Toast.LENGTH_LONG).show()
        thread {
            val msg = try {
                Adb.pairWireless(act, code)
                act.getString(R.string.adb_wireless_pair_ok)
            } catch (e: Exception) {
                act.getString(R.string.adb_auth_failed, e.message ?: e.javaClass.simpleName)
            }
            Diag.result("无线 ADB 配对", msg)
            act.runOnUiThread {
                Toast.makeText(act, msg, Toast.LENGTH_LONG).show()
                onDone()
            }
        }
    }
}