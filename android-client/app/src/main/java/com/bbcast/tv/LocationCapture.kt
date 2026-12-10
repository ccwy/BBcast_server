package com.bbcast.tv

import android.annotation.SuppressLint
import android.content.Context
import android.location.Location
import android.location.LocationListener
import android.location.LocationManager
import android.os.Bundle
import android.os.Looper

/**
 * 采集设备定位（GPS/网络），周期性上报给服务端；由服务端控制启停。
 * 使用系统 LocationManager，不依赖 Google Play Services（模拟器/无 GMS 设备也能用）。
 */
object LocationCapture {
    private var lm: LocationManager? = null
    private var listener: LocationListener? = null
    @Volatile private var running = false
    @Volatile var active: Boolean = false; private set

    @SuppressLint("MissingPermission")
    @Synchronized
    fun start(ctx: Context, client: AgentClient): Boolean {
        stop()
        val manager = ctx.getSystemService(Context.LOCATION_SERVICE) as? LocationManager
        if (manager == null) {
            Diag.log("LocationCapture 不可用：系统没有定位服务")
            return false
        }
        lm = manager
        val l = object : LocationListener {
            override fun onLocationChanged(location: Location) {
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
        // 先补发一次最后已知位置，定位页即时可见
        try {
            val last = bestLast(manager)
            if (last != null) client.sendLocation(last.latitude, last.longitude, last.accuracy.toDouble(), last.provider ?: "last")
        } catch (_: Exception) {}
        var ok = false
        for (prov in listOf(LocationManager.GPS_PROVIDER, LocationManager.NETWORK_PROVIDER)) {
            try {
                if (manager.isProviderEnabled(prov)) {
                    manager.requestLocationUpdates(prov, 3000L, 1f, l, Looper.getMainLooper())
                    ok = true
                }
            } catch (e: Exception) {
                Diag.log("LocationCapture $prov 注册失败：${e.message}")
            }
        }
        Diag.log("LocationCapture 开始 ok=$ok")
        return ok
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
        Diag.log("LocationCapture 停止")
    }
}
