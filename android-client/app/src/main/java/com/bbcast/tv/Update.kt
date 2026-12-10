// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0
// Copyright (c) 2026 小声逼逼
package com.bbcast.tv

import android.content.Context
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import kotlin.concurrent.thread

/**
 * 在线升级：打开 BB Cast 时读一次 latest.json，有新版本就在主界面提醒；
 * 用户按“更新”后下载、核对大小和 SHA-256、包名和版本号，再交给推送的安装流程（系统弹安装确认，签名不对系统会拒绝）。
 * 只发一个不带设备信息的 GET；设置 › 关于 里可以关掉自动检查（默认开）。
 */
object Update {
    data class Latest(
        val versionCode: Long,
        val versionName: String,
        val url: String,
        val size: Long,
        val sha256: String,
        val notes: Map<String, String>,
        val fallbackSources: List<String> = emptyList(),
    )

    sealed class State {
        object Idle : State()
        object Checking : State()
        object UpToDate : State()
        data class Available(val latest: Latest) : State()
        data class Downloading(val latest: Latest, val percent: Int) : State()
        /** 手动检查失败或下载、校验失败：原因给用户看。自动检查失败不打扰用户，只记日志 */
        data class Failed(val reason: Msg) : State()
    }

    @Volatile var state: State = State.Idle
        private set

    private var checkedThisLaunch = false

    fun autoCheck(ctx: Context) = prefs(ctx).getBoolean("autoUpdateCheck", true)

    fun setAutoCheck(ctx: Context, on: Boolean) = prefs(ctx).edit().putBoolean("autoUpdateCheck", on).apply()

    /** 主界面启动时调用：每次打开 BB Cast（进程）检查一次 */
    fun checkOnLaunch(ctx: Context) {
        if (checkedThisLaunch || !autoCheck(ctx)) return
        checkedThisLaunch = true
        check(ctx, manual = false)
    }

    fun check(ctx: Context, manual: Boolean) {
        if (state is State.Checking || state is State.Downloading) return
        state = State.Checking
        lastAvailable = null
        val app = ctx.applicationContext
        thread {
            state = try {
                val latest = fetchLatest(sources(BuildConfig.UPDATE_URL)) { get(it).decodeToString() }
                val current = app.packageManager.getPackageInfo(app.packageName, 0).longVersionCode
                Diag.result("在线升级", "最新 ${latest.versionName}（${latest.versionCode}），当前 $current")
                if (latest.versionCode > current) {
                    lastAvailable = latest
                    State.Available(latest)
                } else State.UpToDate
            } catch (e: Exception) {
                Diag.result("在线升级", "检查失败：$e")
                val reason = Msg(if (e is IOException) R.string.upd_err_network else R.string.upd_err_format)
                if (manual) State.Failed(reason) else State.Idle
            }
        }
    }

    /** 下载并校验，通过后交给推送的安装流程；不通过就删掉文件并显示原因 */
    fun download(ctx: Context) {
        val latest = (state as? State.Available)?.latest ?: (state as? State.Failed)?.let { lastAvailable } ?: return
        lastAvailable = latest
        state = State.Downloading(latest, 0)
        val app = ctx.applicationContext
        thread {
            val f = File(app.cacheDir, "update.apk")
            try {
                downloadWithFallback(latest, f) { state = State.Downloading(latest, it) }
                val bad = verify(f.length(), sha256(f), latest)
                    ?: app.packageManager.getPackageArchiveInfo(f.path, 0).let { info ->
                        val current = app.packageManager.getPackageInfo(app.packageName, 0).longVersionCode
                        when {
                            info == null || info.packageName != app.packageName -> R.string.upd_err_package
                            info.longVersionCode <= current -> R.string.upd_err_version
                            else -> null
                        }
                    }
                if (bad != null) {
                    Diag.result("在线升级", "${latest.versionName} 校验不通过：${Lang.log(bad)}")
                    f.delete()
                    state = State.Failed(Msg(bad))
                    return@thread
                }
                Diag.result("在线升级", "${latest.versionName} 已下载并校验通过，交给系统安装")
                state = State.Idle
                Pushes.installLocal(f, "BB Cast ${latest.versionName}.apk", app.getString(R.string.update_from))
            } catch (e: IOException) {
                Diag.result("在线升级", "下载 ${latest.versionName} 失败：$e")
                f.delete()
                state = State.Failed(Msg(R.string.upd_err_network))
            }
        }
    }

    /** 下载失败后“重试”用 */
    private var lastAvailable: Latest? = null

    /** 失败后的“重试”：下载或校验失败就重新下载，检查失败就重新检查 */
    fun retry(ctx: Context) = if (lastAvailable != null) download(ctx) else check(ctx, manual = true)

    /** 导出诊断用：当前升级状态摘要 */
    fun diagState(): String = when (val s = state) {
        State.Idle -> "未检查"
        State.Checking -> "正在检查"
        State.UpToDate -> "已是最新"
        is State.Available -> "有新版本 ${s.latest.versionName}"
        is State.Downloading -> "正在下载 ${s.latest.versionName} ${s.percent}%"
        is State.Failed -> "失败：${Lang.log(s.reason)}"
    }

    // ---------- 纯逻辑（单元测试 UpdateTest） ----------

    fun sources(raw: String): List<String> = raw.split(',').map { it.trim() }.filter { it.isNotEmpty() }

    /** 按顺序尝试读取各更新源，首个解析成功的返回并将剩余源记入 fallbackSources；全部失败时抛出最后一个异常 */
    fun fetchLatest(urls: List<String>, fetch: (String) -> String): Latest {
        var lastErr: Exception? = null
        for ((i, u) in urls.withIndex()) {
            try {
                return parse(fetch(u), u).copy(fallbackSources = urls.drop(i + 1))
            } catch (e: Exception) {
                Diag.log("[升级] 更新源 $u 不可用：${e.message ?: e}")
                lastErr = e
            }
        }
        throw lastErr ?: IOException("No update URL configured")
    }

    /** latest.json：{ versionCode, versionName, url, size, sha256, notes: { 语言: 说明 } }；url 支持相对于 baseUrl 的文件名 */
    fun parse(json: String, baseUrl: String? = null): Latest {
        val o = JSONObject(json)
        val notes = o.optJSONObject("notes")
        val rawUrl = o.getString("url")
        val resolvedUrl = if (baseUrl != null) URL(URL(baseUrl), rawUrl).toString() else rawUrl
        return Latest(
            o.getLong("versionCode"), o.getString("versionName"), resolvedUrl, o.getLong("size"),
            o.getString("sha256").lowercase(), notes?.keys()?.asSequence()?.associateWith { notes.getString(it) } ?: emptyMap(),
        )
    }

    /** 大小、SHA-256 和 latest.json 对不上时返回原因（文案编号），对得上返回 null */
    fun verify(size: Long, sha256: String, latest: Latest): Int? = when {
        size != latest.size -> R.string.upd_err_size
        !sha256.equals(latest.sha256, ignoreCase = true) -> R.string.upd_err_hash
        else -> null
    }

    fun sha256(f: File): String {
        val md = MessageDigest.getInstance("SHA-256")
        f.inputStream().use { input ->
            val buf = ByteArray(256 * 1024)
            while (true) {
                val n = input.read(buf)
                if (n < 0) break
                md.update(buf, 0, n)
            }
        }
        return md.digest().joinToString("") { "%02x".format(it) }
    }

    /** 当前语言的更新说明：没有就用英文 */
    fun notes(ctx: Context, latest: Latest): String {
        val lang = Lang.app(ctx)
        return latest.notes[lang] ?: latest.notes["en"] ?: ""
    }

    // ---------- 网络 ----------

    /** 不带任何设备信息；GitHub 的 latest/download 地址会跳转到附件，HttpURLConnection 默认跟随同协议跳转 */
    private fun open(url: String) = (URL(url).openConnection() as HttpURLConnection).apply {
        connectTimeout = 8000
        readTimeout = 15000
        setRequestProperty("User-Agent", "BB-Cast")
    }

    private fun get(url: String): ByteArray {
        val c = open(url)
        try {
            if (c.responseCode != 200) throw IOException("HTTP ${c.responseCode}")
            return c.inputStream.use { it.readBytes() }
        } finally {
            c.disconnect()
        }
    }

    /** 首选源下载中途失败时，依次尝试备用源（要求版本号、大小与 SHA-256 完全一致才采用） */
    private fun downloadWithFallback(latest: Latest, to: File, progress: (Int) -> Unit) {
        try {
            download(latest.url, to, progress)
            return
        } catch (firstErr: IOException) {
            for (src in latest.fallbackSources) {
                try {
                    val alt = parse(get(src).decodeToString(), src)
                    if (alt.versionCode != latest.versionCode || alt.size != latest.size || alt.sha256 != latest.sha256) {
                        Diag.log("[升级] 备用源 $src 与首选版本信息不一致，跳过")
                        continue
                    }
                    to.delete()
                    progress(0)
                    download(alt.url, to, progress)
                    return
                } catch (e: Exception) {
                    Diag.log("[升级] 备用源 $src 下载失败：${e.message ?: e}")
                }
            }
            throw firstErr
        }
    }

    private fun download(url: String, to: File, progress: (Int) -> Unit) {
        val c = open(url)
        try {
            if (c.responseCode != 200) throw IOException("HTTP ${c.responseCode}")
            val total = c.contentLengthLong
            var done = 0L
            var shown = -1
            c.inputStream.use { input ->
                to.outputStream().use { out ->
                    val buf = ByteArray(256 * 1024)
                    while (true) {
                        val n = input.read(buf)
                        if (n < 0) break
                        out.write(buf, 0, n)
                        done += n
                        val pct = if (total > 0) (done * 100 / total).toInt() else 0
                        if (pct != shown) { shown = pct; progress(pct) }
                    }
                }
            }
        } finally {
            c.disconnect()
        }
    }

    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
}
