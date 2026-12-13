package com.bbcast.tv

import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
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
 * 查证：详情 action `android.settings.ACCESSIBILITY_DETAILS_SETTINGS` 是 Android 12+
 * （API 31，@SystemApi，Settings 侧由 OPEN_ACCESSIBILITY_DETAILS_SETTINGS 权限保护，
 * 第三方可能被拒）；AOSP 用法是 EXTRA_COMPONENT_NAME=服务组件 flattenToShortString，
 * 另有 ROM 认 data=package:包名。逐一尝试并写诊断日志，哪条成功/被拒一目了然：
 * 1. API31+ 详情 action + data=package:包名 + EXTRA_COMPONENT_NAME（短名）；
 * 2. API31+ 详情 action + 仅 EXTRA_COMPONENT_NAME（短名）；
 * 3. API31+ 详情 action + 仅 data=package:包名；
 * 4. 显式组件 Settings$AccessibilityDetailsSettingsActivity + 同 extras；
 * 5. 显式组件 Settings$AccessibilitySettingsActivity + fragment_args_key 定位；
 * 6. ACTION_ACCESSIBILITY_SETTINGS + fragment_args_key；
 * 7. 普通无障碍列表页。
 * 注意：startActivity 成功只代表页面打开，是否落到详情页以真机为准，日志记录走了哪条。
 */
object AccessibilitySettingsDetail {
    private const val EXTRA_FRAGMENT_ARG_KEY = ":settings:fragment_args_key"
    private const val EXTRA_SHOW_FRAGMENT_ARGS = ":settings:show_fragment_args"
    private const val ACTION_DETAILS = "android.settings.ACCESSIBILITY_DETAILS_SETTINGS"

    private fun serviceComponent(ctx: Context) = ComponentName(ctx, BbAccessibilityService::class.java)

    private fun Intent.withServiceExtras(ctx: Context): Intent {
        val comp = serviceComponent(ctx)
        val short = comp.flattenToShortString()
        val key = comp.flattenToString()
        val args = Bundle().apply {
            putString(EXTRA_FRAGMENT_ARG_KEY, key)
            putString("fragment_args_key", key)
        }
        putExtra(EXTRA_FRAGMENT_ARG_KEY, key)
        putExtra(EXTRA_SHOW_FRAGMENT_ARGS, args)
        // AOSP AccessibilityDetailsSettingsFragment 读 EXTRA_COMPONENT_NAME 字符串并 unflatten
        putExtra(Intent.EXTRA_COMPONENT_NAME, short)
        putExtra("android.provider.extra.ACCESSIBILITY_SERVICE_COMPONENT_NAME", short)
        return this
    }

    /** 只能拿单个 Intent 的入口用最佳一条（API31+ 详情 action，其余显式组件定位）。 */
    fun explicitIntent(ctx: Context): Intent =
        if (Build.VERSION.SDK_INT >= 31)
            Intent(ACTION_DETAILS, Uri.parse("package:${ctx.packageName}")).withServiceExtras(ctx)
        else
            Intent().setComponent(ComponentName("com.android.settings",
                "com.android.settings.Settings\$AccessibilitySettingsActivity")).withServiceExtras(ctx)

    fun attempts(ctx: Context): List<Pair<String, Intent>> {
        val list = mutableListOf<Pair<String, Intent>>()
        if (Build.VERSION.SDK_INT >= 31) {
            list += "详情action+data+组件extra" to
                Intent(ACTION_DETAILS, Uri.parse("package:${ctx.packageName}")).withServiceExtras(ctx)
            list += "详情action+组件extra" to Intent(ACTION_DETAILS).withServiceExtras(ctx)
            list += "详情action+data" to
                Intent(ACTION_DETAILS, Uri.parse("package:${ctx.packageName}"))
        }
        list += "显式AccessibilityDetailsSettingsActivity" to Intent().setComponent(
            ComponentName("com.android.settings",
                "com.android.settings.Settings\$AccessibilityDetailsSettingsActivity")).withServiceExtras(ctx)
        list += "显式AccessibilitySettingsActivity+定位" to Intent().setComponent(
            ComponentName("com.android.settings",
                "com.android.settings.Settings\$AccessibilitySettingsActivity")).withServiceExtras(ctx)
        list += "无障碍action+定位" to Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS).withServiceExtras(ctx)
        list += "无障碍列表页" to Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS)
        return list
    }

    /** 依次尝试直达详情，每步结果写诊断日志；全部失败返回 false（调用方再退系统设置首页）。 */
    fun open(ctx: Context): Boolean {
        Diag.log("[权限] 无障碍详情跳转开始 SDK=${Build.VERSION.SDK_INT} 组件=${serviceComponent(ctx).flattenToShortString()}")
        for ((name, intent) in attempts(ctx)) {
            if (ctx !is android.app.Activity) intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            try {
                ctx.startActivity(intent)
                Diag.log("[权限] 无障碍跳转走：$name（已打开，是否详情页以画面为准）")
                return true
            } catch (e: Exception) {
                Diag.log("[权限] 无障碍跳转失败：$name ${e.javaClass.simpleName}: ${e.message}")
            }
        }
        return false
    }
}
