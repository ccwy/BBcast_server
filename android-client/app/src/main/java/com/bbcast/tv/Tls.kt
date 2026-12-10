package com.bbcast.tv

import android.content.Context
import android.util.Base64
import okhttp3.OkHttpClient
import java.io.ByteArrayInputStream
import java.security.PublicKey
import java.security.Signature
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate

/**
 * 方案B：单套自签证书做「应用层身份密钥」。
 *  - 传输层(TLS)：走系统默认信任（客户端连你的反代域名，反代用你自己的域名证书，通常公共 CA 签发）。
 *  - 应用层：服务端用其私钥对客户端随机数签名，客户端用内置公钥验签。
 *    「内置公钥」来源：构建时从 GitHub 变量 SERVER_PUBKEY(证书下载地址) 下载证书文件，打包进 assets/server_pubkey.crt；
 *    运行期读取该证书取公钥。更换服务端证书/私钥后，内置公钥验签失败 → 必须重打包新客户端才能连。
 */
object Tls {
    @Volatile private var cachedPub: PublicKey? = null
    @Volatile private var pubLoaded = false

    /** 传输层用系统默认信任（反代域名证书）。应用层身份校验由 [verifyServerNonce] 负责。 */
    fun client(ctx: Context): OkHttpClient = OkHttpClient.Builder().build()

    /** 从打包进 assets 的证书文件读取服务端公钥（兼容 PEM / DER）。 */
    fun serverPublicKey(ctx: Context): PublicKey? {
        if (pubLoaded) return cachedPub
        synchronized(this) {
            if (pubLoaded) return cachedPub
            cachedPub = loadPubFromAsset(ctx) ?: loadPubFromBuildConfig()
            pubLoaded = true
            val pub = cachedPub
            if (pub == null) {
                Diag.log("未找到内置服务端证书(assets/server_pubkey.crt 或 SERVER_PUBKEY)")
            } else {
                // 与服务端启动日志里的「SHA-256 指纹」对比即可判断 APK 与服务端是否配套
                Diag.log("内置服务端公钥指纹=${fingerprint(pub)}")
            }
            return cachedPub
        }
    }

    private fun fingerprint(k: PublicKey): String = try {
        java.security.MessageDigest.getInstance("SHA-256").digest(k.encoded).joinToString(":") { "%02X".format(it) }
    } catch (e: Exception) {
        "?"
    }

    private fun loadPubFromAsset(ctx: Context): PublicKey? = try {
        val bytes = ctx.assets.open("server_pubkey.crt").use { it.readBytes() }
        parseCert(bytes)?.publicKey
    } catch (e: Exception) {
        Diag.log("读取 assets/server_pubkey.crt 失败：$e")
        null
    }

    /** 兼容：仍支持构建时把 base64/PEM 直接注入 BuildConfig.SERVER_PUBKEY（本地调试用）。 */
    private fun loadPubFromBuildConfig(): PublicKey? = try {
        val raw = BuildConfig.SERVER_PUBKEY.trim()
        when {
            raw.isEmpty() -> null
            raw.contains("BEGIN CERTIFICATE") -> parseCert(raw.toByteArray(Charsets.US_ASCII))?.publicKey
            else -> parseCert(Base64.decode(raw.replace(Regex("\\s+"), ""), Base64.DEFAULT))?.publicKey
        }
    } catch (e: Exception) {
        Diag.log("解析 BuildConfig.SERVER_PUBKEY 失败：${e.javaClass.simpleName} ${e.message ?: ""}")
        null
    }

    private fun parseCert(bytes: ByteArray): X509Certificate? = try {
        CertificateFactory.getInstance("X.509")
            .generateCertificate(ByteArrayInputStream(bytes)) as X509Certificate
    } catch (e: Exception) {
        Diag.log("解析证书失败：$e")
        null
    }

    /**
     * 验证服务端对 nonce 的签名。按内置公钥类型选择算法：EC→SHA256withECDSA，RSA→SHA256withRSA。
     * - 未内置证书：dev 兜底放行并告警（严谨部署必须内置）。
     * - 已内置：必须验签通过，否则拒连。
     */
    fun verifyServerNonce(ctx: Context, nonce: ByteArray, sigBase64: String): Boolean {
        val pub = serverPublicKey(ctx)
        if (pub == null) {
            Diag.log("警告：未内置服务端证书，跳过应用层身份校验（仅限开发调试）")
            return true
        }
        if (sigBase64.isBlank()) return false
        return try {
            val algo = when (pub) {
                is java.security.interfaces.ECPublicKey -> "SHA256withECDSA"
                is java.security.interfaces.RSAPublicKey -> "SHA256withRSA"
                else -> "SHA256withECDSA"
            }
            val sig = Base64.decode(sigBase64, Base64.DEFAULT)
            val s = Signature.getInstance(algo)
            s.initVerify(pub)
            s.update(nonce)
            s.verify(sig)
        } catch (e: Exception) {
            Diag.log("服务端签名校验异常：$e")
            false
        }
    }
}
