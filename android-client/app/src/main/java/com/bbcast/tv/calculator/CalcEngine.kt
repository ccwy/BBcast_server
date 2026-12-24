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
    private var operandReady = false        // 待算操作数已由正负/百分号确定（未进入数字输入）
    private var chainPrefix = ""            // 完整连续链路前缀，含末尾待算运算符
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
            operandReady = false
            updateExpression()
            return
        }
        val digits = entry.count { it.isDigit() }
        if (digits >= MAX_DIGITS) return
        entry = when {
            entry == "0" -> d.toString()
            entry == "-0" -> "-$d"
            else -> entry + d
        }
        updateExpression()
    }

    fun inputDot() {
        if (error || justEvaluated) reset()
        digitRun = null
        if (!entering) {
            entry = "0."
            entering = true
            operandReady = false
            updateExpression()
            return
        }
        if (!entry.contains('.')) entry += "."
        updateExpression()
    }

    fun inputOp(op: Op) {
        digitRun = null
        if (error) return
        val value = entryValue()
        val acc = accumulator
        val p = pending
        if (acc != null && p != null && (entering || operandReady)) {
            // 连续运算：按从左到右结算上一笔，链路保留全部操作数/运算符
            val chain = "$chainPrefix ${format(value)}"
            val r = compute(acc, p, value)
            if (r == null) {
                chainPrefix = chain
                expression = chain
                return
            }
            accumulator = r
            entry = format(r)
            chainPrefix = "$chain ${op.symbol}"
        } else if (acc != null && p != null) {
            // 未输入新操作数时按运算符 = 只改链路末尾运算符，不结算
            chainPrefix = chainPrefix.dropLast(1) + op.symbol
        } else {
            // 首个运算符、等号后继续、历史回填后继续：以当前值为新链路起点
            accumulator = value
            chainPrefix = "${format(value)} ${op.symbol}"
        }
        pending = op
        entering = false
        operandReady = false
        justEvaluated = false
        expression = chainPrefix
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
            val chain = "$chainPrefix ${format(operand)}"
            val r = compute(acc, p, operand)
            if (r == null) {
                chainPrefix = chain
                expression = "$chain ="
                return
            }
            finish(chain, r)
            lastOp = p
            lastOperand = operand
        } else if (justEvaluated && lastOp != null && lastOperand != null) {
            // 重复等号：把复用的运算符/操作数续到完整链路末尾再算
            val base = entryValue()
            val chain = expression.removeSuffix(" =") +
                " ${lastOp!!.symbol} ${format(lastOperand!!)}"
            val r = compute(base, lastOp!!, lastOperand!!)
            if (r == null) {
                chainPrefix = chain
                expression = "$chain ="
                return
            }
            finish(chain, r)
        }
    }

    private fun finish(chain: String, result: BigDecimal) {
        val expr = "$chain ="
        expression = expr
        chainPrefix = chain
        entry = format(result)
        accumulator = result
        pending = null
        entering = false
        operandReady = false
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
        updateExpression()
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
            chainPrefix = ""
            justEvaluated = false
            entering = false
            operandReady = false
        } else if (pending != null) {
            if (!entering) operandReady = true
            updateExpression()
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
            chainPrefix = ""
            justEvaluated = false
            entering = false
            operandReady = false
        } else if (pending != null) {
            if (!entering) operandReady = true
            updateExpression()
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
        operandReady = false
        chainPrefix = ""
        expression = ""
        justEvaluated = true
    }

    private fun reset() {
        entry = "0"
        accumulator = null
        pending = null
        entering = true
        operandReady = false
        chainPrefix = ""
        justEvaluated = false
        lastOp = null
        lastOperand = null
        error = false
        expression = ""
        digitRun = ""
    }

    /** 输入中的操作数实时续到完整链路末尾；未输入时只显示到待算运算符。 */
    private fun updateExpression() {
        if (pending == null || chainPrefix.isEmpty()) return
        expression = if (entering || operandReady) "$chainPrefix $entry" else chainPrefix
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
