package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.content.Intent
import android.provider.Settings
import android.widget.Toast

/** 客户端“虚拟屏”权限说明：虚拟屏由 shell 引擎创建，前提是 ADB 调试已授权。 */
object VirtualScreenUi {
    fun show(act: Activity, onDone: () -> Unit = {}) {
        val status = VirtualScreen.status(act)
        val message = buildString {
            append("虚拟屏会在设备上创建一个独立的显示空间，电视当前画面不受影响。")
            append("\n\n它需要 ADB 调试权限：网页打开虚拟屏时，客户端会通过本机 ADB 以 shell 身份启动虚拟屏引擎。")
            append("\n\n当前状态：$status")
            if (android.os.Build.VERSION.SDK_INT < 29) {
                append("\n\n系统版本低于 Android 10，不能使用虚拟屏。")
            } else if (!Adb.isAuthorized(act)) {
                append("\n\n请先授权 ADB 调试，再到网页“实时画面”点“打开虚拟屏”。")
            } else {
                append("\n\nADB 已授权，可以直接到网页“实时画面”点“打开虚拟屏”。")
            }
        }
        val builder = AlertDialog.Builder(act)
            .setTitle("虚拟屏")
            .setMessage(message)
            .setNegativeButton(android.R.string.cancel, null)
            .setPositiveButton(if (Adb.isAuthorized(act)) "知道了" else "授权 ADB") { _, _ ->
                if (!Adb.isAuthorized(act)) authorize(act, onDone)
            }
            .setNeutralButton("开发者选项") { _, _ ->
                try {
                    act.startActivity(Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS))
                } catch (_: Exception) {
                    Toast.makeText(act, "无法打开开发者选项", Toast.LENGTH_SHORT).show()
                }
            }
        builder.show()
    }

    private fun authorize(act: Activity, onDone: () -> Unit) {
        Toast.makeText(act, "正在连接 ADB…请在电视上选“始终允许”再点“允许”", Toast.LENGTH_LONG).show()
        kotlin.concurrent.thread {
            val msg = try {
                val st = Adb.authorize(act)
                if (st.auth == Adb.Auth.AUTHORIZED) "ADB 已授权，虚拟屏可用" else act.getString(st.detail)
            } catch (e: Exception) {
                "ADB 授权失败：${e.message ?: e.javaClass.simpleName}"
            }
            Diag.result("虚拟屏 ADB 授权", msg)
            act.runOnUiThread {
                Toast.makeText(act, msg, Toast.LENGTH_LONG).show()
                onDone()
            }
        }
    }
}