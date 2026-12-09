package com.bbcast.tv

import android.content.Context
import android.os.Environment
import android.provider.CallLog
import android.provider.ContactsContract
import android.provider.Telephony
import org.json.JSONArray
import org.json.JSONObject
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

    /** 拍照：返回 JPEG 的 Base64（不含前缀）。Camera2 尽力而为，失败抛异常。 */
    fun takePhoto(ctx: Context): String = CameraCapture.capture(ctx)
}
