package com.bbcast.tv

import android.content.ComponentName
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
        }
    }

    /** 打开开发者选项并高亮指定项；带定位参数失败时回退到普通打开。 */
    fun open(ctx: Context, key: String): Boolean {
        if (runCatching { ctx.startActivity(intent(key)); true }.getOrDefault(false)) return true
        return runCatching {
            val i = Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS)
            if (ctx !is android.app.Activity) i.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            ctx.startActivity(i)
            true
        }.getOrDefault(false)
    }

    fun openUsbDebugging(ctx: Context): Boolean = open(ctx, KEY_USB_DEBUGGING)

    fun openWirelessDebugging(ctx: Context): Boolean = open(ctx, KEY_WIRELESS_DEBUGGING)
}

/**
 * 直达本应用无障碍服务详情页（开关页），不是无障碍管理列表。
 *
 * 只带 `:settings:fragment_args_key` 跳 ACTION_ACCESSIBILITY_SETTINGS 在部分 ROM/模拟器
 * （如雷电）只会落到列表页、不进详情。按顺序尝试，任一成功即停：
 * 1. 详情专用 action `android.settings.ACCESSIBILITY_DETAILS_SETTINGS` + EXTRA_COMPONENT_NAME；
 * 2. 显式组件 com.android.settings 的 AccessibilitySettingsActivity，带 fragment_args_key
 *    与 show_fragment_args（Bundle 内两种键名都放，兼容不同 Settings 实现）；
 * 3. 显式组件 com.android.settings.accessibility.AccessibilitySettings + 同样 extras；
 * 4. ACTION_ACCESSIBILITY_SETTINGS + 同样 extras；
 * 5. 普通无障碍列表页。
 */
object AccessibilitySettingsDetail {
    private const val EXTRA_FRAGMENT_ARG_KEY = ":settings:fragment_args_key"
    private const val EXTRA_SHOW_FRAGMENT_ARGS = ":settings:show_fragment_args"

    private fun serviceComponent(ctx: Context) = ComponentName(ctx, BbAccessibilityService::class.java)

    private fun Intent.withServiceExtras(ctx: Context): Intent {
        val key = serviceComponent(ctx).flattenToString()
        val args = Bundle().apply {
            putString(EXTRA_FRAGMENT_ARG_KEY, key)
            putString("fragment_args_key", key)
        }
        putExtra(EXTRA_FRAGMENT_ARG_KEY, key)
        putExtra(EXTRA_SHOW_FRAGMENT_ARGS, args)
        putExtra(Intent.EXTRA_COMPONENT_NAME, key)
        putExtra("android.provider.extra.ACCESSIBILITY_SERVICE_COMPONENT_NAME", key)
        return this
    }

    /** 显式组件指向 Settings 的无障碍页并定位到本服务（供只能拿单个 Intent 的入口用）。 */
    fun explicitIntent(ctx: Context): Intent =
        Intent().setComponent(ComponentName("com.android.settings",
            "com.android.settings.Settings\$AccessibilitySettingsActivity")).withServiceExtras(ctx)

    fun intents(ctx: Context): List<Intent> = listOf(
        Intent("android.settings.ACCESSIBILITY_DETAILS_SETTINGS").withServiceExtras(ctx),
        explicitIntent(ctx),
        Intent().setComponent(ComponentName("com.android.settings",
            "com.android.settings.accessibility.AccessibilitySettings")).withServiceExtras(ctx),
        Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS).withServiceExtras(ctx),
        Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS),
    )

    /** 依次尝试直达详情，全部失败返回 false（调用方再退系统设置首页）。 */
    fun open(ctx: Context): Boolean {
        for (intent in intents(ctx)) {
            if (ctx !is android.app.Activity) intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            if (runCatching { ctx.startActivity(intent); true }.getOrDefault(false)) return true
        }
        return false
    }
}
