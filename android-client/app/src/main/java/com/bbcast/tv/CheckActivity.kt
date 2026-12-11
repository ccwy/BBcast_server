package com.bbcast.tv

import android.app.Activity
import android.content.ActivityNotFoundException
import android.graphics.drawable.GradientDrawable
import android.os.Build
import android.os.Bundle
import android.view.Gravity
import android.view.View
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast

/**
 * 自检页：上方四项核心功能（推送安装、远程输入、遥控、截屏）能否使用；下方是“权限 / 按键通道 / 其他 + 资源”详情。
 * 有问题且能修的功能块和行可以选中，按 OK 跳到对应设置页。
 */
class CheckActivity : Activity() {
    // 小屏触屏设备上整页等比缩小（Ui.fit）
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))

    private lateinit var summary: TextView
    private lateinit var features: LinearLayout
    private lateinit var cards: LinearLayout
    private val refresh = object : Runnable {
        override fun run() {
            render()
            cards.postDelayed(this, 2000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_check)
        summary = findViewById(R.id.summary)
        features = findViewById(R.id.features)
        cards = findViewById(R.id.cards)
        // 手机竖屏把“功能块”和“详情卡片”两排横排改成纵向堆叠；
        // 电视横屏仍保持一排四项 / 三张卡片，布局不变。
        val stack = Ui.isPortrait(this)
        features.orientation = if (stack) LinearLayout.VERTICAL else LinearLayout.HORIZONTAL
        cards.orientation = if (stack) LinearLayout.VERTICAL else LinearLayout.HORIZONTAL
        findViewById<TextView>(R.id.device).text = "${Build.MANUFACTURER} ${Build.MODEL} · Android ${Build.VERSION.RELEASE}"
        findViewById<TextView>(R.id.version).text = packageManager.getPackageInfo(packageName, 0).versionName

        val recheck = findViewById<View>(R.id.recheck)
        recheck.setOnClickListener {
            // 重新检测时顺带重连一次增强模式（标准模式时什么也不做）
            Remote.connect()
            render()
        }
        Ui.scaleOnFocus(recheck)
        recheck.requestFocus()
    }

    override fun onResume() {
        super.onResume()
        refresh.run()
    }

    override fun onPause() {
        cards.removeCallbacks(refresh)
        super.onPause()
    }

    private fun render() {
        val featureList = Checks.features(this)
        logFeatureChanges(featureList)
        val groups = Checks.run(this)
        val ok = featureList.count { it.state == Checks.State.OK }
        summary.text = if (ok == featureList.size) getString(R.string.stat_all_ok) else getString(R.string.chk_summary, ok, featureList.size)

        // 检测结果没变时只更新资源数字，不重建，避免焦点所在的块每 2 秒重新放大一次
        val signature = featureList.toString() + groups.dropLast(1)
        if (signature == shownSignature) {
            groups.last().items.forEachIndexed { i, item -> resourceNotes[i].text = item.note }
            return
        }
        shownSignature = signature
        val focusedTag = currentFocus?.tag
        resourceNotes.clear()
        features.removeAllViews()
        featureList.forEach { addFeature(it) }
        cards.removeAllViews()
        addCard(listOf(groups[0]))
        addCard(listOf(groups[1]))
        addCard(listOf(groups[2], groups[3]))
        if (focusedTag != null) {
            // 原来选中的块可能已经消失（问题刚被修好），找不到就回到“重新检测”。类型写 View?：找不到时返回 null
            (features.findViewWithTag<View?>(focusedTag) ?: cards.findViewWithTag<View?>(focusedTag) ?: findViewById(R.id.recheck)).requestFocus()
        }
    }

    /** 自检页可见期间记录功能可用性变化，便于在网页诊断日志里看到权限修复后的结果 */
    private val lastFeatureStates = HashMap<String, Checks.State>()

    private fun logFeatureChanges(list: List<Checks.Feature>) {
        for (f in list) {
            val old = lastFeatureStates[f.id]
            // 只记录“可用/不可用”的翻转，避免连接中之类的中途状态反复刷屏
            if (old != null && (old == Checks.State.OK) != (f.state == Checks.State.OK)) {
                val now = if (f.state == Checks.State.OK) "可用" else "不可用（${f.note}）"
                Diag.log("[自检] ${f.name} $now")
            }
            lastFeatureStates[f.id] = f.state
        }
    }

    /** 功能块：图标 + 名称 + “可用”或缺什么 */
    private fun addFeature(feature: Checks.Feature) {
        val ok = feature.state == Checks.State.OK
        val tile = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setBackgroundResource(R.drawable.bg_tile)
            isActivated = !ok
            setPadding(Ui.dp(context, 12f), Ui.dp(context, 12f), Ui.dp(context, 12f), Ui.dp(context, 12f))
        }
        tile.addView(ImageView(this).apply {
            setImageResource(feature.icon)
            background = Ui.square(context, if (ok) feature.colors else if (feature.state == Checks.State.WARN) Ui.ORANGE else Ui.RED, 8f)
            setPadding(Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f), Ui.dp(context, 7f))
        }, LinearLayout.LayoutParams(Ui.dp(this, 33f), Ui.dp(this, 33f)))
        val texts = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        texts.addView(TextView(this).apply {
            text = feature.name
            textSize = 14f
            setTextColor(0xFFF5F5F7.toInt())
            typeface = android.graphics.Typeface.create("sans-serif-medium", android.graphics.Typeface.NORMAL)
        })
        texts.addView(TextView(this).apply {
            text = feature.note
            textSize = 10.5f
            setTextColor(if (ok) 0xFF8E8E93.toInt() else 0xFFF5F5F7.toInt())
            maxLines = 2
            compoundDrawablePadding = Ui.dp(context, 4f)
            val dot = when (feature.state) { Checks.State.OK -> Ui.DOT_OK; Checks.State.WARN -> Ui.DOT_WARN; else -> Ui.DOT_ERROR }
            Ui.setLeading(this, Ui.dot(dot), 6f)
        })
        tile.addView(texts, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
            marginStart = Ui.dp(this@CheckActivity, 10f)
        })

        val fix = feature.fix
        if (fix != null) {
            tile.tag = "feature/${feature.id}"
            tile.isFocusable = true
            Ui.scaleOnFocus(tile)
            tile.setOnClickListener { openSettings(fix) }
        }
        val vertical = features.orientation == LinearLayout.VERTICAL
        features.addView(tile, LinearLayout.LayoutParams(
            if (vertical) LinearLayout.LayoutParams.MATCH_PARENT else 0,
            if (vertical) LinearLayout.LayoutParams.WRAP_CONTENT else LinearLayout.LayoutParams.MATCH_PARENT,
            if (vertical) 0f else 1f).apply {
            if (features.childCount > 0) {
                if (vertical) topMargin = Ui.dp(this@CheckActivity, 10f)
                else marginStart = Ui.dp(this@CheckActivity, 13f)
            }
        })
    }

    private fun openSettings(intent: android.content.Intent) {
        Diag.log("[自检] 打开设置：${intent.action}")
        try {
            startActivity(intent)
        } catch (e: ActivityNotFoundException) {
            // 部分电视精简掉了对应的系统设置页，这里给出提示
            Toast.makeText(this, getString(R.string.no_settings_page), Toast.LENGTH_LONG).show()
            Diag.log("设置页不存在：${intent.action}")
        }
    }

    private var shownSignature = ""
    private val resourceNotes = mutableListOf<TextView>()

    private fun addCard(groups: List<Checks.Group>) {
        val card = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            background = GradientDrawable().apply {
                cornerRadius = Ui.dp(context, 15f).toFloat()
                setColor(0x0FFFFFFF)
            }
            setPadding(Ui.dp(context, 13f), Ui.dp(context, 13f), Ui.dp(context, 13f), Ui.dp(context, 10f))
        }
        for (g in groups) {
            card.addView(TextView(this).apply {
                text = g.title
                textSize = 10f
                letterSpacing = 0.08f
                setTextColor(0xFF8E8E93.toInt())
                setPadding(0, if (card.childCount > 0) Ui.dp(context, 10f) else 0, 0, Ui.dp(context, 6f))
            })
            for (item in g.items) card.addView(row(g.title, item))
        }
        // 横屏三张卡片等高（高度取最高的一张）；竖屏改为上下排列，宽度占满
        val vertical = cards.orientation == LinearLayout.VERTICAL
        cards.addView(card, LinearLayout.LayoutParams(
            if (vertical) LinearLayout.LayoutParams.MATCH_PARENT else 0,
            if (vertical) LinearLayout.LayoutParams.WRAP_CONTENT else LinearLayout.LayoutParams.MATCH_PARENT,
            if (vertical) 0f else 1f).apply {
            if (cards.childCount > 0) {
                if (vertical) topMargin = Ui.dp(this@CheckActivity, 10f)
                else marginStart = Ui.dp(this@CheckActivity, 13f)
            }
        })
    }

    private fun row(group: String, item: Checks.Item): View {
        val row = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(Ui.dp(context, 6f), Ui.dp(context, 5f), Ui.dp(context, 6f), Ui.dp(context, 5f))
        }
        val (icon, color) = when (item.state) {
            Checks.State.OK -> R.drawable.ic_checkc to 0xFF30D158.toInt()
            Checks.State.WARN -> R.drawable.ic_alertc to 0xFFFF9F0A.toInt()
            Checks.State.BAD -> R.drawable.ic_xc to 0xFFFF453A.toInt()
            // 不计入可用数的行用灰色图标，与状态图标保持对齐
            Checks.State.INFO -> when (item.name) {
                getString(R.string.chk_mem) -> R.drawable.ic_memory
                getString(R.string.chk_cpu) -> R.drawable.ic_gauge
                getString(R.string.chk_clients) -> R.drawable.ic_phone
                getString(R.string.chk_last_crash) -> R.drawable.ic_alertc
                else -> R.drawable.ic_minusc
            } to 0xFF8E8E93.toInt()
        }
        row.addView(ImageView(this).apply { setImageDrawable(Ui.icon(context, icon, color)) },
            LinearLayout.LayoutParams(Ui.dp(this, 13.5f), Ui.dp(this, 13.5f)).apply { marginEnd = Ui.dp(this@CheckActivity, 8f) })
        row.addView(TextView(this).apply {
            text = item.name
            textSize = 12f
            setTextColor(0xFFF5F5F7.toInt())
            maxLines = 1
        })
        val note = TextView(this).apply {
            text = item.note
            textSize = 10f
            setTextColor(0xFF8E8E93.toInt())
            gravity = Gravity.END
            maxLines = 1
        }
        row.addView(note, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply { marginStart = Ui.dp(this@CheckActivity, 8f) })
        if (group == getString(R.string.grp_resources)) resourceNotes.add(note)

        val fix = item.fix
        if (fix != null) {
            row.tag = "$group/${item.name}"
            row.isFocusable = true
            row.setBackgroundResource(R.drawable.bg_item)
            Ui.scaleOnFocus(row)
            row.setOnClickListener { openSettings(fix) }
        }
        return row
    }
}
