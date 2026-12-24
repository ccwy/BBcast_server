package com.bbcast.tv.calculator

import android.app.Activity
import android.annotation.SuppressLint
import android.content.Context
import android.content.res.Configuration
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.StateListDrawable
import android.os.Bundle
import android.view.Gravity
import android.view.MotionEvent
import android.view.View
import android.widget.Button
import android.widget.HorizontalScrollView
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import com.bbcast.tv.BbTheme
import com.bbcast.tv.Diag
import com.bbcast.tv.Lang
import com.bbcast.tv.R
import com.bbcast.tv.ServerConfig
import android.content.Intent
import com.bbcast.tv.MainActivity
import com.bbcast.tv.NotifyStore
import com.bbcast.tv.PermHost
import com.bbcast.tv.PermHostActivity
import com.bbcast.tv.ScreenConsentAuto
import com.bbcast.tv.Ui
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

/**
 * 简单计算器：十进制四则运算 + 历史记录，无科学计算。
 * 代码建 View 沿用客户端 BbTheme/Lang；不套 Ui.fit 的 960×540 缩放，
 * 手机竖屏按键保持正常尺寸，车机横屏改为左右分栏（键盘左、历史右）。
 */
class CalculatorActivity : PermHostActivity() {
    override fun attachBaseContext(base: Context) =
        super.attachBaseContext(BbTheme.wrap(Lang.wrap(base)))

    private lateinit var store: CalcHistoryStore
    private var history: List<CalcRecord> = emptyList()
    private val engine = CalcEngine { record ->
        history = CalcHistory.add(history, record)
        store.save(history)
        prependHistory(record)
    }
    private lateinit var exprView: TextView
    private lateinit var exprScroll: HorizontalScrollView
    private lateinit var displayView: TextView
    private lateinit var historyBox: LinearLayout
    private var historyEmptyView: TextView? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        BbTheme.applyWindow(this)
        store = CalcHistoryStore(this)
        history = store.load()
        Diag.log("[计算器] 打开计算器")
        buildUi()
        // 后台权限申请按落点拉起本页：计算器内弹窗，结束留计算器；
        // 恢复重建不复活旧流程（extras 已消费/代次核对兜底）
        if (savedInstanceState == null) handlePermIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handlePermIntent(intent)
    }

    /**
     * 重置计算引擎到初始 0：切后台保留本页时旧待算状态（累加值/
     * 待算运算符/半截输入）不残留到下次打开，落点/切回入口统一
     * 先重置为全新计算；重置后无待运算运算符，输密码按等号
     * 即回主页。
     */
    fun resetEngine() {
        engine.clear()
        if (::exprView.isInitialized && ::displayView.isInitialized) refresh()
    }

    /** 落点纠正：拉起后开关已关转交主页弹窗；开则本页内弹窗处理 */
    private fun handlePermIntent(intent: Intent?) {
        if (intent?.hasExtra("req_perm") != true) return
        // 权限落点拉起本页是新入口：清旧待算状态，流程后输密码照常回主页
        resetEngine()
        // 开关关或已解锁：转交主页弹窗（与主页入口解锁判定一致，
        // 已解锁不停计算器）；开且未解锁本页内弹窗
        if (!ServerConfig.calcStart(this) || CalcRouter.isUnlocked()) {
            startActivity(Intent(this, MainActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
                .putExtra("req_perm", intent.getStringExtra("req_perm"))
                .putExtra("perm_flow_gen", intent.getIntExtra("perm_flow_gen", 0))
                .putExtra("screen_consent_auto",
                    intent.getBooleanExtra("screen_consent_auto", false))
                .putExtra("screen_consent_retreat",
                    intent.getBooleanExtra("screen_consent_retreat", false))
                .putExtra("screen_consent_root_mode",
                    intent.getIntExtra("screen_consent_root_mode", ScreenConsentAuto.ROOT_DEFAULT))
                .putExtra("screen_consent_launch_token",
                    intent.getLongExtra("screen_consent_launch_token", 0L)))
            finish()
            return
        }
        PermHost.handleLaunchedPermIntent(this, intent)
    }

    // 服务端消息弹窗不被计算器页阻挡：计算器前台时弹窗挂在本页
    // 之上，关闭后停计算器；后台待弹回前台补弹并迁移到落点页。
    override fun onResume() {
        super.onResume()
        NotifyStore.onActivityResumed(this)
    }

    override fun onPause() {
        NotifyStore.onActivityPaused(this)
        super.onPause()
    }

    override fun onDestroy() {
        NotifyStore.onActivityDestroyed(this)
        super.onDestroy()
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        super.onConfigurationChanged(newConfig)
        BbTheme.applyWindow(this)
        buildUi() // 引擎与历史在字段里，旋转重建布局不丢当前计算
    }

    private fun dp(v: Int) = Ui.dp(this, v.toFloat())

    private fun buildUi() {
        val landscape = resources.configuration.orientation == Configuration.ORIENTATION_LANDSCAPE
        val root = LinearLayout(this).apply {
            orientation = if (landscape) LinearLayout.HORIZONTAL else LinearLayout.VERTICAL
            setBackgroundColor(BbTheme.bg(this@CalculatorActivity))
            setPadding(dp(16), dp(12), dp(16), dp(12))
        }
        val left = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        left.addView(titleRow())
        exprView = TextView(this).apply {
            textSize = 16f
            gravity = Gravity.END or Gravity.CENTER_VERTICAL
            setTextColor(BbTheme.muted(this@CalculatorActivity))
            setPadding(dp(8), dp(10), dp(8), 0)
            minHeight = dp(30)
            maxLines = 1
        }
        // 完整链路单行横向滚动：长链路不增高显示区、不挤键盘，
        // 默认滚到末尾看最新输入，可向左滑回看全链路。
        exprScroll = HorizontalScrollView(this).apply {
            isFillViewport = true
            isHorizontalScrollBarEnabled = false
            addView(exprView, android.view.ViewGroup.LayoutParams(
                android.view.ViewGroup.LayoutParams.MATCH_PARENT,
                android.view.ViewGroup.LayoutParams.WRAP_CONTENT))
        }
        // 表达式行精确固定高度：竖屏左栏只占 3/5、弹性空白常被压到 0，
        // 任何一行高度随内容变化都会直接顶动下方键盘，不能只靠 minHeight。
        left.addView(exprScroll, LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.MATCH_PARENT, fixedLineHeightPx(exprView, dp(10))))
        displayView = TextView(this).apply {
            textSize = 44f
            typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
            gravity = Gravity.END or Gravity.CENTER_VERTICAL
            setTextColor(BbTheme.text(this@CalculatorActivity))
            setPadding(dp(8), 0, dp(8), dp(10))
            maxLines = 1
        }
        // 显示行按 44sp 精确固定高度（非 minHeight）：minHeight 用
        // descent-ascent 小于含 font padding 的实际行高，11/15 位降
        // 字号时显示行仍真缩高；横屏有弹性空白吸收不跳，竖屏空白为 0
        // 键盘就上移补位。固定高度后降字号只变字、不变行高。
        left.addView(displayView, LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.MATCH_PARENT, fixedLineHeightPx(displayView, dp(10))))
        // 键盘高度在建布局时一次定死并锚定左栏底部：显示区字号/高度变化只由
        // 上方弹性空白吸收，键盘高度与位置都不随输入位数变化。
        left.addView(View(this),
            LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f))
        left.addView(keypad(landscape),
            LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(keypadHeightDp(landscape))))

        val historyPanel = historyPanel(landscape)
        if (landscape) {
            root.addView(left, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 3f))
            root.addView(historyPanel, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 2f).apply {
                marginStart = dp(16)
            })
        } else {
            root.addView(left, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 3f))
            root.addView(historyPanel, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 2f))
        }
        setContentView(root)
        refresh()
        renderHistory()
    }

    /**
     * 单行 TextView 在当前字号下的精确固定高度：fontMetricsInt 的
     * top/bottom 含 font padding，与 TextView 实际行高一致（比
     * descent-ascent 大），再加上下 padding 总和。调用前须已设
     * textSize/typeface，度量跟随系统字体缩放。
     */
    private fun fixedLineHeightPx(view: TextView, verticalPaddingPx: Int): Int {
        val fm = view.paint.fontMetricsInt
        return (fm.bottom - fm.top) + verticalPaddingPx
    }

    private fun titleRow(): LinearLayout {
        val row = LinearLayout(this).apply { gravity = Gravity.CENTER_VERTICAL }
        row.addView(TextView(this).apply {
            text = getString(R.string.calc_title)
            textSize = 26f
            maxLines = 1
            typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
            setTextColor(BbTheme.text(this@CalculatorActivity))
        }, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
        return row
    }

    /**
     * 键盘固定高度（dp）：按屏幕高度一次算定，输入过程中永不重算。
     * 竖屏左栏占根布局 3/5，横屏占满高；扣除根 padding 与标题/表达式/
     * 显示区预留（随系统字体缩放）后取剩余，上下限保证小屏不溢出、
     * 大屏按键不过高。
     */
    private fun keypadHeightDp(landscape: Boolean): Int {
        val cfg = resources.configuration
        val leftHeightDp = if (landscape) cfg.screenHeightDp - 24
            else (cfg.screenHeightDp - 24) * 3 / 5
        // 竖屏多预留 12dp：显示行改精确固定高度后比原 minHeight 高，
        // 键盘相应略收，保证左栏不溢出、弹性空白不被压死。
        val headerReserveDp = 82 + (62 * cfg.fontScale).toInt() + if (landscape) 0 else 12
        return if (landscape) (leftHeightDp - headerReserveDp).coerceIn(180, 340)
            else (leftHeightDp - headerReserveDp).coerceIn(220, 380)
    }

    private fun keypad(landscape: Boolean): LinearLayout {
        val pad = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val rows: List<List<Key>> = listOf(
            listOf(
                Key(getString(R.string.calc_clear_label), getString(R.string.calc_clear), KeyKind.FUNC) { engine.clear() },
                Key(getString(R.string.calc_backspace_label), getString(R.string.calc_backspace), KeyKind.FUNC) { engine.backspace() },
                Key("%", getString(R.string.calc_percent), KeyKind.FUNC) { engine.percent() },
                Key("÷", "÷", KeyKind.OP) { engine.inputOp(CalcEngine.Op.DIV) },
            ),
            listOf(
                digit(7), digit(8), digit(9),
                Key("×", "×", KeyKind.OP) { engine.inputOp(CalcEngine.Op.MUL) },
            ),
            listOf(
                digit(4), digit(5), digit(6),
                Key("-", "-", KeyKind.OP) { engine.inputOp(CalcEngine.Op.SUB) },
            ),
            listOf(
                digit(1), digit(2), digit(3),
                Key("+", "+", KeyKind.OP) { engine.inputOp(CalcEngine.Op.ADD) },
            ),
            listOf(
                Key("+/-", getString(R.string.calc_negate), KeyKind.FUNC) { engine.negate() },
                digit(0),
                Key(".", getString(R.string.calc_dot), KeyKind.DIGIT) { engine.inputDot() },
                Key("=", getString(R.string.calc_equals), KeyKind.EQUALS) { onEquals() },
            ),
        )
        for (rowKeys in rows) {
            val row = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
            for (key in rowKeys) {
                row.addView(keyButton(key, landscape), LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.MATCH_PARENT, 1f).apply {
                    setMargins(dp(3), dp(3), dp(3), dp(3))
                })
            }
            pad.addView(row, LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f))
        }
        return pad
    }

    private enum class KeyKind { DIGIT, FUNC, OP, EQUALS }
    private data class Key(val label: String, val desc: String, val kind: KeyKind, val action: () -> Unit)

    private fun digit(d: Int) = Key(d.toString(), d.toString(), KeyKind.DIGIT) { engine.inputDigit(d) }

    private fun keyButton(key: Key, landscape: Boolean): Button = Button(this).apply {
        text = key.label
        contentDescription = key.desc
        // 横屏键盘宽高都够，文字放大一档；清零/删除两字 26sp 仍远小于键宽
        textSize = when {
            key.label.length > 2 -> if (landscape) 20f else 16f
            else -> if (landscape) 26f else 22f
        }
        minWidth = 0
        minHeight = 0
        minimumWidth = 0
        minimumHeight = 0
        setPadding(0, 0, 0, 0)
        when (key.kind) {
            KeyKind.DIGIT -> BbTheme.styleButton(this)
            KeyKind.FUNC -> BbTheme.styleButton(this, BbTheme.muted(this@CalculatorActivity))
            KeyKind.OP -> BbTheme.styleButton(this, BbTheme.accentText(this@CalculatorActivity))
            KeyKind.EQUALS -> BbTheme.styleButton(this, 0xFFFFFFFF.toInt())
        }
        // 按键点击视觉反馈：聚焦中档、按下大幅变色+文字反色（深色按下
        // 亮灰底黑字、浅色按下深板岩底白字，等号绿底按下深绿），触摸
        // 再缩放；只改背景/文字色与 transform，不动布局尺寸，连按每次
        // 都即时反馈。遥控器/键盘按下走 state_pressed 同样变色。
        background = keyBackground(key.kind)
        setTextColor(keyTextColors(key.kind))
        addPressFeedback()
        Ui.scaleOnFocus(this)
        setOnClickListener {
            key.action()
            refresh()
        }
    }

    /**
     * 按键背景：常态/聚焦/按下三档拉开差距。深色按下亮灰 #AEAEB2
     * （常态 #2C2C2E、聚焦 #48484A）+白粗描边，浅色按下深板岩
     * #43536B（常态 #C3CAD4、聚焦 #A3B0C2）；等号绿按下深绿
     * （深色 #0B5D2A+亮绿描边、浅色 #052E12）。按下描边加粗到
     * 2.5dp，聚焦与按下不再同色，遥控聚焦后再按也看得出变化。
     */
    private fun keyBackground(kind: KeyKind): StateListDrawable {
        val light = BbTheme.isLight(this)
        fun pill(fill: Int, stroke: Int, strokeDp: Float = 1.5f) = GradientDrawable().apply {
            cornerRadius = 999f * resources.displayMetrics.density
            setColor(fill)
            setStroke((strokeDp * resources.displayMetrics.density).toInt().coerceAtLeast(1), stroke)
        }
        val normal: GradientDrawable
        val focused: GradientDrawable
        val pressed: GradientDrawable
        if (kind == KeyKind.EQUALS) {
            normal = pill(if (light) 0xFF14532D.toInt() else 0xFF1F9E48.toInt(),
                if (light) 0xFF0A2E19.toInt() else 0xFF14532D.toInt())
            focused = pill(if (light) 0xFF0F4023.toInt() else 0xFF177A38.toInt(),
                if (light) 0xFF052E12.toInt() else 0xFF0A2E19.toInt())
            pressed = pill(if (light) 0xFF052E12.toInt() else 0xFF0B5D2A.toInt(),
                if (light) 0xFF052E12.toInt() else 0xFF32D74B.toInt(), 2.5f)
        } else {
            normal = pill(if (light) 0xFFC3CAD4.toInt() else 0xFF2C2C2E.toInt(),
                0xFF48484A.toInt())
            focused = pill(if (light) 0xFFA3B0C2.toInt() else 0xFF48484A.toInt(),
                if (light) 0xFF111113.toInt() else 0xFF8E8E93.toInt())
            pressed = pill(if (light) 0xFF43536B.toInt() else 0xFFAEAEB2.toInt(),
                if (light) 0xFF0B1220.toInt() else 0xFFFFFFFF.toInt(), 2.5f)
        }
        return StateListDrawable().apply {
            addState(intArrayOf(android.R.attr.state_pressed), pressed)
            addState(intArrayOf(android.R.attr.state_focused), focused)
            addState(intArrayOf(), normal)
        }
    }

    /** 按键文字色：按下随底色反色保证对比（深色黑字、浅色白字），常态/聚焦原色。 */
    private fun keyTextColors(kind: KeyKind): android.content.res.ColorStateList {
        val light = BbTheme.isLight(this)
        val normal = when (kind) {
            KeyKind.DIGIT -> BbTheme.text(this)
            KeyKind.FUNC -> BbTheme.muted(this)
            KeyKind.OP -> BbTheme.accentText(this)
            KeyKind.EQUALS -> 0xFFFFFFFF.toInt()
        }
        val pressed = if (kind == KeyKind.EQUALS || light) 0xFFFFFFFF.toInt() else 0xFF111113.toInt()
        return android.content.res.ColorStateList(
            arrayOf(
                intArrayOf(android.R.attr.state_pressed),
                intArrayOf(android.R.attr.state_focused),
                intArrayOf(),
            ),
            intArrayOf(pressed, normal, normal),
        )
    }

    /** 触摸按下缩放 0.90（不降低 alpha，深色下变淡会抵消变亮），松开/取消恢复；不消费事件。 */
    @SuppressLint("ClickableViewAccessibility")
    private fun Button.addPressFeedback() {
        setOnTouchListener { v, event ->
            when (event.actionMasked) {
                MotionEvent.ACTION_DOWN -> v.animate().cancel().also {
                    v.animate().scaleX(0.90f).scaleY(0.90f).alpha(1f).setDuration(50).start()
                }
                MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                    val s = if (v.isFocused) 1.04f else 1f
                    v.animate().cancel().also {
                        v.animate().scaleX(s).scaleY(s).alpha(1f).setDuration(90).start()
                    }
                }
            }
            false
        }
    }

    /** 清空历史：竖屏缩小（字号/内边距/最小高度），横屏保持原尺寸。 */
    private fun shrinkHeaderButton(btn: Button, landscape: Boolean) {
        if (landscape) return
        btn.textSize = 11f
        btn.minWidth = 0
        btn.minimumWidth = 0
        btn.minHeight = dp(32)
        btn.minimumHeight = dp(32)
        btn.setPadding(dp(12), dp(2), dp(12), dp(2))
    }

    private fun historyPanel(landscape: Boolean): LinearLayout {
        val panel = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val head = LinearLayout(this).apply {
            gravity = Gravity.CENTER_VERTICAL
            setPadding(0, dp(8), 0, dp(4))
        }
        head.addView(TextView(this).apply {
            text = getString(R.string.calc_history)
            textSize = 15f
            typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
            setTextColor(BbTheme.text(this@CalculatorActivity))
        }, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
        head.addView(Button(this).apply {
            text = getString(R.string.calc_history_clear)
            textSize = 12f
            shrinkHeaderButton(this, landscape)
            BbTheme.styleButton(this)
            Ui.scaleOnFocus(this)
            setOnClickListener {
                history = emptyList()
                store.clear()
                clearHistoryViews()
            }
        })
        panel.addView(head)
        historyBox = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        panel.addView(ScrollView(this).apply { addView(historyBox) },
            LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f))
        return panel
    }

    /** 首次打开/旋转重建才全量渲染；日常新增走 prependHistory 增量更新。 */
    private fun renderHistory() {
        if (!::historyBox.isInitialized) return
        historyBox.removeAllViews()
        historyEmptyView = null
        if (history.isEmpty()) {
            showHistoryEmpty()
            return
        }
        for (record in history) {
            historyBox.addView(historyItemView(record), historyItemLayoutParams())
        }
    }

    /** 新记录只在顶部插入一条，超上限删尾部，不重建已有历史 View。 */
    private fun prependHistory(record: CalcRecord) {
        if (!::historyBox.isInitialized) return
        historyEmptyView?.let { historyBox.removeView(it) }
        historyEmptyView = null
        historyBox.addView(historyItemView(record), 0, historyItemLayoutParams())
        while (historyBox.childCount > CalcHistory.MAX_ENTRIES) {
            historyBox.removeViewAt(historyBox.childCount - 1)
        }
    }

    /** 清空历史全删记录 View，并显示空提示。 */
    private fun clearHistoryViews() {
        if (!::historyBox.isInitialized) return
        historyBox.removeAllViews()
        historyEmptyView = null
        showHistoryEmpty()
    }

    private fun showHistoryEmpty() {
        val empty = TextView(this).apply {
            text = getString(R.string.calc_history_empty)
            textSize = 13f
            setTextColor(BbTheme.muted(this@CalculatorActivity))
            setPadding(dp(4), dp(8), dp(4), dp(8))
        }
        historyEmptyView = empty
        historyBox.addView(empty)
    }

    private fun historyItemLayoutParams() = LinearLayout.LayoutParams(
        LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
        bottomMargin = dp(6)
    }

    private fun historyItemView(record: CalcRecord): LinearLayout {
        // 日期时间精确到秒、右对齐；完整链路在剩余宽度内换行显示
        val fmt = SimpleDateFormat("MM-dd HH:mm:ss", Locale.US)
        val item = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            isClickable = true
            isFocusable = true
            setPadding(dp(10), dp(7), dp(10), dp(7))
            background = GradientDrawable().apply {
                cornerRadius = dp(10).toFloat()
                setColor(BbTheme.surface(this@CalculatorActivity))
            }
            contentDescription = "${record.expression} ${record.result}"
            setOnClickListener {
                engine.loadResult(record.result)
                refresh()
            }
        }
        // 算式左、日期时间右对齐：长链路换行，不挤压日期
        val headRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        headRow.addView(TextView(this).apply {
            text = record.expression
            textSize = 13f
            setTextColor(BbTheme.muted(this@CalculatorActivity))
        }, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
        headRow.addView(TextView(this).apply {
            text = fmt.format(Date(record.timeMillis))
            textSize = 13f
            gravity = Gravity.END
            setTextColor(BbTheme.muted(this@CalculatorActivity))
        }, LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply {
            marginStart = dp(8)
        })
        item.addView(headRow)
        item.addView(TextView(this).apply {
            text = "= ${record.result}"
            textSize = 18f
            typeface = Typeface.create("sans-serif-medium", Typeface.BOLD)
            setTextColor(BbTheme.text(this@CalculatorActivity))
        })
        Ui.scaleOnFocus(item)
        return item
    }

    /**
     * 等号：唯一解锁条件是连续输入密码数字后直接按等号（引擎按
     * 按键序列核对，见 CalcEngine.matchesPassword），验证通过回
     * 主页（不记历史、不弹密码框）；混入任何其他符号、运算结果
     * 或历史回填等于密码都只照常计算、不解锁，输错当普通数字、
     * 不提示，须清零重新连续输入。通过后置前台解锁会话，切
     * 后台失效。
     */
    private fun onEquals() {
        if (engine.matchesPassword(ServerConfig.calcPassword(this))) {
            // 清落点残留标记，必须真进主页不被顶回
            CalcRouter.unlockToHome()
            Diag.log("[计算器] 密码验证通过，返回主页")
            goHome()
            return
        }
        engine.equals()
    }

    /**
     * 系统返回键（页面无返回按钮）：整个任务退到后台，回桌面或
     * 上一个切换来的应用，不在客户端内返回主页、不提示输密码。
     * 本次主动退出不拉回前台、后台切页；解锁失效，下次打开仍按开关
     * 落点计算器、返回主页仍需输密码按等号。
     */
    override fun onBackPressed() {
        CalcRouter.onCalculatorBackExit(this)
        if (moveTaskToBack(true)) {
            Diag.log("[计算器] 返回键退出到桌面/上一应用")
        } else {
            CalcRouter.cancelCalculatorBackExit()
            Diag.log("[计算器] 返回键退出失败，留在计算器")
        }
    }

    private fun goHome() {
        // 带解锁直达标记：主页入口认标记停主页，不靠解锁会话
        // 在跳页转场中是否被清的时序
        startActivity(Intent(this, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            .putExtra(MainActivity.EXTRA_FROM_CALC_UNLOCK, true))
        finish()
    }

    private fun refresh() {
        exprView.text = engine.expression
        exprScroll.post { exprScroll.fullScroll(View.FOCUS_RIGHT) }
        if (engine.error) {
            displayView.text = getString(R.string.calc_error_div_zero)
            displayView.textSize = 28f
            displayView.setTextColor(BbTheme.bad(this))
        } else {
            displayView.text = engine.display
            displayView.textSize = when {
                engine.display.length > 14 -> 28f
                engine.display.length > 10 -> 36f
                else -> 44f
            }
            displayView.setTextColor(BbTheme.text(this))
        }
    }
}
