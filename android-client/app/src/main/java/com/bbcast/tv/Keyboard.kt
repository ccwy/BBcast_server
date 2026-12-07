package com.bbcast.tv

import android.content.Context
import android.graphics.Color
import android.graphics.drawable.Drawable
import android.graphics.drawable.GradientDrawable
import android.os.Build
import android.text.SpannableString
import android.text.Spanned
import android.text.TextUtils
import android.graphics.Typeface
import android.text.style.ForegroundColorSpan
import android.text.style.ImageSpan
import android.text.style.RelativeSizeSpan
import android.text.style.StyleSpan
import android.view.Gravity
import android.view.View
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import kotlin.math.abs

/**
 * 电视键盘（设计稿“拼音键盘”）：上面是候选栏（拼音 + 候选词 + 翻页），下面左边二维码、右边按键。
 * 输入法窗口拿不到焦点：遥控器按键由 BbIme.onKeyDown 转给这里（自己记住选中的键，上下移动时在相邻行里找屏幕上水平位置最近的键，
 * 第一行往上进入候选栏）；触屏设备上也可以直接点击按键、候选词和翻页键，长按退格清空。
 * 左边的二维码块只用来扫，不能选中（设计稿是按 OK 放大；二维码已经够大，选中它只会多按一下）。
 */
class Keyboard(ctx: Context, private val onKey: (Key) -> Unit) : LinearLayout(ctx) {
    sealed class Key {
        data class Text(val text: String) : Key()
        /** 当前页的第几个候选词 */
        data class Candidate(val index: Int) : Key()
        object PrevPage : Key()
        object NextPage : Key()
        object Lang : Key()
        object Shift : Key()
        object Delete : Key()
        object Clear : Key()
        object Symbols : Key()
        object Globe : Key()
        object Space : Key()
        object Enter : Key()
    }

    private class Cell(val key: Key, val label: String, val weight: Float, val style: Style, val icon: Int = 0)

    /** CAND：候选词 */
    private enum class Style { NORMAL, FN, GO, CAND }

    private var symbols = false
    var caps = false
        private set
    var chinese = true
        set(v) { field = v; build() }
    var enterLabel = ctx.getString(R.string.enter_done)
        set(v) { field = v; build() }

    private val bar = LinearLayout(ctx).apply { orientation = HORIZONTAL; gravity = Gravity.CENTER_VERTICAL }
    private val spelling = TextView(ctx).apply {
        textSize = 11.5f
        setTextColor(0xFF2997FF.toInt())
        typeface = android.graphics.Typeface.DEFAULT_BOLD
    }
    private val rowsBox = LinearLayout(ctx).apply { orientation = VERTICAL }
    private val qrImage = ImageView(ctx)
    private val rows = mutableListOf<List<Pair<Cell, TextView>>>()
    private var barCells = listOf<Pair<Cell, TextView>>()
    private val icons = HashMap<TextView, Drawable>()
    private var row = 1
    private var col = 0
    private var inBar = false

    init {
        orientation = VERTICAL
        background = GradientDrawable().apply {
            cornerRadius = dp(19f).toFloat()
            setColor(0xF51C1C20.toInt())
        }
        setPadding(dp(13f), dp(10f), dp(13f), dp(12f))
        addView(bar, LayoutParams(LayoutParams.MATCH_PARENT, dp(32f)).apply { bottomMargin = dp(8f) })

        val qrBox = LinearLayout(ctx).apply {
            orientation = VERTICAL
            gravity = Gravity.CENTER
            background = GradientDrawable().apply {
                cornerRadius = dp(12f).toFloat()
                setColor(0x0FFFFFFF)
            }
        }
        qrImage.background = GradientDrawable().apply {
            cornerRadius = dp(8f).toFloat()
            setColor(Color.WHITE)
        }
        qrImage.setPadding(dp(5f), dp(5f), dp(5f), dp(5f))
        qrBox.addView(qrImage, LayoutParams(dp(71f), dp(71f)).apply { bottomMargin = dp(7f) })
        qrBox.addView(TextView(ctx).apply {
            text = ctx.getString(R.string.kb_scan)
            gravity = Gravity.CENTER
            textSize = 10.5f
            setTextColor(0xFFC7C7CC.toInt())
        })
        val body = LinearLayout(ctx).apply { orientation = HORIZONTAL }
        body.addView(qrBox, LayoutParams(dp(106f), LayoutParams.MATCH_PARENT))
        body.addView(rowsBox, LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f).apply { marginStart = dp(10f) })
        addView(body)
        build()
        setCandidates("", emptyList(), prev = false, next = false)
    }

    fun setQr(url: String) = qrImage.setImageBitmap(Ui.qr(url, dp(61f)))

    private fun layout(): List<List<Cell>> {
        val digits = "1234567890".map { Cell(Key.Text(it.toString()), it.toString(), 1f, Style.NORMAL) }
        fun letters(s: String) = s.map { val c = if (caps) it.uppercaseChar() else it; Cell(Key.Text(c.toString()), c.toString(), 1f, Style.NORMAL) }
        fun chars(s: String) = s.map { Cell(Key.Text(it.toString()), it.toString(), 1f, Style.NORMAL) }
        val shift = Cell(Key.Shift, "", 1.5f, Style.FN, R.drawable.ic_shift)
        val del = Cell(Key.Delete, "", 1.5f, Style.FN, R.drawable.ic_del)
        val bottom = listOf(
            Cell(Key.Lang, context.getString(R.string.kb_lang), 1.5f, Style.FN),
            Cell(Key.Symbols, if (symbols) "abc" else "123", 1.5f, Style.FN),
            Cell(Key.Globe, "", 1f, Style.FN, R.drawable.ic_globe),
            Cell(Key.Space, context.getString(R.string.kb_space), 5f, Style.NORMAL),
            Cell(Key.Enter, enterLabel, 2f, Style.GO),
        )
        return if (!symbols) listOf(
            digits,
            letters("qwertyuiop"),
            letters("asdfghjkl") + chars("'"),
            listOf(shift) + letters("zxcvbnm") + del,
            bottom,
        ) else listOf(
            digits,
            chars("@#\$%&*-+()"),
            chars("!?:;/\\'\"_="),
            listOf(Cell(Key.Text(".com"), ".com", 1.5f, Style.FN)) + chars(",.~<>[]") + del,
            bottom,
        )
    }

    private fun keyView(cell: Cell) = TextView(context).apply {
        gravity = Gravity.CENTER
        textSize = when (cell.style) {
            Style.CAND -> 15f
            Style.NORMAL -> 14f
            else -> 11.5f
        }
        maxLines = 1
        ellipsize = TextUtils.TruncateAt.END
        text = if (cell.icon == 0) cell.label else {
            // 图标键：图标放在文字里才能居中
            val d = context.getDrawable(cell.icon)!!.mutate()
            d.setBounds(0, 0, dp(17f), dp(17f))
            icons[this] = d
            SpannableString(" ").apply { setSpan(ImageSpan(d, if (Build.VERSION.SDK_INT >= 29) ImageSpan.ALIGN_CENTER else ImageSpan.ALIGN_BASELINE), 0, 1, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE) }
        }
    }

    private fun build() {
        rowsBox.removeAllViews()
        rows.clear()
        icons.keys.retainAll(barCells.map { it.second }.toSet())
        for ((i, cells) in layout().withIndex()) {
            // 不按文字基线对齐：图标键和文字键基线不同，对齐后整行键会上下错开（截图核对）
            val line = LinearLayout(context).apply { orientation = HORIZONTAL; isBaselineAligned = false }
            rows.add(cells.mapIndexed { j, cell ->
                val v = keyView(cell)
                v.setOnClickListener { tap(false, i, j) }
                if (cell.key == Key.Delete) v.setOnLongClickListener {
                    inBar = false; row = i; col = j; paint()
                    onKey(Key.Clear)
                    true
                }
                line.addView(v, LayoutParams(0, dp(34f), cell.weight).apply { if (line.childCount > 0) marginStart = dp(5f) })
                cell to v
            })
            rowsBox.addView(line, LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.WRAP_CONTENT).apply { if (i > 0) topMargin = dp(5f) })
        }
        row = row.coerceIn(0, rows.size - 1)
        col = col.coerceIn(0, rows[row].size - 1)
        paint()
    }

    /** 候选栏：左边拼音（如“纪录pian”），中间当前页的候选词，右边翻页 */
    fun setCandidates(display: String, list: List<String>, prev: Boolean, next: Boolean) {
        val wasPaging = inBar && barCells.getOrNull(col)?.first?.key.let { it == Key.PrevPage || it == Key.NextPage }
        val pagingKey = if (wasPaging) barCells[col].first.key else null
        bar.removeAllViews()
        icons.keys.removeAll(barCells.map { it.second }.toSet())
        spelling.text = display
        bar.addView(spelling, LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT).apply { marginEnd = dp(10f) })
        val cells = list.mapIndexed { i, s -> Cell(Key.Candidate(i), s, 0f, Style.CAND) } +
            listOfNotNull(if (prev) Cell(Key.PrevPage, "‹", 0f, Style.FN) else null, if (next) Cell(Key.NextPage, "›", 0f, Style.FN) else null)
        barCells = cells.mapIndexed { j, cell ->
            val v = keyView(cell)
            v.setPadding(dp(11f), 0, dp(11f), 0)
            v.setOnClickListener { tap(true, 0, j) }
            // 翻页键靠右
            if (cell.style == Style.FN && bar.childCount == list.size + 1) bar.addView(View(context), LayoutParams(0, 0, 1f))
            bar.addView(v, LayoutParams(if (cell.style == Style.CAND) LayoutParams.WRAP_CONTENT else dp(30f), dp(28f)).apply { marginEnd = dp(4f) })
            cell to v
        }
        if (inBar) {
            if (barCells.none { it.first.key is Key.Candidate }) {
                // 选完了：回到按键第一行
                inBar = false
                row = 0
                col = col.coerceIn(0, rows[0].size - 1)
            } else {
                // 连续翻页时焦点留在翻页键上，否则回到第一个候选词
                col = barCells.indexOfFirst { it.first.key == pagingKey }.takeIf { it >= 0 } ?: 0
            }
        }
        paint()
    }

    private fun paint() {
        val selectedView = if (inBar) barCells[col].second else rows[row][col].second
        for ((cell, v) in rows.flatten() + barCells) {
            val selected = v == selectedView
            val bg = when {
                selected -> 0xFFF5F5F7.toInt()
                cell.style == Style.GO -> 0xFF0071E3.toInt()
                // 大写锁定时 shift 键高亮
                cell.key == Key.Shift && caps -> 0x66FFFFFF
                cell.style == Style.FN -> 0x0FFFFFFF
                cell.style == Style.CAND -> 0x00000000
                else -> 0x1FFFFFFF
            }
            val fg = when {
                selected -> Color.BLACK
                cell.style == Style.FN -> 0xFFC7C7CC.toInt()
                else -> Color.WHITE
            }
            v.background = GradientDrawable().apply {
                cornerRadius = dp(8f).toFloat()
                setColor(bg)
            }
            v.setTextColor(fg)
            icons[v]?.setTint(fg)
            if (cell.key == Key.Lang) v.text = langLabel()
            v.invalidate()
        }
    }

    /**
     * “中/英”键同时显示两个字，当前激活的一侧用蓝色加粗突出显示、另一侧灰色
     */
    private fun langLabel() = SpannableString(context.getString(R.string.kb_lang)).apply {
        // 文案是“中文那一半/英文那一半”（如“中/英”“中/EN”），按斜杠分成两段分别着色
        val slash = indexOf('/')
        val (on, off) = if (chinese) (0 until slash) to (slash + 1 until length) else (slash + 1 until length) to (0 until slash)
        setSpan(ForegroundColorSpan(0xFF2997FF.toInt()), on.first, on.last + 1, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
        setSpan(StyleSpan(Typeface.BOLD), on.first, on.last + 1, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
        setSpan(RelativeSizeSpan(1.25f), on.first, on.last + 1, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
        setSpan(ForegroundColorSpan(0xFF8E8E93.toInt()), off.first, off.last + 1, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
    }

    /**
     * 候选栏一页放得下几个：按候选栏的实际宽度量文字，单字多放、长词少放。
     * 键盘还没显示时没有宽度，按屏幕宽度减去两边边距估算
     */
    fun fit(display: String, list: List<String>): Int {
        val total = (if (width > 0) width else resources.displayMetrics.widthPixels - dp(96f)) - paddingLeft - paddingRight
        var left = total - spelling.paint.measureText(display).toInt() - dp(10f) - dp(34f) * 2 - dp(10f)
        val paint = keyView(Cell(Key.Space, "", 0f, Style.CAND)).paint
        var n = 0
        for (s in list) {
            left -= paint.measureText(s).toInt() + dp(22f) + dp(4f)
            if (left < 0) break
            n++
        }
        return maxOf(n, 1)
    }

    /** 方向键：dx 左右、dy 上下 */
    fun move(dx: Int, dy: Int) {
        when {
            inBar && dx != 0 -> col = (col + dx).coerceIn(0, barCells.size - 1)
            inBar && dy > 0 -> {
                val x = centerX(barCells[col].second)
                inBar = false
                row = 0
                col = nearest(rows[0], x)
            }
            inBar -> {}
            dx != 0 -> col = (col + dx).coerceIn(0, rows[row].size - 1)
            dy < 0 && row == 0 && barCells.any { it.first.key is Key.Candidate } -> {
                col = nearest(barCells, centerX(rows[0][col].second))
                inBar = true
            }
            row + dy in rows.indices -> {
                // 相邻行里屏幕上水平位置最近的键（各行键宽不同）
                col = nearest(rows[row + dy], centerX(rows[row][col].second))
                row += dy
            }
        }
        paint()
    }

    private fun nearest(cells: List<Pair<Cell, TextView>>, x: Int) = cells.indices.minBy { abs(centerX(cells[it].second) - x) }

    private fun centerX(v: View): Int {
        val pos = IntArray(2)
        v.getLocationOnScreen(pos)
        return pos[0] + v.width / 2
    }

    fun selected(): Key = if (inBar) barCells[col].first.key else rows[row][col].first.key

    private fun tap(bar: Boolean, r: Int, c: Int) {
        inBar = bar
        if (!bar) row = r
        col = c
        press()
        paint()
    }

    fun press() {
        when (val k = selected()) {
            Key.Shift -> { caps = !caps; build() }
            Key.Symbols -> { symbols = !symbols; build() }
            else -> onKey(k)
        }
    }

    /** 每次打开键盘回到字母页、小写，选中“q” */
    fun reset() {
        symbols = false
        caps = false
        inBar = false
        row = 1
        col = 0
        build()
    }

    private fun dp(v: Float) = Ui.dp(context, v)
}
