package com.bbcast.tv

import android.annotation.SuppressLint
import android.app.ActivityManager
import android.content.Context
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkRequest
import android.net.NetworkCapabilities
import android.net.TrafficStats
import android.location.LocationManager
import android.net.wifi.WifiInfo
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
 * 由 [StatePublisher] 在按需密集上报时调用一次 snapshot()，随 `{t:"state", data:{..., dev:{...}}}` 上报。
 */
object DevStatus {
    // WiFi 名称缓存：漫游/重连瞬间系统会短暂返回 <unknown ssid>/null，
    // 同一 WiFi 还连着时用上次读到的名称，避免网页上名称一闪一闪地消失。
    private var lastSsid: String? = null
    private var lastBssid: String? = null
    private var lastWifiReason: String? = null
    // API 31+ 拉取式 getNetworkCapabilities 的 transportInfo 里 SSID/BSSID 被系统脱敏，
    // 只有带 FLAG_INCLUDE_LOCATION_INFO 注册的 NetworkCallback 回调里才是真值，缓存下来用。
    @Volatile private var cbSsid: String? = null
    @Volatile private var cbBssid: String? = null
    private var wifiCbRegistered = false
    private var lastCpuTotal = 0L
    private var lastCpuIdle = 0L
    private var lastProcTicks = -1L

    fun snapshot(ctx: Context): JSONObject {
        val o = JSONObject()
        put(o, "name", TvState.tvName(ctx))
        put(o, "deviceId", ServerConfig.deviceId(ctx))
        put(o, "brand", brandName())
        put(o, "model", Build.MODEL ?: "")
        put(o, "os", "Android ${Build.VERSION.RELEASE} · SDK ${Build.VERSION.SDK_INT}")
        put(o, "abi", Build.SUPPORTED_ABIS.firstOrNull() ?: "—")
        put(o, "cores", Runtime.getRuntime().availableProcessors())
        put(o, "screen", screen(ctx))
        put(o, "appVer", appVersion(ctx))
        // 开机自启开关状态：网页「设备状态」面板据此渲染开关
        put(o, "autoStart", AutoStart.enabled(ctx))
        put(o, "watchdogs", Watchdogs.all(ctx))
        put(o, "serverAddr", ServerConfig.baseUrl(ctx))
        put(o, "addrInput", ServerConfig.addrInputVisible(ctx))
        put(o, "certPick", ServerConfig.certPickVisible(ctx))
        put(o, "calcStart", ServerConfig.calcStart(ctx))
        put(o, "calcPassword", ServerConfig.calcPassword(ctx))
        collect("电池") { battery(ctx, o) }
        put(o, "uptime", uptime()); put(o, "uptimeSec", SystemClock.elapsedRealtime() / 1000)
        collect("网络") { net(ctx, o) }
        collect("CPU") { cpuStats(o) }
        collect("内存") { mem(ctx, o) }
        collect("存储") { storage(o) }
        collect("应用占用") { appRes(ctx, o) }
        return o
    }

    /** 已失败的采集项：只在「刚开始失败」和「恢复正常」时各记一条日志，避免每次采集刷屏 */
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

    /** 品牌单独上报（网页拼「品牌 型号」）；型号只报 Build.MODEL 本身，不再品牌+型号混在一起。 */
    private fun brandName(): String {
        val b = (Build.BRAND ?: "").ifBlank { Build.MANUFACTURER ?: "" }
        return b.replaceFirstChar { if (it.isLowerCase()) it.titlecase(Locale.US) else it.toString() }
    }

    private fun screen(ctx: Context): String {
        val dm = ctx.resources.displayMetrics
        return "${dm.widthPixels}×${dm.heightPixels} @${dm.densityDpi}dpi"
    }

    @SuppressLint("MissingPermission", "DEPRECATION")
    private fun net(ctx: Context, o: JSONObject) {
        // 默认网络类型（activeNetwork 是默认路由，WiFi 无网时可能切到移动网络）
        var type = "none"
        var wifiCaps: NetworkCapabilities? = null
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
            // WiFi 名称不能只看默认网络：WiFi 连着但无互联网/待认证时默认路由会切到移动网络，
            // 此前按 type==wifi 才读 SSID，名称就间歇消失。遍历全部网络找 WiFi 传输。
            if (cm != null) {
                for (n in cm.allNetworks) {
                    val c = cm.getNetworkCapabilities(n) ?: continue
                    if (c.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)) { wifiCaps = c; break }
                }
            }
        } catch (_: Exception) {}
        put(o, "netType", type)

        val tm = try { ctx.getSystemService(TelephonyManager::class.java) } catch (_: Exception) { null }
        // 运营商（无需权限）
        var carrier = ""
        try { carrier = tm?.networkOperatorName ?: "" } catch (_: Exception) {}
        put(o, "carrier", carrier.ifBlank { "—" })

        collectWifi(ctx, o, wifiCaps)

        // 手机号 / IMEI：需要 READ_PHONE_STATE，且 Android 10+ 普通应用基本拿不到。
        // 值拿不到时上报状态码，网页按自己的语言显示“受限”，不再把中文写进值里。
        val phoneGranted = try {
            ctx.checkSelfPermission(android.Manifest.permission.READ_PHONE_STATE) == PackageManager.PERMISSION_GRANTED
        } catch (_: Exception) { false }
        if (phoneGranted) {
            var num = ""
            var numState = "empty"
            try {
                num = tm?.line1Number?.takeUnless { it.isBlank() } ?: ""
                if (num.isNotEmpty()) numState = "ok"
            } catch (_: Exception) { numState = "restricted" }
            put(o, "phone", num); put(o, "phoneState", numState)
            var imei = ""
            var imeiState = "restricted"
            try {
                val id = if (Build.VERSION.SDK_INT >= 26) tm?.imei else tm?.deviceId
                if (!id.isNullOrBlank()) { imei = id; imeiState = "ok" }
            } catch (_: Exception) { imeiState = "restricted" }
            put(o, "imei", imei); put(o, "imeiState", imeiState)
        } else {
            put(o, "phone", ""); put(o, "phoneState", "restricted")
            put(o, "imei", ""); put(o, "imeiState", "restricted")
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

    /**
     * WiFi 名称。系统限制：读 SSID 需要「精确」定位权限已授权（仅大致定位不够）且定位开关开启
     * （Android 8.1+），否则返回 <unknown ssid>；漫游/重连瞬间也会短暂 unknown/null。
     * 双源读取（API 31+ transportInfo + connectionInfo 兜底），瞬时读不到用缓存，
     * 真拿不到时上报原因码（no_perm/loc_off/not_wifi/unknown），网页明示原因不留空白。
     */
    private fun collectWifi(ctx: Context, o: JSONObject, wifiCaps: NetworkCapabilities?) {
        if (wifiCaps == null) {
            lastSsid = null; lastBssid = null; cbSsid = null; cbBssid = null
            putWifi(o, "", "not_wifi")
            return
        }
        var ssid: String? = null
        var bssid: String? = null
        // 源零：API 31+ 带位置信息的 NetworkCallback 缓存（拉取式 transportInfo 已脱敏，读不到真值）
        if (Build.VERSION.SDK_INT >= 31) {
            ensureWifiCallback(ctx)
            ssid = cbSsid; bssid = cbBssid
        }
        // 源一：API 31+ NetworkCapabilities.transportInfo（connectionInfo 已弃用）
        if (Build.VERSION.SDK_INT >= 31 && (ssid.isNullOrBlank() || ssid == "<unknown ssid>")) {
            try {
                val info = wifiCaps.transportInfo as? WifiInfo
                val s1 = info?.ssid?.removeSurrounding("\"")
                if (!s1.isNullOrBlank() && s1 != "<unknown ssid>") ssid = s1
                if (bssid.isNullOrBlank()) bssid = info?.bssid
            } catch (_: Exception) {}
        }
        // 源二：WifiManager.connectionInfo（低版本唯一来源，高版本兜底）
        if (ssid.isNullOrBlank() || ssid == "<unknown ssid>") {
            try {
                val wm = ctx.applicationContext.getSystemService(WifiManager::class.java)
                val info = wm?.connectionInfo
                val s2 = info?.ssid?.removeSurrounding("\"")
                if (!s2.isNullOrBlank() && s2 != "<unknown ssid>") ssid = s2
                if (bssid.isNullOrBlank()) bssid = info?.bssid
            } catch (_: Exception) {}
        }
        val validBssid = bssid?.takeUnless { it.isBlank() || it == "02:00:00:00:00:00" }
        if (!ssid.isNullOrBlank() && ssid != "<unknown ssid>") {
            lastSsid = ssid; lastBssid = validBssid
            putWifi(o, ssid, "ok")
            return
        }
        // 读不到：先分清是权限/定位开关问题，还是瞬时 unknown
        val fineGranted = try {
            ctx.checkSelfPermission(android.Manifest.permission.ACCESS_FINE_LOCATION) == PackageManager.PERMISSION_GRANTED
        } catch (_: Exception) { false }
        if (!fineGranted) {
            lastSsid = null; lastBssid = null; cbSsid = null; cbBssid = null // 权限已撤销就不再展示旧名称
            putWifi(o, "", "no_perm")
            return
        }
        if (!locationEnabled(ctx)) {
            putWifi(o, "", "loc_off")
            return
        }
        // 权限与定位都正常却读不到：漫游/重连瞬时状态，同一 BSSID（或 BSSID 也读不到）时用缓存顶住
        val cached = lastSsid
        if (cached != null && (validBssid == null || lastBssid == null || validBssid == lastBssid)) {
            putWifi(o, cached, "ok")
        } else {
            putWifi(o, "", "unknown")
        }
    }

    /** 注册一次带位置信息的 WiFi 网络回调，缓存未脱敏的 SSID/BSSID（进程级，不注销）。 */
    private fun ensureWifiCallback(ctx: Context) {
        if (wifiCbRegistered || Build.VERSION.SDK_INT < 31) return
        wifiCbRegistered = true
        try {
            val cm = ctx.applicationContext.getSystemService(ConnectivityManager::class.java) ?: return
            val req = NetworkRequest.Builder()
                .addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
                .build()
            val cb = object : ConnectivityManager.NetworkCallback(ConnectivityManager.NetworkCallback.FLAG_INCLUDE_LOCATION_INFO) {
                override fun onCapabilitiesChanged(network: Network, caps: NetworkCapabilities) {
                    val info = caps.transportInfo as? WifiInfo ?: return
                    val s = info.ssid?.removeSurrounding("\"")
                    if (!s.isNullOrBlank() && s != "<unknown ssid>") {
                        cbSsid = s
                        cbBssid = info.bssid?.takeUnless { it.isBlank() || it == "02:00:00:00:00:00" }
                    }
                }
                override fun onLost(network: Network) { cbSsid = null; cbBssid = null }
            }
            cm.registerNetworkCallback(req, cb)
        } catch (_: Exception) { wifiCbRegistered = false }
    }

    private fun putWifi(o: JSONObject, ssid: String, reason: String) {
        put(o, "wifi", ssid)
        put(o, "wifiReason", reason)
        if (reason != lastWifiReason) {
            val was = lastWifiReason
            lastWifiReason = reason
            // 只在状态变化时记一条，不刷屏；不记 SSID 本身
            if (was != null) {
                Diag.log(when (reason) {
                    "ok" -> "[网络] WiFi名称已恢复显示"
                    "no_perm" -> "[网络] WiFi名称不可用：未授予精确定位权限"
                    "loc_off" -> "[网络] WiFi名称不可用：定位开关未开启"
                    "not_wifi" -> "[网络] 未连接WiFi"
                    else -> "[网络] WiFi名称暂时读取不到"
                })
            }
        }
    }

    private fun locationEnabled(ctx: Context): Boolean = try {
        if (Build.VERSION.SDK_INT >= 28) {
            ctx.getSystemService(LocationManager::class.java)?.isLocationEnabled ?: true
        } else {
            @Suppress("DEPRECATION")
            android.provider.Settings.Secure.getInt(
                ctx.contentResolver, android.provider.Settings.Secure.LOCATION_MODE,
                android.provider.Settings.Secure.LOCATION_MODE_OFF,
            ) != android.provider.Settings.Secure.LOCATION_MODE_OFF
        }
    } catch (_: Exception) { true }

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
    fun appVersion(ctx: Context): String {
        return try {
            val pi = ctx.packageManager.getPackageInfo(ctx.packageName, 0)
            val vn = pi.versionName ?: "?"
            val vc = if (Build.VERSION.SDK_INT >= 28) pi.longVersionCode else pi.versionCode.toLong()
            "$vn ($vc)"
        } catch (_: Exception) { "?" }
    }

    /** 电量百分比 + 是否充电。getIntProperty 在部分机型返回 MIN_VALUE 拿不到，
     *  兜底读粘性广播 ACTION_BATTERY_CHANGED 的 level/scale（免权限、免注册）。 */
    private fun battery(ctx: Context, o: JSONObject) {
        val bm = ctx.getSystemService(BatteryManager::class.java)
        var pct = bm?.getIntProperty(BatteryManager.BATTERY_PROPERTY_CAPACITY) ?: -1
        var charging = try { bm?.isCharging ?: false } catch (_: Exception) { false }
        if (pct !in 0..100) {
            try {
                val i = ctx.registerReceiver(null, android.content.IntentFilter(android.content.Intent.ACTION_BATTERY_CHANGED))
                val level = i?.getIntExtra(BatteryManager.EXTRA_LEVEL, -1) ?: -1
                val scale = i?.getIntExtra(BatteryManager.EXTRA_SCALE, -1) ?: -1
                if (level >= 0 && scale > 0) pct = level * 100 / scale
                val status = i?.getIntExtra(BatteryManager.EXTRA_STATUS, -1) ?: -1
                charging = status == BatteryManager.BATTERY_STATUS_CHARGING || status == BatteryManager.BATTERY_STATUS_FULL
            } catch (_: Exception) {}
        }
        if (pct in 0..100) put(o, "battPct", pct)
        put(o, "charging", charging)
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
