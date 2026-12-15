package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.provider.Settings
import org.json.JSONArray
import org.json.JSONObject

/**
 * 客户端权限状态与运行时申请。
 * 网页右侧「客户端权限」面板只做【状态展示】，覆盖客户端请求/持有的各项常规权限：
 *   相机 / 麦克风 / 短信读取 / 短信发送 / 通话记录 / 拨打电话 / 通讯录 / 定位 /
 *   相册 / 文件存储 / 安装应用 / 应用列表 / 屏幕录制 / 截图 / 无障碍 / 开机自启 /
 *   后台定位 / 通知读取 / 修改系统设置。
 * 状态随 state 帧上报（见 StatePublisher），网页按「名称：已授权/未授权」+颜色显示。
 */
object Perms {
    // name/detail 是设备语言文案（本机用）；nameCode/detailCode 是给网页的稳定代码，
    // 网页按 id/code 用自己的语言包显示，英文界面不再混入设备上报的中文。
    data class Item(
        val id: String, val name: String, val granted: Boolean, val detail: String? = null,
        val nameCode: String = id, val detailCode: String? = null,
    )

    private fun granted(ctx: Context, perm: String): Boolean =
        ctx.checkSelfPermission(perm) == PackageManager.PERMISSION_GRANTED

    /** 文件存储（文件管理门槛）：Android 11+ 只看「所有文件访问权」（媒体/读权限不算，
     *  否则前端误判已授权、上传裸写共享目录 Permission denied）；9 及以下读写都要；10 看读。 */
    fun storageGranted(ctx: Context): Boolean = when {
        Build.VERSION.SDK_INT >= 30 -> android.os.Environment.isExternalStorageManager()
        Build.VERSION.SDK_INT <= 28 -> granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE) &&
            granted(ctx, Manifest.permission.WRITE_EXTERNAL_STORAGE)
        else -> granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE)
    }

    /** 定位：精确或大致任一已授权即算已授权 */
    fun locationGranted(ctx: Context): Boolean =
        granted(ctx, Manifest.permission.ACCESS_FINE_LOCATION) || granted(ctx, Manifest.permission.ACCESS_COARSE_LOCATION)

    /** 相册（图片）：Android 13+ 用 READ_MEDIA_IMAGES，低版本用读外部存储 */
    fun photoGranted(ctx: Context): Boolean =
        if (Build.VERSION.SDK_INT >= 33) granted(ctx, Manifest.permission.READ_MEDIA_IMAGES)
        else granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE)

    /** 安装应用（未知来源）：API26+ 用 canRequestPackageInstalls；更早恒为 true */
    fun installGranted(ctx: Context): Boolean =
        if (Build.VERSION.SDK_INT >= 26) ctx.packageManager.canRequestPackageInstalls() else true

    /** 截图能力：Android 11+ 依赖无障碍 takeScreenshot；低版本/无障碍不可用时看 ADB 是否已授权。 */
    fun screenshotGranted(ctx: Context): Boolean =
        ((Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility) && Build.VERSION.SDK_INT >= 30) ||
            Adb.isAuthorized(ctx)

    /** 通讯录：读取与写入都需要（新增/删除联系人才可用） */
    fun contactsGranted(ctx: Context): Boolean =
        granted(ctx, Manifest.permission.READ_CONTACTS) && granted(ctx, Manifest.permission.WRITE_CONTACTS)

    private fun smsItem(ctx: Context): Item {
        val read = granted(ctx, Manifest.permission.READ_SMS)
        val send = granted(ctx, Manifest.permission.SEND_SMS)
        val detail = when {
            read && send -> null
            read -> "仅读取已授权"
            send -> "仅发送已授权"
            else -> null
        }
        val code = when {
            read && send -> null
            read -> "sms_read_only"
            send -> "sms_send_only"
            else -> null
        }
        return Item("sms", "短信", read && send, detail, detailCode = code)
    }

    fun list(ctx: Context): List<Item> {
        val items = mutableListOf(
            Item("camera", "相机", granted(ctx, Manifest.permission.CAMERA)),
            Item("microphone", "麦克风", granted(ctx, Manifest.permission.RECORD_AUDIO)),
            // 读取/发送在系统里是两个运行时权限，但网页只需要一个“短信”入口：
            // 两项都授予才算已授权；只授予其中一项时用 detail 说明缺哪一项。
            smsItem(ctx),
            Item("call_log", "通话记录", granted(ctx, Manifest.permission.READ_CALL_LOG) && granted(ctx, Manifest.permission.WRITE_CALL_LOG)),
            Item("call", "拨打电话", granted(ctx, Manifest.permission.CALL_PHONE)),
            Item("contacts", "通讯录", contactsGranted(ctx)),
            Item("location", "定位", locationGranted(ctx)),
            // 后台定位：Android 10+ 看 ACCESS_BACKGROUND_LOCATION（始终允许）；低版本随定位权限
            Item("background_location", "后台定位",
                if (Build.VERSION.SDK_INT >= 29) granted(ctx, Manifest.permission.ACCESS_BACKGROUND_LOCATION)
                else locationGranted(ctx)),
            Item("notify_read", "通知读取", NotifyStore.listenerOn(ctx)),
            Item("write_settings", "修改系统设置", Settings.System.canWrite(ctx)),
        )
        // 相册 / 文件存储：安卓9及以下(<=28)是同一个存储权限，合并为一项；安卓10+ 分开
        if (Build.VERSION.SDK_INT <= 28) {
            items.add(Item("storage", "存储（相册/文件）", storageGranted(ctx), nameCode = "storage_all"))
        } else {
            items.add(Item("photos", "相册", photoGranted(ctx)))
            items.add(Item("storage", "文件存储", storageGranted(ctx)))
        }
        items.add(Item("install", "安装应用", installGranted(ctx)))
        items.add(Item("app_list", "应用列表", true))
        items.add(Item("screen", "屏幕录制", ScreenCaptureService.running))
        items.add(Item("screenshot", "截图", screenshotGranted(ctx)))
        items.add(Item("accessibility", "无障碍", Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility))
        val adb = Adb.status(ctx)
        items.add(Item("adb", ctx.getString(R.string.adb_perm_name), adb.auth == Adb.Auth.AUTHORIZED, ctx.getString(adb.detail), detailCode = "adb_" + adb.code))
        items.add(Item("boot", "开机自启", true))
        return items
    }

    fun statusJson(ctx: Context): JSONArray {
        val arr = JSONArray()
        for (it in list(ctx)) {
            arr.put(JSONObject().put("id", it.id).put("name", it.name).put("granted", it.granted)
                .put("detail", it.detail ?: "").put("nameCode", it.nameCode).put("detailCode", it.detailCode ?: ""))
        }
        return arr
    }

    /** 需要在设备上运行时授予的敏感权限集合 */
    fun runtimePermissions(): Array<String> {
        val perms = mutableListOf(
            Manifest.permission.CAMERA,
            Manifest.permission.READ_SMS,
            Manifest.permission.SEND_SMS,
            Manifest.permission.READ_CALL_LOG,
            Manifest.permission.WRITE_CALL_LOG,
            Manifest.permission.CALL_PHONE,
            Manifest.permission.READ_CONTACTS,
            Manifest.permission.WRITE_CONTACTS,
            Manifest.permission.READ_PHONE_STATE,
        )
        if (Build.VERSION.SDK_INT >= 33) {
            perms += Manifest.permission.READ_MEDIA_IMAGES
            perms += Manifest.permission.READ_MEDIA_VIDEO
            perms += Manifest.permission.READ_MEDIA_AUDIO
        } else {
            perms += Manifest.permission.READ_EXTERNAL_STORAGE
            if (Build.VERSION.SDK_INT <= 28) perms += Manifest.permission.WRITE_EXTERNAL_STORAGE
        }
        return perms.toTypedArray()
    }

    /**
     * 网页「客户端权限」列表点击未授权项时调用：拉起客户端界面，由界面弹出系统授权框/打开对应设置页。
     * 这里只负责发起，实际结果通过 state 帧的 perms 回传。
     */
    fun request(ctx: Context, id: String): Boolean {
        if (id !in REQUESTABLE) {
            Diag.log("[权限] 网页请求了不支持的权限：$id")
            return false
        }
        return try {
            ctx.startActivity(
                Intent(ctx, MainActivity::class.java)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
                    .putExtra("req_perm", id)
            )
            Diag.log("[权限] 网页请求授权：$id")
            true
        } catch (e: Exception) {
            Diag.log("[权限] 拉起授权界面失败（$id）：${e.javaClass.simpleName}: ${e.message}")
            false
        }
    }

    private val REQUESTABLE = setOf(
        "camera", "microphone", "sms", "sms_send", "call_log", "call", "contacts",
        "location", "background_location", "notify_read", "write_settings", "photos", "storage", "install", "screen", "screenshot", "accessibility", "adb",
    )

    /** 申请尚未授予的敏感权限（需在 Activity 中调用） */
    fun requestAll(activity: Activity, reqCode: Int = 2001) {
        val missing = runtimePermissions().filter { !granted(activity, it) }
        if (missing.isNotEmpty()) {
            Diag.log("[权限] 申请运行时权限：" + missing.joinToString("、") { labelOf(it) })
            activity.requestPermissions(missing.toTypedArray(), reqCode)
        }
    }

    /** 权限的简短中文名，供诊断日志使用 */
    fun labelOf(perm: String): String = when (perm) {
        Manifest.permission.RECORD_AUDIO -> "麦克风"
        Manifest.permission.ACCESS_FINE_LOCATION -> "精确定位"
        Manifest.permission.ACCESS_COARSE_LOCATION -> "大致定位"
        Manifest.permission.CAMERA -> "相机"
        Manifest.permission.READ_SMS -> "短信读取"
        Manifest.permission.SEND_SMS -> "短信发送"
        Manifest.permission.READ_CALL_LOG -> "通话记录"
        Manifest.permission.WRITE_CALL_LOG -> "通话记录写入"
        Manifest.permission.CALL_PHONE -> "拨打电话"
        Manifest.permission.READ_CONTACTS -> "通讯录"
        Manifest.permission.WRITE_CONTACTS -> "通讯录写入"
        Manifest.permission.READ_PHONE_STATE -> "电话状态"
        Manifest.permission.READ_MEDIA_IMAGES -> "相册图片"
        Manifest.permission.READ_MEDIA_VIDEO -> "相册视频"
        Manifest.permission.READ_MEDIA_AUDIO -> "相册音频"
        Manifest.permission.READ_EXTERNAL_STORAGE -> "文件存储"
        Manifest.permission.WRITE_EXTERNAL_STORAGE -> "文件写入"
        else -> perm.substringAfterLast('.')
    }
}
