// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0
// Copyright (c) 2026 小声逼逼
package com.bbcast.tv

import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/** 诊断里的隐私遮挡测试 */
class PrivacyTest {
    @Test
    fun masksIpv4KeepingFirstTwoParts() {
        assertEquals("已注册（192.168.x.x）", Privacy.scrub("已注册（192.168.1.23）", emptyList()))
        assertEquals("http://10.0.x.x:6688", Privacy.scrub("http://10.0.2.15:6688", emptyList()))
    }

    @Test
    fun keepsVersionNumbersAndLongerDottedStrings() {
        assertEquals("BB Cast 0.15.0", Privacy.scrub("BB Cast 0.15.0", emptyList()))
        // 五段的不是 IPv4（例如某些版本号），不动
        assertEquals("1.2.3.4.5", Privacy.scrub("1.2.3.4.5", emptyList()))
    }

    @Test
    fun replacesNamesLongestFirst() {
        assertEquals("已注册 <名称>（10.0.x.x）", Privacy.scrub("已注册 客厅电视 (2)（10.0.2.15）", listOf("客厅电视", "客厅电视 (2)")))
        assertEquals("网页已连接：<名称>，共 1 台", Privacy.scrub("网页已连接：iPhone · Safari，共 1 台", listOf("iPhone · Safari")))
    }

    @Test
    fun keepsAppNameWhenTvNameIsPartOfIt() {
        // 模拟器的电视名叫“BB”
        assertEquals("BB Cast 已注册 <名称>", Privacy.scrub("BB Cast 已注册 BB", listOf("BB")))
    }

    @Test
    fun ignoresBlankNames() {
        assertEquals("abc", Privacy.scrub("abc", listOf("", " ")))
    }

    @Test
    fun scrubsDiagnosticsBeforeEscapingAndPreservesKeysAndModel() {
        // 名称带引号或反斜杠不会因 JSON 转义而漏掉；短名称（如“tv”“Sony”）不会误伤 JSON 键名、包名或硬件型号
        val root = JSONObject()
            .put("device", JSONObject().put("brand", "Sony").put("model", "BRAVIA 4K").put("tv", true))
            .put("app", JSONObject().put("remoteError", "192.168.1.9 连接失败").put("updateState", "失败：http://10.0.2.2:8765"))
            .put("features", JSONArray().put(JSONObject().put("id", "tv").put("note", "Alex\"s WiFi")))
            .put("checks", JSONArray().put(JSONObject().put("name", "实测：局域网广播").put("detail", "已注册 tv（192.168.1.9）")))
            .put("log", JSONArray().put("授权请求：Alex\"s iPhone（192.168.1.20）未允许").put("包名 com.bbcast.tv"))
            .put("keys", JSONArray().put("DOWN 标准 2ms Alex\\PC @com.sony.dtv"))
            .put("crash", "最近日志：Alex\"s WiFi 192.168.1.1")
        val names = listOf("tv", "Sony", "BRAVIA 4K", "Alex\"s WiFi", "Alex\"s iPhone", "Alex\\PC")
        Privacy.scrubDiagnostics(root, names)

        assertEquals("Sony", root.getJSONObject("device").getString("brand"))
        assertEquals("BRAVIA 4K", root.getJSONObject("device").getString("model"))
        assertTrue(root.getJSONObject("device").getBoolean("tv"))
        assertEquals("tv", root.getJSONArray("features").getJSONObject(0).getString("id"))
        assertEquals("<名称>", root.getJSONArray("features").getJSONObject(0).getString("note"))
        assertEquals("已注册 <名称>（192.168.x.x）", root.getJSONArray("checks").getJSONObject(0).getString("detail"))
        assertEquals("授权请求：<名称>（192.168.x.x）未允许", root.getJSONArray("log").getString(0))
        assertEquals("192.168.x.x 连接失败", root.getJSONObject("app").getString("remoteError"))
        assertEquals("失败：http://10.0.x.x:8765", root.getJSONObject("app").getString("updateState"))
        assertEquals("DOWN 标准 2ms <名称> @com.sony.dtv", root.getJSONArray("keys").getString(0))
        assertEquals("最近日志：<名称> 192.168.x.x", root.getString("crash"))
        // 序列化后的整份 JSON 依然合法且不包含带引号的真实设备名
        val text = root.toString(2)
        assertTrue(!text.contains("Alex") && JSONObject(text).getJSONObject("device").getBoolean("tv"))
    }
}
