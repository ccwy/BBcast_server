package com.bbcast.tv

import android.content.Context
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL

/**
 * 通道 D：索尼 IP 控制（IRCC）。设备内部访问 http://127.0.0.1 可用（索尼实测）。
 * 按键码从设备自己的 getRemoteControllerInfo 取，不写死。连接异常原样抛出，由 Remote 换成原因。
 */
object Ircc {
    private const val BASE = "http://127.0.0.1"
    private var codes: Map<String, String> = emptyMap()

    fun psk(ctx: Context): String = prefs(ctx).getString("psk", "")!!

    fun setPsk(ctx: Context, value: String) {
        Diag.log(if (value.isEmpty()) "[IRCC] 已清除 IP 控制密钥" else "[IRCC] 已保存 IP 控制密钥")
        prefs(ctx).edit().putString("psk", value).apply()
        codes = emptyMap()
    }

    /** 读设备的按键表；成功即表示 IP 控制已打开、密钥正确 */
    @Synchronized
    fun probe(ctx: Context) {
        val psk = psk(ctx)
        if (psk.isEmpty()) throw KeyFailed(Msg(R.string.ircc_no_key))
        val body = """{"method":"getRemoteControllerInfo","id":10,"params":[],"version":"1.0"}"""
        val json = JSONObject(post("$BASE/sony/system", psk, "application/json", null, body))
        // 出错时 error 是 [错误码, 说明]，例如 [403, "Forbidden"]
        if (json.has("error")) throw IllegalStateException("设备返回错误 ${json.getJSONArray("error")}")
        val list = json.getJSONArray("result").getJSONArray(1)
        codes = (0 until list.length()).associate {
            val o = list.getJSONObject(it)
            o.getString("name") to o.getString("value")
        }
    }

    @Synchronized
    fun send(ctx: Context, key: Key): String {
        val name = key.ircc ?: throw KeyFailed(Msg(R.string.ircc_no_button, key.name))
        if (codes.isEmpty()) probe(ctx)
        val code = codes[name] ?: throw KeyFailed(Msg(R.string.ircc_not_in_table, name))
        val soap = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:X_SendIRCC xmlns:u="urn:schemas-sony-com:service:IRCC:1"><IRCCCode>$code</IRCCCode></u:X_SendIRCC></s:Body></s:Envelope>"""
        post("$BASE/sony/IRCC", psk(ctx), "text/xml; charset=UTF-8", "\"urn:schemas-sony-com:service:IRCC:1#X_SendIRCC\"", soap)
        return "已发送 $name"
    }

    private fun post(url: String, psk: String, type: String, soapAction: String?, body: String): String {
        val c = URL(url).openConnection() as HttpURLConnection
        c.connectTimeout = 3000
        c.readTimeout = 5000
        c.requestMethod = "POST"
        c.doOutput = true
        c.setRequestProperty("Content-Type", type)
        c.setRequestProperty("X-Auth-PSK", psk)
        if (soapAction != null) c.setRequestProperty("SOAPACTION", soapAction)
        c.outputStream.use { it.write(body.toByteArray()) }
        if (c.responseCode != 200) throw IllegalStateException("HTTP ${c.responseCode}")
        return c.inputStream.bufferedReader().readText()
    }

    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
}
