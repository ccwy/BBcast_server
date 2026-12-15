package com.bbcast.tv

import android.app.Activity
import android.app.AlertDialog
import android.widget.Toast

/** 客户端“虚拟屏”权限说明：虚拟屏由 shell 引擎创建，前提是 ADB 调试已授权。 */
object VirtualScreenUi {
    fun show(act: Activity, onDone: () -> Unit = {}) {
        val status = VirtualScreen.status(act)
        val message = buildString {
            append(act.getString(R.string.vs_intro, status))
            append(act.getString(when {
                android.os.Build.VERSION.SDK_INT < 29 -> R.string.vs_need_android10
                !Adb.isAuthorized(act) -> R.string.vs_need_adb
                else -> R.string.vs_ready
            }))
        }
        val builder = AlertDialog.Builder(act)
            .setTitle(R.string.vs_title)
            .setMessage(message)
            .setNegativeButton(android.R.string.cancel, null)
            .setPositiveButton(if (Adb.isAuthorized(act)) R.string.btn_got_it else R.string.btn_authorize_adb) { _, _ ->
                if (!Adb.isAuthorized(act)) authorize(act, onDone)
            }
            .setNeutralButton(R.string.btn_dev_options) { _, _ ->
                if (!DevSettings.openUsbDebugging(act)) {
                    Toast.makeText(act, R.string.dev_options_failed, Toast.LENGTH_SHORT).show()
                }
            }
        builder.show()
    }

    private fun authorize(act: Activity, onDone: () -> Unit) {
        Toast.makeText(act, R.string.adb_auth_running, Toast.LENGTH_LONG).show()
        kotlin.concurrent.thread {
            var logMsg = ""
            val msg = try {
                val st = Adb.authorize(act)
                if (st.auth == Adb.Auth.AUTHORIZED) act.getString(R.string.vs_authorized)
                else { logMsg = Lang.log(Msg(st.detail)); act.getString(st.detail) }
            } catch (e: KeyFailed) {
                logMsg = e.message ?: ""
                act.getString(R.string.adb_auth_failed, e.msg.text(act))
            } catch (e: Exception) {
                logMsg = "ADB 授权失败：${e.message ?: e.javaClass.simpleName}"
                act.getString(R.string.adb_auth_failed, e.message ?: e.javaClass.simpleName)
            }
            Diag.result("虚拟屏 ADB 授权", logMsg.ifEmpty { Lang.log(Msg(R.string.vs_authorized)) })
            act.runOnUiThread {
                Toast.makeText(act, msg, Toast.LENGTH_LONG).show()
                onDone()
            }
        }
    }
}