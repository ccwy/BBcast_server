package com.bbcast.tv

import android.content.ComponentName
import android.content.Context
import android.content.Intent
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
            // AOSP SettingsPreferenceFragment 只读 fragment 参数包
            // 内的 fragment_args_key 单项高亮。旧版（SDK≤28）实测
            // 主页点击高亮五项，只留包内单份参数恢复单项定位；
            // SDK≥29 双份参数已实测正常，零改动
            if (!UsbDebugEnablePolicy.legacy(Build.VERSION.SDK_INT)) {
                putExtra(EXTRA_FRAGMENT_ARG_KEY, key)
            }
            putExtra(EXTRA_SHOW_FRAGMENT_ARGS, args)
        }
    }

    /**
     * 打开开发者选项并高亮指定项，与主页 USB 调试按钮同一触发。
     * 主页按钮是 Activity 上下文；一键授权在无障碍服务上下文里
     * 重发高亮跳转，服务 startActivity 必须带 NEW_TASK，否则抛
     * AndroidRuntimeException。旧代码只在回退的普通打开里加
     * NEW_TASK 且丢掉高亮 extras，服务触发必然落开发者选项
     * 顶部、高亮失效（实测滑动过去识别不到 USB 行）。两种
     * 上下文都带同一高亮 extras，回退也不剥离定位参数。
     */
    fun open(ctx: Context, key: String): Boolean {
        com.bbcast.tv.calculator.CalcRouter.expectSystemPage()
        fun launch(i: Intent): Boolean = runCatching {
            if (ctx !is android.app.Activity) i.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            ctx.startActivity(i)
            true
        }.onFailure {
            Diag.log("[ADB] 打开开发者选项高亮定位失败 key=$key " +
                "ctx=${ctx.javaClass.simpleName} ${it.javaClass.simpleName}: ${it.message}")
        }.getOrDefault(false)
        if (launch(intent(key))) return true
        // 高亮 intent 被拒时仍带定位参数普通打开，不退无高亮首页
        return launch(intent(key))
    }

    fun developmentEnabled(ctx: Context): Boolean = runCatching {
        Settings.Global.getInt(ctx.contentResolver,
            Settings.Global.DEVELOPMENT_SETTINGS_ENABLED, 0) == 1
    }.getOrDefault(false)

    fun openUsbDebugging(ctx: Context): Boolean = open(ctx, KEY_USB_DEBUGGING)

    /**
     * 普通打开开发者选项，不带高亮定位 extras，落页面顶部。
     * 只供旧版（SDK≤28）无障碍开启 USB 调试先行几何识别：
     * 关于页刚开开发者模式时高亮快照位置滚动实测滑到最
     * 底部（见 UsbDebugEnablePolicy）。新版/主页按钮仍走
     * 高亮定位，不改。
     */
    fun openUsbDebuggingPlain(ctx: Context): Boolean {
        com.bbcast.tv.calculator.CalcRouter.expectSystemPage()
        return runCatching {
            val i = Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS)
            if (ctx !is android.app.Activity) i.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            ctx.startActivity(i)
            true
        }.onFailure {
            Diag.log("[ADB] 普通打开开发者选项失败 " +
                "ctx=${ctx.javaClass.simpleName} ${it.javaClass.simpleName}: ${it.message}")
        }.getOrDefault(false)
    }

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

    private fun serviceComponent(ctx: Context) = ComponentName(ctx, BbAccessibilityService::class.java)

    private fun Intent.withServiceExtras(ctx: Context): Intent {
        val comp = serviceComponent(ctx)
        val short = comp.flattenToString()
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

    /**
     * 日志证据：详情 action 被 OPEN_ACCESSIBILITY_DETAILS_SETTINGS 权限拒绝
     * （SecurityException），第三方应用无法直达无障碍详情页，系统限制。
     * 只保留无障碍列表+高亮定位本服务（fragment_args_key），用户点一下进详情开关。
     */
    fun explicitIntent(ctx: Context): Intent =
        Intent().setComponent(ComponentName("com.android.settings",
            "com.android.settings.Settings\$AccessibilitySettingsActivity")).withServiceExtras(ctx)

    /** 是否打开无障碍设置的 intent（显式组件或列表 action），供手动关判定窗识别入口 */
    fun isAccessibilityIntent(intent: Intent): Boolean =
        intent.action == Settings.ACTION_ACCESSIBILITY_SETTINGS ||
            intent.component?.className == "com.android.settings.Settings\$AccessibilitySettingsActivity"

    fun attempts(ctx: Context): List<Pair<String, Intent>> = listOf(
        "显式AccessibilitySettingsActivity+高亮定位" to explicitIntent(ctx),
        "无障碍action+高亮定位" to Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS).withServiceExtras(ctx),
        "无障碍列表页" to Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS),
    )

    /** 依次尝试直达详情，每步结果写诊断日志；全部失败返回 false（调用方再退系统设置首页）。 */
    fun open(ctx: Context): Boolean {
        Diag.log("[权限] 打开无障碍列表并高亮定位本服务（系统限制：详情页需系统权限，第三方无法直达）SDK=${Build.VERSION.SDK_INT} 组件=${serviceComponent(ctx).flattenToString()}")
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
