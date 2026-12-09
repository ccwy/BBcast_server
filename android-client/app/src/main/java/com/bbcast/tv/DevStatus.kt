package com.bbcast.tv

import android.annotation.SuppressLint
import android.app.ActivityManager
import android.content.Context
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.TrafficStats
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Environment
import android.os.StatFs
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

    fun snapshot(ctx: Context): JSONObject {
        val o = JSONObject()
        put(o, "model", deviceModel())
        put(o, "os", "Android ${Build.VERSION.RELEASE} · SDK ${Build.VERSION.SDK_INT}")
        put(o, "abi", Build.SUPPORTED_ABIS.firstOrNull() ?: "—")
        put(o, "cores", Runtime.getRuntime().availableProcessors())
        put(o, "screen", screen(ctx))
        try { net(ctx, o) } catch (_: Exception) {}
        put(o, "cpu", cpuPercent())
        try { mem(ctx, o) } catch (_: Exception) {}
        try { storage(o) } catch (_: Exception) {}
        return o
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

    private fun cpuPercent(): Int {
        return try {
            val line = File("/proc/stat").useLines { seq ->
                seq.firstOrNull { it.startsWith("cpu ") }
            } ?: return 0
            val nums = line.trim().split(Regex("\\s+")).drop(1).mapNotNull { it.toLongOrNull() }
            if (nums.size < 4) return 0
            val idle = nums[3] + (nums.getOrNull(4) ?: 0L) // idle + iowait
            val total = nums.sum()
            val lt = lastCpuTotal; val li = lastCpuIdle
            lastCpuTotal = total; lastCpuIdle = idle
            if (lt == 0L || total <= lt) return 0
            val dt = total - lt; val di = idle - li
            if (dt <= 0) return 0
            (((dt - di) * 100.0) / dt).toInt().coerceIn(0, 100)
        } catch (_: Exception) { 0 }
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
