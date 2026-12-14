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
    @Volatile private var cachedPubs: List<PublicKey> = emptyList()
    @Volatile private var pubLoaded = false
    @Volatile private var cachedCertFp: String = ""

    private fun downloadedCertFile(ctx: Context) = java.io.File(ctx.filesDir, "server-cert.pem")

    /** 传输层用系统默认信任（反代域名证书）。应用层身份校验由 [verifyServerNonce] 负责。 */
    fun client(ctx: Context): OkHttpClient = OkHttpClient.Builder().build()

    /**
     * 当前唯一信任的服务端证书：已下发保存的新证书优先，否则打包内置证书。
     * 换证保存后旧内置证书立即失效，不再双信任——旧私钥不能再冒充服务端或下发证书。
     * 已保存证书损坏时明确失败，不静默退回旧内置证书。
     */
    fun currentCert(ctx: Context): X509Certificate? {
        val f = downloadedCertFile(ctx)
        if (f.exists()) {
            val cert = loadDownloadedCert(ctx)
            if (cert == null) Diag.log("[证书] 已保存的新服务端证书损坏，拒绝退回旧内置证书")
            return cert
        }
        return loadAssetCert(ctx) ?: loadBuildConfigCert()
    }

    fun trustedPublicKeys(ctx: Context): List<PublicKey> {
        if (pubLoaded) return cachedPubs
        synchronized(this) {
            if (pubLoaded) return cachedPubs
            val cert = currentCert(ctx)
            cachedCertFp = cert?.let { certFingerprint(it) } ?: ""
            cachedPubs = cert?.let { listOf(it.publicKey) } ?: emptyList()
            pubLoaded = true
            if (cachedPubs.isEmpty()) Diag.log("[证书] 未找到可用的服务端证书（内置或已下发）")
            return cachedPubs
        }
    }

    fun serverPublicKey(ctx: Context): PublicKey? = trustedPublicKeys(ctx).firstOrNull()

    /** 当前生效证书指纹（已下发优先，否则内置），入网时上报服务端校验。 */
    fun currentCertFingerprint(ctx: Context): String {
        trustedPublicKeys(ctx)
        return cachedCertFp
    }

    fun certFingerprint(cert: X509Certificate): String =
        java.security.MessageDigest.getInstance("SHA-256").digest(cert.encoded)
            .joinToString(":") { "%02X".format(it) }

    private fun loadDownloadedCert(ctx: Context): X509Certificate? = try {
        val f = downloadedCertFile(ctx)
        if (f.exists()) parseCert(f.readBytes()) else null
    } catch (e: Exception) { null }

    private fun loadAssetCert(ctx: Context): X509Certificate? = try {
        parseCert(ctx.assets.open("server_pubkey.crt").use { it.readBytes() })
    } catch (e: Exception) { null }

    private fun loadBuildConfigCert(): X509Certificate? = try {
        val raw = BuildConfig.SERVER_PUBKEY.trim()
        when {
            raw.isEmpty() -> null
            raw.contains("BEGIN CERTIFICATE") -> parseCert(raw.toByteArray(Charsets.US_ASCII))
            else -> parseCert(Base64.decode(raw.replace(Regex("\\s+"), ""), Base64.DEFAULT))
        }
    } catch (e: Exception) { null }

    /**
     * 应用服务端下发的过渡链：每环证书由上一环私钥签名，从当前信任证书逐环验签前进，
     * 离线期间连换多次也能追上。已越过的环跳过；接不上的环不保存，最终由 welcome 验签明确失败。
     * 内容按 PEM/DER/base64 识别，不依赖后缀。返回最终信任证书指纹（无变化也返回，供服务端标记）。
     */
    fun installCertChain(ctx: Context, chain: org.json.JSONArray?): String? {
        var cur = currentCert(ctx) ?: run {
            Diag.log("[证书] 无当前信任证书，无法验过渡链，拒绝保存"); return null
        }
        if (chain == null || chain.length() == 0) return certFingerprint(cur)
        var changed = false
        for (i in 0 until chain.length()) {
            val step = chain.optJSONObject(i) ?: continue
            val cert = parseCertText(step.optString("cert")) ?: continue
            if (certFingerprint(cert) == certFingerprint(cur)) continue
            val sig = try {
                Base64.decode(step.optString("sig"), Base64.DEFAULT)
            } catch (e: Exception) { null } ?: continue
            if (verifyWith(cur.publicKey, cert.encoded, sig)) {
                cur = cert
                changed = true
            }
        }
        if (!changed) return certFingerprint(cur)
        return try {
            val pem = "-----BEGIN CERTIFICATE-----\n" +
                Base64.encodeToString(cur.encoded, Base64.NO_WRAP).chunked(64).joinToString("\n") +
                "\n-----END CERTIFICATE-----\n"
            val tmp = java.io.File(ctx.filesDir, "server-cert.pem.tmp")
            tmp.writeText(pem)
            if (!tmp.renameTo(downloadedCertFile(ctx))) {
                downloadedCertFile(ctx).delete()
                if (!tmp.renameTo(downloadedCertFile(ctx))) throw java.io.IOException("rename failed")
            }
            synchronized(this) { pubLoaded = false; cachedPubs = emptyList(); cachedCertFp = "" }
            val fp = certFingerprint(cur)
            Diag.log("[证书] 已保存新服务端证书指纹=$fp（旧证书失效）")
            fp
        } catch (e: Exception) {
            Diag.log("[证书] 保存新证书失败：${e.message}"); null
        }
    }

    private fun parseCertText(text: String): X509Certificate? {
        val t = text.trim()
        parseCert(t.toByteArray(Charsets.US_ASCII))?.let { return it }
        return try {
            parseCert(Base64.decode(t.replace(Regex("\\s+"), ""), Base64.DEFAULT))
        } catch (e: Exception) { null }
    }

    private fun verifyWith(pub: PublicKey, data: ByteArray, sig: ByteArray): Boolean = try {
        val algo = when (pub) {
            is java.security.interfaces.ECPublicKey -> "SHA256withECDSA"
            is java.security.interfaces.RSAPublicKey -> "SHA256withRSA"
            else -> "SHA256withECDSA"
        }
        val s = Signature.getInstance(algo)
        s.initVerify(pub); s.update(data); s.verify(sig)
    } catch (e: Exception) { false }

    private fun fingerprint(k: PublicKey): String = try {
        java.security.MessageDigest.getInstance("SHA-256").digest(k.encoded).joinToString(":") { "%02X".format(it) }
    } catch (e: Exception) {
        "?"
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
        val pubs = trustedPublicKeys(ctx)
        if (pubs.isEmpty()) {
            Diag.log("[证书] 警告：无服务端证书，跳过身份校验（仅限开发调试）")
            return true
        }
        if (sigBase64.isBlank()) return false
        val sig = try { Base64.decode(sigBase64, Base64.DEFAULT) } catch (e: Exception) { return false }
        return pubs.any { verifyWith(it, nonce, sig) }
    }
}
