package com.bbcast.tv

import android.content.Context
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.wifi.WifiManager
import org.json.JSONObject
import java.net.ConnectException
import java.net.Inet4Address
import java.net.NetworkInterface
import java.net.SocketException
import java.net.SocketTimeoutException
import java.net.UnknownHostException
import java.security.cert.CertificateException
import javax.net.ssl.SSLException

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


/**
 * 把服务端/NGINX 的错误网页压成一句可读提示。
 * 客户端日志和电视状态栏只显示关键信息，绝不把整段 HTML 或整页错误日志塞进去。
 */
object HttpErr {
    fun message(code: Int, body: String?): String {
        val base = when (code) {
            301, 302, 303, 307, 308 -> "连接被重定向"
            400 -> "请求参数错误"
            401, 403 -> "认证失败"
            404 -> "连接地址不存在"
            408 -> "请求超时"
            413 -> "请求内容过大"
            429 -> "请求过于频繁"
            500 -> "服务端内部错误"
            502, 503, 504 -> "服务端未启动或网关异常"
            in 500..599 -> "服务端异常"
            200 -> "服务端返回异常"
            else -> "HTTP 状态异常"
        }
        val reason = jsonReason(body)
        return if (reason.isBlank()) "$base（HTTP $code）" else "$base：$reason（HTTP $code）"
    }

    fun exception(t: Throwable): String {
        val raw = summarize(t.message, 140)
        return when (t) {
            is UnknownHostException -> "域名解析失败，请检查服务端域名和网络"
            is ConnectException -> "无法连接服务端（端口未开放或被拒绝）"
            is SocketTimeoutException -> "连接服务端超时"
            is SSLException, is CertificateException -> "TLS/证书校验失败，请检查域名和证书"
            else -> if (raw.isBlank()) t.javaClass.simpleName else "${t.javaClass.simpleName}：$raw"
        }
    }

    private fun jsonReason(body: String?): String {
        if (body.isNullOrBlank() || body.length > 4096) return ""
        val s = body.trim()
        if (!s.startsWith("{")) return ""
        return runCatching {
            val o = JSONObject(s)
            val v = o.optString("reason").ifBlank { o.optString("error") }.ifBlank { o.optString("message") }
            summarize(v, 120)
        }.getOrDefault("")
    }

    fun summarize(text: String?, max: Int = 160): String {
        if (text.isNullOrBlank()) return ""
        return text.replace(Regex("<[^>]*>"), " ")
            .replace(Regex("\\s+"), " ")
            .trim()
            .take(max)
    }
}
