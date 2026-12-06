package com.bbcast.tv

import android.content.Context
import java.io.File

/**
 * 拼音输入：AOSP PinyinIME 引擎（native，全局只有一份状态）加上正在输入的拼音。只在输入法主线程上用。
 * 流程：逐个字母 type → 候选词 candidates → pick 选一个（长拼音可以分几次选完）→ 全部选定后返回要上屏的文字。
 */
object Pinyin {
    init {
        System.loadLibrary("bbpinyin")
    }

    private var opened = false

    /** 正在输入的拼音字母，空串表示没有在输入 */
    var spelling = ""
        private set

    /** 当前候选词总数 */
    var total = 0
        private set

    fun type(ctx: Context, ch: Char) {
        if (!opened) {
            ctx.assets.openFd("dict_pinyin.dat").use { afd ->
                check(open(afd.parcelFileDescriptor.fd, afd.startOffset, afd.length, File(ctx.filesDir, "usr_dict.dat").path)) { "词库打开失败" }
            }
            opened = true
        }
        spelling += ch
        total = search(spelling)
    }

    /** 退格：先撤销上一次选词，没有选过就删最后一个字母 */
    fun backspace() {
        if (fixedLen() > 0) {
            total = cancelLastChoice()
            return
        }
        spelling = spelling.dropLast(1)
        total = if (spelling.isEmpty()) 0 else search(spelling)
    }

    fun candidates(from: Int, count: Int): List<String> = (from until minOf(total, from + count)).mapNotNull { candidate(it) }

    /** 选一个候选词；拼音全部选定时返回要上屏的文字并结束输入，否则返回 null，接着选剩下的部分 */
    fun pick(index: Int): String? {
        total = choose(index)
        val starts = splStart()
        if (fixedLen() < starts.size - 1) return null
        // 引擎解析不了的尾部字母（比如“v”）原样跟在后面
        val result = candidate(0)!! + spelling.substring(starts.last())
        reset()
        return result
    }

    /** 候选栏左边显示的拼音：已选定的汉字 + 剩下的拼音（音节之间用 ' 隔开），如“纪录pian” */
    fun display(): String {
        val starts = splStart()
        val fixed = fixedLen()
        val chosen = if (fixed > 0) candidate(0)!!.take(fixed) else ""
        val rest = (fixed until starts.size - 1).joinToString("'") { spelling.substring(starts[it], starts[it + 1]) }
        return chosen + rest + spelling.substring(starts.last())
    }

    fun reset() {
        spelling = ""
        total = 0
    }

    private external fun open(fd: Int, offset: Long, length: Long, usrDict: String): Boolean
    private external fun search(pinyin: String): Int
    private external fun candidate(index: Int): String?
    private external fun choose(index: Int): Int
    private external fun cancelLastChoice(): Int
    private external fun fixedLen(): Int
    private external fun splStart(): IntArray
}
