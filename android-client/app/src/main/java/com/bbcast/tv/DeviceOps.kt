package com.bbcast.tv

import android.content.ContentUris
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

    /** 相册：按时间倒序列出 MediaStore 图片，返回 {items:[{id,name,date,size,width,height,mime}]}。 */
    fun galleryList(ctx: Context, limit: Int = 60): JSONObject {
        val arr = JSONArray()
        ctx.contentResolver.query(
            MediaStore.Images.Media.EXTERNAL_CONTENT_URI,
            arrayOf(
                MediaStore.Images.Media._ID,
                MediaStore.Images.Media.DISPLAY_NAME,
                MediaStore.Images.Media.DATE_ADDED,
                MediaStore.Images.Media.SIZE,
                MediaStore.Images.Media.WIDTH,
                MediaStore.Images.Media.HEIGHT,
                MediaStore.Images.Media.MIME_TYPE,
            ),
            null, null, MediaStore.Images.Media.DATE_ADDED + " DESC"
        )?.use { c ->
            var n = 0
            while (c.moveToNext() && n < limit) {
                arr.put(
                    JSONObject()
                        .put("id", c.getLong(0))
                        .put("name", c.getString(1) ?: "")
                        .put("date", c.getLong(2) * 1000)
                        .put("size", c.getLong(3))
                        .put("width", c.getInt(4))
                        .put("height", c.getInt(5))
                        .put("mime", c.getString(6) ?: "image/jpeg")
                )
                n++
            }
        }
        return JSONObject().put("items", arr)
    }

    /** 相册缩略图：按 id 读取原图并按最长边缩放后压缩成 JPEG Base64，减少回传体积。 */
    fun galleryThumb(ctx: Context, id: Long, max: Int = 480): String {
        val uri = ContentUris.withAppendedId(MediaStore.Images.Media.EXTERNAL_CONTENT_URI, id)
        val input = ctx.contentResolver.openInputStream(uri)
            ?: throw IllegalStateException("图片不存在或无权读取")
        input.use { stream ->
            val raw = BitmapFactory.decodeStream(stream) ?: throw IllegalStateException("无法解码图片")
            val limit = max.coerceIn(120, 1024)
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

    /** 启动应用：优先使用桌面入口 Intent。 */
    fun appOpen(ctx: Context, pkg: String?) {
        if (pkg.isNullOrBlank()) throw IllegalStateException("缺少包名")
        val intent = ctx.packageManager.getLaunchIntentForPackage(pkg)
            ?: throw IllegalStateException("应用没有可启动的入口")
        intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        ctx.startActivity(intent)
    }

    /** 拍照：返回 JPEG 的 Base64（不含前缀）。Camera2 尽力而为，失败抛异常。 */
    fun takePhoto(ctx: Context): String = CameraCapture.capture(ctx)
}
