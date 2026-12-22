package com.bbcast.tv.screenrecord

import java.io.BufferedOutputStream
import java.io.OutputStream

/**
 * GIF89a 编码器（纯 Kotlin、无 Android 依赖，可 JVM 单测）：
 * 固定 3-3-2 RGB 256 色全局调色板 + Floyd–Steinberg 抖动 + LZW 压缩。
 * 不引入第三方 GIF 库；画质以抖动换取，录屏动图足够。
 */
class GifEncoder(out: OutputStream, private val width: Int, private val height: Int) {

    private val out = BufferedOutputStream(out, 64 * 1024)
    private var finished = false

    init {
        require(width > 0 && height > 0) { "GIF 尺寸无效" }
        writeHeader()
    }

    private fun writeHeader() {
        out.write("GIF89a".toByteArray(Charsets.US_ASCII))
        writeShort(width)
        writeShort(height)
        out.write(0xF7) // 全局调色板 256 色、8 位色深
        out.write(0)    // 背景色索引
        out.write(0)    // 像素宽高比
        for (i in 0 until 256) {
            out.write(((i shr 5) and 7) * 255 / 7)
            out.write(((i shr 2) and 7) * 255 / 7)
            out.write((i and 3) * 255 / 3)
        }
        // NETSCAPE2.0 无限循环
        out.write(0x21); out.write(0xFF); out.write(11)
        out.write("NETSCAPE2.0".toByteArray(Charsets.US_ASCII))
        out.write(3); out.write(1); writeShort(0); out.write(0)
    }

    /** 加入一帧 ARGB 像素（长度须为 width*height），delayMs 为本帧显示时长。 */
    fun addFrame(pixels: IntArray, delayMs: Long) {
        check(!finished) { "GIF 已结束" }
        require(pixels.size == width * height) { "GIF 帧像素数不匹配" }
        val delayCs = (delayMs / 10).toInt().coerceIn(2, 65535)
        // 图形控制扩展
        out.write(0x21); out.write(0xF9); out.write(4)
        out.write(0) // 无透明、无处置方式
        writeShort(delayCs)
        out.write(0) // 透明色索引（未用）
        out.write(0)
        // 图像描述符
        out.write(0x2C)
        writeShort(0); writeShort(0); writeShort(width); writeShort(height)
        out.write(0) // 无局部调色板
        val indices = quantize(pixels)
        out.write(8) // LZW 最小码长
        LzwWriter(out).write(indices)
        out.write(0) // 块终结
    }

    fun finish() {
        if (finished) return
        finished = true
        out.write(0x3B)
        out.flush()
        out.close()
    }

    /** ARGB → 3-3-2 索引，Floyd–Steinberg 误差扩散。 */
    private fun quantize(pixels: IntArray): ByteArray {
        val idx = ByteArray(pixels.size)
        val errR = IntArray(width + 2)
        val errG = IntArray(width + 2)
        val errB = IntArray(width + 2)
        var nextR = IntArray(width + 2)
        var nextG = IntArray(width + 2)
        var nextB = IntArray(width + 2)
        for (y in 0 until height) {
            for (x in 0 until width) {
                val p = pixels[y * width + x]
                val r = (((p shr 16) and 0xFF) + errR[x + 1] / 16).coerceIn(0, 255)
                val g = (((p shr 8) and 0xFF) + errG[x + 1] / 16).coerceIn(0, 255)
                val b = ((p and 0xFF) + errB[x + 1] / 16).coerceIn(0, 255)
                val ri = (r * 7 + 127) / 255
                val gi = (g * 7 + 127) / 255
                val bi = (b * 3 + 127) / 255
                idx[y * width + x] = ((ri shl 5) or (gi shl 2) or bi).toByte()
                val dr = (r - ri * 255 / 7) * 16
                val dg = (g - gi * 255 / 7) * 16
                val db = (b - bi * 255 / 3) * 16
                // 误差扩散：右 7、下左 3、下 5、下右 1（单位 1/16）
                errR[x + 2] += dr * 7 / 16; errG[x + 2] += dg * 7 / 16; errB[x + 2] += db * 7 / 16
                nextR[x] += dr * 3 / 16; nextG[x] += dg * 3 / 16; nextB[x] += db * 3 / 16
                nextR[x + 1] += dr * 5 / 16; nextG[x + 1] += dg * 5 / 16; nextB[x + 1] += db * 5 / 16
                nextR[x + 2] += dr / 16; nextG[x + 2] += dg / 16; nextB[x + 2] += db / 16
            }
            errR.fill(0); errG.fill(0); errB.fill(0)
            // 滚动误差行：next 成为当前行（交换引用后清零旧行复用）
            val tmpR = errR; val tmpG = errG; val tmpB = errB
            System.arraycopy(nextR, 0, errR, 0, width + 2)
            System.arraycopy(nextG, 0, errG, 0, width + 2)
            System.arraycopy(nextB, 0, errB, 0, width + 2)
            nextR = tmpR; nextG = tmpG; nextB = tmpB
            nextR.fill(0); nextG.fill(0); nextB.fill(0)
        }
        return idx
    }

    private fun writeShort(v: Int) {
        out.write(v and 0xFF)
        out.write((v shr 8) and 0xFF)
    }

    /** GIF LZW 压缩写入（子块最大 255 字节）。 */
    private class LzwWriter(private val out: OutputStream) {
        private val block = ByteArray(255)
        private var blockLen = 0
        private var bitBuffer = 0
        private var bitCount = 0

        fun write(indices: ByteArray) {
            val clearCode = 256
            val eoiCode = 257
            var nextCode = 258
            var codeSize = 9
            val dict = HashMap<Int, Int>(8192)
            emit(clearCode, codeSize)
            var prefix = indices[0].toInt() and 0xFF
            for (i in 1 until indices.size) {
                val k = indices[i].toInt() and 0xFF
                val key = (prefix shl 8) or k
                val existing = dict[key]
                if (existing != null) {
                    prefix = existing
                } else {
                    emit(prefix, codeSize)
                    if (nextCode < 4096) {
                        dict[key] = nextCode++
                        if (nextCode > (1 shl codeSize) && codeSize < 12) codeSize++
                    } else {
                        emit(clearCode, codeSize)
                        dict.clear()
                        nextCode = 258
                        codeSize = 9
                    }
                    prefix = k
                }
            }
            emit(prefix, codeSize)
            emit(eoiCode, codeSize)
            if (bitCount > 0) pushByte(bitBuffer and 0xFF)
            flushBlock()
        }

        private fun emit(code: Int, codeSize: Int) {
            bitBuffer = bitBuffer or (code shl bitCount)
            bitCount += codeSize
            while (bitCount >= 8) {
                pushByte(bitBuffer and 0xFF)
                bitBuffer = bitBuffer ushr 8
                bitCount -= 8
            }
        }

        private fun pushByte(b: Int) {
            block[blockLen++] = b.toByte()
            if (blockLen == 255) flushBlock()
        }

        private fun flushBlock() {
            if (blockLen == 0) return
            out.write(blockLen)
            out.write(block, 0, blockLen)
            blockLen = 0
        }
    }
}
