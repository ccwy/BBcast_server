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
 * 除原有「无障碍 / 屏幕采集 / 录音」外，本次新增：
 *   相机(CAMERA)、短信(READ_SMS)、通话记录(READ_CALL_LOG)、通讯录(READ_CONTACTS)、文件存储。
 * 网页右侧「客户端权限」面板通过 state 帧拿到 [statusJson] 的结果来显示。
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

    /** 权限清单（含本次新增的敏感权限），order 即网页展示顺序；action 非空表示右栏有对应操作按钮 */
    fun list(ctx: Context): List<Item> = listOf(
        Item("camera", "相机", granted(ctx, Manifest.permission.CAMERA), "camera_photo"),
        Item("sms", "短信", granted(ctx, Manifest.permission.READ_SMS), "sms_list"),
        Item("call_log", "通话记录", granted(ctx, Manifest.permission.READ_CALL_LOG), "calls_list"),
        Item("contacts", "通讯录", granted(ctx, Manifest.permission.READ_CONTACTS), "contacts_list"),
        Item("storage", "文件存储", storageGranted(ctx), "files_list"),
        Item("record_audio", "录音(内置声音)", granted(ctx, Manifest.permission.RECORD_AUDIO), ""),
        Item("accessibility", "无障碍服务", Setup.accessibilityOn(ctx) || AgentService.restoringAccessibility, ""),
        Item("screen", "屏幕采集", ScreenCaptureService.running, ""),
    )

    fun statusJson(ctx: Context): JSONArray {
        val arr = JSONArray()
        for (it in list(ctx)) {
            arr.put(JSONObject().put("id", it.id).put("name", it.name).put("granted", it.granted).put("action", it.action))
        }
        return arr
    }

    /** 本次新增、需要在设备上运行时授予的权限集合 */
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
