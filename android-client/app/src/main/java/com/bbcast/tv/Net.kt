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
 * 客户端日志和设备状态栏只显示关键信息，绝不把整段 HTML 或整页错误日志塞进去。
 */
object HttpErr {
    /** 界面显示用：按设备语言生成；String 版固定中文，供诊断日志与网页错误映射 */
    fun messageMsg(code: Int, body: String?): Msg {
        val base = when (code) {
            301, 302, 303, 307, 308 -> R.string.http_redirect
            400 -> R.string.http_bad_request
            401, 403 -> R.string.http_auth
            404 -> R.string.http_not_found
            408 -> R.string.http_timeout
            413 -> R.string.http_too_large
            429 -> R.string.http_too_many
            500 -> R.string.http_server_error
            502, 503, 504 -> R.string.http_gateway
            in 500..599 -> R.string.http_server_abnormal
            200 -> R.string.http_returned_abnormal
            else -> R.string.http_status_abnormal
        }
        val reason = jsonReason(body)
        return if (reason.isBlank()) Msg(R.string.http_with_code, Msg(base), code)
        else Msg(R.string.http_reason_code, Msg(base), reason, code)
    }

    fun message(code: Int, body: String?): String = Lang.log(messageMsg(code, body))

    fun exceptionMsg(t: Throwable): Msg {
        val raw = summarize(t.message, 140)
        return when (t) {
            is UnknownHostException -> Msg(R.string.exc_dns)
            is ConnectException -> Msg(R.string.exc_connect)
            is SocketTimeoutException -> Msg(R.string.exc_timeout)
            is SSLException, is CertificateException -> Msg(R.string.exc_tls)
            else -> if (raw.isBlank()) Msg(R.string.raw, t.javaClass.simpleName)
            else Msg(R.string.exc_named, t.javaClass.simpleName, raw)
        }
    }

    fun exception(t: Throwable): String = Lang.log(exceptionMsg(t))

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
