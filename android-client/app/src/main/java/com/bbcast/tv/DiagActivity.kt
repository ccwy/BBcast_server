package com.bbcast.tv

import com.bbcast.tv.calculator.CalcRouter

import android.app.Activity
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.graphics.Color
import android.graphics.Typeface
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.view.View
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast

/**
 * 诊断日志窗口：查看客户端运行日志与遥控指令日志，最新一条排在最上面。
 * “复制全部”把日志写进系统剪贴板（长文本，手机/电脑上粘贴即可发给别人排查）；
 * “清空日志”清空内存日志。每秒自动刷新，视图停在顶部时保持看到最新，往上翻看历史就不打扰。
 * 显示开关由服务端「设备状态」页控制（只隐藏这个按钮和窗口，日志始终记录并上报），首次安装默认显示。
 * 设置页导航和主界面都能进入。
 */
class DiagActivity : Activity() {
    /** 切到其他应用/桌面：窗口仍可见时先检测，按开关立即切回 */
    override fun onUserLeaveHint() {
        CalcRouter.onUserLeaveHint(this)
        super.onUserLeaveHint()
    }

    // 小屏触屏设备上整页等比缩小（Ui.fit）
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private lateinit var scroll: ScrollView
    private lateinit var logView: TextView
    private lateinit var countView: TextView
    private lateinit var serverView: TextView
    private val main = Handler(Looper.getMainLooper())
    private val tick = object : Runnable {
        override fun run() {
            // 开着窗口时服务端把入口关了：直接关窗，别让用户停在一个被撤掉的页面
            if (!Diag.visible) {
                finish()
                return
            }
            refresh()
            main.postDelayed(this, 1000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        BbTheme.applyWindow(this)
        Diag.log("[诊断] 打开诊断日志窗口")

        val dp = { v: Int -> (v * resources.displayMetrics.density).toInt() }
        val content = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundColor(BbTheme.parse(this@DiagActivity, "#0B0B0D"))
            setPadding(dp(24), dp(16), dp(24), dp(16))
        }

        // 顶部：标题 + 条数
        val top = LinearLayout(this).apply { gravity = Gravity.CENTER_VERTICAL }
        top.addView(TextView(this).apply {
            text = getString(R.string.diag_logs)
            textSize = 19f
            setTextColor(BbTheme.parse(this@DiagActivity, "#F5F5F7"))
        }, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
        countView = TextView(this).apply {
            textSize = 12f
            setTextColor(BbTheme.parse(this@DiagActivity, "#8E8E93"))
        }
        top.addView(countView)
        content.addView(top)

        // 顶部固定显示实际使用的服务器地址（已保存值优先，否则打包注入值），便于先核对连的是哪台服务端
        serverView = TextView(this).apply {
            textSize = 13f
            typeface = Typeface.MONOSPACE
            setTextColor(BbTheme.parse(this@DiagActivity, "#64D2FF"))
            setTextIsSelectable(true)
            setPadding(0, dp(4), 0, 0)
        }
        content.addView(serverView)

        // 操作按钮：复制 / 清空 / 返回
        val buttons = LinearLayout(this).apply { setPadding(0, dp(10), 0, dp(10)) }
        fun act(label: String, onClick: () -> Unit) {
            buttons.addView(Button(this).apply {
                text = label
                textSize = 13f
                BbTheme.styleButton(this)
                setOnClickListener { onClick() }
            }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
                marginEnd = dp(10)
            })
        }
        act(getString(R.string.diag_copy_all)) { copyAll() }
        act(getString(R.string.diag_clear)) {
            Diag.clear()
            Diag.log("[诊断] 已清空日志")
            refresh()
        }
        act(getString(R.string.btn_back)) { finish() }
        content.addView(buttons)

        logView = TextView(this).apply {
            textSize = 12f
            typeface = Typeface.create(Typeface.MONOSPACE, Typeface.BOLD)
            setLineSpacing(0f, 1.35f)
            setTextColor(BbTheme.diagText(this@DiagActivity))
            setTextIsSelectable(true)
            setPadding(dp(10), dp(8), dp(10), dp(8))
        }
        scroll = ScrollView(this).apply {
            setBackgroundColor(BbTheme.diagBg(this@DiagActivity))
            addView(logView)
        }
        content.addView(scroll, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f))

        setContentView(content)
        refresh()
        // 最新日志在顶部：打开默认停在顶部，不要被焦点带到最底下
        scroll.post { scroll.scrollTo(0, 0) }
    }

    override fun onResume() {
        super.onResume()
        // 服务端隐藏了诊断入口：窗口当场关掉
        if (!Diag.visible) {
            finish()
            return
        }
        tick.run()
    }

    override fun onPause() {
        main.removeCallbacks(tick)
        super.onPause()
    }

    private var lastText = ""
    private var firstRefresh = true

    /**
     * 刷新内容：最新在上，停在顶部时保持跟随最新；
     * 用户往下翻看历史时保持正在看的位置（新日志从顶部插入，补偿高度差不跳动）。
     */
    private fun refresh() {
        val text = Diag.fullText()
        val server = ServerConfig.baseUrl(this)
        serverView.text = getString(R.string.diag_server_addr, server.ifBlank { getString(R.string.diag_not_builtin) })
        countView.text = getString(R.string.diag_count, Diag.recent().size, Diag.keys().size)
        if (text == lastText) return
        val atTop = firstRefresh || scroll.scrollY <= 8
        firstRefresh = false
        val oldY = scroll.scrollY
        val oldHeight = logView.height
        lastText = text
        logView.text = text
        if (atTop) {
            scroll.post { scroll.scrollTo(0, 0) }
        } else {
            scroll.post {
                val diff = logView.height - oldHeight
                scroll.scrollTo(0, (oldY + diff).coerceAtLeast(0))
            }
        }
    }

    /** 按点击位置定位文本行并复制单条日志 */
    private fun copyLineAt(x: Float, y: Float) {
        val layout = logView.layout ?: return
        val line = layout.getLineForVertical(y.toInt() - logView.paddingTop)
        if (line < 0 || line >= layout.lineCount) return
        val start = layout.getLineStart(line)
        val end = layout.getLineEnd(line)
        val text = logView.text?.substring(start, end)?.trim().orEmpty()
        if (text.isEmpty()) return
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText(getString(R.string.diag_logs), text))
        Toast.makeText(this, R.string.diag_copied_line, Toast.LENGTH_SHORT).show()
    }

    private fun copyAll() {
        val text = Diag.fullText()
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText(getString(R.string.diag_logs), text))
        Toast.makeText(this, getString(R.string.diag_copied_chars, text.length), Toast.LENGTH_SHORT).show()
    }
}
