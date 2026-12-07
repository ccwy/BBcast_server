// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0
// Copyright (c) 2026 小声逼逼
package com.bbcast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test
import java.io.File

/** 在线升级：latest.json 解析、下载后的大小和哈希校验测试 */
class UpdateTest {
    private val json = """
        {"versionCode": 30, "versionName": "1.0.0", "url": "https://example.com/bb-cast-1.0.0.apk",
         "size": 12345, "sha256": "ABCDEF0123", "notes": {"en": "First release", "zh-CN": "首次发布"}}
    """

    @Test
    fun parsesLatestJson() {
        val l = Update.parse(json)
        assertEquals(30L, l.versionCode)
        assertEquals("1.0.0", l.versionName)
        assertEquals("https://example.com/bb-cast-1.0.0.apk", l.url)
        assertEquals(12345L, l.size)
        // 哈希统一成小写，和 Update.sha256 的输出比较
        assertEquals("abcdef0123", l.sha256)
        assertEquals(mapOf("en" to "First release", "zh-CN" to "首次发布"), l.notes)
    }

    @Test
    fun notesAreOptional() {
        val l = Update.parse("""{"versionCode": 1, "versionName": "a", "url": "u", "size": 1, "sha256": "x"}""")
        assertEquals(emptyMap<String, String>(), l.notes)
    }

    @Test(expected = Exception::class)
    fun missingFieldThrows() {
        Update.parse("""{"versionCode": 1, "versionName": "a", "url": "u", "size": 1}""")
    }

    @Test(expected = Exception::class)
    fun notJsonThrows() {
        Update.parse("<html>404</html>")
    }

    @Test
    fun verifyChecksSizeThenHash() {
        val l = Update.parse(json)
        assertNull(Update.verify(12345, "abcdef0123", l))
        assertNull(Update.verify(12345, "ABCDEF0123", l))
        assertEquals(R.string.upd_err_size, Update.verify(12344, "abcdef0123", l))
        assertEquals(R.string.upd_err_hash, Update.verify(12345, "abcdef0124", l))
    }

    @Test
    fun sha256OfFile() {
        val f = File.createTempFile("bbcast", ".bin").apply { writeText("abc"); deleteOnExit() }
        // “abc”的 SHA-256 是标准测试向量
        assertEquals("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", Update.sha256(f))
    }

    @Test
    fun resolvesRelativeApkUrlAndFallsBackAcrossSources() {
        val urls = Update.sources("https://a.example.com/bb-cast/dl/latest.json, https://b.example.com/releases/latest.json")
        assertEquals(listOf("https://a.example.com/bb-cast/dl/latest.json", "https://b.example.com/releases/latest.json"), urls)

        // 首源正常返回相对文件名时，解析成同源完整地址，并保留备选源
        val primary = Update.fetchLatest(urls) { u ->
            assertEquals("https://a.example.com/bb-cast/dl/latest.json", u)
            """{"versionCode": 32, "versionName": "1.1.0", "url": "bb-cast-1.1.0.apk", "size": 100, "sha256": "aa"}"""
        }
        assertEquals("https://a.example.com/bb-cast/dl/bb-cast-1.1.0.apk", primary.url)
        assertEquals(listOf("https://b.example.com/releases/latest.json"), primary.fallbackSources)

        // 首源网络失败时，自动回退到第二源
        val fallback = Update.fetchLatest(urls) { u ->
            if (u.startsWith("https://a.")) throw java.io.IOException("timeout")
            """{"versionCode": 32, "versionName": "1.1.0", "url": "https://b.example.com/files/bb-cast-1.1.0.apk", "size": 100, "sha256": "aa"}"""
        }
        assertEquals("https://b.example.com/files/bb-cast-1.1.0.apk", fallback.url)
        assertEquals(emptyList<String>(), fallback.fallbackSources)
    }
}
