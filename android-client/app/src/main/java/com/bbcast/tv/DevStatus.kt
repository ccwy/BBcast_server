package com.bbcast.tv

import android.annotation.SuppressLint
import android.app.ActivityManager
import android.content.Context
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.TrafficStats
import android.net.wifi.WifiManager
import android.os.BatteryManager
import android.os.Build
import android.os.Environment
import android.os.Process
import android.os.StatFs
import android.os.SystemClock
import android.telephony.TelephonyManager
import org.json.JSONObject
import java.io.File
import java.util.Locale

/**
 * 采集客户端设备状态，供网页右侧「设备状态」面板展示：
 *  设备型号 / 系统版本 / 架构核心 / 分辨率、网络(类型/运营商/WiFi/手机号/IMEI/累计流量)、
 *  CPU 使用率 / 内存占用 / 存储占用。
 *
 * 全部字段 best-effort：无权限或机型不支持时给出 "—" 或 "受限"，绝不抛异常影响状态上报。
 * 由 [StatePublisher] 每 ~2s 调用一次 snapshot()，随 `{t:"state", data:{..., dev:{...}}}` 上报。
 */
object DevStatus {
    private var lastCpuTotal = 0L
    private var lastCpuIdle = 0L
    private var lastProcTicks = -1L

    fun snapshot(ctx: Context): JSONObject {
        val o = JSONObject()
        put(o, "model", deviceModel())
        put(o, "os", "Android ${Build.VERSION.RELEASE} · SDK ${Build.VERSION.SDK_INT}")
        put(o, "abi", Build.SUPPORTED_ABIS.firstOrNull() ?: "—")
        put(o, "cores", Runtime.getRuntime().availableProcessors())
        put(o, "screen", screen(ctx))
        put(o, "appVer", appVersion(ctx))
        // 开机自启开关状态：网页「设备状态」面板据此渲染开关
        put(o, "autoStart", AutoStart.enabled(ctx))
        put(o, "serverAddr", ServerConfig.baseUrl(ctx))
        put(o, "addrInput", ServerConfig.addrInputVisible(ctx))
        put(o, "certPick", ServerConfig.certPickVisible(ctx))
        collect("电池") { battery(ctx, o) }
        put(o, "uptime", uptime())
        collect("网络") { net(ctx, o) }
        collect("CPU") { cpuStats(o) }
        collect("内存") { mem(ctx, o) }
        collect("存储") { storage(o) }
        collect("应用占用") { appRes(ctx, o) }
        return o
    }

    /** 已失败的采集项：只在「刚开始失败」和「恢复正常」时各记一条日志，避免每 2s 刷屏 */
    private val failedParts = java.util.Collections.synchronizedSet(HashSet<String>())

    private fun collect(name: String, block: () -> Unit) {
        try {
            block()
            if (failedParts.remove(name)) Diag.log("[设备状态] $name 采集已恢复")
        } catch (e: Exception) {
            if (failedParts.add(name)) Diag.log("[设备状态] $name 采集失败：${e.javaClass.simpleName} ${e.message ?: ""}")
        }
    }

    private fun put(o: JSONObject, key: String, value: Any?) {
        try { if (value != null) o.put(key, value) } catch (_: Exception) {}
    }

    private fun deviceModel(): String {
        val m = Build.MANUFACTURER ?: ""
        val model = Build.MODEL ?: ""
        val brand = m.replaceFirstChar { if (it.isLowerCase()) it.titlecase(Locale.US) else it.toString() }
        return if (model.startsWith(m, ignoreCase = true)) model else (brand + " " + model).trim()
    }

    private fun screen(ctx: Context): String {
        val dm = ctx.resources.displayMetrics
        return "${dm.widthPixels}×${dm.heightPixels} @${dm.densityDpi}dpi"
    }

    @SuppressLint("MissingPermission", "DEPRECATION")
    private fun net(ctx: Context, o: JSONObject) {
        // 网络类型
        var type = "none"
        try {
            val cm = ctx.getSystemService(ConnectivityManager::class.java)
            val caps = cm?.activeNetwork?.let { cm.getNetworkCapabilities(it) }
            type = when {
                caps == null -> "none"
                caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "wifi"
                caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "cell"
                caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "eth"
                else -> "other"
            }
        } catch (_: Exception) {}
        put(o, "netType", type)

        val tm = try { ctx.getSystemService(TelephonyManager::class.java) } catch (_: Exception) { null }
        // 运营商（无需权限）
        var carrier = ""
        try { carrier = tm?.networkOperatorName ?: "" } catch (_: Exception) {}
        put(o, "carrier", carrier.ifBlank { "—" })

        // WiFi SSID（需要已授权的定位权限；Android 8.1+ 还需定位开启，否则返回 <unknown ssid>）
        if (type == "wifi") {
            val ssid = try {
                val wm = ctx.applicationContext.getSystemService(WifiManager::class.java)
                wm?.connectionInfo?.ssid?.removeSurrounding("\"")
            } catch (_: Exception) { null }
            put(o, "wifi", ssid?.takeUnless { it.isBlank() || it == "<unknown ssid>" } ?: "—")
        } else {
            put(o, "wifi", "—")
        }

        // 手机号 / IMEI：需要 READ_PHONE_STATE，且 Android 10+ 普通应用基本拿不到（显示“受限”）
        val phoneGranted = try {
            ctx.checkSelfPermission(android.Manifest.permission.READ_PHONE_STATE) == PackageManager.PERMISSION_GRANTED
        } catch (_: Exception) { false }
        if (phoneGranted) {
            var num = "—"
            try { num = tm?.line1Number?.takeUnless { it.isBlank() } ?: "—" } catch (_: Exception) { num = "受限" }
            put(o, "phone", num)
            var imei = "—"
            try {
                val id = if (Build.VERSION.SDK_INT >= 26) tm?.imei else tm?.deviceId
                imei = if (!id.isNullOrBlank()) id else "受限"
            } catch (_: Exception) { imei = "受限" }
            put(o, "imei", imei)
        } else {
            put(o, "phone", "受限")
            put(o, "imei", "受限")
        }

        // 累计流量（设备开机以来，含所有 App；无需权限）
        try {
            val rx = TrafficStats.getTotalRxBytes()
            val tx = TrafficStats.getTotalTxBytes()
            put(o, "rx", if (rx >= 0) fmtBytes(rx) else "—")
            put(o, "tx", if (tx >= 0) fmtBytes(tx) else "—")
        } catch (_: Exception) {
            put(o, "rx", "—"); put(o, "tx", "—")
        }
    }

    /** 读取设备 CPU 使用率（0-100，全机）与本 App CPU 占比（0-100，占整机 CPU 的百分比） */
    private fun cpuStats(o: JSONObject) {
        val procTicks = readSelfTicks()
        val line = try {
            File("/proc/stat").useLines { seq -> seq.firstOrNull { it.startsWith("cpu ") } }
        } catch (_: Exception) { null }
        if (line == null) { lastProcTicks = procTicks; return }
        val nums = line.trim().split(" ").filter { it.isNotBlank() }.drop(1).mapNotNull { it.toLongOrNull() }
        if (nums.size < 4) { lastProcTicks = procTicks; return }
        val idle = nums[3] + (nums.getOrNull(4) ?: 0L)
        val total = nums.sum()
        val lt = lastCpuTotal; val li = lastCpuIdle; val lp = lastProcTicks
        lastCpuTotal = total; lastCpuIdle = idle; lastProcTicks = procTicks
        if (lt != 0L && total > lt) {
            val dt = total - lt; val di = idle - li
            if (dt > 0) {
                put(o, "cpu", (((dt - di) * 100.0) / dt).toInt().coerceIn(0, 100))
                if (procTicks >= 0 && lp >= 0) {
                    val dp = procTicks - lp
                    if (dp >= 0) put(o, "appCpu", ((dp * 100.0) / dt).toInt().coerceIn(0, 100))
                }
            }
        }
    }

    /** 读取 /proc/self/stat 的 utime+stime（本进程累计 CPU 滴答数） */
    private fun readSelfTicks(): Long {
        return try {
            val s = File("/proc/self/stat").readText()
            val idx = s.lastIndexOf(')')
            if (idx < 0) return -1
            val rest = s.substring(idx + 1).trim().split(" ").filter { it.isNotBlank() }
            val utime = rest.getOrNull(11)?.toLongOrNull() ?: return -1
            val stime = rest.getOrNull(12)?.toLongOrNull() ?: return -1
            utime + stime
        } catch (_: Exception) { -1 }
    }

    /** App 版本：versionName (versionCode) */
    private fun appVersion(ctx: Context): String {
        return try {
            val pi = ctx.packageManager.getPackageInfo(ctx.packageName, 0)
            val vn = pi.versionName ?: "?"
            val vc = if (Build.VERSION.SDK_INT >= 28) pi.longVersionCode else pi.versionCode.toLong()
            "$vn ($vc)"
        } catch (_: Exception) { "?" }
    }

    /** 电量百分比 + 是否充电 */
    private fun battery(ctx: Context, o: JSONObject) {
        val bm = ctx.getSystemService(BatteryManager::class.java) ?: return
        val pct = bm.getIntProperty(BatteryManager.BATTERY_PROPERTY_CAPACITY)
        if (pct in 0..100) put(o, "battPct", pct)
        put(o, "charging", bm.isCharging)
    }

    /** 系统运行时长（自开机，含深睡） */
    private fun uptime(): String {
        val s = SystemClock.elapsedRealtime() / 1000
        val d = s / 86400; val h = (s % 86400) / 3600; val m = (s % 3600) / 60
        val sb = StringBuilder()
        if (d > 0) sb.append(d).append("天")
        if (d > 0 || h > 0) sb.append(h).append("小时")
        sb.append(m).append("分")
        return sb.toString()
    }

    /** 本 App 自身内存占用（PSS） */
    private fun appRes(ctx: Context, o: JSONObject) {
        val am = ctx.getSystemService(ActivityManager::class.java) ?: return
        val mi = am.getProcessMemoryInfo(intArrayOf(Process.myPid())) ?: return
        if (mi.isNotEmpty()) put(o, "appMem", fmtBytes(mi[0].totalPss.toLong() * 1024))
    }

    private fun mem(ctx: Context, o: JSONObject) {
        val am = ctx.getSystemService(ActivityManager::class.java)
        val mi = ActivityManager.MemoryInfo()
        am.getMemoryInfo(mi)
        val used = mi.totalMem - mi.availMem
        put(o, "memUsed", fmtBytes(used))
        put(o, "memTotal", fmtBytes(mi.totalMem))
        put(o, "memPct", if (mi.totalMem > 0) (used * 100 / mi.totalMem).toInt() else 0)
    }

    private fun storage(o: JSONObject) {
        val stat = StatFs(Environment.getDataDirectory().path)
        val total = stat.blockCountLong * stat.blockSizeLong
        val avail = stat.availableBlocksLong * stat.blockSizeLong
        val used = (total - avail).coerceAtLeast(0)
        put(o, "stoUsed", fmtBytes(used))
        put(o, "stoTotal", fmtBytes(total))
        put(o, "stoPct", if (total > 0) (used * 100 / total).toInt() else 0)
    }

    private fun fmtBytes(b: Long): String {
        if (b <= 0) return "0 B"
        val units = arrayOf("B", "KB", "MB", "GB", "TB")
        var v = b.toDouble(); var i = 0
        while (v >= 1024 && i < units.size - 1) { v /= 1024.0; i++ }
        return String.format(Locale.US, if (i == 0) "%.0f %s" else "%.1f %s", v, units[i])
    }
}
