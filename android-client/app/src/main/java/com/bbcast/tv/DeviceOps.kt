package com.bbcast.tv

import android.content.ContentUris
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.content.pm.ApplicationInfo
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.os.Environment
import android.provider.CallLog
import android.provider.ContactsContract
import android.provider.MediaStore
import android.provider.Telephony
import android.util.Base64
import org.json.JSONArray
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.io.File

/**
 * 依赖新增权限的「设备操作」：读短信 / 通话记录 / 通讯录 / 文件列表，以及拍照。
 * 全部同步执行，由 CommandRouter 放到 IO 线程调用；无权限时 ContentResolver 会抛 SecurityException，
 * 由上层捕获并把原因回传网页。
 */
object DeviceOps {

    fun smsList(ctx: Context, limit: Int = 30): JSONArray {
        val arr = JSONArray()
        ctx.contentResolver.query(
            Telephony.Sms.CONTENT_URI,
            arrayOf(Telephony.Sms.ADDRESS, Telephony.Sms.BODY, Telephony.Sms.DATE),
            null, null, Telephony.Sms.DATE + " DESC"
        )?.use { c ->
            var n = 0
            while (c.moveToNext() && n < limit) {
                arr.put(
                    JSONObject()
                        .put("address", c.getString(0) ?: "")
                        .put("body", c.getString(1) ?: "")
                        .put("date", c.getLong(2))
                )
                n++
            }
        }
        return arr
    }

    fun callsList(ctx: Context, limit: Int = 30): JSONArray {
        val arr = JSONArray()
        ctx.contentResolver.query(
            CallLog.Calls.CONTENT_URI,
            arrayOf(CallLog.Calls.NUMBER, CallLog.Calls.TYPE, CallLog.Calls.DURATION, CallLog.Calls.DATE),
            null, null, CallLog.Calls.DATE + " DESC"
        )?.use { c ->
            var n = 0
            while (c.moveToNext() && n < limit) {
                arr.put(
                    JSONObject()
                        .put("number", c.getString(0) ?: "")
                        .put("type", c.getInt(1))
                        .put("duration", c.getLong(2))
                        .put("date", c.getLong(3))
                )
                n++
            }
        }
        return arr
    }

    fun contactsList(ctx: Context, limit: Int = 50): JSONArray {
        val arr = JSONArray()
        ctx.contentResolver.query(
            ContactsContract.CommonDataKinds.Phone.CONTENT_URI,
            arrayOf(
                ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME,
                ContactsContract.CommonDataKinds.Phone.NUMBER
            ),
            null, null, ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME + " ASC"
        )?.use { c ->
            var n = 0
            while (c.moveToNext() && n < limit) {
                arr.put(
                    JSONObject()
                        .put("name", c.getString(0) ?: "")
                        .put("number", c.getString(1) ?: "")
                )
                n++
            }
        }
        return arr
    }

    /** 新增联系人：写入本地 RawContacts，再补姓名与手机号。需要 WRITE_CONTACTS 权限。 */
    fun contactsAdd(ctx: Context, name: String?, number: String?): JSONObject {
        val n = (name ?: "").trim()
        val num = (number ?: "").trim()
        if (n.isEmpty()) throw IllegalStateException("缺少联系人姓名")
        if (num.isEmpty()) throw IllegalStateException("缺少联系人号码")
        val resolver = ctx.contentResolver
        val raw = resolver.insert(
            ContactsContract.RawContacts.CONTENT_URI,
            ContentValues().apply {
                put(ContactsContract.RawContacts.ACCOUNT_TYPE, null as String?)
                put(ContactsContract.RawContacts.ACCOUNT_NAME, null as String?)
            }
        ) ?: throw IllegalStateException("创建联系人失败")
        val rawId = ContentUris.parseId(raw)
        try {
            resolver.insert(ContactsContract.Data.CONTENT_URI, ContentValues().apply {
                put(ContactsContract.Data.RAW_CONTACT_ID, rawId)
                put(ContactsContract.Data.MIMETYPE, ContactsContract.CommonDataKinds.StructuredName.CONTENT_ITEM_TYPE)
                put(ContactsContract.CommonDataKinds.StructuredName.DISPLAY_NAME, n)
            })
            resolver.insert(ContactsContract.Data.CONTENT_URI, ContentValues().apply {
                put(ContactsContract.Data.RAW_CONTACT_ID, rawId)
                put(ContactsContract.Data.MIMETYPE, ContactsContract.CommonDataKinds.Phone.CONTENT_ITEM_TYPE)
                put(ContactsContract.CommonDataKinds.Phone.NUMBER, num)
                put(ContactsContract.CommonDataKinds.Phone.TYPE, ContactsContract.CommonDataKinds.Phone.TYPE_MOBILE)
            })
        } catch (e: Exception) {
            try { resolver.delete(raw, null, null) } catch (_: Exception) {}
            throw IllegalStateException("写入联系人失败：${e.message}")
        }
        Diag.log("[通讯录] 已添加 $n $num")
        return JSONObject().put("result", "ok")
    }

    /** 删除联系人：按姓名/号码定位联系人后删除对应 RawContacts。需要 WRITE_CONTACTS 权限。 */
    fun contactsDelete(ctx: Context, name: String?, number: String?): JSONObject {
        val n = (name ?: "").trim()
        val num = (number ?: "").trim()
        if (n.isEmpty() && num.isEmpty()) throw IllegalStateException("缺少联系人信息")
        val sel = StringBuilder()
        val args = ArrayList<String>()
        if (n.isNotEmpty()) {
            sel.append(ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME).append("=?")
            args.add(n)
        }
        if (num.isNotEmpty()) {
            if (sel.isNotEmpty()) sel.append(" AND ")
            sel.append(ContactsContract.CommonDataKinds.Phone.NUMBER).append("=?")
            args.add(num)
        }
        val ids = LinkedHashSet<Long>()
        ctx.contentResolver.query(
            ContactsContract.CommonDataKinds.Phone.CONTENT_URI,
            arrayOf(ContactsContract.CommonDataKinds.Phone.CONTACT_ID),
            sel.toString(), args.toTypedArray(), null
        )?.use { c ->
            while (c.moveToNext()) ids.add(c.getLong(0))
        }
        if (ids.isEmpty()) throw IllegalStateException("未找到该联系人")
        val rawUri = ContactsContract.RawContacts.CONTENT_URI.buildUpon()
            .appendQueryParameter(ContactsContract.CALLER_IS_SYNCADAPTER, "true")
            .build()
        var deleted = 0
        for (id in ids) {
            deleted += ctx.contentResolver.delete(
                rawUri,
                ContactsContract.RawContacts.CONTACT_ID + "=?",
                arrayOf(id.toString()),
            )
        }
        Diag.log("[通讯录] 已删除 ${ids.size} 个联系人（raw=${deleted}）")
        return JSONObject().put("deleted", deleted)
    }

    /** 列出目录（默认外部存储根目录），返回 {path, items:[{name,dir,size,path}]} */
    fun filesList(ctx: Context, path: String?, limit: Int = 100): JSONObject {
        val root = if (path.isNullOrBlank()) Environment.getExternalStorageDirectory() else File(path)
        val arr = JSONArray()
        root.listFiles()?.sortedWith(compareByDescending<File> { it.isDirectory }.thenBy { it.name })?.take(limit)?.forEach { f ->
            arr.put(
                JSONObject()
                    .put("name", f.name)
                    .put("dir", f.isDirectory)
                    .put("size", if (f.isFile) f.length() else 0L)
                    .put("path", f.absolutePath)
            )
        }
        return JSONObject().put("path", root.absolutePath).put("items", arr)
    }

    /** 下载文件：读取指定路径，返回 {name,size,base64}。上限 8MB，避免一次回传过大压垮中继。 */
    fun fileRead(path: String?, maxBytes: Long = 8L * 1024 * 1024): JSONObject {
        if (path.isNullOrBlank()) throw IllegalStateException("缺少文件路径")
        val f = File(path)
        if (!f.isFile) throw IllegalStateException("文件不存在")
        if (f.length() > maxBytes) throw IllegalStateException("文件超过 8MB，暂不支持下载")
        val bytes = f.readBytes()
        return JSONObject()
            .put("name", f.name)
            .put("size", f.length())
            .put("base64", Base64.encodeToString(bytes, Base64.NO_WRAP))
    }

    /** 相册：按时间倒序合并设备图片与视频，返回 {items:[{id,type,name,date,size,width,height,mime,duration}]}。 */
    fun galleryList(ctx: Context, limit: Int = 60): JSONObject {
        val arr = JSONArray()
        val all = ArrayList<Triple<Long, JSONObject, String>>() // date, item, type

        fun scan(uri: android.net.Uri, type: String, withDuration: Boolean) {
            val cols = arrayOf(
                MediaStore.MediaColumns._ID,
                MediaStore.MediaColumns.DISPLAY_NAME,
                MediaStore.MediaColumns.DATE_ADDED,
                MediaStore.MediaColumns.SIZE,
                MediaStore.MediaColumns.WIDTH,
                MediaStore.MediaColumns.HEIGHT,
                MediaStore.MediaColumns.MIME_TYPE,
            )
            val order = MediaStore.MediaColumns.DATE_ADDED + " DESC"
            ctx.contentResolver.query(uri, cols, null, null, order)?.use { c ->
                var n = 0
                while (c.moveToNext() && n < limit) {
                    val id = c.getLong(0)
                    val dateMs = c.getLong(2) * 1000
                    val mime = c.getString(6) ?: if (type == "video") "video/mp4" else "image/jpeg"
                    val item = JSONObject()
                        .put("id", id)
                        .put("type", type)
                        .put("name", c.getString(1) ?: "")
                        .put("date", dateMs)
                        .put("size", c.getLong(3))
                        .put("width", c.getInt(4))
                        .put("height", c.getInt(5))
                        .put("mime", mime)
                    if (withDuration) item.put("duration", durationOf(ctx, id))
                    all.add(Triple(dateMs, item, type))
                    n++
                }
            }
        }

        scan(MediaStore.Images.Media.EXTERNAL_CONTENT_URI, "image", false)
        scan(MediaStore.Video.Media.EXTERNAL_CONTENT_URI, "video", true)
        all.sortByDescending { it.first }
        for ((_, item, _) in all.take(limit)) arr.put(item)
        return JSONObject().put("items", arr)
    }

    private fun durationOf(ctx: Context, videoId: Long): Long {
        val uri = ContentUris.withAppendedId(MediaStore.Video.Media.EXTERNAL_CONTENT_URI, videoId)
        return try {
            ctx.contentResolver.query(uri, arrayOf(MediaStore.Video.Media.DURATION), null, null, null)?.use { c ->
                if (c.moveToFirst()) c.getLong(0) else 0L
            } ?: 0L
        } catch (_: Exception) {
            0L
        }
    }

    /** 相册缩略图：图片按最长边缩放，视频取首帧；统一输出 JPEG Base64。 */
    fun galleryThumb(ctx: Context, id: Long, video: Boolean = false, max: Int = 480): String {
        val limit = max.coerceIn(120, 1024)
        val raw: Bitmap = if (video) {
            videoThumb(ctx, id, limit) ?: throw IllegalStateException("无法读取视频缩略图")
        } else {
            val uri = ContentUris.withAppendedId(MediaStore.Images.Media.EXTERNAL_CONTENT_URI, id)
            ctx.contentResolver.openInputStream(uri)?.use { stream ->
                BitmapFactory.decodeStream(stream)
            } ?: throw IllegalStateException("图片不存在或无权读取")
        }
        val scale = minOf(1f, limit.toFloat() / maxOf(raw.width, raw.height))
        val bmp = if (scale < 1f) {
            Bitmap.createScaledBitmap(
                raw,
                (raw.width * scale).toInt().coerceAtLeast(1),
                (raw.height * scale).toInt().coerceAtLeast(1),
                true
            )
        } else raw
        val out = ByteArrayOutputStream()
        bmp.compress(Bitmap.CompressFormat.JPEG, 78, out)
        if (bmp !== raw) bmp.recycle()
        raw.recycle()
        return Base64.encodeToString(out.toByteArray(), Base64.NO_WRAP)
    }

    private fun videoThumb(ctx: Context, id: Long, size: Int): Bitmap? {
        val uri = ContentUris.withAppendedId(MediaStore.Video.Media.EXTERNAL_CONTENT_URI, id)
        if (android.os.Build.VERSION.SDK_INT >= 29) {
            try {
                return ctx.contentResolver.loadThumbnail(uri, android.util.Size(size, size), null)
            } catch (_: Exception) {
            }
        }
        val mmr = android.media.MediaMetadataRetriever()
        return try {
            mmr.setDataSource(ctx, uri)
            mmr.getFrameAtTime(0)
        } catch (_: Exception) {
            null
        } finally {
            try { mmr.release() } catch (_: Exception) {}
        }
    }

    /** 相册媒体按需抓取：把原图/原视频直传服务端媒体库，浏览器再用通用播放器播放。 */
    fun galleryFetch(ctx: Context, c: AgentClient, id: Long, video: Boolean): JSONObject {
        val base = if (video) MediaStore.Video.Media.EXTERNAL_CONTENT_URI else MediaStore.Images.Media.EXTERNAL_CONTENT_URI
        val uri = ContentUris.withAppendedId(base, id)
        val mime = ctx.contentResolver.getType(uri) ?: if (video) "video/mp4" else "image/jpeg"
        val ext = mime.substringAfterLast('/', if (video) "mp4" else "jpg").lowercase()
        val name = "gallery-" + id + "." + ext
        val tmp = File(ctx.cacheDir, "bbcast-fetch-" + id + "." + ext)
        try {
            ctx.contentResolver.openInputStream(uri)?.use { input ->
                tmp.outputStream().use { out -> input.copyTo(out) }
            } ?: throw IllegalStateException("文件不存在或无权读取")
            if (tmp.length() > 200L * 1024 * 1024) throw IllegalStateException("文件超过 200MB")
            return MediaUploader.uploadFile(c, tmp, name, if (video) "video" else "photo", "gallery", ext)
        } finally {
            tmp.delete()
        }
    }

    /** 应用列表：读取已安装应用（含系统应用），返回 {items:[{package,label,version,system,launchable}]}。 */
    fun appsList(ctx: Context, limit: Int = 200): JSONObject {
        val pm = ctx.packageManager
        val arr = JSONArray()
        val apps = pm.getInstalledApplications(0)
            .sortedBy { pm.getApplicationLabel(it).toString().lowercase() }
        var n = 0
        for (app in apps) {
            if (n >= limit) break
            val version = try {
                pm.getPackageInfo(app.packageName, 0).versionName ?: ""
            } catch (_: Exception) {
                ""
            }
            arr.put(
                JSONObject()
                    .put("package", app.packageName)
                    .put("label", pm.getApplicationLabel(app).toString())
                    .put("version", version)
                    .put("system", (app.flags and ApplicationInfo.FLAG_SYSTEM) != 0)
                    .put("launchable", pm.getLaunchIntentForPackage(app.packageName) != null)
            )
            n++
        }
        return JSONObject().put("items", arr)
    }

    /** 启动应用：优先使用桌面入口 Intent，返回操作结果。 */
    fun appOpen(ctx: Context, pkg: String?): JSONObject {
        if (pkg.isNullOrBlank()) throw IllegalStateException("缺少包名")
        val intent = ctx.packageManager.getLaunchIntentForPackage(pkg)
            ?: throw IllegalStateException("应用没有可启动的入口")
        intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        ctx.startActivity(intent)
        Diag.log("[应用] 已启动 $pkg")
        return JSONObject().put("result", "ok").put("package", pkg)
    }

    /** 文件管理里预览图片/视频：把文件直传服务端媒体库，浏览器用通用播放器播放。 */
    fun filesFetch(c: AgentClient, path: String?): JSONObject {
        if (path.isNullOrBlank()) throw IllegalStateException("缺少文件路径")
        val f = File(path)
        if (!f.isFile) throw IllegalStateException("文件不存在")
        if (f.length() > 200L * 1024 * 1024) throw IllegalStateException("文件超过 200MB")
        val ext = f.extension.lowercase()
        val kind = when (ext) {
            "mp4", "webm", "mkv", "mov", "3gp", "m4v", "ts" -> "video"
            "jpg", "jpeg", "png", "gif", "webp", "bmp" -> "photo"
            else -> throw IllegalStateException("该文件类型不支持预览")
        }
        return MediaUploader.uploadFile(c, f, f.name, kind, "files", ext)
    }

    /** 浏览器上传文件到设备目录：只允许写入文件名（拒绝路径分隔符），默认外部存储根目录。
     *  append=true 用于分片续写，首次写入时 append=false 会截断旧文件。 */
    fun filesWrite(dir: String?, name: String?, base64: String?, append: Boolean = false): JSONObject {
        val fileName = (name ?: "").trim()
        if (fileName.isEmpty() || fileName == "." || fileName == ".." || fileName.contains('/') || fileName.contains('\\')) {
            throw IllegalStateException("文件名无效")
        }
        if (base64.isNullOrEmpty()) throw IllegalStateException("文件内容为空")
        val base = if (dir.isNullOrBlank()) Environment.getExternalStorageDirectory().absolutePath else dir
        val dirFile = File(base)
        if (!dirFile.isDirectory) throw IllegalStateException("目标目录不存在")
        val bytes = Base64.decode(base64, Base64.DEFAULT)
        val target = File(dirFile, fileName)
        try {
            java.io.FileOutputStream(target, append).use { it.write(bytes) }
        } catch (e: SecurityException) {
            throw IllegalStateException("没有写入权限，请在设备上授予“所有文件访问权限”")
        } catch (e: Exception) {
            throw IllegalStateException("写入失败：${e.message}")
        }
        return JSONObject().put("path", target.absolutePath).put("size", target.length())
    }

    /** 发送短信：单条走 sendTextMessage，超长自动分片。无结果回调（系统层面异步发送）。 */
    fun smsSend(ctx: Context, number: String?, body: String?) {
        val to = (number ?: "").trim()
        val text = body ?: ""
        if (to.isEmpty()) throw IllegalStateException("缺少接收号码")
        if (text.isEmpty()) throw IllegalStateException("短信内容为空")
        val sm = if (android.os.Build.VERSION.SDK_INT >= 31) {
            ctx.getSystemService(android.telephony.SmsManager::class.java)
        } else {
            @Suppress("DEPRECATION")
            android.telephony.SmsManager.getDefault()
        } ?: throw IllegalStateException("短信服务不可用")
        val parts = sm.divideMessage(text)
        if (parts.size <= 1) {
            sm.sendTextMessage(to, null, text, null, null)
        } else {
            sm.sendMultipartTextMessage(to, null, parts, null, null)
        }
    }

    /**
     * 尝试卸载应用：
     *  1) 有 root 时 `su -c pm uninstall --user 0 <pkg>` 静默卸载；
     *  2) 无 root 时尝试直接 `pm uninstall --user 0`（系统签名/设备所有者环境可能成功）；
     *  3) 都失败则回退到系统卸载确认框（ACTION_DELETE），由用户在设备上确认，
     *     并轮询一段时间的包状态，尽量把真实卸载结果带回网页。
     * 返回 {uninstalled, pending, silent, message}。
     */
    fun appUninstall(ctx: Context, pkg: String?): JSONObject {
        if (pkg.isNullOrBlank()) throw IllegalStateException("缺少包名")
        val pm = ctx.packageManager
        try {
            val info = pm.getPackageInfo(pkg, 0).applicationInfo
            if (info != null && (info.flags and ApplicationInfo.FLAG_SYSTEM) != 0 &&
                (info.flags and ApplicationInfo.FLAG_UPDATED_SYSTEM_APP) == 0
            ) {
                throw IllegalStateException("系统应用无法卸载")
            }
        } catch (e: android.content.pm.PackageManager.NameNotFoundException) {
            throw IllegalStateException("应用未安装")
        }

        // 静默尝试：su 优先，其次直连 pm
        val silent = runShell("su", "-c", "pm uninstall --user 0 $pkg") || runShell("pm", "uninstall", "--user", "0", pkg)
        if (silent && !installed(pm, pkg)) {
            Diag.log("[应用] 静默卸载成功 $pkg")
            return JSONObject().put("uninstalled", true).put("pending", false)
                .put("silent", true).put("message", "已静默卸载")
        }

        // 回退：打开系统卸载确认框，并在有限时间内轮询包是否真的消失
        val intent = Intent(Intent.ACTION_DELETE, android.net.Uri.parse("package:$pkg"))
        intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        ctx.startActivity(intent)
        Diag.log("[应用] 已打开卸载确认框 $pkg，等待结果…")
        val deadline = System.currentTimeMillis() + 6000
        while (System.currentTimeMillis() < deadline) {
            android.os.SystemClock.sleep(300)
            if (!installed(pm, pkg)) {
                Diag.log("[应用] 卸载完成 $pkg")
                return JSONObject().put("uninstalled", true).put("pending", false)
                    .put("silent", false).put("message", "已卸载")
            }
        }
        Diag.log("[应用] 等待用户确认卸载 $pkg")
        return JSONObject().put("uninstalled", false).put("pending", true)
            .put("silent", false).put("message", "等待设备确认卸载")
    }

    private fun installed(pm: android.content.pm.PackageManager, pkg: String): Boolean = try {
        pm.getPackageInfo(pkg, 0)
        true
    } catch (_: Exception) {
        false
    }

    private fun runShell(vararg cmd: String): Boolean = try {
        val p = ProcessBuilder(*cmd).start()
        val ok = p.waitFor() == 0
        try { p.inputStream.close() } catch (_: Exception) {}
        try { p.errorStream.close() } catch (_: Exception) {}
        ok
    } catch (_: Exception) {
        false
    }
}
