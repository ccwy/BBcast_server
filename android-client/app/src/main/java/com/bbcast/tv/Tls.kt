package com.bbcast.tv

import android.content.Context
import android.util.Base64
import okhttp3.OkHttpClient
import java.io.ByteArrayInputStream
import java.security.KeyStore
import java.security.SecureRandom
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import javax.net.ssl.SSLContext
import javax.net.ssl.TrustManager
import javax.net.ssl.TrustManagerFactory
import javax.net.ssl.X509TrustManager

/**
 * 统一的 TLS 客户端：同时信任「系统 CA」与「打包时注入的默认公钥（服务器 CA 证书，BuildConfig.SERVER_PUBKEY）」，
 * 任意一个校验通过即可。
 * - 直连服务器 TLS 端口时：由注入的 CA 完成固定校验；
 * - 经沙箱/反代（平台证书）访问时：由系统 CA 信任平台证书。
 * 这样“默认公钥”由 GitHub Actions Secrets 在打包时注入，不写死、不进仓库，同时兼容测试用的代理链路。
 */
object Tls {
    fun client(ctx: Context): OkHttpClient {
        val b = OkHttpClient.Builder()
        val ca: X509Certificate? = loadInjectedCa() ?: loadAssetCa(ctx)
        if (ca != null) {
            try {
                val composite = CompositeX509TrustManager(listOf(systemTrustManager(), caTrustManager(ca)))
                val ssl = SSLContext.getInstance("TLS")
                ssl.init(null, arrayOf<TrustManager>(composite), SecureRandom())
                b.sslSocketFactory(ssl.socketFactory, composite)
            } catch (e: Exception) {
                Diag.log("配置 TLS 失败，回退系统信任：$e")
            }
        }
        return b.build()
    }

    /** 打包注入的默认公钥：SERVER_PUBKEY = 服务器 CA 证书的 Base64（PEM 或 DER 均可） */
    private fun loadInjectedCa(): X509Certificate? {
        val b64 = BuildConfig.SERVER_PUBKEY
        if (b64.isBlank()) return null
        return try {
            val der = Base64.decode(b64, Base64.DEFAULT)
            CertificateFactory.getInstance("X.509")
                .generateCertificate(ByteArrayInputStream(der)) as X509Certificate
        } catch (e: Exception) {
            Diag.log("解析注入公钥失败：$e")
            null
        }
    }

    private fun loadAssetCa(ctx: Context): X509Certificate? = try {
        CertificateFactory.getInstance("X.509").generateCertificate(ctx.assets.open("ca.crt")) as X509Certificate
    } catch (_: Exception) {
        null
    }

    private fun systemTrustManager(): X509TrustManager {
        val tmf = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm())
        tmf.init(null as KeyStore?)
        return tmf.trustManagers.filterIsInstance<X509TrustManager>().first()
    }

    private fun caTrustManager(ca: X509Certificate): X509TrustManager {
        val ks = KeyStore.getInstance(KeyStore.getDefaultType()).apply { load(null, null) }
        ks.setCertificateEntry("bbcast-ca", ca)
        val tmf = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm())
        tmf.init(ks)
        return tmf.trustManagers.filterIsInstance<X509TrustManager>().first()
    }

    /** 同时信任多个 TrustManager：任意一个校验通过即视为通过 */
    private class CompositeX509TrustManager(private val delegates: List<X509TrustManager>) : X509TrustManager {
        override fun checkClientTrusted(chain: Array<out X509Certificate>?, authType: String?) {
            var last: Exception? = null
            for (d in delegates) {
                try { d.checkClientTrusted(chain, authType); return } catch (e: Exception) { last = e }
            }
            throw java.security.cert.CertificateException(last)
        }

        override fun checkServerTrusted(chain: Array<out X509Certificate>?, authType: String?) {
            var last: Exception? = null
            for (d in delegates) {
                try { d.checkServerTrusted(chain, authType); return } catch (e: Exception) { last = e }
            }
            throw java.security.cert.CertificateException(last)
        }

        override fun getAcceptedIssuers(): Array<X509Certificate> =
            delegates.flatMap { it.acceptedIssuers.toList() }.toTypedArray()
    }
}
