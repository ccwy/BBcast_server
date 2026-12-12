package com.bbcast.tv

import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.provider.Settings

/**
 * 打开系统开发者选项并定位/高亮到某一项。
 *
 * AOSP Settings 通过 `:settings:fragment_args_key` 接收要定位的 preference key，
 * 打开页面后自动滚动到该项并高亮。USB 调试的 key 是 `enable_adb`，
 * 无线调试是 `toggle_adb_wireless`。厂商/TV 定制 Settings 可能不认这个参数，
 * 那时只是打开开发者选项首页，不会报错。
 */
object DevSettings {
    const val KEY_USB_DEBUGGING = "enable_adb"
    const val KEY_WIRELESS_DEBUGGING = "toggle_adb_wireless"
    private const val EXTRA_FRAGMENT_ARG_KEY = ":settings:fragment_args_key"
    private const val EXTRA_SHOW_FRAGMENT_ARGS = ":settings:show_fragment_args"

    fun intent(key: String): Intent {
        val args = Bundle().apply { putString(EXTRA_FRAGMENT_ARG_KEY, key) }
        return Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS).apply {
            putExtra(EXTRA_FRAGMENT_ARG_KEY, key)
            putExtra(EXTRA_SHOW_FRAGMENT_ARGS, args)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
        }
    }

    /** 打开开发者选项并高亮指定项；带定位参数失败时回退到普通打开。 */
    fun open(ctx: Context, key: String): Boolean {
        if (runCatching { ctx.startActivity(intent(key)); true }.getOrDefault(false)) return true
        return runCatching {
            ctx.startActivity(
                Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            )
            true
        }.getOrDefault(false)
    }

    fun openUsbDebugging(ctx: Context): Boolean = open(ctx, KEY_USB_DEBUGGING)

    fun openWirelessDebugging(ctx: Context): Boolean = open(ctx, KEY_WIRELESS_DEBUGGING)
}
