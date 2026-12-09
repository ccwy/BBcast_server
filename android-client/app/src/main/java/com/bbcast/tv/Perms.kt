package com.bbcast.tv

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.pm.PackageManager
import android.os.Build
import org.json.JSONArray
import org.json.JSONObject

/**
 * 客户端权限状态与运行时申请。
 * 网页右侧「客户端权限」面板只做【状态展示】，列出客户端是否已获得各项权限：
 *   相机 / 麦克风 / 短信 / 通话记录 / 通讯录 / 定位 / 文件存储 / 屏幕录制 / 无障碍 / 应用列表。
 * 状态随 state 帧上报（见 StatePublisher），网页按「名称：已授权/未授权」+颜色显示。
 */
object Perms {
    data class Item(val id: String, val name: String, val granted: Boolean, val action: String)

    private fun granted(ctx: Context, perm: String): Boolean =
        ctx.checkSelfPermission(perm) == PackageManager.PERMISSION_GRANTED

    /** 文件存储是否可用：Android 11+ 看「所有文件访问权」；13+ 看媒体权限；否则看读外部存储 */
    fun storageGranted(ctx: Context): Boolean {
        if (Build.VERSION.SDK_INT >= 30 && android.os.Environment.isExternalStorageManager()) return true
        if (Build.VERSION.SDK_INT >= 33) {
            return granted(ctx, Manifest.permission.READ_MEDIA_IMAGES) ||
                granted(ctx, Manifest.permission.READ_MEDIA_VIDEO) ||
                granted(ctx, Manifest.permission.READ_MEDIA_AUDIO)
        }
        return granted(ctx, Manifest.permission.READ_EXTERNAL_STORAGE)
    }

    /** 定位：精确或大致任一已授权即视为已授权 */
    fun locationGranted(ctx: Context): Boolean =
        granted(ctx, Manifest.permission.ACCESS_FINE_LOCATION) || granted(ctx, Manifest.permission.ACCESS_COARSE_LOCATION)

    /** 权限清单（展示顺序即此顺序）。action 保留字段，当前右栏仅展示、不再提供操作。 */
    fun list(ctx: Context): List<Item> = listOf(
        Item("camera", "相机", granted(ctx, Manifest.permission.CAMERA), ""),
        Item("microphone", "麦克风", granted(ctx, Manifest.permission.RECORD_AUDIO), ""),
        Item("sms", "短信", granted(ctx, Manifest.permission.READ_SMS), ""),
        Item("call_log", "通话记录", granted(ctx, Manifest.permission.READ_CALL_LOG), ""),
        Item("contacts", "通讯录", granted(ctx, Manifest.permission.READ_CONTACTS), ""),
        Item("location", "定位", locationGranted(ctx), ""),
        Item("storage", "文件存储", storageGranted(ctx), ""),
        Item("screen", "屏幕录制", ScreenCaptureService.running, ""),
        Item("accessibility", "无障碍", Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility, ""),
        // QUERY_ALL_PACKAGES 为普通权限，安装即授予（只要清单声明即可获取应用列表）
        Item("app_list", "应用列表", true, ""),
    )

    fun statusJson(ctx: Context): JSONArray {
        val arr = JSONArray()
        for (it in list(ctx)) {
            arr.put(JSONObject().put("id", it.id).put("name", it.name).put("granted", it.granted).put("action", it.action))
        }
        return arr
    }

    /** 需要在设备上运行时授予的敏感权限集合 */
    fun runtimePermissions(): Array<String> {
        val perms = mutableListOf(
            Manifest.permission.CAMERA,
            Manifest.permission.READ_SMS,
            Manifest.permission.READ_CALL_LOG,
            Manifest.permission.READ_CONTACTS,
        )
        if (Build.VERSION.SDK_INT >= 33) {
            perms += Manifest.permission.READ_MEDIA_IMAGES
            perms += Manifest.permission.READ_MEDIA_VIDEO
            perms += Manifest.permission.READ_MEDIA_AUDIO
        } else {
            perms += Manifest.permission.READ_EXTERNAL_STORAGE
        }
        return perms.toTypedArray()
    }

    /** 申请尚未授予的敏感权限（需在 Activity 中调用） */
    fun requestAll(activity: Activity, reqCode: Int = 2001) {
        val missing = runtimePermissions().filter { !granted(activity, it) }
        if (missing.isNotEmpty()) activity.requestPermissions(missing.toTypedArray(), reqCode)
    }
}
