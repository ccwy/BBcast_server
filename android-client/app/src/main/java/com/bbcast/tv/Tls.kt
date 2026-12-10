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
 *  - 传输层(TLS)：走系统默认信任（客户端连的是你的反代域名，反代用你自己的域名证书，通常公共 CA 签发）；
 *  - 应用层：服务端用其私钥对客户端随机数签名，客户端用内置公钥（BuildConfig.SERVER_PUBKEY = 服务端 server.crt 的公钥）验签。
 * 两者都对上，才认为「连到的是持有该私钥的真服务端」。更换服务端证书/私钥后，内置公钥验签失败 → 必须重打包新客户端才能连。
 */
object Tls {
    /** 传输层用系统默认信任（反代域名证书）。应用层身份校验由 [verifyServerNonce] 负责。 */
    fun client(ctx: Context): OkHttpClient = OkHttpClient.Builder().build()

    /** 内置的「服务端证书」公钥（BuildConfig.SERVER_PUBKEY 可以是：base64(DER 证书) / base64(PEM) / 直接 PEM 文本，允许带换行）。 */
    fun serverPublicKey(): PublicKey? {
        val raw = BuildConfig.SERVER_PUBKEY.trim()
        if (raw.isEmpty()) return null
        return try {
            val cf = CertificateFactory.getInstance("X.509")
            val cert = if (raw.contains("BEGIN CERTIFICATE")) {
                cf.generateCertificate(ByteArrayInputStream(raw.toByteArray(Charsets.US_ASCII))) as X509Certificate
            } else {
                val cleaned = raw.replace(Regex("\\s+"), "") // 去掉换行/空白，兼容被折行的 base64
                val der = Base64.decode(cleaned, Base64.DEFAULT)
                cf.generateCertificate(ByteArrayInputStream(der)) as X509Certificate
            }
            cert.publicKey
        } catch (e: Exception) {
            Diag.log("解析内置服务端公钥失败：$e")
            null
        }
    }

    /**
     * 验证服务端对 nonce 的签名。按内置公钥类型选择算法：
     *  - EC  -> SHA256withECDSA
     *  - RSA -> SHA256withRSA
     * - 未内置公钥（SERVER_PUBKEY 为空）：dev 兜底放行并告警（严谨部署必须内置）。
     * - 已内置：必须验签通过，否则拒连。
     */
    fun verifyServerNonce(nonce: ByteArray, sigBase64: String): Boolean {
        val pub = serverPublicKey()
        if (pub == null) {
            Diag.log("警告：未内置服务端公钥(SERVER_PUBKEY 为空)，跳过应用层身份校验（仅限开发调试）")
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
