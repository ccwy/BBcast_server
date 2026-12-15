package com.bbcast.tv

import android.content.Context
import android.util.Base64
import okhttp3.OkHttpClient
import java.io.ByteArrayInputStream
import java.io.File
import java.io.FileInputStream
import java.io.FileOutputStream
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.PublicKey
import java.security.Signature
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.interfaces.ECPublicKey
import java.security.interfaces.RSAPublicKey
import java.security.spec.ECFieldFp
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint

/**
 * 方案B：单套自签证书做「应用层身份密钥」。
 *  - 传输层(TLS)：走系统默认信任（客户端连你的反代域名，反代用你自己的域名证书，通常公共 CA 签发）。
 *  - 应用层：服务端用其私钥对客户端随机数签名，客户端用内置公钥验签。
 *    「内置公钥」来源：构建时从 GitHub 变量 SERVER_PUBKEY(证书下载地址) 下载证书文件，打包进 assets/server_pubkey.crt；
 *    运行期读取该证书取公钥。更换服务端证书/私钥后，内置公钥验签失败 → 必须重打包新客户端才能连。
 *
 * 签名域隔离（与服务端约定，不兼容旧签名）：
 *  - welcome 签名数据 = "BBCAST-WELCOME-V1\0" + nonce
 *  - 过渡链每环签名数据 = "BBCAST-CERT-ROTATE-V1\0" + 下一环证书 DER
 * 两种签名不能互相冒用（welcome 签名不能当换证环签名，反之亦然）。
 */
object Tls {
    private val WELCOME_DOMAIN = "BBCAST-WELCOME-V1\u0000".toByteArray(Charsets.US_ASCII)
    private val ROTATE_DOMAIN = "BBCAST-CERT-ROTATE-V1\u0000".toByteArray(Charsets.US_ASCII)

    private const val MAX_CHAIN_LEN = 64
    private const val MAX_CERT_TEXT_LEN = 64 * 1024
    private const val MAX_SIG_LEN = 1024
    private const val MAX_SAVED_CERT_LEN = 128 * 1024L
    /** 本地导入证书文件大小上限，读取方须流式限长（防大文件 OOM），与保存上限一致。 */
    const val MAX_IMPORT_CERT_BYTES = 128 * 1024

    @Volatile private var cachedCert: X509Certificate? = null
    @Volatile private var cachedPubs: List<PublicKey> = emptyList()
    @Volatile private var cachedHasSource = false
    @Volatile private var pubLoaded = false
    @Volatile private var cachedCertFp: String = ""

    private fun downloadedCertFile(ctx: Context) = File(ctx.filesDir, "server-cert.pem")

    /** 传输层用系统默认信任（反代域名证书）。应用层身份校验由 [verifyServerNonce] 负责。 */
    fun client(ctx: Context): OkHttpClient = OkHttpClient.Builder().build()

    /**
     * 是否存在任一证书来源（不论内容是否可解析）：已保存文件 / assets 内置证书 / BuildConfig 注入。
     * 只要有来源但解析不出可用证书，验签必须失败，绝不退回 dev 放行——否则损坏已保存证书即可绕过单信任。
     */
    /** 是否存在任一证书来源（已保存/内置），供证书选择框显隐判断。 */
    fun hasAnyCertSource(ctx: Context): Boolean = hasCertSource(ctx)

    private fun hasCertSource(ctx: Context): Boolean {
        if (downloadedCertFile(ctx).exists()) return true
        if (BuildConfig.SERVER_PUBKEY.isNotBlank()) return true
        val inAssets = try {
            ctx.assets.list("")?.contains("server_pubkey.crt") == true
        } catch (e: Exception) { false }
        if (inAssets) return true
        return try {
            ctx.assets.open("server_pubkey.crt").use { true }
        } catch (e: Exception) { false }
    }

    /**
     * 当前唯一信任的服务端证书：已下发保存的新证书优先，否则打包内置证书。
     * 换证保存后旧内置证书立即失效，不再双信任——旧私钥不能再冒充服务端或下发证书。
     * 已保存证书损坏时明确失败（返回 null），不静默退回旧内置证书。
     * 与 [installCertChain] 共用同一把锁同步读，避免 rename 窗口读到中间状态退回内置旧证书。
     */
    fun currentCert(ctx: Context): X509Certificate? = synchronized(this) {
        val f = downloadedCertFile(ctx)
        if (f.exists()) {
            loadDownloadedCert(ctx)
        } else {
            loadAssetCert(ctx) ?: loadBuildConfigCert()
        }
    }

    fun trustedPublicKeys(ctx: Context): List<PublicKey> {
        if (pubLoaded) return cachedPubs
        synchronized(this) {
            if (pubLoaded) return cachedPubs
            val cert = currentCert(ctx)
            cachedCert = cert
            cachedHasSource = cert != null || hasCertSource(ctx)
            cachedCertFp = cert?.let { certFingerprint(it) } ?: ""
            cachedPubs = cert?.let { listOf(it.publicKey) } ?: emptyList()
            pubLoaded = true
            if (cachedPubs.isEmpty()) {
                if (cachedHasSource) Diag.log("[证书] 证书来源存在但解析不出可用证书，拒绝放行（不退回开发兜底）")
                else Diag.log("[证书] 未找到服务端证书来源（内置或已下发）")
            }
            return cachedPubs
        }
    }

    fun serverPublicKey(ctx: Context): PublicKey? = trustedPublicKeys(ctx).firstOrNull()

    /** 当前生效证书指纹（已下发优先，否则内置），入网时上报服务端校验。 */
    fun currentCertFingerprint(ctx: Context): String = synchronized(this) {
        trustedPublicKeys(ctx)
        cachedCertFp
    }

    fun certFingerprint(cert: X509Certificate): String =
        java.security.MessageDigest.getInstance("SHA-256").digest(cert.encoded)
            .joinToString(":") { "%02X".format(it) }

    private fun loadDownloadedCert(ctx: Context): X509Certificate? = try {
        val f = downloadedCertFile(ctx)
        if (f.exists() && f.length() in 1..MAX_SAVED_CERT_LEN) parseCert(f.readBytes()) else null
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
     * 应用服务端下发的过渡链：每环证书由上一环私钥签名（域隔离数据见类注释），
     * 从当前信任证书逐环验签前进，离线期间连换多次也能追上。
     *
     * 连续性（全有全无）：先解析全部环定位当前信任证书——指纹匹配则从下一环开始，
     * 不在链中则第一环必须由当前证书验签；其后每一环必须逐环验签成功，
     * 任一环解析/尺寸/有效期/公钥强度/验签失败则整链不保存（截断或重放的部分链不能把客户端降到中间证书）。
     * 已越过的环只参与解析定位与尺寸上限，不再校验有效期/验签（旧证过期不阻断追赶）；
     * 本次将要信任的每一环都校验有效期与公钥类型/强度。
     *
     * 返回 Pair(最终信任证书指纹, 是否变化)；无变化也返回指纹供服务端标记，调用方据 changed 决定是否断开重连。
     * 验链或保存失败返回 null，旧信任保持不变。
     */
    fun installCertChain(ctx: Context, chain: org.json.JSONArray?): Pair<String, Boolean>? =
        synchronized(this) {
            val initial = currentCert(ctx) ?: run {
                Diag.log("[证书] 无当前信任证书，无法验过渡链，拒绝保存")
                return@synchronized null
            }
            val initialFp = certFingerprint(initial)
            if (chain == null || chain.length() == 0) {
                refreshCacheLocked(initial)
                return@synchronized Pair(initialFp, false)
            }
            if (chain.length() > MAX_CHAIN_LEN) {
                Diag.log("[证书] 过渡链过长（${chain.length()} 环，上限 $MAX_CHAIN_LEN），整链拒绝")
                return@synchronized null
            }

            // 解析全部环并做尺寸上限；任一环不合规整链拒绝，不跳过、不部分保存。
            val certs = ArrayList<X509Certificate>(chain.length())
            val sigs = ArrayList<ByteArray>(chain.length())
            for (i in 0 until chain.length()) {
                val step = chain.optJSONObject(i) ?: run {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环格式无效，整链拒绝"); return@synchronized null
                }
                val certText = step.optString("cert")
                if (certText.isBlank() || certText.length > MAX_CERT_TEXT_LEN) {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环证书文本为空或超限，整链拒绝"); return@synchronized null
                }
                val cert = parseCertText(certText) ?: run {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环证书解析失败，整链拒绝"); return@synchronized null
                }
                val sigText = step.optString("sig")
                if (sigText.isBlank() || sigText.length > MAX_SIG_LEN * 4) {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环签名为空或超限，整链拒绝"); return@synchronized null
                }
                val sig = try {
                    Base64.decode(sigText, Base64.DEFAULT)
                } catch (e: Exception) { null } ?: run {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环签名解码失败，整链拒绝"); return@synchronized null
                }
                if (sig.isEmpty() || sig.size > MAX_SIG_LEN) {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环签名长度超限，整链拒绝"); return@synchronized null
                }
                certs.add(cert)
                sigs.add(sig)
            }

            // 定位当前信任证书：匹配则从下一环开始；不在链中则从第一环开始且必须由当前证书验签。
            val matchIdx = certs.indexOfFirst { certFingerprint(it) == initialFp }
            var cur = initial
            for (i in (matchIdx + 1) until certs.size) {
                val next = certs[i]
                if (!isUsableCert(next)) {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环证书已过期/未生效或公钥类型/强度不合格，整链拒绝")
                    return@synchronized null
                }
                if (!verifyWith(cur.publicKey, ROTATE_DOMAIN + next.encoded, sigs[i])) {
                    Diag.log("[证书] 过渡链第 ${i + 1} 环验签失败，整链拒绝保存")
                    return@synchronized null
                }
                cur = next
            }

            val finalFp = certFingerprint(cur)
            if (finalFp == initialFp) {
                refreshCacheLocked(initial)
                return@synchronized Pair(finalFp, false)
            }
            if (!saveCertLocked(ctx, cur)) return@synchronized null
            refreshCacheLocked(cur)
            Diag.log("[证书] 已保存新服务端证书指纹=$finalFp（旧证书失效）")
            Pair(finalFp, true)
        }

    /** 调用方须持有 this 锁。把缓存直接更新为已确认的信任证书，避免清缓存后重读的竞态窗口。 */
    private fun refreshCacheLocked(cert: X509Certificate) {
        cachedCert = cert
        cachedHasSource = true
        cachedCertFp = certFingerprint(cert)
        cachedPubs = listOf(cert.publicKey)
        pubLoaded = true
    }

    /**
     * 临时文件 + fsync + renameTo 直接替换（同目录 rename 原子覆盖目标，不先 delete 留窗口）。
     * 任一步失败保留旧文件并清理临时文件。调用方须持有 this 锁。
     */
    private fun saveCertLocked(ctx: Context, cert: X509Certificate): Boolean {
        val pem = "-----BEGIN CERTIFICATE-----\n" +
            Base64.encodeToString(cert.encoded, Base64.NO_WRAP).chunked(64).joinToString("\n") +
            "\n-----END CERTIFICATE-----\n"
        val tmp = File(ctx.filesDir, "server-cert.pem.tmp")
        return try {
            FileOutputStream(tmp).use { out ->
                out.write(pem.toByteArray(Charsets.US_ASCII))
                out.flush()
                out.fd.sync()
            }
            if (!tmp.renameTo(downloadedCertFile(ctx))) {
                throw java.io.IOException("rename failed")
            }
            // 目录项落盘（尽力而为，失败不回滚已生效的 rename）
            try {
                FileInputStream(ctx.filesDir).use { it.channel.force(true) }
            } catch (e: Exception) { /* 部分文件系统不支持目录 fsync */ }
            true
        } catch (e: Exception) {
            try { tmp.delete() } catch (ignored: Exception) { }
            Diag.log("[证书] 保存新证书失败（旧证书保留）：${e.message}")
            false
        }
    }

    /**
     * 解析并校验待导入证书（不保存）：按内容识别 PEM/DER/base64（后缀不限），
     * 校验有效期与公钥强度；供导入前弹窗展示新指纹、用户确认后再 [importCert]。
     */
    private fun parseImportCert(bytes: ByteArray): X509Certificate? {
        if (bytes.isEmpty() || bytes.size > MAX_SAVED_CERT_LEN) {
            Diag.log("[证书] 本地导入证书文件为空或超限，拒绝导入")
            return null
        }
        val cert = parseCert(bytes)
            ?: parseCertText(String(bytes, Charsets.US_ASCII))
            ?: run {
                Diag.log("[证书] 本地导入证书解析失败（非 PEM/DER 证书内容），拒绝导入")
                return null
            }
        if (!isUsableCert(cert)) {
            Diag.log("[证书] 本地导入证书已过期/未生效或公钥类型/强度不合格，拒绝导入")
            return null
        }
        return cert
    }

    /** 待导入证书指纹预览（解析+校验，不落盘不换信任）；不合格返回 null。 */
    fun previewImportCertFingerprint(bytes: ByteArray): String? =
        parseImportCert(bytes)?.let { certFingerprint(it) }

    /** 本地导入证书：重新解析校验后原子保存为当前信任证书（旧信任失效）。成功返回指纹，失败返回 null 且旧信任不变。 */
    fun importCert(ctx: Context, bytes: ByteArray): String? = synchronized(this) {
        // 确认后重新解析校验再保存，不信任预览阶段的中间结果
        val cert = parseImportCert(bytes) ?: return@synchronized null
        if (!saveCertLocked(ctx, cert)) return@synchronized null
        refreshCacheLocked(cert)
        val fp = certFingerprint(cert)
        Diag.log("[证书] 已本地导入服务端证书指纹=$fp（旧证书失效）")
        fp
    }

    private fun parseCertText(text: String): X509Certificate? {
        val t = text.trim()
        parseCert(t.toByteArray(Charsets.US_ASCII))?.let { return it }
        return try {
            parseCert(Base64.decode(t.replace(Regex("\\s+"), ""), Base64.DEFAULT))
        } catch (e: Exception) { null }
    }

    /**
     * 将要信任的证书须在有效期内且公钥强度合格：RSA >= 2048（指数为 >=3 的奇数），
     * EC 仅 NIST P-256/P-384/P-521 且公钥点在曲线上，其他类型一律拒绝。
     */
    private fun isUsableCert(cert: X509Certificate): Boolean {
        try {
            cert.checkValidity()
        } catch (e: Exception) {
            return false
        }
        return isUsableKey(cert.publicKey)
    }

    private fun isUsableKey(pub: PublicKey): Boolean = when (pub) {
        is RSAPublicKey ->
            pub.modulus.bitLength() >= 2048 &&
                pub.publicExponent >= BigInteger.valueOf(3) &&
                pub.publicExponent.testBit(0)
        is ECPublicKey -> isAllowedEcKey(pub)
        else -> false
    }

    private val allowedEcSpecs: List<ECParameterSpec> by lazy {
        listOf("secp256r1", "secp384r1", "secp521r1").mapNotNull { name ->
            try {
                val ap = AlgorithmParameters.getInstance("EC")
                ap.init(ECGenParameterSpec(name))
                ap.getParameterSpec(ECParameterSpec::class.java)
            } catch (e: Exception) { null }
        }
    }

    private fun isAllowedEcKey(key: ECPublicKey): Boolean {
        val params = key.params ?: return false
        val w = key.w ?: return false
        if (w == ECPoint.POINT_INFINITY) return false
        // 曲线参数须与某条允许的 NIST 曲线逐项一致（只比字段长度会放过同长度的 secp256k1 等）
        return allowedEcSpecs.any { spec -> sameEcParams(params, spec) && isOnCurve(w, spec) }
    }

    private fun sameEcParams(a: ECParameterSpec, b: ECParameterSpec): Boolean {
        val fa = a.curve.field as? ECFieldFp ?: return false
        val fb = b.curve.field as? ECFieldFp ?: return false
        return fa.p == fb.p &&
            a.curve.a == b.curve.a &&
            a.curve.b == b.curve.b &&
            a.generator.affineX == b.generator.affineX &&
            a.generator.affineY == b.generator.affineY &&
            a.order == b.order &&
            a.cofactor == b.cofactor
    }

    private fun isOnCurve(w: ECPoint, spec: ECParameterSpec): Boolean {
        val p = (spec.curve.field as? ECFieldFp)?.p ?: return false
        val x = w.affineX
        val y = w.affineY
        if (x.signum() < 0 || x >= p || y.signum() < 0 || y >= p) return false
        val lhs = y.multiply(y).mod(p)
        val rhs = x.multiply(x).multiply(x)
            .add(spec.curve.a.multiply(x))
            .add(spec.curve.b)
            .mod(p)
        return lhs == rhs
    }

    private fun verifyWith(pub: PublicKey, data: ByteArray, sig: ByteArray): Boolean = try {
        val algo = when (pub) {
            is ECPublicKey -> "SHA256withECDSA"
            is RSAPublicKey -> "SHA256withRSA"
            else -> return false
        }
        val s = Signature.getInstance(algo)
        s.initVerify(pub); s.update(data); s.verify(sig)
    } catch (e: Exception) { false }

    private fun parseCert(bytes: ByteArray): X509Certificate? = try {
        CertificateFactory.getInstance("X.509")
            .generateCertificate(ByteArrayInputStream(bytes)) as X509Certificate
    } catch (e: Exception) {
        // 不逐次记日志防刷屏；失败由调用方汇总一条日志
        null
    }

    /**
     * 验证服务端对 nonce 的签名（域隔离数据见类注释）。按公钥类型选择算法：EC→SHA256withECDSA，RSA→SHA256withRSA。
     * - 完全无证书来源：仅 DEBUG 构建放行并告警，正式包一律拒绝（无信任锚不放行 welcome）。
     * - 有来源但解析不出可用证书（损坏/过期/弱公钥）：必须失败，绝不放行。
     */
    fun verifyServerNonce(ctx: Context, nonce: ByteArray, sigBase64: String): Boolean {
        val pubs = trustedPublicKeys(ctx)
        if (pubs.isEmpty()) {
            if (cachedHasSource) {
                Diag.log("[证书] 证书来源存在但无可用证书，服务端身份校验失败")
                return false
            }
            if (!BuildConfig.DEBUG) {
                Diag.log("[证书] 无服务端证书来源，正式包拒绝放行 welcome（请内置或本地导入证书）")
                return false
            }
            Diag.log("[证书] 警告：无服务端证书，DEBUG 构建跳过身份校验（仅限开发调试）")
            return true
        }
        val cert = cachedCert
        if (cert == null || !isUsableCert(cert)) {
            Diag.log("[证书] 当前信任证书已过期/未生效或公钥类型/强度不合格，服务端身份校验失败")
            return false
        }
        if (sigBase64.isBlank() || sigBase64.length > MAX_SIG_LEN * 4) return false
        val sig = try { Base64.decode(sigBase64, Base64.DEFAULT) } catch (e: Exception) { return false }
        if (sig.isEmpty() || sig.size > MAX_SIG_LEN) return false
        return pubs.any { verifyWith(it, WELCOME_DOMAIN + nonce, sig) }
    }
}
