package com.bbcast.tv

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.location.Location
import android.location.LocationListener
import android.location.LocationManager
import android.os.Bundle
import android.os.Looper

/**
 * 采集设备定位（GPS/网络），周期性上报给服务端；由服务端控制启停。
 * 使用系统 LocationManager，不依赖 Google Play Services（模拟器/无 GMS 设备也能用）。
 *
 * 无定位权限 / 系统无定位服务 / 定位开关未开启 / 定位源注册失败 时，抛出带中文可读原因的异常；
 * 由 CommandRouter 统一捕获并作为 res.reason 回传网页，定位页据此给出与其它页面一致的权限/失败提示。
 */
object LocationCapture {
    private var lm: LocationManager? = null
    private var listener: LocationListener? = null
    @Volatile private var running = false
    @Volatile var active: Boolean = false; private set

    /** 是否已授予定位权限（精确或粗略任一即可）。 */
    private fun hasLocationPermission(ctx: Context): Boolean {
        val fine = ctx.checkSelfPermission(Manifest.permission.ACCESS_FINE_LOCATION) == PackageManager.PERMISSION_GRANTED
        val coarse = ctx.checkSelfPermission(Manifest.permission.ACCESS_COARSE_LOCATION) == PackageManager.PERMISSION_GRANTED
        return fine || coarse
    }

    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient): Boolean {
        stop()
        // 1) 定位权限：未授予时给出与其它页面一致的可读提示（否则 requestLocationUpdates 会抛 SecurityException 且无原因）
        if (!hasLocationPermission(ctx)) {
            Diag.log("[定位采集] LocationCapture 启动被拒：未授予定位权限")
            throw IllegalStateException("设备未授予「定位」权限，请在设备上允许定位权限后重试")
        }
        val manager = ctx.getSystemService(Context.LOCATION_SERVICE) as? LocationManager
        if (manager == null) {
            Diag.log("[定位采集] LocationCapture 不可用：系统没有定位服务")
            throw IllegalStateException("设备不支持定位服务")
        }
        // 2) 定位开关：GPS/网络均关闭时提示去系统设置打开（取不到定位的常见原因）
        val providers = listOf(LocationManager.GPS_PROVIDER, LocationManager.NETWORK_PROVIDER)
            .filter { runCatching { manager.isProviderEnabled(it) }.getOrDefault(false) }
        if (providers.isEmpty()) {
            Diag.log("[定位采集] LocationCapture 启动失败：定位开关未开启（GPS/网络均不可用）")
            throw IllegalStateException("设备定位服务未开启，请在系统设置中开启定位（GPS）后重试")
        }
        lm = manager
        val l = object : LocationListener {
            override fun onLocationChanged(location: Location) {
                // 停止后系统可能仍投递在途回调：已停/已被新监听取代时不再上报，防服务端误判仍开启
                if (!running || listener !== this) return
                try {
                    client.sendLocation(
                        location.latitude, location.longitude,
                        location.accuracy.toDouble(), location.provider ?: "unknown"
                    )
                } catch (_: Exception) {}
            }
            override fun onProviderEnabled(provider: String) {}
            override fun onProviderDisabled(provider: String) {}
            @Deprecated("Deprecated in API 29")
            override fun onStatusChanged(provider: String?, status: Int, extras: Bundle?) {}
        }
        listener = l
        running = true
        active = true
        // 仅当「最后已知位置」足够新（≤5 秒）才立即补发一次，避免把很旧的缓存坐标当实时位置。
        try {
            val last = bestLast(manager)
            if (last != null && System.currentTimeMillis() - last.time <= 5000L) {
                client.sendLocation(last.latitude, last.longitude, last.accuracy.toDouble(), last.provider ?: "last")
            }
        } catch (_: Exception) {}
        var ok = false
        for (prov in providers) {
            try {
                manager.requestLocationUpdates(prov, 3000L, 0f, l, Looper.getMainLooper())
                ok = true
            } catch (e: Exception) {
                Diag.log("[定位采集] LocationCapture $prov 注册失败：${e.message}")
            }
        }
        // 3) 定位源全部注册失败：明确提示，避免网页一直停在“正在请求定位”
        if (!ok) {
            stop()
            Diag.log("[定位采集] LocationCapture 启动失败：所有定位源注册失败")
            throw IllegalStateException("设备定位启动失败，请检查定位权限或系统设置")
        }
        Diag.log("[定位采集] LocationCapture 开始 ok=$ok providers=$providers")
        return true
    }

    @SuppressLint("MissingPermission")
    private fun bestLast(manager: LocationManager): Location? {
        return try {
            val gps = manager.getLastKnownLocation(LocationManager.GPS_PROVIDER)
            val net = manager.getLastKnownLocation(LocationManager.NETWORK_PROVIDER)
            when {
                gps != null && net != null -> if (gps.time >= net.time) gps else net
                gps != null -> gps
                else -> net
            }
        } catch (_: Exception) {
            null
        }
    }

    @Synchronized
    fun stop() {
        running = false
        active = false
        val l = listener; listener = null
        val manager = lm; lm = null
        try { if (l != null) manager?.removeUpdates(l) } catch (_: Exception) {}
        Diag.log("[定位采集] LocationCapture 停止")
    }
}
