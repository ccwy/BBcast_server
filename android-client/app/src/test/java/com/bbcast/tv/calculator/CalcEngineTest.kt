package com.bbcast.tv.calculator

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 等号解锁判定：仅无待运算运算符且显示值等于密码才算密码；
 * 输密码后按运算符再按等号只作普通运算，不解锁。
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
    fun clearAfterOperatorRestoresPasswordMatch() {
        val e = CalcEngine()
        type(e, "123456")
        e.inputOp(CalcEngine.Op.ADD)
        e.clear()
        type(e, "123456")
        assertTrue(e.matchesPassword("123456"))
    }
}
