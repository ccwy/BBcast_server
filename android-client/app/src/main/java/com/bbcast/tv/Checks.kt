package com.bbcast.tv

import android.Manifest
import android.app.ActivityManager
import android.app.UiModeManager
import android.content.res.Configuration
import android.os.StatFs
import java.io.IOException
import java.net.InetSocketAddress
import java.net.Socket
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Debug
import android.os.Process
import android.os.SystemClock
import android.provider.Settings
import android.view.inputmethod.InputMethodManager
import org.json.JSONArray
import org.json.JSONObject

/**
 * 自检。用户关心的是“推送、输入、遥控、截屏能不能用”（features），权限和通道是背后的原因（run，作为详情）。
 * fix 是能修复这一项的系统设置页。
 */
object Checks {
    enum class State { OK, WARN, BAD, INFO }

    data class Item(val name: String, val state: State, val note: String = "", val fix: Intent? = null)

    data class Group(val title: String, val items: List<Item>)

    /** id 不随语言变（push、input、remote、shot），网页按 id 找功能 */
    data class Feature(val id: String, val name: String, val icon: Int, val colors: IntArray, val state: State, val note: String, val fix: Intent?)

    /** 一次检测用到的系统状态，功能和详情都从这里推出 */
    private class Facts(ctx: Context) {
        val pkg: String = ctx.packageName
        val accessibilityCrashed = Setup.accessibilityCrashed(ctx)
        val accessibilityOn = Setup.accessibilityOn(ctx)
        val canInstall = Perms.installGranted(ctx)
        val location = ctx.checkSelfPermission(Manifest.permission.ACCESS_FINE_LOCATION) == PackageManager.PERMISSION_GRANTED
        val serverOk = AgentService.startError == null

        val accessibilityFix = AccessibilitySettingsDetail.explicitIntent(ctx)
        val installFix = Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$pkg"))
        val remoteFix = SettingsActivity.page(ctx, SettingsActivity.Page.REMOTE)
    }

    /** 四项核心功能在本机能否使用；不能用时写出缺什么，并给出去修复的设置页。文字按 ctx 的语言（网页用网页的语言） */
    fun features(ctx: Context): List<Feature> {
        val f = Facts(ctx)
        fun s(id: Int) = ctx.getString(id)
        fun feature(id: String, name: Int, icon: Int, colors: IntArray, missing: List<Pair<String, Intent?>>, partial: Boolean = false) =
            when {
                !f.serverOk -> Feature(id, s(name), icon, colors, State.BAD, s(R.string.feat_server_down), null)
                missing.isEmpty() -> Feature(id, s(name), icon, colors, State.OK, s(R.string.feat_ok), null)
                else -> Feature(id, s(name), icon, colors, if (partial) State.WARN else State.BAD, missing.first().first, missing.first().second)
            }

        val a11yCrashedNote = if (f.accessibilityCrashed) s(R.string.chk_a11y_crashed) else null
        val push = listOfNotNull(
            if (f.canInstall) null else s(R.string.need_install) to f.installFix,
            // 推送前要在设备上弹出“是否接收”，靠无障碍浮层
            if (f.accessibilityOn) null else (a11yCrashedNote ?: s(R.string.need_a11y_confirm)) to f.accessibilityFix,
        )
        // 远程输入走无障碍节点写文本（ACTION_SET_TEXT），不再要求 BB Cast 是输入法
        val input = listOfNotNull(if (f.accessibilityOn) null else (a11yCrashedNote ?: s(R.string.need_a11y)) to f.accessibilityFix)
        // 方向键、OK：标准模式走无障碍（Android 13+ 全局动作、更早的焦点导航），增强模式走 IP 控制或 ADB；返回、主页都走无障碍。
        // 增强模式连不上时方向键全部失效，算不可用
        val error = Remote.error
        val adbControl = Adb.isAuthorized(ctx)
        val enhancedDown = Remote.mode() != Remote.Mode.STANDARD && !Remote.connecting && error != null
        val remote = listOfNotNull(
            when {
                Remote.connecting -> s(R.string.remote_connecting) to f.remoteFix
                enhancedDown -> Msg(R.string.remote_down, error).text(ctx) to f.remoteFix
                else -> null
            },
            if (f.accessibilityOn || adbControl) null else (a11yCrashedNote ?: s(R.string.need_a11y_back_home)) to f.accessibilityFix,
        )
        val adbShot = Adb.available(ctx)
        val shot = when {
            // Android 10 及以下没有无障碍截屏 API：无障碍已开走授权+投影截帧，ADB 可用亦能看屏
            Build.VERSION.SDK_INT < 30 && (f.accessibilityOn || ScreenCaptureService.running || adbShot) -> emptyList()
            Build.VERSION.SDK_INT < 30 -> listOf(s(R.string.need_android11) to f.remoteFix)
            f.accessibilityOn -> emptyList()
            adbShot -> emptyList()
            else -> listOf((a11yCrashedNote ?: s(R.string.need_a11y)) to f.accessibilityFix)
        }
        return listOf(
            feature("push", R.string.feat_push, R.drawable.ic_download, Ui.BLUE, push),
            feature("input", R.string.feat_input, R.drawable.ic_kb, Ui.GRAY, input),
            feature("remote", R.string.feat_remote, R.drawable.ic_remote, Ui.INDIGO, remote, partial = remote.size == 1 && !enhancedDown),
            feature("shot", R.string.feat_shot, R.drawable.ic_screenshot, Ui.TEAL, shot),
        )
    }

    private var lastCpuMs = 0L
    private var lastWallMs = 0L

    fun run(ctx: Context): List<Group> {
        val f = Facts(ctx)
        fun s(id: Int) = ctx.getString(id)
        val accessibilityOn = f.accessibilityOn
        val accessibilityFix = f.accessibilityFix
        fun needsAccessibility(name: Int) =
            if (accessibilityOn) Item(s(name), State.OK) else Item(s(name), State.BAD, s(R.string.chk_needs_a11y), accessibilityFix)

        // 正常时也写明每项权限用来做什么（用户问过“定位是干什么的”）
        val a11y = s(R.string.chk_a11y)
        val install = s(R.string.chk_install)
        val location = s(R.string.chk_location)
        val port = ctx.getString(R.string.chk_port, Net.PORT)
        val permissions = listOf(
            when {
                accessibilityOn -> Item(a11y, State.OK, s(R.string.chk_a11y_ok))
                f.accessibilityCrashed -> Item(a11y, State.BAD, s(R.string.chk_a11y_crashed), accessibilityFix)
                else -> Item(a11y, State.BAD, s(R.string.chk_not_on), accessibilityFix)
            },
            if (f.canInstall) Item(install, State.OK, s(R.string.chk_install_ok)) else Item(install, State.BAD, s(R.string.chk_not_allowed), f.installFix),
            if (f.location) Item(location, State.OK, s(R.string.chk_location_ok))
            else Item(location, State.WARN, s(R.string.chk_location_no), Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${f.pkg}"))),
            if (f.serverOk) Item(port, State.OK, s(R.string.chk_port_ok)) else Item(port, State.BAD, s(R.string.chk_port_busy)),
        )

        val adbShot = Adb.available(ctx)
        val adbStatus = Adb.status(ctx)
        // 增强模式正在用的通道显示连接状态；没在用的只作说明
        fun enhanced(name: String, mode: Remote.Mode, idle: Item): Item {
            val error = Remote.error
            return when {
                Remote.mode() != mode -> idle
                Remote.connecting -> Item(name, State.WARN, s(R.string.chk_connecting), f.remoteFix)
                error != null -> Item(name, State.BAD, error.text(ctx), f.remoteFix)
                else -> Item(name, State.OK, s(R.string.chk_enhanced_ok))
            }
        }
        val ircc = s(R.string.mode_ircc)
        val touch = when {
            Remote.mode() == Remote.Mode.ADB && Remote.connecting -> Item(s(R.string.chk_touch), State.WARN, s(R.string.chk_connecting), f.remoteFix)
            Remote.mode() == Remote.Mode.ADB && Remote.error != null -> Item(s(R.string.chk_touch), State.BAD, Remote.error!!.text(ctx), f.remoteFix)
            Remote.mode() == Remote.Mode.ADB -> Item(s(R.string.chk_touch), State.OK, s(R.string.chk_touch_hid))
            !accessibilityOn && Adb.isAuthorized(ctx) -> Item(s(R.string.chk_touch), State.OK, s(R.string.chk_touch_hid))
            !accessibilityOn -> Item(s(R.string.chk_touch), State.BAD, s(R.string.chk_needs_a11y), accessibilityFix)
            else -> Item(s(R.string.chk_touch), State.OK, s(R.string.chk_touch_a11y))
        }
        val channels = listOf(
            needsAccessibility(R.string.chk_global),
            if (Build.VERSION.SDK_INT < 33) Item(s(R.string.chk_a11y_dpad), State.BAD, s(R.string.chk_needs_a13)) else needsAccessibility(R.string.chk_a11y_dpad),
            needsAccessibility(R.string.chk_focus_nav),
            touch,
            enhanced(ircc, Remote.Mode.IRCC, Item(ircc, State.INFO, s(if (Remote.sony) R.string.chk_unused else R.string.chk_sony_only))),
            enhanced("ADB", Remote.Mode.ADB,
                Item("ADB", if (adbStatus.auth == Adb.Auth.AUTHORIZED) State.OK else State.INFO, s(adbStatus.detail))),
        )

        // 上次崩溃只作信息展示，3 天后自动隐藏；堆栈仍保留在导出诊断里
        val crash = Diag.lastCrash()
        val crashRecent = crash.isNotEmpty() && System.currentTimeMillis() - Diag.lastCrashTime() < 3 * 86_400_000L
        val others = listOfNotNull(
            when {
                Build.VERSION.SDK_INT < 30 && (accessibilityOn || ScreenCaptureService.running) ->
                    Item(s(R.string.chk_shot), State.OK)
                Build.VERSION.SDK_INT < 30 && adbShot -> Item(s(R.string.chk_shot), State.OK, s(R.string.chk_shot_adb))
                Build.VERSION.SDK_INT < 30 -> Item(s(R.string.chk_shot), State.BAD, s(R.string.chk_needs_a11), accessibilityFix)
                accessibilityOn -> Item(s(R.string.chk_shot), State.OK)
                adbShot -> Item(s(R.string.chk_shot), State.OK, s(R.string.chk_shot_adb))
                else -> Item(s(R.string.chk_shot), State.BAD, s(R.string.chk_needs_a11y), accessibilityFix)
            },
            needsAccessibility(R.string.chk_bg_confirm),
            if (crashRecent) Item(s(R.string.chk_last_crash), State.INFO,
                ctx.getString(R.string.chk_crash_note, crash.lineSequence().first().substringBefore(" 线程"))) else null,
        )

        // CPU 占用：两次检测之间本进程用掉的 CPU 时间 ÷ 经过的时间 ÷ 核数
        val cpuMs = Process.getElapsedCpuTime()
        val wallMs = SystemClock.elapsedRealtime()
        val cpu = if (lastWallMs == 0L) "—" else
            "%.1f%%".format((cpuMs - lastCpuMs) * 100.0 / (wallMs - lastWallMs) / Runtime.getRuntime().availableProcessors())
        lastCpuMs = cpuMs
        lastWallMs = wallMs
        val resources = listOf(
            // 统计 BB Cast 自身进程占用
            Item(s(R.string.chk_mem), State.INFO, "${Debug.getPss() / 1024} MB"),
            Item(s(R.string.chk_cpu), State.INFO, cpu),
            Item(s(R.string.chk_clients), State.INFO, ctx.getString(R.string.chk_clients_n, Clients.count)),
        )

        return listOf(
            Group(s(R.string.grp_permissions), permissions),
            Group(s(R.string.grp_channels), channels),
            Group(s(R.string.grp_others), others),
            Group(s(R.string.grp_resources), resources),
        )
    }

    /** 安装包签名证书 SHA-256 的前 8 字节，放在导出诊断里便于核对安装包签名 */
    private fun signature(ctx: Context): String {
        // signingInfo 是 API28，低版本走旧 GET_SIGNATURES
        val cert = if (android.os.Build.VERSION.SDK_INT >= 28) {
            ctx.packageManager.getPackageInfo(ctx.packageName, PackageManager.GET_SIGNING_CERTIFICATES)
                .signingInfo!!.apkContentsSigners[0].toByteArray()
        } else {
            @Suppress("DEPRECATION")
            ctx.packageManager.getPackageInfo(ctx.packageName, PackageManager.GET_SIGNATURES)
                .signatures!![0].toByteArray()
        }
        return java.security.MessageDigest.getInstance("SHA-256").digest(cert).take(8).joinToString(":") { "%02X".format(it) }
    }

    // ---------- 诊断里的设备和设置信息：供提交 issue 时定位机型与系统环境 ----------

    private fun device(ctx: Context): JSONObject {
        val dm = ctx.resources.displayMetrics
        val mem = ActivityManager.MemoryInfo().also { ctx.getSystemService(ActivityManager::class.java).getMemoryInfo(it) }
        return JSONObject()
            .put("brand", Build.BRAND).put("manufacturer", Build.MANUFACTURER).put("model", Build.MODEL)
            .put("device", Build.DEVICE).put("product", Build.PRODUCT).put("hardware", Build.HARDWARE)
            .put("fingerprint", Build.FINGERPRINT)
            .put("android", Build.VERSION.RELEASE).put("sdk", Build.VERSION.SDK_INT).put("securityPatch", Build.VERSION.SECURITY_PATCH)
            .put("abis", JSONArray(Build.SUPPORTED_ABIS))
            .put("tv", ctx.getSystemService(UiModeManager::class.java).currentModeType == Configuration.UI_MODE_TYPE_TELEVISION)
            .put("screen", "${dm.widthPixels}×${dm.heightPixels} · ${dm.densityDpi} dpi")
            .put("ramMB", mem.totalMem / 1048576)
            .put("storageFreeMB", StatFs(ctx.filesDir.path).availableBytes / 1048576)
    }

    private fun system(ctx: Context): JSONObject {
        val cr = ctx.contentResolver
        val imm = ctx.getSystemService(InputMethodManager::class.java)
        // 本机调试端口有没有在监听：手机类设备默认不开（增强模式 · ADB 调试连不上的常见原因）
        val adbPort = try {
            Socket().use { it.connect(InetSocketAddress("127.0.0.1", 5555), 300) }
            true
        } catch (e: IOException) {
            false
        }
        val home = ctx.packageManager.resolveActivity(Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_HOME), 0)
        // 引导里每个“去设置”的系统页在这台设备上是否存在
        val pages = JSONObject()
        for (i in 0 until Setup.count - 1) {
            val step = Setup.step(i)
            val intent = step.settings?.second?.invoke(ctx) ?: continue
            pages.put(Lang.log(step.title), intent.resolveActivity(ctx.packageManager) != null)
        }
        return JSONObject()
            .put("defaultIme", Settings.Secure.getString(cr, Settings.Secure.DEFAULT_INPUT_METHOD) ?: "")
            .put("enabledImes", JSONArray(imm.enabledInputMethodList.map { it.id }))
            .put("accessibilityServices", Settings.Secure.getString(cr, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES) ?: "")
            .put("accessibilityBound", Setup.accessibilityServiceActive(ctx))
            .put("usbDebugging", Settings.Global.getInt(cr, Settings.Global.ADB_ENABLED, 0) == 1)
            .put("adbPort5555", adbPort)
            // 关掉后，系统认为连接了实体键盘时虚拟键盘不弹出
            .put("showImeWithHardKeyboard", Settings.Secure.getInt(cr, "show_ime_with_hard_keyboard", 0) == 1)
            .put("highTextContrast", Settings.Secure.getInt(cr, "high_text_contrast_enabled", 0) == 1)
            .put("launcher", home?.activityInfo?.packageName ?: "")
            .put("settingsPages", pages)
            // 设备的系统语言（导出时 ctx 被换成了中文，不能用它）；按应用设置的语言另记
            .put("locale", Lang.systemLocale(android.content.res.Resources.getSystem().configuration).toLanguageTag())
            // 按应用设置语言是安卓 13 才有的
            .put("appLocale", if (Build.VERSION.SDK_INT >= 33) ctx.getSystemService(android.app.LocaleManager::class.java).applicationLocales.toLanguageTags() else "")
    }

    private fun app(ctx: Context): JSONObject {
        val f = Facts(ctx)
        val info = ctx.packageManager.getPackageInfo(ctx.packageName, 0)
        // 不含 IP 控制密钥
        return JSONObject()
            .put("version", info.versionName).put("versionCode", if (android.os.Build.VERSION.SDK_INT >= 28) info.longVersionCode else info.versionCode.toLong())
            .put("remoteMode", Remote.mode().name).put("remoteConnecting", Remote.connecting)
            .put("remoteError", Remote.error?.let { Lang.log(it) } ?: "")
            .put("accessibility", f.accessibilityOn)
            .put("canInstall", f.canInstall).put("location", f.location)
            .put("authorizedDevices", Auth.devices().size).put("connectedPages", Clients.count)
            .put("guided", !GuideActivity.needed(ctx))
    }

    /** 导出诊断（/api/diag）：在序列化前对日志、详情和错误文字去掉隐私，避免转义绕过或误伤 JSON 键名与设备型号 */
    fun export(ctx: Context): String {
        val names = Privacy.seenNames() + listOfNotNull(TvState.tvName(ctx), Net.ssid(ctx)) +
            Auth.devices().map { it.name } + Clients.names()
        // 和日志一样用简体中文（Lang.log）：读的是开发者
        val o = json(Lang.ctx(ctx, "zh-CN"))
        Privacy.scrubDiagnostics(o, names)
        return o.toString(2)
    }

    /** 自动化测试脚本和导出诊断用：检测结果、各项实测结果、运行日志、上次崩溃 */
    fun json(ctx: Context): JSONObject = JSONObject()
        .put("version", ctx.packageManager.getPackageInfo(ctx.packageName, 0).versionName)
        .put("signature", signature(ctx))
        .put("device", device(ctx))
        .put("system", system(ctx))
        .put("app", app(ctx))
        .put("features", JSONArray(features(ctx).map { JSONObject().put("id", it.id).put("name", it.name).put("state", it.state.name).put("note", it.note) }))
        .put("checks", JSONArray(run(ctx).flatMap { g ->
            g.items.map {
                val state = when (it.state) { State.OK -> "ok"; State.INFO -> "info"; else -> "no" }
                JSONObject().put("name", "${g.title} · ${it.name}").put("state", state).put("detail", it.note)
            }
        } + Diag.results.toSortedMap().map { (k, v) -> JSONObject().put("name", "实测：$k").put("state", "info").put("detail", v) }))
        .put("log", JSONArray(Diag.recent()))
        .put("keys", JSONArray(Diag.keys()))
        .put("crash", Diag.lastCrash())
}
