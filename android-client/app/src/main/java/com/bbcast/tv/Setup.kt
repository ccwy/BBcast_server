package com.bbcast.tv

import android.Manifest
import android.accessibilityservice.AccessibilityServiceInfo
import android.app.Activity
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.SystemClock
import android.provider.Settings
import android.view.Gravity
import android.view.View
import android.view.accessibility.AccessibilityManager
import android.view.inputmethod.InputMethodManager
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import kotlin.concurrent.thread

/**
 * 首次引导的前四步：默认输入法、无障碍、安装应用、定位。设置页的“输入法”就是第一步。
 * 每步：做什么用、现在的状态、去设置的按钮；这台电视没有对应设置页时，显示电脑上执行的 ADB 命令。
 * 本机调试已打开时，输入法和无障碍多一个“用 ADB 一键设置”（有的电视里开关用遥控器拨不动）。
 */
object Setup {
    class Step(
        val title: Int,
        val note: Int,
        val icon: Int,
        val colors: IntArray,
        val done: (Context) -> Boolean,
        /** 状态行：已设好 / 还差什么 */
        val state: (Context) -> String,
        /** 去设置的按钮和它打开的设置页 */
        val settings: Pair<Int, (Context) -> Intent>?,
        /** 其他按钮，只在没设好时显示；第三项决定按钮出不出现 */
        val extra: List<Triple<Int, (Activity) -> Unit, (Context) -> Boolean>>,
        /** 没有设置页时给出的 ADB 命令 */
        val adb: String,
    )

    fun imeName(ctx: Context): String {
        val id = Settings.Secure.getString(ctx.contentResolver, Settings.Secure.DEFAULT_INPUT_METHOD) ?: ""
        return ctx.getSystemService(InputMethodManager::class.java).inputMethodList
            .firstOrNull { it.id == id }?.loadLabel(ctx.packageManager)?.toString() ?: ctx.getString(R.string.none)
    }

    fun imeIsOurs(ctx: Context) = ComponentName.unflattenFromString(
        Settings.Secure.getString(ctx.contentResolver, Settings.Secure.DEFAULT_INPUT_METHOD) ?: "",
    )?.packageName == ctx.packageName

    fun imeEnabled(ctx: Context) =
        ctx.getSystemService(InputMethodManager::class.java).enabledInputMethodList.any { it.packageName == ctx.packageName }

    /** 系统设置里是否已勾选 BB Cast 无障碍服务（按组件名精确匹配） */
    fun accessibilitySettingOn(ctx: Context): Boolean {
        val me = ComponentName(ctx, BbAccessibilityService::class.java)
        val raw = Settings.Secure.getString(ctx.contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES)
        val on = raw != null && raw.split(':').any { ComponentName.unflattenFromString(it) == me }
        if (!on) settingUnboundSince = 0L
        return on
    }

    @Volatile private var settingUnboundSince = 0L

    fun noteAccessibilityBound() { settingUnboundSince = 0L }

    fun noteAccessibilityUnbound() { settingUnboundSince = SystemClock.elapsedRealtime() }

    /** 系统已绑定本无障碍服务，且未处于系统 Crashed services 隔离态 */
    fun accessibilityServiceActive(ctx: Context): Boolean {
        if (BbAccessibilityService.instance == null) return false
        val me = ComponentName(ctx, BbAccessibilityService::class.java)
        return try {
            ctx.getSystemService(AccessibilityManager::class.java)
                .getEnabledAccessibilityServiceList(AccessibilityServiceInfo.FEEDBACK_ALL_MASK)
                .any { info ->
                    val si = info.resolveInfo?.serviceInfo ?: return@any false
                    ComponentName(si.packageName, si.name) == me
                }
        } catch (e: Exception) {
            Diag.log("读取无障碍服务状态失败：${e.javaClass.simpleName}")
            false
        }
    }

    /**
     * 系统设置显示已开启，但服务连续 5 秒仍未处于正常激活态（进程异常退出后被系统记入 Crashed services）。
     * 5 秒宽限期兼顾开机启动、刚打开开关与 uiautomator dump 临时解绑，避免界面闪烁。
     */
    fun accessibilityCrashed(ctx: Context): Boolean {
        if (!accessibilitySettingOn(ctx) || AgentService.restoringAccessibility) return false
        if (accessibilityServiceActive(ctx)) {
            settingUnboundSince = 0L
            return false
        }
        val now = SystemClock.elapsedRealtime()
        val since = settingUnboundSince
        if (since == 0L) {
            settingUnboundSince = now
            return false
        }
        return now - since >= 5000L
    }

    /** 无障碍服务实际可用 */
    fun accessibilityOn(ctx: Context): Boolean = accessibilitySettingOn(ctx) && !accessibilityCrashed(ctx)

    private fun adbOn(ctx: Context) = Settings.Global.getInt(ctx.contentResolver, Settings.Global.ADB_ENABLED, 0) == 1

    /** 用本机 ADB 执行，结果用提示条告诉用户；成功与否最终以状态行为准（每秒刷新） */
    private fun viaAdb(act: Activity, whatRes: Int, run: (Context) -> Unit) {
        val what = act.getString(whatRes)
        Toast.makeText(act, act.getString(R.string.adb_running, what), Toast.LENGTH_LONG).show()
        thread {
            val result = try { run(act); act.getString(R.string.adb_done) } catch (e: Exception) { act.getString(R.string.adb_failed, e.toString()) }
            Diag.result("ADB $what", result)
            act.runOnUiThread { Toast.makeText(act, act.getString(R.string.adb_result, what, result), Toast.LENGTH_LONG).show() }
        }
    }

    val ime = Step(
        R.string.g_ime_title,
        R.string.g_ime_note,
        R.drawable.ic_kb, Ui.GRAY,
        ::imeIsOurs,
        { ctx ->
            when {
                imeIsOurs(ctx) -> ctx.getString(R.string.g_done_set)
                imeEnabled(ctx) -> ctx.getString(R.string.g_ime_enabled_not_default, imeName(ctx))
                else -> ctx.getString(R.string.g_ime_not_enabled, imeName(ctx))
            }
        },
        R.string.g_open_kb_settings to { _ -> Intent(Settings.ACTION_INPUT_METHOD_SETTINGS) },
        listOf(
            Triple(R.string.g_pick_ime, { act -> act.getSystemService(InputMethodManager::class.java).showInputMethodPicker() }, ::imeEnabled),
            Triple(R.string.g_adb_set, { act -> viaAdb(act, R.string.g_adb_set_what) { Adb.enableIme(it) } }, ::adbOn),
        ),
        "adb shell ime enable com.bbcast.tv/.BbIme && adb shell ime set com.bbcast.tv/.BbIme",
    )

    private val steps = listOf(
        ime,
        Step(
            R.string.g_a11y_title,
            R.string.g_a11y_note,
            R.drawable.ic_access, Ui.TEAL,
            ::accessibilityOn,
            { ctx -> ctx.getString(when { accessibilityOn(ctx) -> R.string.g_on; accessibilityCrashed(ctx) -> R.string.chk_a11y_crashed; else -> R.string.g_not_on }) },
            R.string.g_open_a11y_settings to { _ -> Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS) },
            listOf(Triple(R.string.g_adb_on, { act -> viaAdb(act, R.string.g_adb_on_what) { Adb.enableAccessibility(it) } }, ::adbOn)),
            "adb shell settings put secure enabled_accessibility_services com.bbcast.tv/.BbAccessibilityService && adb shell settings put secure accessibility_enabled 1",
        ),
        Step(
            R.string.g_install_title,
            R.string.g_install_note,
            R.drawable.ic_download, Ui.BLUE,
            { it.packageManager.canRequestPackageInstalls() },
            { ctx -> ctx.getString(if (ctx.packageManager.canRequestPackageInstalls()) R.string.g_allowed else R.string.g_not_allowed) },
            R.string.g_open_settings to { ctx -> Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:${ctx.packageName}")) },
            emptyList(),
            "adb shell appops set com.bbcast.tv REQUEST_INSTALL_PACKAGES allow",
        ),
        Step(
            R.string.g_wifi_title,
            R.string.g_wifi_note,
            R.drawable.ic_wifi, Ui.GREEN,
            ::locationGranted,
            { ctx -> ctx.getString(if (locationGranted(ctx)) R.string.g_allowed else R.string.g_not_allowed) },
            null,
            listOf(Triple(R.string.g_allow, { act -> act.requestPermissions(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION), 1) }, { true })),
            "adb shell pm grant com.bbcast.tv android.permission.ACCESS_FINE_LOCATION",
        ),
    )

    /** 引导的全部步骤数：前四步 + 遥控方式 */
    val count = steps.size + 1

    fun step(i: Int) = steps[i]

    private fun locationGranted(ctx: Context) =
        ctx.checkSelfPermission(Manifest.permission.ACCESS_FINE_LOCATION) == PackageManager.PERMISSION_GRANTED

    /** 一步的界面：图标、标题、说明、状态行、按钮、（没有设置页时）ADB 命令。状态由所在界面每秒调用 render 刷新 */
    class StepView(private val act: Activity, parent: LinearLayout, private val step: Step) {
        private val status = RemotePane.statusView(act)
        private val extras: List<Pair<TextView, (Context) -> Boolean>>
        private var lastDone: Boolean? = null

        init {
            val head = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER_VERTICAL }
            head.addView(ImageView(act).apply {
                setImageResource(step.icon)
                background = Ui.square(act, step.colors, 12f)
                setPadding(Ui.dp(act, 10f), Ui.dp(act, 10f), Ui.dp(act, 10f), Ui.dp(act, 10f))
            }, LinearLayout.LayoutParams(Ui.dp(act, 44f), Ui.dp(act, 44f)))
            head.addView(status, Ui.wrap(act, start = 14f))
            parent.addView(head, Ui.wrap(act, top = 15f))
            parent.addView(Ui.text(act, act.getString(step.note), 12f, 0xFFC7C7CC.toInt()), Ui.wrap(act, top = 12f))
            // 不裁子控件：获得焦点的按钮放大 4%，第一个按钮贴着左边，会被裁掉一截
            val buttons = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; clipChildren = false }
            // 设置页在不在由系统决定（部分电视盒子没有），找不到时不放按钮，改为给出 ADB 命令
            val intent = step.settings?.second?.invoke(act)
            val settings = if (intent != null && intent.resolveActivity(act.packageManager) != null) {
                Ui.button(act, act.getString(step.settings.first)) {
                    Diag.log("[引导] 打开设置：${act.getString(step.title)}")
                    act.startActivity(intent)
                }.also { buttons.addView(it) }
            } else null
            extras = step.extra.map { (label, run, show) ->
                Ui.button(act, act.getString(label)) { run(act) }.also { buttons.addView(it, Ui.wrap(act, start = if (buttons.childCount > 0) 10f else 0f)) } to show
            }
            parent.addView(buttons, Ui.wrap(act, top = 15f))
            if (step.settings != null && settings == null) {
                parent.addView(Ui.text(act, act.getString(R.string.g_no_settings_page, step.adb), 11f, 0xFF8E8E93.toInt()), Ui.wrap(act, top = 12f))
            }
        }

        /** 只在状态变了时改界面：每秒都重设会让界面一直在重绘（uiautomator 等不到空闲，模拟器实测） */
        fun render() {
            val done = step.done(act)
            if (lastDone != null && lastDone != done) {
                Diag.log("[引导] ${act.getString(step.title)} " + if (done) "已完成" else "已失效")
            }
            lastDone = done
            val state = step.state(act)
            if (state == status.text.toString()) return
            status.text = state
            Ui.setLeading(status, Ui.dot(if (done) Ui.DOT_OK else Ui.DOT_WARN), 7f)
            for ((b, show) in extras) b.visibility = if (!done && show(act)) View.VISIBLE else View.GONE
        }
    }
}
