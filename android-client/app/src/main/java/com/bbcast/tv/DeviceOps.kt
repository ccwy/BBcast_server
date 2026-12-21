package com.bbcast.tv

import android.Manifest
import android.accessibilityservice.AccessibilityService
import android.app.ActivityManager
import android.content.ContentUris
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.content.pm.ApplicationInfo
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.os.Build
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

    /** files_read 硬上限：Base64 后经 WS JSON 回传，8MB 文件约 10.7MB 帧，留足服务端 16MB 读上限余量。 */
    private const val MAX_FILE_READ_BYTES = 8L * 1024 * 1024

    /** 是否符号链接（lstat 不跟随，API 21+；minSdk 23 可用）。 */
    private fun isSymlink(f: File): Boolean = try {
        android.system.OsConstants.S_ISLNK(android.system.Os.lstat(f.absolutePath).st_mode)
    } catch (_: Exception) { false }

    private fun requirePerm(ctx: Context, perm: String, label: String) {
        if (ctx.checkSelfPermission(perm) != PackageManager.PERMISSION_GRANTED) {
            throw IllegalStateException("设备未授予「$label」权限")
        }
    }

    private fun mediaGranted(ctx: Context): Boolean =
        if (Build.VERSION.SDK_INT >= 33) {
            ctx.checkSelfPermission(Manifest.permission.READ_MEDIA_IMAGES) == PackageManager.PERMISSION_GRANTED ||
                ctx.checkSelfPermission(Manifest.permission.READ_MEDIA_VIDEO) == PackageManager.PERMISSION_GRANTED
        } else {
            ctx.checkSelfPermission(Manifest.permission.READ_EXTERNAL_STORAGE) == PackageManager.PERMISSION_GRANTED
        }

    private fun requireMedia(ctx: Context) {
        if (!mediaGranted(ctx)) throw IllegalStateException("设备未授予「相册」权限")
    }

    fun requireAllFiles(ctx: Context) {
        // 已授权 root 时文件指令走 su 读写，不再受所有文件访问权限限制
        if (Root.isGranted(ctx)) return
        if (Build.VERSION.SDK_INT < 30 && Build.VERSION.SDK_INT >= 23 &&
            ctx.checkSelfPermission(Manifest.permission.READ_EXTERNAL_STORAGE) != PackageManager.PERMISSION_GRANTED) {
            throw IllegalStateException("设备未授予「所有文件访问权限」，请到系统设置中开启后重试")
        }
        if (Build.VERSION.SDK_INT >= 30 && !Environment.isExternalStorageManager()) {
            throw IllegalStateException("设备未授予「所有文件访问权限」，请到系统设置中开启后重试")
        }
    }

    /**
     * 上传写入权限：与列表/下载同门槛（所有文件访问），安卓 9 及以下另需写外部存储
     * （requireAllFiles 只查读，读已授写未授时裸写 Download 会 Permission denied）。
     * 安卓 10 无所有文件访问开关、targetSdk 35 分区存储下裸写共享目录同样被拒，
     * 由 openUploadTmp 把 Permission denied 转成同一权限提示，不透传英文路径。
     */
    fun requireAllFilesWrite(ctx: Context) {
        if (Root.isGranted(ctx)) return
        requireAllFiles(ctx)
        if (Build.VERSION.SDK_INT in 23..28 &&
            ctx.checkSelfPermission(Manifest.permission.WRITE_EXTERNAL_STORAGE) != PackageManager.PERMISSION_GRANTED) {
            throw IllegalStateException("设备未授予「所有文件访问权限」，请到系统设置中开启后重试")
        }
    }

    /** 打开上传临时文件：无写权限（未授所有文件访问/分区存储拒绝）转中文权限提示。 */
    fun openUploadTmp(tmpFile: File): java.io.FileOutputStream =
        try {
            java.io.FileOutputStream(tmpFile)
        } catch (e: Exception) {
            val m = e.message.orEmpty()
            if (e is SecurityException || m.contains("Permission denied", true) || m.contains("EACCES", true)) {
                throw IllegalStateException("设备未授予「所有文件访问权限」，请到系统设置中开启后重试")
            }
            throw e
        }

    /** 上传目标文件名校验：取 basename，拒绝目录穿越与超长名（中转与 RTC 共用）。 */
    fun safeBaseName(name: String): String {
        val baseName = name.substringAfterLast('/').substringAfterLast('\\').trim()
        if (baseName.isEmpty() || baseName == "." || baseName == ".." || baseName.contains('\u0000') ||
            baseName.toByteArray(Charsets.UTF_8).size > 255) {
            throw IllegalStateException("文件名无效")
        }
        return baseName
    }

    /** 上传目标目录：空走 Download，不存在则创建（中转与 RTC 共用）。 */
    fun uploadTargetDir(dir: String): File {
        val targetDir = File(if (dir.isBlank()) "/sdcard/Download" else dir).canonicalFile
        if (!targetDir.exists()) targetDir.mkdirs()
        if (!targetDir.isDirectory) throw IllegalStateException("目标目录不存在")
        return targetDir
    }

    /** 同目录临时文件原子改名到目标；目标是符号链接时替换链接本身、不跟随写穿。 */
    fun atomicMove(tmpFile: File, targetFile: File) {
        if (Build.VERSION.SDK_INT >= 26) {
            try {
                java.nio.file.Files.move(
                    tmpFile.toPath(), targetFile.toPath(),
                    java.nio.file.StandardCopyOption.ATOMIC_MOVE,
                    java.nio.file.StandardCopyOption.REPLACE_EXISTING,
                )
            } catch (_: java.nio.file.AtomicMoveNotSupportedException) {
                java.nio.file.Files.move(
                    tmpFile.toPath(), targetFile.toPath(),
                    java.nio.file.StandardCopyOption.REPLACE_EXISTING,
                )
            }
        } else {
            if (!tmpFile.renameTo(targetFile)) {
                if (targetFile.exists() || isSymlink(targetFile)) targetFile.delete()
                if (!tmpFile.renameTo(targetFile)) throw IllegalStateException("写入失败：无法改名到目标文件")
            }
        }
    }

    /** 按号码查通讯录姓名（PhoneLookup 模糊匹配），无权限/查不到返回空。 */
    private fun lookupName(ctx: Context, number: String): String {
        if (number.isBlank()) return ""
        return try {
            val uri = android.net.Uri.withAppendedPath(
                ContactsContract.PhoneLookup.CONTENT_FILTER_URI, android.net.Uri.encode(number))
            ctx.contentResolver.query(uri, arrayOf(ContactsContract.PhoneLookup.DISPLAY_NAME), null, null, null)
                ?.use { c -> if (c.moveToFirst()) c.getString(0) ?: "" else "" } ?: ""
        } catch (_: Exception) { "" }
    }

    fun smsList(ctx: Context, limit: Int = 30): JSONArray {
        requirePerm(ctx, Manifest.permission.READ_SMS, "短信读取")
        val arr = JSONArray()
        ctx.contentResolver.query(
            Telephony.Sms.CONTENT_URI,
            arrayOf(Telephony.Sms._ID, Telephony.Sms.ADDRESS, Telephony.Sms.BODY, Telephony.Sms.DATE),
            null, null, Telephony.Sms.DATE + " DESC"
        )?.use { c ->
            var n = 0
            while (c.moveToNext() && n < limit) {
                arr.put(
                    JSONObject()
                        .put("id", c.getLong(0))
                        .put("address", c.getString(1) ?: "")
                        .put("name", lookupName(ctx, c.getString(1) ?: ""))
                        .put("body", c.getString(2) ?: "")
                        .put("date", c.getLong(3))
                )
                n++
            }
        }
        return arr
    }

    fun callsList(ctx: Context, limit: Int = 30): JSONArray {
        requirePerm(ctx, Manifest.permission.READ_CALL_LOG, "通话记录")
        val arr = JSONArray()
        ctx.contentResolver.query(
            CallLog.Calls.CONTENT_URI,
            arrayOf(CallLog.Calls._ID, CallLog.Calls.NUMBER, CallLog.Calls.TYPE, CallLog.Calls.DURATION, CallLog.Calls.DATE),
            null, null, CallLog.Calls.DATE + " DESC"
        )?.use { c ->
            var n = 0
            while (c.moveToNext() && n < limit) {
                arr.put(
                    JSONObject()
                        .put("id", c.getLong(0))
                        .put("number", c.getString(1) ?: "")
                        .put("name", lookupName(ctx, c.getString(1) ?: ""))
                        .put("type", c.getInt(2))
                        .put("duration", c.getLong(3))
                        .put("date", c.getLong(4))
                )
                n++
            }
        }
        return arr
    }

    /** 删除单条短信。WRITE_SMS 是系统权限，普通应用通常会被系统拒绝，这里给出明确原因。 */
    fun smsDelete(ctx: Context, id: Long): JSONObject {
        if (id <= 0) throw IllegalStateException("缺少短信 ID")
        val n = try {
            ctx.contentResolver.delete(ContentUris.withAppendedId(Telephony.Sms.CONTENT_URI, id), null, null)
        } catch (e: SecurityException) {
            throw IllegalStateException("系统限制：应用没有删除短信的权限（WRITE_SMS 为系统权限）")
        }
        if (n <= 0) throw IllegalStateException("删除失败：短信不存在或系统不允许删除")
        Diag.log("[短信] 已删除 id=$id")
        return JSONObject().put("deleted", n)
    }

    /** 删除单条通话记录，需要 WRITE_CALL_LOG。 */
    fun callsDelete(ctx: Context, id: Long): JSONObject {
        if (id <= 0) throw IllegalStateException("缺少通话记录 ID")
        requirePerm(ctx, Manifest.permission.WRITE_CALL_LOG, "通话记录写入")
        val n = ctx.contentResolver.delete(ContentUris.withAppendedId(CallLog.Calls.CONTENT_URI, id), null, null)
        if (n <= 0) throw IllegalStateException("删除失败：记录不存在或系统不允许删除")
        Diag.log("[通话] 已删除 id=$id")
        return JSONObject().put("deleted", n)
    }

    /** 通讯录列表：按联系人聚合全部号码（一个联系人可有多个号码）。 */
    fun contactsList(ctx: Context, limit: Int = 50): JSONArray {
        requirePerm(ctx, Manifest.permission.READ_CONTACTS, "通讯录")
        val byId = LinkedHashMap<Long, JSONObject>()
        ctx.contentResolver.query(
            ContactsContract.CommonDataKinds.Phone.CONTENT_URI,
            arrayOf(
                ContactsContract.CommonDataKinds.Phone.CONTACT_ID,
                ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME,
                ContactsContract.CommonDataKinds.Phone.NUMBER
            ),
            null, null, ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME + " ASC"
        )?.use { c ->
            while (c.moveToNext()) {
                val id = c.getLong(0)
                val num = (c.getString(2) ?: "").trim()
                val obj = byId.getOrPut(id) {
                    if (byId.size >= limit) return@getOrPut JSONObject()
                    JSONObject().put("id", id).put("name", c.getString(1) ?: "")
                        .put("numbers", JSONArray())
                }
                if (obj.length() == 0) continue
                val nums = obj.getJSONArray("numbers")
                if (num.isNotEmpty() && (0 until nums.length()).none { nums.optString(it) == num }) {
                    nums.put(num)
                }
            }
        }
        val arr = JSONArray()
        for (obj in byId.values) {
            if (obj.length() == 0) continue
            val nums = obj.getJSONArray("numbers")
            obj.put("number", if (nums.length() > 0) nums.optString(0) else "")
            arr.put(obj)
        }
        return arr
    }

    private fun insertPhones(ctx: Context, rawId: Long, numbers: List<String>) {
        for (num in numbers) {
            ctx.contentResolver.insert(ContactsContract.Data.CONTENT_URI, ContentValues().apply {
                put(ContactsContract.Data.RAW_CONTACT_ID, rawId)
                put(ContactsContract.Data.MIMETYPE, ContactsContract.CommonDataKinds.Phone.CONTENT_ITEM_TYPE)
                put(ContactsContract.CommonDataKinds.Phone.NUMBER, num)
                put(ContactsContract.CommonDataKinds.Phone.TYPE, ContactsContract.CommonDataKinds.Phone.TYPE_MOBILE)
            })
        }
    }

    /** 新增联系人（姓名 + 多个号码）。需要 WRITE_CONTACTS。 */
    fun contactsAdd(ctx: Context, name: String?, numbers: List<String>): JSONObject {
        requirePerm(ctx, Manifest.permission.READ_CONTACTS, "通讯录")
        requirePerm(ctx, Manifest.permission.WRITE_CONTACTS, "通讯录写入")
        val n = (name ?: "").trim()
        val nums = numbers.map { it.trim() }.filter { it.isNotEmpty() }.distinct()
        if (n.isEmpty()) throw IllegalStateException("缺少联系人姓名")
        if (nums.isEmpty()) throw IllegalStateException("缺少联系人号码")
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
            insertPhones(ctx, rawId, nums)
        } catch (e: Exception) {
            try { resolver.delete(raw, null, null) } catch (_: Exception) {}
            throw IllegalStateException("写入联系人失败：${e.message}")
        }
        Diag.log("[通讯录] 已添加 $n ${nums.joinToString()}")
        return JSONObject().put("result", "ok")
    }

    /** 编辑联系人：按 ID 更新姓名并整体替换号码列表。 */
    fun contactsEdit(ctx: Context, contactId: Long, name: String?, numbers: List<String>): JSONObject {
        requirePerm(ctx, Manifest.permission.READ_CONTACTS, "通讯录")
        requirePerm(ctx, Manifest.permission.WRITE_CONTACTS, "通讯录写入")
        val n = (name ?: "").trim()
        val nums = numbers.map { it.trim() }.filter { it.isNotEmpty() }.distinct()
        if (contactId <= 0 || n.isEmpty() || nums.isEmpty()) throw IllegalStateException("联系人信息无效")
        val resolver = ctx.contentResolver
        val rawIds = ArrayList<Long>()
        resolver.query(
            ContactsContract.RawContacts.CONTENT_URI,
            arrayOf(ContactsContract.RawContacts._ID),
            ContactsContract.RawContacts.CONTACT_ID + "=?", arrayOf(contactId.toString()), null
        )?.use { c -> while (c.moveToNext()) rawIds.add(c.getLong(0)) }
        if (rawIds.isEmpty()) throw IllegalStateException("未找到该联系人")
        val rawId = rawIds[0]
        // 更新姓名（无则插入）
        val updated = resolver.update(
            ContactsContract.Data.CONTENT_URI,
            ContentValues().apply { put(ContactsContract.CommonDataKinds.StructuredName.DISPLAY_NAME, n) },
            ContactsContract.Data.RAW_CONTACT_ID + "=? AND " + ContactsContract.Data.MIMETYPE + "=?",
            arrayOf(rawId.toString(), ContactsContract.CommonDataKinds.StructuredName.CONTENT_ITEM_TYPE)
        )
        if (updated == 0) {
            resolver.insert(ContactsContract.Data.CONTENT_URI, ContentValues().apply {
                put(ContactsContract.Data.RAW_CONTACT_ID, rawId)
                put(ContactsContract.Data.MIMETYPE, ContactsContract.CommonDataKinds.StructuredName.CONTENT_ITEM_TYPE)
                put(ContactsContract.CommonDataKinds.StructuredName.DISPLAY_NAME, n)
            })
        }
        // 号码整体替换：删旧插新（跨该联系人全部 RawContacts 清理旧号码）
        for (rid in rawIds) {
            resolver.delete(
                ContactsContract.Data.CONTENT_URI,
                ContactsContract.Data.RAW_CONTACT_ID + "=? AND " + ContactsContract.Data.MIMETYPE + "=?",
                arrayOf(rid.toString(), ContactsContract.CommonDataKinds.Phone.CONTENT_ITEM_TYPE)
            )
        }
        insertPhones(ctx, rawId, nums)
        Diag.log("[通讯录] 已编辑 $n ${nums.joinToString()}")
        return JSONObject().put("result", "ok")
    }

    /** 删除联系人：优先按 ID，其次按姓名/号码。需要 WRITE_CONTACTS。 */
    fun contactsDelete(ctx: Context, contactId: Long, name: String?, number: String?): JSONObject {
        requirePerm(ctx, Manifest.permission.READ_CONTACTS, "通讯录")
        requirePerm(ctx, Manifest.permission.WRITE_CONTACTS, "通讯录写入")
        val ids = LinkedHashSet<Long>()
        if (contactId > 0) {
            ids.add(contactId)
        } else {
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
            ctx.contentResolver.query(
                ContactsContract.CommonDataKinds.Phone.CONTENT_URI,
                arrayOf(ContactsContract.CommonDataKinds.Phone.CONTACT_ID),
                sel.toString(), args.toTypedArray(), null
            )?.use { c -> while (c.moveToNext()) ids.add(c.getLong(0)) }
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
        Diag.log("[通讯录] 已删除 ${ids.size} 个联系人（raw=$deleted）")
        return JSONObject().put("deleted", deleted)
    }


    // ---- root 文件读写：已授权 root 时系统文件走 su，无 root 保持原路径 ----
    private fun shQuote(s: String): String = "'" + s.replace("'", "'\\''") + "'"

    private fun isExternalPath(path: String): Boolean {
        val root = Environment.getExternalStorageDirectory().absolutePath
        return path == root || path.startsWith("$root/") ||
            path == "/sdcard" || path.startsWith("/sdcard/") ||
            path.startsWith("/storage/")
    }

    /** 分区存储对其他应用隐藏的外部目录：普通列/写/删列不全或被拒，root 才完整。 */
    private fun isRestrictedExternal(path: String): Boolean {
        val p = "/" + path.trim('/') + "/"
        return p.contains("/Android/data/") || p.contains("/Android/obb/")
    }

    /**
     * su 在全局挂载命名空间执行脚本（Magisk/KernelSU/APatch 的 -M/--mount-master）。
     * 普通 su 继承 App 的私有挂载命名空间：/data_mirror、/debug_ramdisk、/metadata、
     * /linkerconfig 等 init 命名空间的挂载点在 App 视图里不存在或为空，
     * /data/user/0 下其他应用目录也被隐藏，列出的文件比系统文件管理器（全局视图）少。
     * -M 不被该 su 支持（选项解析报错、脚本未执行）时回退普通 su；脚本已执行后失败
     * 不回退重跑（mv/rm 等重跑会误报/重复），只换下一个 su 候选（既有口径）。
     * idempotent=true 的只读/可重写脚本（列目录、读、cat 覆盖写）-M 失败一律可回退普通 su。
     * input/output 非空时流式喂入/落盘（不整包进内存），返回 stdout 文本。
     */
    private fun runRoot(
        ctx: Context, script: String, timeoutSec: Long, label: String,
        input: File? = null, output: File? = null, idempotent: Boolean = false,
    ): String {
        // 自动/远程路径零弹窗：root 未授权不执行 su（手动 Root 项才弹框）
        if (!Root.isGranted(ctx)) throw IllegalStateException("Root 未授权")
        var lastErr = ""
        for (cmd in Root.suCommands()) {
            for (global in listOf(true, false)) {
                val argv = if (global) listOf(cmd, "-M", "-c", script) else listOf(cmd, "-c", script)
                val proc = try {
                    ProcessBuilder(argv).start()
                } catch (e: Exception) { lastErr = e.message ?: ""; break }
                val err = StringBuilder()
                val errThread = kotlin.concurrent.thread {
                    try { proc.errorStream.bufferedReader().forEachLine { err.append(it).append('\n') } } catch (_: Exception) {}
                }
                var out = ""
                if (input != null) {
                    try {
                        proc.outputStream.use { o -> input.inputStream().use { it.copyTo(o, 256 * 1024) } }
                    } catch (_: Exception) {}
                }
                if (output != null) {
                    output.outputStream().use { o -> proc.inputStream.copyTo(o, 256 * 1024) }
                } else {
                    out = proc.inputStream.readBytes().toString(Charsets.UTF_8)
                }
                if (!ProcWait.await(proc, timeoutSec * 1000)) {
                    ProcWait.destroyForcibly(proc); throw IllegalStateException("root $label" + "超时")
                }
                errThread.join(1000)
                if (proc.exitValue() == 0) { Root.noteGranted(ctx); return out }
                lastErr = err.toString().trim().ifEmpty { out.trim() }
                if (lastErr.contains("denied", true) || lastErr.contains("not allowed", true)) {
                    Root.noteDenied(ctx)
                    throw IllegalStateException("root $label" + "失败：${lastErr.take(200)}")
                }
                if (!global) break
                // -M 失败：选项不被支持（脚本未执行）或脚本可重跑时才回退普通 su
                val unsupported = listOf(
                    "unknown option", "invalid option", "unrecognized option",
                    "bad option", "illegal option", "mount-master",
                ).any { lastErr.contains(it, true) }
                if (!unsupported && !idempotent) break
            }
        }
        throw IllegalStateException("root $label" + "失败：${lastErr.take(200).ifEmpty { "无输出" }}")
    }

    /** su 执行脚本，stdout 文本返回；失败抛带 stderr 的异常。 */
    private fun rootExec(ctx: Context, script: String, timeoutSec: Long = 60): String =
        runRoot(ctx, script, timeoutSec, "执行")

    /** su cat 文件到本地临时文件（流式，不整包进内存）。 */
    private fun rootCatTo(ctx: Context, path: String, dst: File) {
        runRoot(ctx, "cat ${shQuote(path)}", 600, "读取", output = dst, idempotent = true)
    }

    /** su 把本地文件写入目标：cat > 目标原地覆盖，保留原文件权限/SELinux 上下文。 */
    private fun rootWriteFrom(ctx: Context, src: File, target: String) {
        val dir = target.substringBeforeLast('/', "/").ifEmpty { "/" }
        runRoot(ctx, "mkdir -p ${shQuote(dir)} && cat > ${shQuote(target)}", 600, "写入",
            input = src, idempotent = true)
    }

    /**
     * root 列目录（全局挂载命名空间）：type\tsize\tmtime秒\tname，条目间 NUL 分隔
     * （文件名可含换行/制表符）。glob 三段覆盖普通+隐藏文件（不含 . 与 ..），
     * 悬空符号链接靠 [ -L ] 保留，链接到目录 [ -d ] 跟随判定为目录可点进；
     * stat 一次取大小+修改时间，-- 防 - 开头文件名被当选项。
     */
    private fun rootList(ctx: Context, path: String, limit: Int): JSONObject {
        val script = "cd ${shQuote(path)} 2>/dev/null || exit 1; " +
            "for f in * .[!.]* ..?*; do [ -e \"\$f\" ] || [ -L \"\$f\" ] || continue; " +
            "if [ -d \"\$f\" ]; then t=d; else t=f; fi; " +
            "sm=\$(stat -L -c '%s %Y' -- \"\$f\" 2>/dev/null || echo '0 0'); " +
            "printf '%s\\t%s\\t%s\\0' \"\$t\" \"\$sm\" \"\$f\"; done"
        val out = runRoot(ctx, script, 60, "执行", idempotent = true)
        val items = ArrayList<JSONObject>()
        for (rec in out.split('\u0000')) {
            if (rec.isEmpty()) continue
            val parts = rec.split('\t', limit = 3)
            if (parts.size < 3) continue
            val sm = parts[1].split(' ')
            val name = parts[2]
            items.add(JSONObject()
                .put("name", name)
                .put("dir", parts[0] == "d")
                .put("size", if (parts[0] == "d") 0L else sm.getOrNull(0)?.toLongOrNull() ?: 0L)
                .put("path", if (path == "/") "/$name" else "${path.trimEnd('/')}/$name")
                .put("modified", (sm.getOrNull(1)?.toLongOrNull() ?: 0L) * 1000))
        }
        items.sortWith(compareByDescending<JSONObject> { it.optBoolean("dir") }
            .thenBy { it.optString("name") })
        val arr = JSONArray()
        items.take(limit).forEach { arr.put(it) }
        return JSONObject().put("path", path).put("items", arr)
            .put("total", items.size).put("truncated", items.size > limit)
    }

    fun filesList(ctx: Context, path: String?, limitIn: Int = 100): JSONObject {
        requireAllFiles(ctx)
        val limit = limitIn.coerceIn(1, 5000)
        val root = if (path.isNullOrBlank()) Environment.getExternalStorageDirectory() else File(path)
        // 已授权 root 一律走 su 全局命名空间列：普通列在外部存储也列不全
        // （Android/data、Android/obb 其他应用目录被分区存储隐藏，/storage 视图被裁剪），
        // 系统目录更列不到。无 root 保持普通列。
        if (Root.isGranted(ctx)) return rootList(ctx, root.absolutePath, limit)
        val arr = JSONArray()
        val listed = root.listFiles()
        val sorted = listed?.sortedWith(compareByDescending<File> { it.isDirectory }.thenBy { it.name })
        sorted?.take(limit)?.forEach { f ->
            arr.put(
                JSONObject()
                    .put("name", f.name)
                    .put("dir", f.isDirectory)
                    .put("size", if (f.isFile) f.length() else 0L)
                    .put("path", f.absolutePath)
                    .put("modified", f.lastModified())
            )
        }
        return JSONObject().put("path", root.absolutePath).put("items", arr)
            .put("total", sorted?.size ?: 0).put("truncated", (sorted?.size ?: 0) > limit)
    }

    /** 下载文件：读取指定路径，返回 {name,size,base64}。仅保留给小文件/旧前端兼容，新前端走媒体库分片上传。 */
    fun fileRead(ctx: Context, path: String?, maxBytes: Long = 0): JSONObject {
        requireAllFiles(ctx)
        if (path.isNullOrBlank()) throw IllegalStateException("缺少文件路径")
        val f = File(path)
        if ((!f.isFile || !f.canRead()) && Root.isGranted(ctx)) {
            val size = rootExec(ctx, "stat -L -c %s ${shQuote(path)}").trim().toLongOrNull()
                ?: throw IllegalStateException("文件不存在")
            val lim = if (maxBytes > 0) minOf(maxBytes, MAX_FILE_READ_BYTES) else MAX_FILE_READ_BYTES
            if (size > lim) throw IllegalStateException("文件过大（上限 ${lim / 1024 / 1024}MB）")
            val tmp = File(ctx.cacheDir, "bbcast-root-read-" + java.util.UUID.randomUUID())
            try {
                rootCatTo(ctx, path, tmp)
                val bytes = tmp.readBytes()
                if (bytes.size > lim) throw IllegalStateException("文件过大（上限 ${lim / 1024 / 1024}MB）")
                return JSONObject().put("name", f.name)
                    .put("size", bytes.size.toLong())
                    .put("base64", Base64.encodeToString(bytes, Base64.NO_WRAP))
            } finally { tmp.delete() }
        }
        if (!f.isFile) throw IllegalStateException("文件不存在")
        // 调用方上限与硬上限取小；流式限长读取，防文件在 length 检查后变大/特殊文件无界读入内存
        val limit = if (maxBytes > 0) minOf(maxBytes, MAX_FILE_READ_BYTES) else MAX_FILE_READ_BYTES
        if (f.length() > limit) throw IllegalStateException("文件过大（上限 ${limit / 1024 / 1024}MB）")
        val bytes = f.inputStream().use { input ->
            val out = ByteArrayOutputStream()
            val buf = ByteArray(64 * 1024)
            var total = 0L
            while (true) {
                val n = input.read(buf)
                if (n < 0) break
                total += n
                if (total > limit) throw IllegalStateException("文件过大（上限 ${limit / 1024 / 1024}MB）")
                out.write(buf, 0, n)
            }
            out.toByteArray()
        }
        return JSONObject()
            .put("name", f.name)
            .put("size", bytes.size.toLong())
            .put("base64", Base64.encodeToString(bytes, Base64.NO_WRAP))
    }

    /** 相册条目 URI：列表带回 volume（SD 卡等副卷）时按卷拼，避免只用 external 聚合 URI 定位不到。 */
    private fun galleryUri(video: Boolean, id: Long, volume: String): android.net.Uri {
        val base = if (video) {
            if (Build.VERSION.SDK_INT >= 29 && volume.isNotEmpty()) MediaStore.Video.Media.getContentUri(volume)
            else MediaStore.Video.Media.EXTERNAL_CONTENT_URI
        } else {
            if (Build.VERSION.SDK_INT >= 29 && volume.isNotEmpty()) MediaStore.Images.Media.getContentUri(volume)
            else MediaStore.Images.Media.EXTERNAL_CONTENT_URI
        }
        return ContentUris.withAppendedId(base, id)
    }

    /** 相册：按时间倒序合并设备图片与视频，返回 {items:[{id,type,name,date,size,width,height,mime,volume,duration}]}。 */
    fun galleryList(ctx: Context, limit: Int = 60): JSONObject {
        requireMedia(ctx)
        val arr = JSONArray()
        val all = ArrayList<Triple<Long, JSONObject, String>>() // date, item, type

        fun scan(uri: android.net.Uri, type: String, withDuration: Boolean) {
            val cols = arrayListOf(
                MediaStore.MediaColumns._ID,
                MediaStore.MediaColumns.DISPLAY_NAME,
                MediaStore.MediaColumns.DATE_ADDED,
                MediaStore.MediaColumns.SIZE,
                MediaStore.MediaColumns.WIDTH,
                MediaStore.MediaColumns.HEIGHT,
                MediaStore.MediaColumns.MIME_TYPE,
            )
            // VOLUME_NAME API 29+：副卷（SD 卡）条目后续打开要按卷定位
            if (Build.VERSION.SDK_INT >= 29) cols.add(MediaStore.MediaColumns.VOLUME_NAME)
            // 回收站/待定（未写完）条目列表能查到但打开必失败，提前过滤（列分别 API 30/29+）
            val selection = when {
                Build.VERSION.SDK_INT >= 30 -> "${MediaStore.MediaColumns.IS_TRASHED}=0 AND ${MediaStore.MediaColumns.IS_PENDING}=0"
                Build.VERSION.SDK_INT >= 29 -> "${MediaStore.MediaColumns.IS_PENDING}=0"
                else -> null
            }
            val order = MediaStore.MediaColumns.DATE_ADDED + " DESC"
            ctx.contentResolver.query(uri, cols.toTypedArray(), selection, null, order)?.use { c ->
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
                    if (Build.VERSION.SDK_INT >= 29) item.put("volume", c.getString(7) ?: "")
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

    /** 相册缩略图：图片按最长边缩放，视频取首帧；生成 JPEG 后上传到服务端媒体库，返回媒体 ID（不再用 Base64）。 */
    fun galleryThumbUpload(ctx: Context, c: AgentClient, id: Long, video: Boolean = false, max: Int = 480, lease: MediaUploader.UploadLease?, volume: String = ""): JSONObject {
        requireMedia(ctx)
        val limit = max.coerceIn(120, 1024)
        val raw: Bitmap = if (video) {
            videoThumb(ctx, id, limit, volume) ?: throw IllegalStateException("无法读取视频缩略图")
        } else {
            val uri = galleryUri(false, id, volume)
            // 先走系统缩略图服务（API 29+）：HEIC/AVIF 等 BitmapFactory 解不了的格式、
            // 部分授权场景下系统服务更稳；失败再手动采样解码。
            var bmp: Bitmap? = null
            if (Build.VERSION.SDK_INT >= 29) {
                bmp = try {
                    ctx.contentResolver.loadThumbnail(uri, android.util.Size(limit, limit), null)
                } catch (e: Exception) {
                    Diag.log("[相册] 系统缩略图失败 id=$id：${e.message}，改手动解码")
                    null
                }
            }
            if (bmp == null) {
                // 先 bounds 探尺寸再采样解码：原图全尺寸解码会被超大图（解压炸弹）OOM。
                // 打开失败与解码失败分开报：PNG 截图也报“不存在”说明根因不在格式，
                // 不能再把权限/定位失败与格式问题混成一句。
                try {
                    val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
                    val boundsStream = ctx.contentResolver.openInputStream(uri)
                        ?: throw IllegalStateException("图片不存在 id=$id volume=$volume")
                    boundsStream.use { BitmapFactory.decodeStream(it, null, bounds) }
                    if (bounds.outWidth <= 0 || bounds.outHeight <= 0) {
                        throw IllegalStateException("图片格式无法解码 id=$id mime=${ctx.contentResolver.getType(uri)}")
                    }
                    var sample = 1
                    while (maxOf(bounds.outWidth, bounds.outHeight) / (sample * 2) >= limit ||
                        (bounds.outWidth / sample).toLong() * (bounds.outHeight / sample) > 16L * 1024 * 1024) {
                        sample *= 2
                        if (sample > 1024) break
                    }
                    val opts = BitmapFactory.Options().apply { inSampleSize = sample }
                    val stream = ctx.contentResolver.openInputStream(uri)
                        ?: throw IllegalStateException("图片不存在 id=$id volume=$volume")
                    bmp = stream.use { BitmapFactory.decodeStream(it, null, opts) }
                    if (bmp == null) {
                        // 流式解码返回空再走文件描述符解码（部分 provider 流不可靠）
                        bmp = ctx.contentResolver.openFileDescriptor(uri, "r")?.use { pfd ->
                            BitmapFactory.decodeFileDescriptor(pfd.fileDescriptor, null, opts)
                        }
                    }
                    if (bmp == null) {
                        throw IllegalStateException("图片格式无法解码 id=$id mime=${ctx.contentResolver.getType(uri)} ${bounds.outWidth}x${bounds.outHeight}")
                    }
                } catch (e: SecurityException) {
                    Diag.log("[相册] 图片无权读取 id=$id volume=$volume：${e.message}")
                    throw IllegalStateException("图片无权读取 id=$id，请确认相册权限已授予全部照片")
                } catch (e: java.io.FileNotFoundException) {
                    Diag.log("[相册] 图片打开失败 id=$id volume=$volume：${e.message}")
                    throw IllegalStateException("图片不存在 id=$id volume=$volume")
                }
            }
            bmp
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
        val bytes = out.toByteArray()
        val name = "thumb_$id.jpg"
        return MediaUploader.upload(c, bytes, name, "photo", "gallery-thumb", "jpg", lease)
    }

    private fun videoThumb(ctx: Context, id: Long, size: Int, volume: String = ""): Bitmap? {
        val uri = galleryUri(true, id, volume)
        if (android.os.Build.VERSION.SDK_INT >= 29) {
            try {
                return ctx.contentResolver.loadThumbnail(uri, android.util.Size(size, size), null)
            } catch (_: Exception) {
            }
        }
        val mmr = android.media.MediaMetadataRetriever()
        return try {
            mmr.setDataSource(ctx, uri)
            if (android.os.Build.VERSION.SDK_INT >= 27) {
                mmr.getScaledFrameAtTime(0, android.media.MediaMetadataRetriever.OPTION_CLOSEST_SYNC, size, size)
            } else {
                mmr.getFrameAtTime(0)
            }
        } catch (_: Exception) {
            null
        } finally {
            try { mmr.release() } catch (_: Exception) {}
        }
    }

    // mime 子类型不能直接当扩展名：quicktime/3gpp/x-matroska 等不在服务端白名单，
    // 上传会被拒并误报租约失效；统一规范化映射。
    private fun extForMime(mime: String, video: Boolean): String = when (mime.lowercase()) {
        "video/mp4" -> "mp4"
        "video/quicktime" -> "mov"
        "video/3gpp" -> "3gp"
        "video/x-matroska" -> "mkv"
        "video/x-msvideo" -> "avi"
        "video/webm" -> "webm"
        "video/mp2t" -> "ts"
        "image/jpeg" -> "jpg"
        "image/png" -> "png"
        "image/webp" -> "webp"
        "image/gif" -> "gif"
        "image/bmp", "image/x-ms-bmp" -> "bmp"
        "image/heic" -> "heic"
        "image/heif" -> "heif"
        "image/avif" -> "avif"
        "image/tiff" -> "tiff"
        else -> {
            val raw = mime.substringAfterLast('/').lowercase()
            if (raw.matches(Regex("[a-z0-9]{1,8}"))) raw else if (video) "mp4" else "jpg"
        }
    }

    /** 探视频轨编码（video/avc、video/hevc 等），探不到返回空。 */
    private fun videoCodecOf(file: File): String {
        val ex = android.media.MediaExtractor()
        return try {
            ex.setDataSource(file.absolutePath)
            for (i in 0 until ex.trackCount) {
                val m = ex.getTrackFormat(i).getString(android.media.MediaFormat.KEY_MIME) ?: continue
                if (m.startsWith("video/")) return m
            }
            ""
        } catch (_: Exception) {
            ""
        } finally {
            ex.release()
        }
    }

    /** 相册媒体按需抓取：把原图/原视频直传服务端媒体库，浏览器再用通用播放器播放。
     *  预览与下载都传原文件、不转码；浏览器解不了的编码由前端检测提示。 */
    fun galleryFetch(ctx: Context, c: AgentClient, id: Long, video: Boolean, lease: MediaUploader.UploadLease?, volume: String = ""): JSONObject {
        requireMedia(ctx)
        val uri = galleryUri(video, id, volume)
        val mime = ctx.contentResolver.getType(uri) ?: if (video) "video/mp4" else "image/jpeg"
        val ext = extForMime(mime, video)
        val name = "gallery-" + id + "." + ext
        val tmp = File(ctx.cacheDir, "bbcast-fetch-" + id + "." + ext)
        try {
            // 流式复制到临时文件再分片上传，总大小不设上限、内存有界
            ctx.contentResolver.openInputStream(uri)?.use { inp ->
                tmp.outputStream().use { out ->
                    val buf = ByteArray(256 * 1024)
                    while (true) {
                        val n = inp.read(buf)
                        if (n < 0) break
                        out.write(buf, 0, n)
                    }
                }
            } ?: throw IllegalStateException("文件不存在 id=$id volume=$volume")
            val codec = if (video) videoCodecOf(tmp) else ""
            Diag.log("[相册] 正在上传${if (video) "视频" else "照片"} id=$id（${tmp.length() / 1024}KB${if (codec.isNotEmpty()) " 编码=$codec" else ""}）")
            val res = MediaUploader.uploadFile(c, tmp, name, if (video) "video" else "photo", "gallery", ext, lease)
            if (codec.isNotEmpty()) res.put("codec", codec)
            return res
        } catch (e: SecurityException) {
            Diag.log("[相册] 文件无权读取 id=$id volume=$volume：${e.message}")
            throw IllegalStateException("文件无权读取 id=$id，请确认相册权限已授予全部照片和视频")
        } catch (e: java.io.FileNotFoundException) {
            Diag.log("[相册] 文件打开失败 id=$id volume=$volume：${e.message}")
            throw IllegalStateException("文件不存在 id=$id volume=$volume")
        } finally {
            tmp.delete()
        }
    }

    /** 删除相册媒体：直接调用 MediaStore 删除，失败时给出可操作的权限提示。 */
    fun galleryDelete(ctx: Context, id: Long, video: Boolean, volume: String = ""): JSONObject {
        requireMedia(ctx)
        val uri = galleryUri(video, id, volume)
        return try {
            val n = ctx.contentResolver.delete(uri, null, null)
            if (n <= 0) throw IllegalStateException("未删除任何内容（可能已被删除）")
            Diag.log("[相册] 已删除 ${if (video) "视频" else "照片"} id=$id")
            JSONObject().put("deleted", n)
        } catch (e: SecurityException) {
            throw IllegalStateException("设备未授予删除相册媒体的权限，请开启「文件存储」全部文件访问后重试")
        }
    }

    /**
     * 通过一次 ADB ps 取出所有正在运行的进程名，得到“有进程存活”的包集合。
     * 只靠无障碍的前台包名会让后台运行/虚拟屏里的应用看起来没运行，网页就不显示“关闭”。
     * ps 不可用（无 ADB 或系统限制）时返回空集合，仍保留前台包名兜底。
     */
    private fun runningPackages(ctx: Context): Set<String> {
        if (!Adb.isAuthorized(ctx)) return emptySet()
        // Android 8+ 优先用 toybox 的 ps -A -o NAME；老系统（Android 6/7）不支持 -A 时回退到 ps。
        val out = try {
            Adb.exec(ctx, "ps -A -o NAME")
        } catch (_: Exception) {
            ""
        }
        val packages = parseRunningPackages(out)
        if (packages.isNotEmpty()) return packages
        return try {
            parseRunningPackages(Adb.exec(ctx, "ps"))
        } catch (_: Exception) {
            emptySet()
        }
    }

    private fun parseRunningPackages(out: String): Set<String> {
        val packages = HashSet<String>()
        for (raw in out.lineSequence()) {
            val line = raw.trim()
            if (line.isEmpty() || line == "NAME" || line.startsWith("USER ")) continue
            // “ps -A -o NAME” 只有进程名；“ps” 是 USER PID ... NAME，取最后一列。
            val name = if (line.indexOf(' ') >= 0) line.substringAfterLast(' ') else line
            val pkg = name.substringBefore(':')
            // 排除 kworker/u16:1、init、logd 等非应用进程。
            if (pkg.matches(Regex("[A-Za-z0-9_][A-Za-z0-9_.]*"))) packages.add(pkg)
        }
        return packages
    }

    /** 应用列表：读取已安装应用（含系统应用），返回 {adb,root,items:[...]}。
     *  adb=ADB shell 可用，网页据此决定系统应用是否显示“关闭”；
     *  root=root 已授权（真实证据），网页据此决定系统应用是否展示卸载。 */
    fun appsList(ctx: Context, limit: Int = 200): JSONObject {
        val pm = ctx.packageManager
        val arr = JSONArray()
        val apps = pm.getInstalledApplications(0)
            .sortedBy { pm.getApplicationLabel(it).toString().lowercase() }
        // 优先用无障碍的窗口事件；无障碍不可用时再用 ADB dumpsys 取一次前台包名。
        val foreground = BbAccessibilityService.instance?.foregroundPackage?.takeIf { it.isNotEmpty() }
            ?: Adb.foregroundPackage(ctx).orEmpty()
        // ps 能看到后台进程和虚拟屏里的进程；前台包名再补进去，避免 ps 权限受限时漏掉。
        val running = runningPackages(ctx).toMutableSet()
        if (foreground.isNotEmpty()) running.add(foreground)
        var n = 0
        for (app in apps) {
            if (n >= limit) break
            val pkgInfo = try { pm.getPackageInfo(app.packageName, 0) } catch (_: Exception) { null }
            val version = pkgInfo?.versionName ?: ""
            arr.put(
                JSONObject()
                    .put("package", app.packageName)
                    .put("label", pm.getApplicationLabel(app).toString())
                    .put("version", version)
                    .put("system", (app.flags and ApplicationInfo.FLAG_SYSTEM) != 0)
                    .put("updatedSystem", (app.flags and ApplicationInfo.FLAG_UPDATED_SYSTEM_APP) != 0)
                    .put("launchable", pm.getLaunchIntentForPackage(app.packageName) != null)
                    // 进程存在（前台/后台/虚拟屏）即显示“关闭”，由 am force-stop 真正结束
                    .put("running", running.contains(app.packageName))
                    .put("self", app.packageName == ctx.packageName)
                    .put("firstInstallTime", pkgInfo?.firstInstallTime ?: 0L)
                    .put("lastUpdateTime", pkgInfo?.lastUpdateTime ?: 0L)
            )
            n++
        }
        return JSONObject().put("adb", Adb.isAuthorized(ctx)).put("root", Root.isGranted(ctx)).put("items", arr)
    }

    /** 应用权限：声明权限 + 运行时授权状态。 */
    fun appPermissions(ctx: Context, pkg: String?): JSONObject {
        val name = (pkg ?: "").trim()
        if (name.isEmpty()) throw IllegalStateException("缺少包名")
        val pm = ctx.packageManager
        val info = try {
            pm.getPackageInfo(name, android.content.pm.PackageManager.GET_PERMISSIONS)
        } catch (_: Exception) { throw IllegalStateException("应用不存在") }
        val arr = JSONArray()
        val requested = info.requestedPermissions ?: emptyArray()
        val flags = info.requestedPermissionsFlags ?: IntArray(0)
        for (i in requested.indices) {
            val perm = requested[i]
            val granted = i < flags.size &&
                (flags[i] and android.content.pm.PackageInfo.REQUESTED_PERMISSION_GRANTED) != 0
            val label = try {
                pm.getPermissionInfo(perm, 0).loadLabel(pm).toString()
            } catch (_: Exception) { perm.substringAfterLast('.') }
            arr.put(JSONObject().put("name", perm).put("label", label).put("granted", granted))
        }
        return JSONObject().put("package", name).put("items", arr)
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

    /** 关闭/退出应用：优先 ADB am force-stop；普通应用无 ADB 时先回桌面再 kill 后台。
     *  系统应用只能走 shell 强停：无 ADB 或强停失败直接报错，不退到无障碍/kill 后台（对系统应用无效）。 */
    fun appClose(ctx: Context, pkg: String?): JSONObject {
        if (pkg.isNullOrBlank()) throw IllegalStateException("缺少包名")
        if (!pkg.matches(Regex("[A-Za-z0-9_.]+"))) throw IllegalStateException("包名无效")
        val system = try {
            (ctx.packageManager.getApplicationInfo(pkg, 0).flags and ApplicationInfo.FLAG_SYSTEM) != 0
        } catch (_: Exception) { false }
        var via = "adb"
        var ok = false
        if (Adb.isAuthorized(ctx)) {
            try {
                Adb.forceStop(ctx, pkg)
                ok = true
            } catch (e: Exception) {
                Diag.log("[应用] ADB 关闭 $pkg 失败：${e.message ?: e.javaClass.simpleName}")
                if (system) throw IllegalStateException("关闭系统应用失败：${e.message ?: e.javaClass.simpleName}")
            }
        } else if (system) {
            throw IllegalStateException("关闭系统应用需要 ADB 权限")
        }
        if (!ok) {
            val a11y = BbAccessibilityService.instance
                ?: throw IllegalStateException("关闭应用需要开启无障碍或 ADB")
            via = "a11y"
            a11y.performGlobalAction(AccessibilityService.GLOBAL_ACTION_HOME)
            try {
                ctx.getSystemService(ActivityManager::class.java).killBackgroundProcesses(pkg)
                ok = true
            } catch (e: Exception) {
                throw IllegalStateException("关闭失败：${e.message ?: e.javaClass.simpleName}")
            }
        }
        Diag.log("[应用] 已关闭 $pkg（$via）")
        return JSONObject().put("result", "ok").put("package", pkg).put("via", via)
    }

    /** 文件管理下载：设备直传服务端媒体库（任意类型），浏览器再按 id 下载，避免 base64 大文件限制。 */
    fun filesFetch(ctx: Context, c: AgentClient, path: String?, lease: MediaUploader.UploadLease?): JSONObject {
        requireAllFiles(ctx)
        if (path.isNullOrBlank()) throw IllegalStateException("缺少文件路径")
        val f = File(path)
        val ext = f.extension.lowercase()
        val kind = when (ext) {
            "mp4", "webm", "mkv", "mov", "3gp", "m4v", "ts" -> "video"
            "jpg", "jpeg", "png", "gif", "webp", "bmp" -> "photo"
            else -> "file"
        }
        if (f.isFile && f.canRead()) {
            Diag.log("[文件] 正在上传 ${f.absolutePath}（${f.length() / 1024}KB，${kind}）")
            return MediaUploader.uploadFile(c, f, f.name, kind, "files", ext, lease)
        }
        if (!Root.isGranted(ctx)) throw IllegalStateException("文件不存在")
        // 系统文件普通权限读不到：su cat 到缓存临时文件再上传，完后删除
        val tmp = File(ctx.cacheDir, "bbcast-root-fetch-" + java.util.UUID.randomUUID() + "." + ext)
        try {
            rootCatTo(ctx, path, tmp)
            Diag.log("[文件] root 正在上传 $path（${tmp.length() / 1024}KB，${kind}）")
            return MediaUploader.uploadFile(c, tmp, f.name, kind, "files", ext, lease)
        } finally { tmp.delete() }
    }

    /**
     * 从服务端 HTTP 下载文件并写入设备指定目录（二进制，不再使用 Base64）。
     * 安全约束：url 只允许服务端相对 /dl/<id> 路径（拒绝绝对 URL/其他路径/query，防 SSRF 与
     * 把设备签名头带到第三方）；文件名取 basename（拒绝目录穿越）；先流式写同目录临时文件，
     * 总大小不设上限（流式写入），sha256 校验通过后原子改名到目标，失败不留半成品、不覆盖原文件。
     */
    fun filesWriteUrl(ctx: Context, c: AgentClient, dir: String, name: String, url: String, artifactId: String = "", sha256: String = ""): JSONObject {
        val baseName = safeBaseName(name)
        if (!url.matches(Regex("/dl/[A-Za-z0-9_-]{1,128}"))) {
            Diag.log("[文件] files_write_url 拒绝非服务端 /dl/ 路径：${url.take(100)}")
            throw IllegalStateException("下载地址不合法（只允许服务端 /dl/ 路径）")
        }
        if (artifactId.isBlank() || url != "/dl/$artifactId") {
            throw IllegalStateException("下载地址与制品 ID 不一致")
        }
        if (!sha256.matches(Regex("[0-9a-fA-F]{64}"))) throw IllegalStateException("缺少有效的 sha256 校验值")
        requireAllFilesWrite(ctx)
        val dirPath = if (dir.isBlank()) "/sdcard/Download" else dir
        // 系统目录普通权限写不进：下载到缓存校验后 su 写入目标
        val useRoot = Root.isGranted(ctx) && (!isExternalPath(dirPath) || isRestrictedExternal(dirPath))
        val targetDir = if (useRoot) File(dirPath) else uploadTargetDir(dir)
        val targetFile = File(targetDir, baseName)
        val tmpFile = if (useRoot) File(ctx.cacheDir, "bbcast-root-write-" + java.util.UUID.randomUUID())
            else File(targetDir, ".bbcast-tmp-" + java.util.UUID.randomUUID().toString())
        try {
            val reqB = okhttp3.Request.Builder().url(c.serverBaseUrl() + url)
            // /dl/<id> 需要设备签名鉴权（与 APK 推送同一条链路），否则会 HTTP 401。
            val (ts, sig) = c.dlAuth(artifactId)
            reqB.header("X-BB-Device", c.deviceId()).header("X-BB-Ts", ts).header("X-BB-Sig", sig)
            val http = c.httpClient().newBuilder()
                .writeTimeout(120, java.util.concurrent.TimeUnit.SECONDS)
                .readTimeout(120, java.util.concurrent.TimeUnit.SECONDS)
                .build()
            var total = 0L
            http.newCall(reqB.build()).execute().use { resp ->
                if (!resp.isSuccessful) throw IllegalStateException("下载失败：HTTP ${resp.code}")
                val body = resp.body ?: throw IllegalStateException("下载失败：空响应")
                val md = java.security.MessageDigest.getInstance("SHA-256")
                body.byteStream().use { input ->
                    openUploadTmp(tmpFile).use { output ->
                        val buf = ByteArray(256 * 1024)
                        while (true) {
                            val n = input.read(buf)
                            if (n < 0) break
                            total += n
                            md.update(buf, 0, n)
                            output.write(buf, 0, n)
                        }
                        output.flush()
                        output.fd.sync()
                    }
                }
                val got = md.digest().joinToString("") { "%02x".format(it) }
                if (!got.equals(sha256, ignoreCase = true)) {
                    throw IllegalStateException("校验失败：sha256 不一致")
                }
            }
            if (useRoot) {
                rootWriteFrom(ctx, tmpFile, targetFile.absolutePath)
                tmpFile.delete()
            } else atomicMove(tmpFile, targetFile)
            Diag.log("[文件] 已写入 $targetFile（$total 字节）")
            return JSONObject().put("result", "ok").put("path", targetFile.absolutePath).put("size", total)
        } catch (e: Exception) {
            try { tmpFile.delete() } catch (_: Exception) {}
            Diag.log("[文件] 写入失败 $targetFile：${e.message}")
            throw e
        }
    }

    /** 重命名文件/目录（仅同目录内改名）。 */
    fun filesRename(ctx: Context, path: String?, newName: String?): JSONObject {
        requireAllFiles(ctx)
        if (path.isNullOrBlank()) throw IllegalStateException("缺少文件路径")
        val name = (newName ?: "").trim()
        if (name.isEmpty() || name == "." || name == ".." || name.contains('/') || name.contains('\\')) {
            throw IllegalStateException("文件名无效")
        }
        val src = File(path)
        val dst = File(src.parentFile ?: throw IllegalStateException("无法重命名根目录"), name)
        if (!src.exists() && !isSymlink(src)) {
            if (!Root.isGranted(ctx)) throw IllegalStateException("文件不存在")
            // 系统文件普通权限看不见存在性，root mv 判定
            rootExec(ctx, "test ! -e ${shQuote(dst.absolutePath)} && mv ${shQuote(path)} ${shQuote(dst.absolutePath)}")
            Diag.log("[文件] root 已重命名 $path -> $name")
            return JSONObject().put("path", dst.absolutePath).put("name", name)
        }
        if (dst.exists()) throw IllegalStateException("同名文件已存在")
        if (!src.renameTo(dst)) {
            if (!Root.isGranted(ctx)) throw IllegalStateException("重命名失败（无权限或文件被占用）")
            rootExec(ctx, "test ! -e ${shQuote(dst.absolutePath)} && test ! -L ${shQuote(dst.absolutePath)} && mv ${shQuote(path)} ${shQuote(dst.absolutePath)}")
        }
        Diag.log("[文件] 已重命名 ${src.absolutePath} -> $name")
        return JSONObject().put("path", dst.absolutePath).put("name", name)
    }

    /**
     * 删除文件/目录（目录递归删除）。
     * 安全约束：目标 canonical 路径必须严格位于外部存储根之下（拒绝删除存储根、根的祖先及
     * 外部存储之外的路径）；路径本身或递归中的符号链接只删链接、不跟随，防符号链接逃逸
     * 删到外部存储之外的内容。残余 TOCTOU（检查与删除间被换链）需 fd 级删除才能根除，暂接受。
     */
    fun filesDelete(ctx: Context, path: String?): JSONObject {
        requireAllFiles(ctx)
        if (path.isNullOrBlank()) throw IllegalStateException("缺少文件路径")
        val root = Environment.getExternalStorageDirectory().canonicalFile
        val f = File(path)
        // 已授权 root 可删系统文件（仍拒绝删根目录本身）
        if (Root.isGranted(ctx) && (!isExternalPath(f.absolutePath) || isRestrictedExternal(f.absolutePath))) {
            if (f.absolutePath in listOf("/", "/sdcard", "/storage", "/storage/emulated",
                    Environment.getExternalStorageDirectory().absolutePath))
                throw IllegalStateException("不允许删除根目录")
            rootExec(ctx, "rm -rf ${shQuote(path)}")
            Diag.log("[文件] root 已删除 $path")
            return JSONObject().put("deleted", true)
        }
        if (!f.exists() && !isSymlink(f)) throw IllegalStateException("文件不存在")
        if (isSymlink(f)) {
            // 链接本身位于外部存储内才允许删链接；指向外部不跟随删除目标
            val parent = f.absoluteFile.parentFile?.canonicalFile
            if (parent == null || !(parent == root || parent.path.startsWith(root.path + "/"))) {
                throw IllegalStateException("不允许删除外部存储之外的路径")
            }
            if (!f.delete()) throw IllegalStateException("删除失败（无权限或文件被占用）")
            Diag.log("[文件] 已删除符号链接 ${f.absolutePath}（未跟随目标）")
            return JSONObject().put("deleted", true)
        }
        val canon = f.canonicalFile
        if (canon == root) throw IllegalStateException("不允许删除存储根目录")
        if (!canon.path.startsWith(root.path + "/")) {
            throw IllegalStateException("不允许删除外部存储之外的路径")
        }
        val ok = deleteTree(canon, root)
        if (!ok) throw IllegalStateException("删除失败（无权限或文件被占用）")
        Diag.log("[文件] 已删除 ${canon.absolutePath}")
        return JSONObject().put("deleted", true)
    }

    /** 递归删除：符号链接只删链接不递归；每项 canonical 必须仍在外部存储根之下。 */
    private fun deleteTree(f: File, root: File): Boolean {
        if (isSymlink(f)) return f.delete()
        if (!f.canonicalFile.path.startsWith(root.path + "/")) return false
        if (f.isDirectory) {
            f.listFiles()?.forEach { if (!deleteTree(it, root)) return false }
        }
        return f.delete()
    }

    /**
     * 粘贴（复制/移动批量）：前端只下发 mode+源路径+目标目录，设备端逐项执行，
     * 逐项结果回传（成功 dest / 失败 reason），失败不静默、不中断其余项。
     * 安全约束同删除：源与目标 canonical 必须在外部存储根之下（源严格在根之下、
     * 目标可为根）；符号链接不跟随（源是链接或目录内含链接直接报失败，防逃逸）。
     * 复制同名自动加「 (n)」后缀（同目录粘贴即副本）；移动同名明确失败。
     * 移动先 renameTo，跨文件系统失败再复制后删源（复制失败清理半成品、源保留）。
     */
    fun filesPaste(ctx: Context, mode: String, paths: List<String>, destDir: String?): JSONObject {
        requireAllFilesWrite(ctx)
        if (mode != "copy" && mode != "move") throw IllegalStateException("复制/移动模式无效")
        if (paths.isEmpty()) throw IllegalStateException("缺少文件路径")
        if (destDir.isNullOrBlank()) throw IllegalStateException("缺少目标目录")
        val root = Environment.getExternalStorageDirectory().canonicalFile
        val dest = File(destDir).canonicalFile
        val rootOk = Root.isGranted(ctx)
        if (!rootOk && dest != root && !dest.path.startsWith(root.path + "/")) {
            throw IllegalStateException("不允许粘贴到外部存储之外的路径")
        }
        if (rootOk) rootExec(ctx, "mkdir -p ${shQuote(dest.path)}")
        if (!dest.isDirectory && !rootOk) throw IllegalStateException("目标目录不存在")
        val results = JSONArray()
        var ok = 0
        var fail = 0
        for (p in paths.distinct()) {
            val name = File(p).name
            try {
                val out = if (rootOk && (!isExternalPath(p) || !isExternalPath(dest.path) ||
                        isRestrictedExternal(p) || isRestrictedExternal(dest.path))) {
                    // 系统文件复制/移动走 su cp/mv，同名规则与普通路径一致
                    val srcName = File(p).name
                    var target = File(dest, srcName)
                    val exists = rootExec(ctx,
                        "if [ -e ${shQuote(target.path)} ] || [ -L ${shQuote(target.path)} ]; then echo 1; else echo 0; fi")
                        .trim() == "1"
                    if (exists && mode == "move") throw IllegalStateException("同名文件已存在")
                    if (exists) {
                        var i = 1
                        while (true) {
                            val dot = srcName.lastIndexOf('.')
                            val cand = if (dot > 0) "${srcName.substring(0, dot)} ($i)${srcName.substring(dot)}"
                                else "$srcName ($i)"
                            target = File(dest, cand)
                            val e2 = rootExec(ctx,
                                "if [ -e ${shQuote(target.path)} ] || [ -L ${shQuote(target.path)} ]; then echo 1; else echo 0; fi").trim() == "1"
                            if (!e2) break
                            i++
                        }
                    }
                    if (mode == "copy") rootExec(ctx, "cp -r ${shQuote(p)} ${shQuote(target.path)}")
                    else rootExec(ctx, "mv ${shQuote(p)} ${shQuote(target.path)}")
                    target
                } else pasteOne(mode, p, dest, root)
                ok++
                results.put(JSONObject().put("path", p).put("name", name).put("ok", true).put("dest", out.absolutePath))
            } catch (e: Exception) {
                fail++
                results.put(JSONObject().put("path", p).put("name", name).put("ok", false)
                    .put("reason", e.message ?: e.toString()))
            }
        }
        Diag.log("[文件] ${if (mode == "copy") "复制" else "移动"} ${paths.distinct().size} 项到 ${dest.absolutePath}：成功 $ok，失败 $fail")
        return JSONObject().put("mode", mode).put("okCount", ok).put("failCount", fail).put("results", results)
    }

    private fun pasteOne(mode: String, path: String, dest: File, root: File): File {
        val raw = File(path)
        if (isSymlink(raw)) throw IllegalStateException("不允许复制/移动符号链接")
        if (!raw.exists()) throw IllegalStateException("文件不存在")
        val src = raw.canonicalFile
        if (src == root || !src.path.startsWith(root.path + "/")) {
            throw IllegalStateException("不允许复制/移动外部存储之外的路径")
        }
        if (src.isDirectory && (dest == src || dest.path.startsWith(src.path + "/"))) {
            throw IllegalStateException("不能把文件夹粘贴到它自己里面")
        }
        if (mode == "move" && src.parentFile?.canonicalFile == dest) {
            throw IllegalStateException("已在目标目录")
        }
        var target = File(dest, src.name)
        if (target.exists() || isSymlink(target)) {
            if (mode == "move") throw IllegalStateException("同名文件已存在")
            target = uniqueCopyTarget(dest, src.name)
        }
        if (mode == "move" && src.renameTo(target)) return target
        // 复制（或跨文件系统移动）：先完整复制，失败清理半成品；移动复制成功后再删源。
        try {
            copyTree(src, target)
        } catch (e: Exception) {
            deleteTree(target, root)
            throw IllegalStateException("${if (mode == "copy") "复制" else "移动"}失败：${e.message ?: e}")
        }
        if (mode == "move" && !deleteTree(src, root)) {
            throw IllegalStateException("移动失败：已复制到目标，但删除源文件失败")
        }
        return target
    }

    /** 复制同名目标：name.ext -> name (1).ext -> name (2).ext … */
    private fun uniqueCopyTarget(dest: File, name: String): File {
        val dot = name.lastIndexOf('.')
        val base = if (dot > 0) name.substring(0, dot) else name
        val ext = if (dot > 0) name.substring(dot) else ""
        var i = 1
        while (true) {
            val f = File(dest, "$base ($i)$ext")
            if (!f.exists() && !isSymlink(f)) return f
            i++
        }
    }

    /** 递归复制文件/目录；目录内符号链接直接失败（不跟随，防逃逸到外部存储之外）。 */
    private fun copyTree(src: File, dst: File) {
        if (isSymlink(src)) throw IllegalStateException("不允许复制/移动符号链接：${src.name}")
        if (src.isDirectory) {
            if (!dst.mkdirs() && !dst.isDirectory) throw IllegalStateException("创建目录失败：${dst.name}")
            src.listFiles()?.forEach { copyTree(it, File(dst, it.name)) }
                ?: throw IllegalStateException("无法读取目录：${src.name}")
        } else {
            src.inputStream().use { input ->
                dst.outputStream().use { output -> input.copyTo(output, 256 * 1024) }
            }
            if (dst.length() != src.length()) throw IllegalStateException("复制不完整：${src.name}")
        }
        dst.setLastModified(src.lastModified())
    }

    /** 打开系统「所有文件访问权限」设置页，供文件管理未授权时一键去开启。 */
    fun openAllFilesSettings(ctx: Context): JSONObject {
        if (Build.VERSION.SDK_INT < 30) return JSONObject().put("result", "not_needed")
        val pkg = android.net.Uri.parse("package:${ctx.packageName}")
        try {
            ctx.startActivity(
                Intent(android.provider.Settings.ACTION_MANAGE_APP_ALL_FILES_ACCESS_PERMISSION, pkg)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            )
        } catch (_: Exception) {
            try {
                ctx.startActivity(
                    Intent(android.provider.Settings.ACTION_MANAGE_ALL_FILES_ACCESS_PERMISSION)
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                )
            } catch (e: Exception) {
                // 个别定制系统没有该设置页，不能因此崩溃
                Diag.log("打开所有文件访问设置失败：${e.javaClass.simpleName}: ${e.message}")
            }
        }
        return JSONObject().put("result", "ok")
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
        Diag.log("[短信] 已提交发送到 $to（${text.length} 字，${parts.size} 条）")
    }

    private val selfUninstallStarted = java.util.concurrent.atomic.AtomicBoolean(false)

    /**
     * 删除设备时卸载自身：立即确认接收，异步走 ADB → 无障碍 → root →
     * 弹窗手动链。成功卸载时本进程被系统杀掉、无法回报终态，服务端
     * 只以确认接收为准；链在本地继续执行，不受随后断开连接影响。
     * 显式删除指令不受 silentInstall 看门狗拦截（root/ADB 仍只认
     * 已授权证据，未授权不弹授权框，逐级回退）。
     */
    fun selfUninstall(ctx: Context): JSONObject {
        val app = ctx.applicationContext
        if (!selfUninstallStarted.compareAndSet(false, true)) {
            Diag.log("[应用] 卸载自身指令重复收到，已在执行")
            return JSONObject().put("accepted", true).put("pending", true)
                .put("message", "卸载自身已在执行")
        }
        Diag.log("[应用] 收到删除设备指令，卸载自身：ADB→无障碍→root→弹窗手动")
        Thread {
            // 先等确认接收帧送达服务端再动手：ADB/root 成功会杀本进程，
            // 抢跑可能让确认帧发不出去、服务端误报下发未确认。
            android.os.SystemClock.sleep(800)
            val r = runCatching {
                uninstallOne(app, app.packageName, allowSelf = true, forceSilent = true)
            }.getOrElse { e ->
                Diag.log("[应用] 卸载自身异常：${e.message}")
                null
            }
            // 走到这里说明还没被卸载杀掉：记录终态/待确认，手动弹窗
            // 已拉起时用户点卸载后进程随即被杀，不再有后续日志。
            if (r != null) {
                Diag.log(
                    "[应用] 卸载自身结果 channel=${r.optString("channel")} " +
                        "uninstalled=${r.optBoolean("uninstalled")} pending=${r.optBoolean("pending")} " +
                        r.optString("message")
                )
            }
            selfUninstallStarted.set(false)
        }.apply { name = "bbcast-self-uninstall"; isDaemon = true }.start()
        return JSONObject().put("accepted", true).put("pending", true)
            .put("message", "已接收卸载自身指令")
    }

    /**
     * 卸载应用（单/批量共用）：静默链 ADB → 无障碍自动确认 → root →
     * 系统卸载确认框手动确认。系统应用仅 root 已授权可卸载（走 su），
     * 应用列表卸载自身不可卸载（删除设备走 selfUninstall）。
     * 返回 {package,label,uninstalled,pending,silent,channel,message}。
     */
    fun appUninstall(ctx: Context, pkg: String?): JSONObject {
        val r = uninstallOne(ctx, (pkg ?: "").trim())
        // 单卸载旧口径：不可卸载直接报错给网页
        if (r.optString("channel") == "rejected") {
            throw IllegalStateException(r.optString("message"))
        }
        return r
    }

    /** 批量卸载：逐个走静默链，逐个结果回报，单个失败不中断其余。 */
    fun appUninstallBatch(ctx: Context, packages: JSONArray?): JSONObject {
        val results = JSONArray()
        var ok = 0
        val n = packages?.length() ?: 0
        for (i in 0 until n) {
            val pkg = packages?.optString(i)?.trim().orEmpty()
            val r = try {
                uninstallOne(ctx, pkg)
            } catch (e: Exception) {
                Diag.log("[应用] 批量卸载异常 $pkg：${e.message}")
                JSONObject().put("package", pkg).put("label", pkg)
                    .put("uninstalled", false).put("pending", false).put("silent", false)
                    .put("channel", "error").put("message", e.message ?: "卸载失败")
            }
            if (r.optBoolean("uninstalled")) ok++
            results.put(r)
        }
        Diag.log("[应用] 批量卸载完成：成功 $ok/$n")
        return JSONObject().put("results", results).put("uninstalledCount", ok)
    }

    private fun uninstallResult(
        pkg: String, label: String, uninstalled: Boolean, pending: Boolean,
        silent: Boolean, channel: String, message: String,
    ): JSONObject = JSONObject()
        .put("package", pkg).put("label", label)
        .put("uninstalled", uninstalled).put("pending", pending)
        .put("silent", silent).put("channel", channel).put("message", message)

    private fun uninstallOne(
        ctx: Context, pkg: String,
        allowSelf: Boolean = false, forceSilent: Boolean = false,
    ): JSONObject {
        val pm = ctx.packageManager
        if (pkg.isEmpty() || !Regex("^[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z][A-Za-z0-9_]*)+$").matches(pkg)) {
            return uninstallResult(pkg, pkg, false, false, false, "rejected", "包名无效")
        }
        if (pkg == ctx.packageName && !allowSelf) {
            return uninstallResult(pkg, pkg, false, false, false, "rejected", "自身应用无法卸载")
        }
        val info = try {
            pm.getPackageInfo(pkg, 0).applicationInfo
        } catch (e: android.content.pm.PackageManager.NameNotFoundException) {
            return uninstallResult(pkg, pkg, false, false, false, "rejected", "应用未安装")
        }
        val label = info?.let { pm.getApplicationLabel(it).toString() } ?: pkg
        val systemApp = info != null && (info.flags and ApplicationInfo.FLAG_SYSTEM) != 0 &&
            (info.flags and ApplicationInfo.FLAG_UPDATED_SYSTEM_APP) == 0
        if (systemApp && !allowSelf) {
            // 系统应用只有 root 已授权能卸载（pm uninstall --user 0 为当前用户移除）；
            // 未授权不弹 root 授权框、不走 ADB/无障碍/系统确认框，直接拒绝与前端过滤口径一致。
            if (!Root.isGranted(ctx)) {
                return uninstallResult(pkg, label, false, false, false, "rejected", "系统应用无法卸载")
            }
            if (rootUninstall(ctx, pkg) && !installed(pm, pkg)) {
                Diag.log("[应用] root 静默卸载系统应用成功 $label（$pkg）")
                return uninstallResult(pkg, label, true, false, true, "root", "已静默卸载")
            }
            Diag.log("[应用] root 卸载系统应用未成功 $label（$pkg）")
            return uninstallResult(pkg, label, false, false, false, "error", "系统应用卸载失败")
        }
        val silentAllowed = forceSilent || Watchdogs.enabled(ctx, Watchdogs.SILENT_INSTALL)

        // 1) ADB 静默：shell pm uninstall（已授权才走，未授权不弹授权框堵队列）
        if (silentAllowed && Adb.isAuthorized(ctx)) {
            val out = runCatching { Adb.exec(ctx, "pm uninstall --user 0 $pkg") }
                .onFailure { Diag.log("[应用] ADB 卸载失败 $pkg：${it.message}") }
                .getOrDefault("")
            if (!installed(pm, pkg)) {
                Diag.log("[应用] ADB 静默卸载成功 $label（$pkg）")
                return uninstallResult(pkg, label, true, false, true, "adb", "已静默卸载")
            }
            if (out.isNotBlank()) Diag.log("[应用] ADB 卸载未成功 $pkg：${out.trim().take(120)}")
        }

        // 2) 无障碍自动确认：武装后拉系统卸载确认框，自动点卸载
        var confirmLaunched = false
        if (silentAllowed && BbAccessibilityService.instance != null) {
            BbAccessibilityService.armUninstallAutoClick(pkg, label, force = forceSilent)
            confirmLaunched = launchUninstallConfirm(ctx, pkg)
            if (confirmLaunched) {
                Diag.log("[应用] 无障碍卸载自动确认已武装 $label（$pkg）")
                if (waitUninstalled(pm, pkg, 12_000)) {
                    BbAccessibilityService.disarmUninstallAutoClick(pkg)
                    Diag.log("[应用] 无障碍卸载成功 $label（$pkg）")
                    return uninstallResult(pkg, label, true, false, true, "accessibility", "已静默卸载")
                }
                BbAccessibilityService.disarmUninstallAutoClick(pkg)
                Diag.log("[应用] 无障碍卸载未确认 $pkg，继续 root/手动确认")
            }
        }

        // 3) root 静默（不受 silentInstall 看门狗影响），其次直连 pm（系统签名环境）
        val rootOk = rootUninstall(ctx, pkg) ||
            runShell("pm", "uninstall", "--user", "0", pkg)
        if (rootOk && !installed(pm, pkg)) {
            Diag.log("[应用] root 静默卸载成功 $label（$pkg）")
            return uninstallResult(pkg, label, true, false, true, "root", "已静默卸载")
        }

        // 4) 系统确认框手动确认（无障碍步已拉起则不重复拉）
        if (!confirmLaunched) {
            if (!launchUninstallConfirm(ctx, pkg)) {
                return uninstallResult(pkg, label, false, false, false, "error", "卸载确认框打开失败")
            }
            Diag.log("[应用] 已打开卸载确认框 $label（$pkg），等待结果…")
        }
        if (waitUninstalled(pm, pkg, 6_000)) {
            Diag.log("[应用] 卸载完成 $label（$pkg）")
            return uninstallResult(pkg, label, true, false, false, "system", "已卸载")
        }
        Diag.log("[应用] 等待用户确认卸载 $label（$pkg）")
        return uninstallResult(pkg, label, false, true, false, "system", "等待设备确认卸载")
    }

    /** root 卸载：逐个 su 候选执行 pm uninstall，输出 Success 才算成功（pm 失败退出码常为 0）。 */
    private fun rootUninstall(ctx: Context, pkg: String): Boolean {
        if (!Root.isGranted(ctx)) return false // 未授权跳过，不弹 root 授权框
        for (cmd in Root.suCommands()) {
            val out = try {
                val p = ProcessBuilder(cmd, "-c", "pm uninstall --user 0 $pkg")
                    .redirectErrorStream(true).start()
                val text = p.inputStream.bufferedReader().readText()
                p.waitFor()
                text
            } catch (e: Exception) {
                Diag.log("[应用] root 卸载执行失败 $pkg：${e.message}")
                ""
            }
            if (out.contains("Success")) {
                Root.noteGranted(ctx)
                return true
            }
            if (out.isNotBlank()) Diag.log("[应用] root 卸载未成功 $pkg：${out.trim().take(120)}")
        }
        return false
    }

    private fun launchUninstallConfirm(ctx: Context, pkg: String): Boolean = try {
        val intent = Intent(Intent.ACTION_DELETE, android.net.Uri.parse("package:$pkg"))
        intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        ctx.startActivity(intent)
        true
    } catch (e: Exception) {
        Diag.log("[应用] 打开卸载确认框失败 $pkg：${e.message}")
        false
    }

    private fun waitUninstalled(
        pm: android.content.pm.PackageManager, pkg: String, timeoutMs: Long,
    ): Boolean {
        val deadline = System.currentTimeMillis() + timeoutMs
        while (System.currentTimeMillis() < deadline) {
            android.os.SystemClock.sleep(300)
            if (!installed(pm, pkg)) return true
        }
        return !installed(pm, pkg)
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
