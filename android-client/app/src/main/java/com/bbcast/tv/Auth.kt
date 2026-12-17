package com.bbcast.tv

import android.content.Context
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.security.MessageDigest
import java.security.SecureRandom

/**
 * 设备授权：
 * - 二维码网址带配对码（#k=…），扫码的设备用它换取设备令牌，直接可用；
 * - 手动输入地址的设备，在设备上弹窗由用户允许；
 * - 网页的接口和实时连接都要带设备令牌；令牌和配对码不写进日志和诊断。
 */
object Auth {
    /** via：qr 扫码，tv 设备上允许 */
    data class Device(val token: String, val name: String, val via: String, val added: Long)

    sealed class Approval {
        data class Allowed(val token: String) : Approval()
        /** reason 按网页的语言显示在网页上 */
        data class Refused(val reason: Msg) : Approval()
    }

    private lateinit var file: File
    private var pairingKey = ""
    private val devices = mutableListOf<Device>()
    private val random = SecureRandom()

    /** 同一时间只在设备上弹一个授权请求 */
    private var confirming = false
    /** IP → 被拒绝的时间，60 秒内不再弹窗 */
    private val refusedAt = HashMap<String, Long>()

    @Synchronized
    fun init(ctx: Context) {
        file = File(ctx.filesDir, "devices.json")
        if (file.exists()) {
            val o = JSONObject(file.readText())
            pairingKey = o.getString("pairingKey")
            val arr = o.getJSONArray("devices")
            for (i in 0 until arr.length()) {
                val d = arr.getJSONObject(i)
                // 0.13.0 及以前 via 存的是中文（用户数据迁移）
                val via = when (val v = d.getString("via")) { "扫码" -> "qr"; "设备允许" -> "tv"; else -> v }
                val name = d.getString("name").also { Privacy.note(it) }
                devices.add(Device(d.getString("token"), name, via, d.getLong("added")))
            }
        } else {
            pairingKey = newSecret()
            save()
        }
    }

    @Synchronized
    fun pairingKey() = pairingKey

    @Synchronized
    fun devices(): List<Device> = devices.toList()

    @Synchronized
    fun device(token: String?): Device? = if (token == null) null else devices.firstOrNull { equal(it.token, token) }

    /** 扫码：配对码正确就登记为新设备并返回令牌 */
    @Synchronized
    fun pairWithKey(key: String, name: String): String? {
        if (!equal(key, pairingKey)) return null
        return add(name, "qr")
    }

    /** 手动输入地址：在设备上弹窗，最多等 60 秒；请求方中途断开连接时弹窗自动关闭并释放锁 */
    suspend fun requestApproval(name: String, ip: String): Approval {
        Privacy.note(name)
        val a11y: BbAccessibilityService
        synchronized(this) {
            val refused = refusedAt[ip]
            if (refused != null && System.currentTimeMillis() - refused < 60_000) return Approval.Refused(Msg(R.string.pair_refused_recently))
            if (confirming) return Approval.Refused(Msg(R.string.pair_busy))
            a11y = BbAccessibilityService.instance ?: return Approval.Refused(Msg(R.string.pair_no_a11y))
            confirming = true
        }
        val allowed = try {
            val ctx = Lang.ctx(App.ctx, Lang.app(App.ctx))
            val icon = if (name.startsWith("Mac") || name.startsWith("Windows")) R.drawable.ic_mac else R.drawable.ic_phone
            a11y.prompt(icon, Ui.DARK, ctx.getString(R.string.pair_prompt, name), ip, ctx.getString(R.string.pair_allow))
        } finally {
            synchronized(this) { confirming = false }
        } ?: return Approval.Refused(Msg(R.string.pair_no_a11y))
        if (!allowed) synchronized(this) {
            val now = System.currentTimeMillis()
            refusedAt[ip] = now
            // 过期条目顺手清掉，防不同 IP 拒绝记录只增不减
            refusedAt.entries.removeAll { now - it.value >= 60_000 }
        }
        Diag.log("授权请求：$name（$ip）${if (allowed) "已允许" else "未允许"}")
        return if (allowed) Approval.Allowed(add(name, "tv")) else Approval.Refused(Msg(R.string.pair_denied))
    }

    @Synchronized
    fun remove(token: String) {
        val name = devices.firstOrNull { it.token == token }?.name
        devices.removeAll { it.token == token }
        if (name != null) Diag.log("已移除已授权设备：$name")
        save()
        Clients.disconnect(token)
    }

    /** 重新生成二维码：旧二维码和所有已授权设备都失效 */
    @Synchronized
    fun regenerate() {
        pairingKey = newSecret()
        val tokens = devices.map { it.token }
        devices.clear()
        save()
        tokens.forEach { Clients.disconnect(it) }
        Diag.log("已重新生成二维码，所有设备需要重新授权")
    }

    @Synchronized
    private fun add(name: String, via: String): String {
        Privacy.note(name)
        val token = newSecret()
        devices.add(Device(token, name, via, System.currentTimeMillis()))
        save()
        Diag.log("新设备已授权：$name（$via）")
        return token
    }

    private fun save() {
        file.writeText(JSONObject()
            .put("pairingKey", pairingKey)
            .put("devices", JSONArray(devices.map {
                JSONObject().put("token", it.token).put("name", it.name).put("via", it.via).put("added", it.added)
            }))
            .toString())
    }

    private fun newSecret(): String = ByteArray(16).also { random.nextBytes(it) }.joinToString("") { "%02x".format(it) }

    /** 比较密钥时不因第一个不同字符就提前返回，避免按耗时猜测 */
    private fun equal(a: String, b: String) = MessageDigest.isEqual(a.toByteArray(), b.toByteArray())
}
