package com.bbcast.tv

import android.content.Context
import android.util.Base64
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONObject
import java.io.File
import java.security.KeyFactory
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.SecureRandom
import java.security.Signature
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.spec.PKCS8EncodedKeySpec
import org.bouncycastle.jce.provider.BouncyCastleProvider
import java.security.spec.X509EncodedKeySpec
import javax.net.ssl.SSLContext
import javax.net.ssl.TrustManagerFactory
import javax.net.ssl.X509TrustManager

/**
 * 到中心服务端的 WebSocket 客户端。
 * TLS 固定内置 CA；设备用 Ed25519 私钥对 challenge.nonce 签名完成 hello 握手。
 * 帧编解码与 reqId 关联在这里完成，命令业务交给 [Listener]。
 */
class AgentClient(
    private val ctx: Context,
    private val baseUrlProvider: () -> String,
    private val deviceIdProvider: () -> String,
    private val listener: Listener,
) {
    interface Listener {
        fun onOpen()
        fun onCommand(op: String, args: JSONObject, reqId: String)
        fun onArtifact(artifactId: String, url: String, sha256: String, size: Long, name: String)
        fun onClosed(reason: String)
    }

    @Volatile
    private var ws: WebSocket? = null

    @Volatile
    private var connected = false

    private val keyPair: KeyPair = AgentKey.loadOrCreate(ctx)
    private val clientNonce: String = randomNonce()
    private val http: OkHttpClient = buildHttpClient(ctx)

    fun httpClient(): OkHttpClient = http

    fun connect() {
        val base = baseUrlProvider().trimEnd('/')
        require(base.isNotEmpty()) { "server base url not configured" }
        val wsUrl = base.replaceFirst("https", "wss").replaceFirst("http", "ws") + "/agent"
        val req = Request.Builder()
            .url(wsUrl)
            .header("X-BB-Device", deviceIdProvider())
            .build()
        ws = http.newWebSocket(req, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                Diag.log("Agent WebSocket 已连接 $wsUrl")
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                try {
                    handle(text)
                } catch (e: Exception) {
                    Diag.log("处理服务端帧失败：$e")
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                connected = false
                listener.onClosed(t.message ?: "failure")
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                connected = false
                listener.onClosed("closed $code $reason")
            }
        })
    }

    private fun handle(text: String) {
        val o = JSONObject(text)
        when (o.optString("t")) {
            "challenge" -> {
                val nonce = Base64.decode(o.getString("nonce"), Base64.DEFAULT)
                val sig = sign(nonce)
                val hello = JSONObject()
                    .put("t", "hello")
                    .put("deviceId", deviceIdProvider())
                    .put("sig", Base64.encodeToString(sig, Base64.NO_WRAP))
                    .put("nonce", clientNonce)
                ws?.send(hello.toString())
            }
            "welcome" -> {
                connected = true
                Diag.log("服务端验证通过（welcome）")
                listener.onOpen()
            }
            "ping" -> sendHeartbeat()
            "cmd" -> listener.onCommand(
                o.optString("op"),
                o.optJSONObject("args") ?: JSONObject(),
                o.optString("reqId"),
            )
            "artifact" -> listener.onArtifact(
                o.getString("artifactId"),
                o.optString("url", "/dl/${o.getString("artifactId")}"),
                o.optString("sha256"),
                o.optLong("size"),
                o.optString("name"),
            )
        }
    }

    fun sendHeartbeat() {
        ws?.send(JSONObject().put("t", "hb").put("ts", System.currentTimeMillis()).toString())
    }

    fun sendState(state: JSONObject) {
        ws?.send(JSONObject().put("t", "state").put("data", state).toString())
    }

    fun sendResult(reqId: String, ok: Boolean, data: JSONObject) {
        ws?.send(JSONObject().put("t", "res").put("reqId", reqId).put("ok", ok).put("data", data).toString())
    }

    fun sign(bytes: ByteArray): ByteArray {
        val s = Signature.getInstance("Ed25519", "BC")
        s.initSign(keyPair.private)
        s.update(bytes)
        return s.sign()
    }

    fun isConnected(): Boolean = connected

    fun close() {
        ws?.close(1000, "bye")
        ws = null
        connected = false
    }

    private fun buildHttpClient(ctx: Context): OkHttpClient = Tls.client(ctx)

    companion object {
        private fun randomNonce(): String {
            val b = ByteArray(16)
            SecureRandom().nextBytes(b)
            return Base64.encodeToString(b, Base64.NO_WRAP)
        }
    }
}

/**
 * 设备长期 Ed25519 密钥。优先使用 Android Keystore；不可用时退回应用私有目录里的软件密钥。
 * 私钥永不离开设备，服务端只登记公钥。
 */
object AgentKey {
    init { try { java.security.Security.addProvider(BouncyCastleProvider()) } catch (_: Exception) {} }
    private const val ALIAS = "bbcast-device-ed25519"

    @Synchronized
    fun loadOrCreate(ctx: Context): KeyPair {
        try {
            val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
            if (ks.containsAlias(ALIAS)) {
                val entry = ks.getEntry(ALIAS, null) as KeyStore.PrivateKeyEntry
                return KeyPair(entry.certificate.publicKey, entry.privateKey)
            }
        } catch (_: Exception) {
            // Android Keystore 不支持 Ed25519 时走软件密钥
        }
        val privFile = File(ctx.filesDir, "device-ed25519.pk8")
        val pubFile = File(ctx.filesDir, "device-ed25519.pub")
        val kf = KeyFactory.getInstance("Ed25519", "BC")
        return if (privFile.exists() && pubFile.exists()) {
            val priv = kf.generatePrivate(PKCS8EncodedKeySpec(privFile.readBytes()))
            val pub = kf.generatePublic(X509EncodedKeySpec(pubFile.readBytes()))
            KeyPair(pub, priv)
        } else {
            val kp = KeyPairGenerator.getInstance("Ed25519", "BC").generateKeyPair()
            privFile.writeBytes(kp.private.encoded)
            pubFile.writeBytes(kp.public.encoded)
            kp
        }
    }

    /** 返回裸 32 字节 Ed25519 公钥的 base64（X509 DER 末尾 32 字节），用于 POST /api/enroll */
    fun rawPublicBase64(ctx: Context): String {
        val encoded = loadOrCreate(ctx).public.encoded
        val raw = encoded.copyOfRange(encoded.size - 32, encoded.size)
        return Base64.encodeToString(raw, Base64.NO_WRAP)
    }
}
