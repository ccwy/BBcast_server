package com.bbcast.tv.calculator

import java.math.BigDecimal
import java.math.MathContext
import java.math.RoundingMode

/** 一次完成计算的记录：表达式（含等号）与结果，均为十进制文本。 */
data class CalcRecord(val expression: String, val result: String, val timeMillis: Long)

/**
 * 简单十进制计算引擎：只有加减乘除，无科学计算。
 * 全部运算走 [BigDecimal]，0.1+0.2 精确等于 0.3；除法保留 12 位小数
 * （四舍五入），除零进入明确错误态，不静默给假结果。
 * 纯逻辑无 Android 依赖，可独立跑断言测试。
 */
class CalcEngine(private val onRecord: (CalcRecord) -> Unit = {}) {

    enum class Op(val symbol: String) { ADD("+"), SUB("-"), MUL("×"), DIV("÷") }

    private var entry = "0"                 // 当前输入/显示的数字文本
    private var accumulator: BigDecimal? = null
    private var pending: Op? = null
    private var entering = true             // 是否正在输入新数字（false=显示的是累加值）
    private var justEvaluated = false
    private var lastOp: Op? = null         // 重复按等号时复用
    private var lastOperand: BigDecimal? = null
    // 自上次清零起连续按下的数字键序列；混入任何其他符号（点号/退格/
    // 正负/百分号/运算符/等号/历史回填）即置 null，本次输入不再是
    // 纯密码输入。清零（及算完/出错后按数字自动开新一轮）恢复空序列。
    private var digitRun: String? = ""

    var error = false
        private set
    var expression = ""
        private set

    val display: String get() = entry

    fun inputDigit(d: Int) {
        if (error || justEvaluated) reset()
        // 序列超过密码最大长度后不再增长（已不可能匹配，防连按膨胀）
        digitRun = digitRun?.let { if (it.length > MAX_DIGITS) it else it + d }
        if (!entering) {
            entry = d.toString()
            entering = true
            return
        }
        val digits = entry.count { it.isDigit() }
        if (digits >= MAX_DIGITS) return
        entry = when {
            entry == "0" -> d.toString()
            entry == "-0" -> "-$d"
            else -> entry + d
        }
    }

    fun inputDot() {
        if (error || justEvaluated) reset()
        digitRun = null
        if (!entering) {
            entry = "0."
            entering = true
            return
        }
        if (!entry.contains('.')) entry += "."
    }

    fun inputOp(op: Op) {
        digitRun = null
        if (error) return
        val value = entryValue()
        val acc = accumulator
        val p = pending
        if (acc != null && p != null && entering) {
            // 连续运算：先结算上一笔，再挂新运算符
            val r = compute(acc, p, value) ?: return
            accumulator = r
            entry = format(r)
        } else if (acc == null || justEvaluated) {
            accumulator = value
        }
        // 未输入新数字时按运算符 = 改运算符，不结算
        pending = op
        entering = false
        justEvaluated = false
        expression = "${format(accumulator!!)} ${op.symbol}"
    }

    /**
     * 是否为纯密码输入：唯一条件是自清零起连续按下数字键、序列与
     * 密码 [value] 逐字相等（调用方随即按等号）。混入任何其他符号
     * （点号/退格/正负/百分号/运算符/等号）后 [digitRun] 已置 null，
     * 运算结果、历史回填即使显示值等于密码也不算；输错只能清零
     * 重新连续输入。字符串精确比较，不做数值等价（尾零/小数点
     * 写法不通过）。
     */
    fun matchesPassword(value: String): Boolean {
        val run = digitRun ?: return false
        return run.isNotEmpty() && run == value && entry == value
    }

    fun equals() {
        digitRun = null
        if (error) return
        val acc = accumulator
        val p = pending
        if (acc != null && p != null) {
            val operand = entryValue()
            val r = compute(acc, p, operand) ?: return
            finish(acc, p, operand, r)
            lastOp = p
            lastOperand = operand
        } else if (justEvaluated && lastOp != null && lastOperand != null) {
            // 重复等号：用上次运算符与操作数再算一遍
            val base = entryValue()
            val r = compute(base, lastOp!!, lastOperand!!) ?: return
            finish(base, lastOp!!, lastOperand!!, r)
        }
    }

    private fun finish(left: BigDecimal, op: Op, right: BigDecimal, result: BigDecimal) {
        val expr = "${format(left)} ${op.symbol} ${format(right)} ="
        expression = expr
        entry = format(result)
        accumulator = result
        pending = null
        entering = false
        justEvaluated = true
        onRecord(CalcRecord(expr, entry, System.currentTimeMillis()))
    }

    fun clear() = reset()

    fun backspace() {
        if (error) {
            reset()
            return
        }
        digitRun = null
        if (!entering || justEvaluated) return
        entry = entry.dropLast(1)
        if (entry.isEmpty() || entry == "-") entry = "0"
    }

    fun negate() {
        digitRun = null
        if (error) return
        entry = when {
            entry == "0" || entry == "0." -> entry
            entry.startsWith("-") -> entry.drop(1)
            else -> "-$entry"
        }
        if (justEvaluated) {
            accumulator = entryValue()
            expression = ""
            justEvaluated = false
            entering = false
        }
    }

    fun percent() {
        digitRun = null
        if (error) return
        val r = entryValue().divide(BigDecimal(100))
        entry = format(r)
        if (justEvaluated) {
            accumulator = r
            expression = ""
            justEvaluated = false
            entering = false
        }
    }

    /** 点历史记录回填结果：作为新一轮计算的起点。 */
    fun loadResult(value: String) {
        val v = value.toBigDecimalOrNull() ?: return
        reset()
        digitRun = null
        entry = format(v)
        accumulator = v
        entering = false
        justEvaluated = true
    }

    private fun reset() {
        entry = "0"
        accumulator = null
        pending = null
        entering = true
        justEvaluated = false
        lastOp = null
        lastOperand = null
        error = false
        expression = ""
        digitRun = ""
    }

    private fun entryValue(): BigDecimal = entry.toBigDecimalOrNull() ?: BigDecimal.ZERO

    /** 返回 null 表示已进入错误态（除零）。 */
    private fun compute(left: BigDecimal, op: Op, right: BigDecimal): BigDecimal? {
        val r = when (op) {
            Op.ADD -> left.add(right)
            Op.SUB -> left.subtract(right)
            Op.MUL -> left.multiply(right)
            Op.DIV -> {
                if (right.compareTo(BigDecimal.ZERO) == 0) {
                    error = true
                    expression = "${format(left)} ${op.symbol} ${format(right)} ="
                    return null
                }
                left.divide(right, DIV_SCALE, RoundingMode.HALF_UP)
            }
        }
        // 结果有效数字封顶，避免连续乘法把显示撑成几百位
        return if (r.precision() > MAX_RESULT_DIGITS) r.round(MathContext(MAX_RESULT_DIGITS, RoundingMode.HALF_UP)) else r
    }

    companion object {
        const val MAX_DIGITS = 15
        const val DIV_SCALE = 12
        const val MAX_RESULT_DIGITS = 16

        /** 去尾零、不用科学计数法：0.3000→0.3，100.0→100，-0→0。 */
        fun format(v: BigDecimal): String {
            val s = v.stripTrailingZeros()
            return if (s.compareTo(BigDecimal.ZERO) == 0) "0" else s.toPlainString()
        }
    }
}
