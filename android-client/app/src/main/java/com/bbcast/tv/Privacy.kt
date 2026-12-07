// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0
// Copyright (c) 2026 小声逼逼
package com.bbcast.tv

import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.CopyOnWriteArraySet

/**
 * 导出诊断前去掉隐私：诊断文件是给用户贴到公开 issue 里的。
 * 名称（电视名、Wi-Fi 名、已授权/被拒/已移除设备名、局域网里别的电视名）换成 <名称>，IPv4 只留前两段。
 * 令牌、配对码、IP 控制密钥本来就不进诊断。
 */
object Privacy {
    private val ipv4 = Regex("""(?<![\d.])(\d{1,3})\.(\d{1,3})\.\d{1,3}\.\d{1,3}(?![\d.])""")

    /** 应用名先换成占位，免得电视名恰好是它的一部分（模拟器的电视名就叫“BB”）时把应用名也换掉 */
    private const val APP = "BB Cast"
    private const val APP_HOLD = "\u0000APP\u0000"

    /** 记住运行期间出现过的外部名称，确保被移除设备、被拒请求或改名前的旧名称留在日志里时也能脱敏 */
    private val seen = CopyOnWriteArraySet<String>()

    fun note(name: String?) {
        if (!name.isNullOrBlank()) seen.add(name)
    }

    fun seenNames(): Set<String> = seen

    fun scrub(text: String, names: Collection<String>): String {
        var s = text.replace(APP, APP_HOLD)
        // 长的先换：“客厅电视 (2)”里含“客厅电视”；前后不紧邻包名和路径字符，避免电视名叫“tv”时把 com.bbcast.tv 换掉
        for (n in names.filter { it.isNotBlank() }.distinct().sortedByDescending { it.length }) {
            s = Regex("(?<![A-Za-z0-9_./])${Regex.escape(n)}(?![A-Za-z0-9_./])").replace(s, "<名称>")
        }
        s = ipv4.replace(s) { "${it.groupValues[1]}.${it.groupValues[2]}.x.x" }
        return s.replace(APP_HOLD, APP)
    }

    /** 只对诊断里含自由文本的字段值做脱敏，不碰 JSON 键名、包名或硬件型号，且在 JSON 转义之前执行 */
    fun scrubDiagnostics(root: JSONObject, names: Collection<String>) {
        root.optJSONObject("app")?.let { app ->
            if (app.has("remoteError")) app.put("remoteError", scrub(app.getString("remoteError"), names))
            if (app.has("updateState")) app.put("updateState", scrub(app.getString("updateState"), names))
        }
        root.optJSONArray("features")?.let { arr ->
            for (i in 0 until arr.length()) {
                val item = arr.getJSONObject(i)
                item.put("note", scrub(item.getString("note"), names))
            }
        }
        root.optJSONArray("checks")?.let { arr ->
            for (i in 0 until arr.length()) {
                val item = arr.getJSONObject(i)
                item.put("detail", scrub(item.getString("detail"), names))
            }
        }
        for (field in listOf("log", "keys")) {
            root.optJSONArray(field)?.let { arr ->
                for (i in 0 until arr.length()) arr.put(i, scrub(arr.getString(i), names))
            }
        }
        if (root.has("crash")) root.put("crash", scrub(root.getString("crash"), names))
    }
}
