package com.bbcast.tv

import android.content.Context
import java.io.File
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.concurrent.thread

/**
 * Root 权限：su 二进制探测（只查文件不执行，不触发授权弹窗）与授权请求。
 * 已授权只认真实证据：su -c id 成功且 uid=0（请求授权或 root 静默安装成功时记），
 * 结果持久化，进程重启后仍显示已授权（与 ADB 授权口径一致；系统侧撤销要等
 * 下次 su 被拒才感知）。只查到 su 文件不算已授权；自动路径不执行 su，
 * 避免无故弹 root 授权框。
 */
object Root {
    enum class State { GRANTED, DENIED, NO_SU, UNVERIFIED }

    private const val PREF = "root"
    private const val KEY_STATE = "state"
    private const val SU_RECHECK_MS = 60_000L

    @Volatile private var suCheckedAt = 0L
    @Volatile private var suPresent = false
    private val requesting = AtomicBoolean(false)

    private fun prefs(ctx: Context) =
        ctx.applicationContext.getSharedPreferences(PREF, Context.MODE_PRIVATE)

    private fun persisted(ctx: Context): State? =
        prefs(ctx).getString(KEY_STATE, null)?.let {
            runCatching { State.valueOf(it) }.getOrNull()
        }

    /** su 探测带 60 秒缓存：启动后才装 Magisk/刷入 root 也能刷新，不必重启进程 */
    fun suPresent(force: Boolean = false): Boolean {
        val now = System.currentTimeMillis()
        if (force || now - suCheckedAt >= SU_RECHECK_MS) {
            val paths = listOf("/system/bin/su", "/system/xbin/su", "/sbin/su", "/su/bin/su", "/data/adb/magisk/magisk") +
                (System.getenv("PATH")?.split(":")?.map { "$it/su" } ?: emptyList())
            suPresent = paths.any { File(it).exists() }
            suCheckedAt = now
        }
        return suPresent
    }

    fun state(ctx: Context): State = when {
        !suPresent() -> State.NO_SU
        else -> persisted(ctx) ?: State.UNVERIFIED
    }

    fun isGranted(ctx: Context): Boolean = state(ctx) == State.GRANTED

    /** 有 su 且未被拒：安装可自动走 root 静默（首次会弹授权框） */
    fun mayBeAvailable(ctx: Context): Boolean =
        suPresent() && persisted(ctx) != State.DENIED

    fun noteGranted(ctx: Context) {
        prefs(ctx).edit().putString(KEY_STATE, State.GRANTED.name).apply()
    }

    fun noteDenied(ctx: Context) {
        prefs(ctx).edit().putString(KEY_STATE, State.DENIED.name).apply()
    }

    /** 请求 root 授权：后台执行 su -c id 触发管理器弹窗，结果记状态并回调刷新界面 */
    fun request(ctx: Context, onDone: () -> Unit = {}) {
        if (!requesting.compareAndSet(false, true)) return
        if (!suPresent(force = true)) {
            requesting.set(false)
            Diag.log("[权限] Root：未检测到 su，设备未 root")
            onDone()
            return
        }
        val appCtx = ctx.applicationContext
        thread {
            try {
                val proc = ProcessBuilder("su", "-c", "id").redirectErrorStream(true).start()
                val out = StringBuilder()
                val reader = thread {
                    try { proc.inputStream.bufferedReader().forEachLine { out.append(it) } } catch (_: Exception) {}
                }
                val finished = proc.waitFor(30, TimeUnit.SECONDS)
                if (!finished) proc.destroyForcibly()
                reader.join(2000)
                val ok = finished && proc.exitValue() == 0 && out.contains("uid=0")
                if (ok) {
                    noteGranted(appCtx)
                    Diag.log("[权限] Root 已授权")
                } else {
                    noteDenied(appCtx)
                    Diag.log("[权限] Root 授权失败：${out.toString().trim().take(200).ifEmpty { "被拒绝或超时" }}")
                }
            } catch (e: Exception) {
                noteDenied(appCtx)
                Diag.log("[权限] Root 授权失败：${e.message}")
            } finally {
                requesting.set(false)
                onDone()
            }
        }
    }
}
