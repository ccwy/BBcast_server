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
    fun clearAfterOperatorRestoresPasswordMatch() {
        val e = CalcEngine()
        type(e, "123456")
        e.inputOp(CalcEngine.Op.ADD)
        e.clear()
        type(e, "123456")
        assertTrue(e.matchesPassword("123456"))
    }
}
