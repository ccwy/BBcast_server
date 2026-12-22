package com.bbcast.tv

import android.content.Context
import org.json.JSONObject

/**
 * 客户端看门狗开关：逐个可开关，默认开启（自动一键授权默认关闭），本地持久化（重启保持），
 * 入网/state 上报服务端落库，网页修改经 cfg 下发即时生效（数据库为真值）。
 * 服务端下载停滞看门狗不在内：它在服务端进程、与设备无关，不随设备下发。
 */
object Watchdogs {
    const val KEEP_ALIVE = "keepAlive"      // 保活：60 秒 Alarm 看门狗+快速拉回被杀进程
    const val FRAME = "frame"               // 收帧：45 秒无服务端帧主动断开重连
    const val HANDSHAKE = "handshake"       // 握手：15 秒未验签判失败重连
    const val AUDIO = "audio"               // 音频输出：2 秒无音频释放扬声器
    const val ACCESSIBILITY = "accessibility" // 无障碍自恢复：30 秒检查被关写回
    const val USB_DEBUG = "usbDebug"        // USB 调试自恢复：被关写回 ADB_ENABLED，未授权周期补授权
    const val SCREEN_AUTO = "screenAuto"    // 屏幕采集自动化：开启后每2秒持续监测授权，开机/覆盖升级/拨开/ADB授权/无障碍开启/Root授权/授权被停止（含主页手动停）自动拉起并自动确认，只取决于开关与 ADB/无障碍/root 通道
    const val SILENT_INSTALL = "silentInstall" // ADB/无障碍静默安装：ADB 静默装包，无障碍自动点安装确认
    const val ADB_GRANT = "adbGrant"        // 自动一键授权：默认关；控制 root/ADB/无障碍/弹窗整条自动链，每次重新上线入网自动检查一遍、每连接一轮失败跳过；手动一键授权不受控制

    val KEYS = listOf(KEEP_ALIVE, FRAME, HANDSHAKE, AUDIO, ACCESSIBILITY, USB_DEBUG, SCREEN_AUTO, SILENT_INSTALL, ADB_GRANT)

    /** 各键默认值：只有自动一键授权默认关（涉及批量授权，须管理员显式开启），其余默认开。 */
    fun defaultOf(key: String): Boolean = key != ADB_GRANT

    /** 诊断日志中文名（英文键分不清哪个是哪个）；未知键原样。 */
    private fun nameOf(key: String): String = when (key) {
        KEEP_ALIVE -> "保活"
        FRAME -> "收帧"
        HANDSHAKE -> "握手"
        AUDIO -> "音频输出"
        ACCESSIBILITY -> "无障碍自恢复"
        USB_DEBUG -> "USB调试"
        SCREEN_AUTO -> "屏幕采集自动化"
        SILENT_INSTALL -> "ADB/无障碍静默安装"
        ADB_GRANT -> "自动一键授权"
        else -> key
    }

    private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)

    fun enabled(ctx: Context, key: String): Boolean =
        prefs(ctx).getBoolean("wd_$key", defaultOf(key))

    /** 当前全部开关（入网/state 上报用）。 */
    fun all(ctx: Context): JSONObject {
        val o = JSONObject()
        for (k in KEYS) o.put(k, enabled(ctx, k))
        return o
    }

    /**
     * 应用服务端下发的开关（可只带部分键）：持久化并即时启停各看门狗。
     * 返回是否有变化；无变化不记日志（握手每次都下发）。
     */
    fun apply(ctx: Context, data: JSONObject, connEpoch: Int = -1): Boolean {
        val p = prefs(ctx)
        val changed = mutableListOf<String>()
        val ed = p.edit()
        for (k in KEYS) {
            if (!data.has(k)) continue
            val want = data.optBoolean(k, defaultOf(k))
            if (p.getBoolean("wd_$k", defaultOf(k)) != want) {
                ed.putBoolean("wd_$k", want)
                changed.add("${nameOf(k)}=${if (want) "开" else "关"}")
            }
        }
        if (changed.isEmpty()) return false
        // commit 同步落盘：开关刚下发进程就被杀/断电也不能回退旧值（apply 异步写会丢）
        ed.commit()
        // 即时生效：保活闹钟+持久化 Job 同步布防/撤销、音频输出看门狗启停；
        // 收帧由 AgentService 通知当前连接刷新，无障碍下一轮检查（≤30 秒）按新开关走，
        // 握手看门狗下次连接按新开关走。保活关=真关：闹钟与 Job 都撤销，
        // BootReceiver/划任务/无障碍绑定也不再拉回（各入口按开关拦截），手动打开 App 不受影响。
        if (enabled(ctx, KEEP_ALIVE)) {
            KeepAlive.scheduleWatchdog(ctx)
            BootJobService.schedule(ctx)
        } else {
            KeepAlive.cancelWatchdog(ctx)
            BootJobService.cancel(ctx)
        }
        // 网页把无障碍自恢复由关拨开=明确想恢复，清掉手动关闭标记（握手重放同值不触发）
        if (changed.contains("${nameOf(ACCESSIBILITY)}=开")) AgentService.clearA11yUserOff(ctx)
        AudioPlayer.setWatchdogEnabled(enabled(ctx, AUDIO))
        // 屏幕采集自动化刚关：立即解除看门狗控制的自动点击；
        // 一键授权独立点击不受 screenAuto 开关控制，不误停
        if (!enabled(ctx, SCREEN_AUTO)) ScreenConsentAuto.stopIfWatchdogControlled()
        // 静默安装刚关：立即解除已武装的安装自动点击，当前弹窗改手动确认
        if (!enabled(ctx, SILENT_INSTALL)) {
            BbAccessibilityService.disarmInstallAutoClick()
            BbAccessibilityService.disarmUninstallAutoClick()
        }
        Diag.log("[设置] 看门狗开关已更新：${changed.joinToString("、")}")
        // 自动一键授权刚拨开：立即跑一轮授权链，不等下次上线；
        // force=true 避免本连接手动/自动已跑过一轮时拨开无反应，
        // 并记本连接已尝试，首个 cfg 的上线自动检查不重复跑
        if (changed.contains("${nameOf(ADB_GRANT)}=开")) {
            Perms.grantAllAsync(ctx, "看门狗开启", force = true, auto = true,
                autoEpoch = connEpoch)
        }
        // 屏幕采集自动化刚拨开：立即排自动授权任务，不等下次开机/升级；
        // 与自动一键授权同次拨开时整链含屏幕采集项，任务在 Agent 侧
        // 等整链结束再判是否仍需触发，不叠弹窗。握手重放同值不触发。
        if (changed.contains("${nameOf(SCREEN_AUTO)}=开")) {
            (ctx as? AgentService)?.onScreenAutoWatchdogEnabled()
                ?: Diag.log("[权限] 屏幕采集自动化已开启，但 Agent 未运行，未立即触发自动授权")
        }
        return true
    }
}
