package com.bbcast.tv

import android.content.Context
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.wifi.WifiManager
import java.net.Inet4Address
import java.net.NetworkInterface
import java.net.SocketException

object Net {
    const val PORT = 6688

    /** 本机局域网 IPv4 地址，没有网络时为空 */
    fun ip(): String = localIps().firstOrNull() ?: ""

    /** 本机所有局域网 IPv4 地址（有线、无线可能同时在线），用于 Host 校验；断网或切网卡瞬间无接口时返回空 */
    fun localIps(): List<String> = try {
        (NetworkInterface.getNetworkInterfaces()?.toList() ?: emptyList())
            .filter { it.isUp && !it.isLoopback }
            .flatMap { it.inetAddresses.toList() }
            .filter { it is Inet4Address && it.isSiteLocalAddress }
            .map { it.hostAddress!! }
    } catch (_: SocketException) {
        emptyList()
    }

    /**
     * 状态栏显示的网络名：有线显示“有线网络”；Wi-Fi 显示名称，读取名称需要定位权限，
     * 没有权限时系统返回 <unknown ssid>，这时显示“Wi-Fi”。没有网络时为空。
     */
    fun label(ctx: Context): String {
        val cm = ctx.getSystemService(ConnectivityManager::class.java)
        val caps = cm.getNetworkCapabilities(cm.activeNetwork) ?: return ""
        if (caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)) return ctx.getString(R.string.net_wired)
        if (!caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)) return ""
        return ssid(ctx) ?: "Wi-Fi"
    }

    /** 连着的 Wi-Fi 名称；不是 Wi-Fi 或没有定位权限（系统返回 <unknown ssid>）时为 null。诊断要把它遮掉 */
    fun ssid(ctx: Context): String? {
        @Suppress("DEPRECATION")
        val ssid = ctx.getSystemService(WifiManager::class.java).connectionInfo?.ssid?.removeSurrounding("\"") ?: return null
        return ssid.takeUnless { it == "<unknown ssid>" || it.isEmpty() }?.also { Privacy.note(it) }
    }
}
