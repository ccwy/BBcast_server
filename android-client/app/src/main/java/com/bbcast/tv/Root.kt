package com.bbcast.tv

import android.content.Context
import java.io.File
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.concurrent.thread

/**
 * Root 权限：su 二进制探测（只查文件不执行，不触发授权弹窗）与授权请求。
 * 已授权只认真实证据：su -c id 成功且 uid=0（请求授权或 root 静默安装成功时记），
 * 结果持久化，进程重启后仍显示已授权（与 ADB 授权口径一致；系统侧撤销要等
 * 下次 su 被拒才感知）。只查到 su 文件不算已授权；除客户端启动每进程
 * 尝试一次外，自动路径不执行 su，避免无故弹 root 授权框——启动不尝试，
 * 一键授权的 root 静默阶段永远因未授权被跳过。
 */
object Root {
    enum class State { GRANTED, DENIED, NO_SU, UNVERIFIED }

    private const val PREF = "root"
    private const val KEY_STATE = "state"
    private const val SU_RECHECK_MS = 60_000L

    @Volatile private var suCheckedAt = 0L
    @Volatile private var suPresent = false
    private val requesting = AtomicBoolean(false)
    /** 启动尝试每进程一次：超时未确认也不在本进程反复弹授权框 */
    private val startupAttempted = AtomicBoolean(false)

    private fun prefs(ctx: Context) =
        ctx.applicationContext.getSharedPreferences(PREF, Context.MODE_PRIVATE)

    private fun persisted(ctx: Context): State? =
        prefs(ctx).getString(KEY_STATE, null)?.let {
            runCatching { State.valueOf(it) }.getOrNull()
        }

    // Magisk / KernelSU / APatch 的 su 位置；/data/adb 下的可能被 SELinux 挡住看不见，
    // 看得见时用完整路径执行（PATH 里未必有），看不见仍靠 PATH 里的 su 兜底。
    private val SU_PATHS = listOf(
        "/system/bin/su", "/system/xbin/su", "/sbin/su", "/su/bin/su",
        "/debug_ramdisk/su",
        "/data/adb/ksu/bin/su", "/data/adb/ap/bin/su",
    )

    // 只作 root 存在证据、不能当 su 执行（magisk 本体不认 -c），不进 suPath
    private val SU_DETECT_ONLY = listOf("/data/adb/magisk/magisk")

    @Volatile private var suPaths: List<String> = emptyList()

    /** su 探测带 60 秒缓存：启动后才装 Magisk/刷入 root 也能刷新，不必重启进程 */
    fun suPresent(force: Boolean = false): Boolean {
        val now = System.currentTimeMillis()
        if (force || now - suCheckedAt >= SU_RECHECK_MS) {
            val paths = SU_PATHS + (System.getenv("PATH")?.split(":")?.map { "$it/su" } ?: emptyList())
            suPaths = paths.filter { File(it).exists() }.distinct()
            suPresent = suPaths.isNotEmpty() || SU_DETECT_ONLY.any { File(it).exists() }
            suCheckedAt = now
        }
        return suPresent
    }

    /**
     * su 执行候选：探测到的完整路径依次在前、PATH 查找的 "su" 兜底。
     * 探测只查文件存在，残桩/不可执行的 su 会被选中：执行失败必须能回退
     * 下一个候选，不能让一个坏路径挡住 PATH 里可用的 su。
     */
    fun suCommands(): List<String> {
        suPresent()
        // "su" 若已由 PATH 目录里的探测路径覆盖就不重复加：同一二进制失败后
        // 再以 "su" 重试只会重复弹授权框；探测路径都不在 PATH 里时才兜底。
        val pathDirs = System.getenv("PATH")?.split(":")?.toSet() ?: emptySet()
        val pathCovered = suPaths.any { it.substringBeforeLast('/', "") in pathDirs }
        return if (pathCovered) suPaths else (suPaths + "su").distinct()
    }

    /** 实际执行的 su 命令（首选候选）；需要回退的调用方用 suCommands()。 */
    fun suCommand(): String = suCommands().first()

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

    /**
     * 客户端启动尝试获取 root：每进程只执行一次 su 触发管理器授权框，
     * 已授权/已拒绝（持久化状态）不重试、无 su 直接跳过不记日志刷屏；
     * 超时未确认不记拒绝，下次进程启动再尝试。授权成功回调 onGranted
     * （一键授权看门狗开着时补跑自动授权，root 静默阶段即可用）。
     */
    fun requestOnceOnStartup(ctx: Context, onGranted: () -> Unit = {}) {
        if (!startupAttempted.compareAndSet(false, true)) return
        when (persisted(ctx)) {
            State.GRANTED, State.DENIED -> return
            else -> {}
        }
        if (!suPresent(force = true)) return
        Diag.log("[权限] 客户端启动尝试获取 Root 授权（本进程一次）")
        request(ctx) { if (isGranted(ctx)) onGranted() }
    }

    /** 请求 root 授权：后台执行 su -c id 触发管理器弹窗，结果记状态并回调刷新界面 */
    fun request(ctx: Context, onDone: () -> Unit = {}) {
        if (!requesting.compareAndSet(false, true)) return
        if (!suPresent(force = true)) {
            requesting.set(false)
            Diag.log("[权限] Root 权限：设备无 Root（未检测到 su）")
            onDone()
            return
        }
        val appCtx = ctx.applicationContext
        thread {
            try {
                // 逐候选尝试：进程起不来（残桩/不可执行）或非明确拒绝的失败
                // 回退下一个候选（含 PATH su）；明确拒绝/超时立即停，不重复弹窗。
                var lastOut = ""
                var timedOut = false
                var denied = false
                var granted = false
                for (cmd in suCommands()) {
                    val proc = try {
                        ProcessBuilder(cmd, "-c", "id").redirectErrorStream(true).start()
                    } catch (e: Exception) {
                        Diag.log("[权限] Root su 执行失败（$cmd）：${e.message}，尝试下一候选")
                        continue
                    }
                    val out = StringBuilder()
                    val reader = thread {
                        try { proc.inputStream.bufferedReader().forEachLine { out.append(it) } } catch (_: Exception) {}
                    }
                    val finished = ProcWait.await(proc, 30_000)
                    if (!finished) ProcWait.destroyForcibly(proc)
                    reader.join(2000)
                    lastOut = out.toString()
                    when {
                        finished && proc.exitValue() == 0 && lastOut.contains("uid=0") -> {
                            granted = true
                            break
                        }
                        // 超时只是用户没来得及点弹窗，不等于拒绝：不记 denied、不换候选重复弹窗
                        !finished -> {
                            timedOut = true
                            break
                        }
                        listOf("denied", "not allowed").any { lastOut.contains(it, ignoreCase = true) } -> {
                            denied = true
                            break
                        }
                        else -> Diag.log(
                            "[权限] Root su 未授权（$cmd）：${lastOut.trim().take(200).ifEmpty { "无输出" }}，尝试下一候选"
                        )
                    }
                }
                when {
                    granted -> {
                        noteGranted(appCtx)
                        Diag.log("[权限] Root 已授权")
                    }
                    timedOut -> Diag.log("[权限] Root 授权超时未确认，未记拒绝")
                    denied -> {
                        noteDenied(appCtx)
                        Diag.log("[权限] Root 授权失败：${lastOut.trim().take(200).ifEmpty { "被拒绝" }}")
                    }
                    // 全部候选都起不来/无明确拒绝：不是用户拒绝，不记 denied
                    else -> Diag.log("[权限] Root 授权失败：su 均不可用，未记拒绝")
                }
            } catch (e: Exception) {
                Diag.log("[权限] Root 授权失败：${e.message}")
            } finally {
                requesting.set(false)
                onDone()
            }
        }
    }
}
