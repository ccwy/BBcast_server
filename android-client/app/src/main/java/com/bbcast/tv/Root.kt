package com.bbcast.tv

import java.io.File
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread

/**
 * Root 权限：su 二进制探测（只查文件不执行，不触发授权弹窗）与授权请求。
 * 已授权只认真实证据：su -c id 成功且 uid=0（请求授权或 root 静默安装成功时记）。
 * 只查到 su 文件不算已授权；自动路径不执行 su，避免无故弹 root 授权框。
 */
object Root {
    enum class State { GRANTED, DENIED, NO_SU, UNVERIFIED }

    @Volatile private var granted = false
    @Volatile private var denied = false
    @Volatile private var suChecked = false
    @Volatile private var suPresent = false
    @Volatile private var requesting = false

    fun suPresent(): Boolean {
        if (!suChecked) {
            val paths = listOf("/system/bin/su", "/system/xbin/su", "/sbin/su", "/su/bin/su", "/data/adb/magisk/magisk") +
                (System.getenv("PATH")?.split(":")?.map { "$it/su" } ?: emptyList())
            suPresent = paths.any { File(it).exists() }
            suChecked = true
        }
        return suPresent
    }

    fun state(): State = when {
        granted -> State.GRANTED
        !suPresent() -> State.NO_SU
        denied -> State.DENIED
        else -> State.UNVERIFIED
    }

    fun isGranted(): Boolean = granted

    /** 有 su 且本进程未被拒：安装可自动走 root 静默（首次会弹授权框） */
    fun mayBeAvailable(): Boolean = !denied && suPresent()

    fun noteGranted() { granted = true; denied = false }
    fun noteDenied() { granted = false; denied = true }

    /** 请求 root 授权：后台执行 su -c id 触发管理器弹窗，结果记状态并回调刷新界面 */
    fun request(onDone: () -> Unit = {}) {
        if (requesting) return
        if (!suPresent()) {
            Diag.log("[权限] Root：未检测到 su，设备未 root")
            onDone()
            return
        }
        requesting = true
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
                    noteGranted()
                    Diag.log("[权限] Root 已授权")
                } else {
                    noteDenied()
                    Diag.log("[权限] Root 授权失败：${out.toString().trim().take(200).ifEmpty { "被拒绝或超时" }}")
                }
            } catch (e: Exception) {
                noteDenied()
                Diag.log("[权限] Root 授权失败：${e.message}")
            } finally {
                requesting = false
                onDone()
            }
        }
    }
}
