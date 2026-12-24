package com.bbcast.tv.calculator

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 等号解锁判定：唯一条件是连续输入密码数字后直接按等号；
 * 混入任何其他符号、运算结果或历史回填等于密码都不算，
 * 输错须清零重新连续输入。
 */
class CalcEngineTest {
    private fun type(engine: CalcEngine, digits: String) {
        for (c in digits) engine.inputDigit(c.digitToInt())
    }

    @Test
    fun passwordAloneMatches() {
        val e = CalcEngine()
        type(e, "123456")
        assertTrue(e.matchesPassword("123456"))
        assertFalse(e.matchesPassword("123457"))
    }

    @Test
    fun passwordThenOperatorDoesNotMatchAndEqualsComputes() {
        for (op in CalcEngine.Op.entries) {
            val e = CalcEngine()
            type(e, "123456")
            e.inputOp(op)
            // 显示值仍是密码，但有待运算运算符：不核对密码
            assertEquals("123456", e.display)
            assertFalse(op.name, e.matchesPassword("123456"))
            // 等号照常运算（操作数取当前显示值）
            e.equals()
            val expected = when (op) {
                CalcEngine.Op.ADD -> "246912"
                CalcEngine.Op.SUB -> "0"
                CalcEngine.Op.MUL -> "15241383936"
                CalcEngine.Op.DIV -> "1"
            }
            assertEquals(op.name, expected, e.display)
        }
    }

    @Test
    fun secondOperandEqualsPasswordDoesNotMatch() {
        val e = CalcEngine()
        type(e, "1")
        e.inputOp(CalcEngine.Op.ADD)
        type(e, "123456")
        assertFalse(e.matchesPassword("123456"))
        e.equals()
        assertEquals("123457", e.display)
    }

    @Test
    fun resultEqualsPasswordDoesNotMatch() {
        val e = CalcEngine()
        type(e, "123455")
        e.inputOp(CalcEngine.Op.ADD)
        type(e, "1")
        e.equals()
        assertEquals("123456", e.display)
        assertFalse(e.matchesPassword("123456"))
        // 算完后连续输入密码数字是新一轮纯输入，恢复匹配
        type(e, "123456")
        assertTrue(e.matchesPassword("123456"))
    }

    @Test
    fun historyLoadResultEqualsPasswordDoesNotMatch() {
        val e = CalcEngine()
        e.loadResult("123456")
        assertEquals("123456", e.display)
        assertFalse(e.matchesPassword("123456"))
    }

    @Test
    fun otherSymbolsBreakPasswordMatch() {
        // 点号：数值相等也不算
        CalcEngine().apply {
            type(this, "123456")
            inputDot()
            type(this, "0")
            assertEquals("123456.0", display)
            assertFalse(matchesPassword("123456"))
        }
        // 退格修正到密码不算，须清零重输
        CalcEngine().apply {
            type(this, "1234567")
            backspace()
            assertEquals("123456", display)
            assertFalse(matchesPassword("123456"))
        }
        // 正负号按两次回到密码不算
        CalcEngine().apply {
            type(this, "123456")
            negate()
            negate()
            assertEquals("123456", display)
            assertFalse(matchesPassword("123456"))
        }
        // 百分号算到密码不算
        CalcEngine().apply {
            type(this, "12345600")
            percent()
            assertEquals("123456", display)
            assertFalse(matchesPassword("123456"))
        }
        // 前导零后输密码：序列不是密码本身
        CalcEngine().apply {
            type(this, "0123456")
            assertEquals("123456", display)
            assertFalse(matchesPassword("123456"))
        }
        // 中途按过等号再补齐数字不算
        CalcEngine().apply {
            type(this, "12345")
            equals()
            type(this, "6")
            assertEquals("123456", display)
            assertFalse(matchesPassword("123456"))
        }
    }

    @Test
    fun continuousChainExpressionIsComplete() {
        val records = mutableListOf<CalcRecord>()
        val e = CalcEngine { records.add(it) }
        // 1 + 2 + 3 - 4 ÷ 9 + 9：从左到右结算，表达式保留全链路
        type(e, "1")
        e.inputOp(CalcEngine.Op.ADD)
        assertEquals("1 +", e.expression)
        type(e, "2")
        assertEquals("1 + 2", e.expression)
        e.inputOp(CalcEngine.Op.ADD)
        assertEquals("3", e.display)
        assertEquals("1 + 2 +", e.expression)
        type(e, "3")
        e.inputOp(CalcEngine.Op.SUB)
        assertEquals("1 + 2 + 3 -", e.expression)
        type(e, "4")
        e.inputOp(CalcEngine.Op.DIV)
        assertEquals("1 + 2 + 3 - 4 ÷", e.expression)
        type(e, "9")
        assertEquals("1 + 2 + 3 - 4 ÷ 9", e.expression)
        e.inputOp(CalcEngine.Op.ADD)
        assertEquals("1 + 2 + 3 - 4 ÷ 9 +", e.expression)
        type(e, "9")
        assertEquals("1 + 2 + 3 - 4 ÷ 9 + 9", e.expression)
        e.equals()
        assertEquals("1 + 2 + 3 - 4 ÷ 9 + 9 =", e.expression)
        assertEquals("9.222222222222", e.display)
        assertEquals(1, records.size)
        assertEquals(e.expression, records[0].expression)
        assertEquals(e.display, records[0].result)
    }

    @Test
    fun chainOperatorReplacementAndContinuation() {
        val e = CalcEngine()
        type(e, "1")
        e.inputOp(CalcEngine.Op.ADD)
        e.inputOp(CalcEngine.Op.SUB) // 未输操作数：只改末尾运算符
        assertEquals("1 -", e.expression)
        type(e, "2")
        e.equals()
        assertEquals("1 - 2 =", e.expression)
        assertEquals("-1", e.display)
        // 等号后按运算符以结果为新链路起点；重复等号续到链路末尾
        e.inputOp(CalcEngine.Op.ADD)
        assertEquals("-1 +", e.expression)
        type(e, "5")
        e.equals()
        assertEquals("-1 + 5 =", e.expression)
        e.equals()
        assertEquals("-1 + 5 + 5 =", e.expression)
        assertEquals("9", e.display)
    }

    @Test
    fun chainOperandEditsAreReflected() {
        val e = CalcEngine()
        type(e, "1")
        e.inputOp(CalcEngine.Op.ADD)
        type(e, "23")
        e.backspace()
        assertEquals("1 + 2", e.expression)
        e.inputDot()
        type(e, "5")
        assertEquals("1 + 2.5", e.expression)
        e.negate()
        assertEquals("1 + -2.5", e.expression)
        e.percent()
        assertEquals("1 + -0.025", e.expression)
        e.equals()
        assertEquals("1 + -0.025 =", e.expression)
        assertEquals("0.975", e.display)

        // 运算符后直接正负/百分号：变换的是待算操作数，续算时结算它
        val e2 = CalcEngine()
        type(e2, "1")
        e2.inputOp(CalcEngine.Op.ADD)
        e2.negate()
        assertEquals("1 + -1", e2.expression)
        e2.inputOp(CalcEngine.Op.ADD)
        assertEquals("0", e2.display)
        assertEquals("1 + -1 +", e2.expression)
    }

    @Test
    fun chainDivideByZeroKeepsFullExpression() {
        val e = CalcEngine()
        type(e, "1")
        e.inputOp(CalcEngine.Op.ADD)
        type(e, "2")
        e.inputOp(CalcEngine.Op.DIV)
        type(e, "0")
        e.equals()
        assertTrue(e.error)
        assertEquals("1 + 2 ÷ 0 =", e.expression)

        val e2 = CalcEngine()
        type(e2, "1")
        e2.inputOp(CalcEngine.Op.DIV)
        type(e2, "0")
        e2.inputOp(CalcEngine.Op.ADD) // 续算结算时除零
        assertTrue(e2.error)
        assertEquals("1 ÷ 0", e2.expression)
    }

    @Test
    fun clearAfterOperatorRestoresPasswordMatch() {
        val e = CalcEngine()
        type(e, "123456")
        e.inputOp(CalcEngine.Op.ADD)
        e.clear()
        type(e, "123456")
        assertTrue(e.matchesPassword("123456"))
    }
}
