package com.bbcast.tv.screenrecord

import android.content.Context
import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaFormat
import android.os.Build
import android.view.Surface
import com.bbcast.tv.Diag
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.concurrent.thread

/**
 * 服务端模式实时编码上传：采集帧在本机编码后逐帧经
 * [ScreenRecordFrameSink] 上传，服务端内存封装。
 * 设备端不落文件、不存相册。帧格式见 [ScreenRecordFrame]。
 * stop 一律停采集输入并 flush 编码器（EOS 排空）后才返回。
 */

internal fun elapsedUs(startNanoUs: Long): Long =
    maxOf(0L, System.nanoTime() / 1000 - startNanoUs)

/** 发送失败只记首条日志并置错误，stop 时明确报错，不假装录制成功。 */
internal class StreamSender(private val sink: ScreenRecordFrameSink) {
    @Volatile var error: String? = null
        private set
    @Volatile var framesSent: Long = 0
        private set

    fun send(frame: ByteArray) {
        if (error != null) return
        if (sink.send(frame)) {
            framesSent++
        } else {
            error = "录屏帧发送失败（服务端连接中断）"
            Diag.log("[录屏] $error，后续帧不再发送")
        }
    }
}

/**
 * H.264 Surface 编码器：投影 VirtualDisplay 直挂输入面，
 * 或 ADB/无障碍截屏帧绘制到输入面。配置帧（Annex-B SPS/PPS）
 * 先于样本发送；样本 Annex-B，pts 相对录制开始。
 */
internal class H264SurfaceEncoder(
    private val width: Int,
    private val height: Int,
    fps: Int,
    bitrate: Int,
    iFrameIntervalSec: Int,
    private val frameDurationUs: Long,
    private val startNanoUs: Long,
    sink: ScreenRecordFrameSink,
    repeatPreviousUs: Long = 0,
    maxFpsToEncoder: Int = 0,
) {
    private val sender = StreamSender(sink)
    private val codec: MediaCodec
    val surface: Surface
    val error: String? get() = sender.error ?: codecError
    val framesSent: Long get() = sender.framesSent

    @Volatile private var codecError: String? = null
    @Volatile private var forceStop = false
    private val stopped = AtomicBoolean(false)
    private var drainThread: Thread? = null

    // 配置先于样本：个别编码器样本先于 csd 到达时先排队，配置发出后补发。
    private var configSent = false
    private val pendingSamples = ArrayDeque<ByteArray>()

    // Surface 时间戳时钟域与 nanoTime 可能不一致（boottime/monotonic）：
    // 首样本候选 pts 在合理范围内按共同起点对齐音画，否则以首帧
    // 到达时刻为锚点按编码器 pts 差递增，保证单调。
    private var anchorEncoderPtsUs = -1L
    private var anchorOutPtsUs = 0L
    private var lastOutPtsUs = -1L

    init {
        val enc = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_AVC)
        var surf: Surface? = null
        try {
            fun format(strict: Boolean) =
                MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height).apply {
                    setInteger(MediaFormat.KEY_COLOR_FORMAT,
                        MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface)
                    setInteger(MediaFormat.KEY_BIT_RATE, bitrate)
                    setInteger(MediaFormat.KEY_FRAME_RATE, fps)
                    setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, iFrameIntervalSec)
                    if (maxFpsToEncoder > 0) {
                        setInteger(MediaFormat.KEY_MAX_FPS_TO_ENCODER, maxFpsToEncoder)
                    }
                    if (repeatPreviousUs > 0) {
                        setLong(MediaFormat.KEY_REPEAT_PREVIOUS_FRAME_AFTER, repeatPreviousUs)
                    }
                    if (strict) {
                        setInteger(MediaFormat.KEY_PROFILE,
                            MediaCodecInfo.CodecProfileLevel.AVCProfileBaseline)
                        setInteger(MediaFormat.KEY_BITRATE_MODE,
                            MediaCodecInfo.EncoderCapabilities.BITRATE_MODE_CBR)
                        setInteger(MediaFormat.KEY_PRIORITY, 0)
                        if (Build.VERSION.SDK_INT >= 29) {
                            setInteger(MediaFormat.KEY_MAX_B_FRAMES, 0)
                        }
                        if (Build.VERSION.SDK_INT >= 30) {
                            setInteger(MediaFormat.KEY_LOW_LATENCY, 1)
                        }
                    }
                }
            try {
                enc.configure(format(strict = true), null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            } catch (e: Exception) {
                Diag.log("[录屏] H.264 低延迟配置被拒绝（${e.message}），降级基础配置")
                enc.reset()
                enc.configure(format(strict = false), null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            }
            surf = enc.createInputSurface()
            enc.start()
        } catch (e: Exception) {
            try { surf?.release() } catch (_: Exception) {}
            try { enc.release() } catch (_: Exception) {}
            throw e
        }
        codec = enc
        surface = surf
    }

    fun start() {
        drainThread = thread(name = "bbcast-screenrecord-h264") { drainLoop() }
    }

    /** 停输入并 flush：发 EOS、等排空（含尾帧）后释放编码器。 */
    fun stopAndFlush() {
        if (!stopped.compareAndSet(false, true)) return
        try { codec.signalEndOfInputStream() } catch (_: Exception) {}
        drainThread?.join(6000)
        if (drainThread?.isAlive == true) {
            codecError = "H.264 编码器 flush 超时"
            Diag.log("[录屏] $codecError，强制停止")
            forceStop = true
            drainThread?.join(1000)
        }
        drainThread = null
        try { codec.stop() } catch (_: Exception) {}
        try { codec.release() } catch (_: Exception) {}
        try { surface.release() } catch (_: Exception) {}
        if (framesSent == 0L && codecError == null && sender.error == null) {
            codecError = "录屏无视频帧（采集未产生数据）"
        }
        Diag.log("[录屏] H.264 编码停止（发送 $framesSent 帧）")
    }

    private fun drainLoop() {
        val info = MediaCodec.BufferInfo()
        var eos = false
        while (!eos && !forceStop) {
            try {
                val idx = codec.dequeueOutputBuffer(info, 10_000)
                when {
                    idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> {
                        val of = codec.outputFormat
                        val csd0 = of.getByteBuffer("csd-0")?.let { b ->
                            ByteArray(b.remaining()).also { b.get(it) }
                        }
                        val csd1 = of.getByteBuffer("csd-1")?.let { b ->
                            ByteArray(b.remaining()).also { b.get(it) }
                        }
                        sendConfig(ScreenRecordFrame.annexBConfig(csd0, csd1))
                    }
                    idx >= 0 -> {
                        val buf = codec.getOutputBuffer(idx)
                        if (buf != null && info.size > 0) {
                            buf.position(info.offset)
                            buf.limit(info.offset + info.size)
                            val bytes = ByteArray(info.size)
                            buf.get(bytes)
                            if (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG != 0) {
                                sendConfig(ScreenRecordFrame.annexB(bytes))
                            } else {
                                val key = info.flags and MediaCodec.BUFFER_FLAG_KEY_FRAME != 0
                                val frame = ScreenRecordFrame.build(
                                    track = ScreenRecordFrame.TRACK_H264,
                                    flags = if (key) ScreenRecordFrame.FLAG_KEY else 0,
                                    channels = 0,
                                    ptsUs = rebasePts(info.presentationTimeUs),
                                    width = width, height = height,
                                    sampleRate = 0,
                                    durationUs = frameDurationUs,
                                    payload = ScreenRecordFrame.annexB(bytes),
                                )
                                if (configSent) sender.send(frame) else pendingSamples.add(frame)
                            }
                        }
                        if (info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM != 0) eos = true
                        codec.releaseOutputBuffer(idx, false)
                    }
                }
            } catch (e: Exception) {
                if (!forceStop) {
                    codecError = "H.264 编码异常：${e.javaClass.simpleName}: ${e.message}"
                    Diag.log("[录屏] $codecError")
                }
                break
            }
        }
        if (!configSent && pendingSamples.isNotEmpty() && codecError == null) {
            codecError = "H.264 编码器未输出 SPS/PPS 配置，样本无法封装"
            Diag.log("[录屏] $codecError（丢弃 ${pendingSamples.size} 帧）")
        }
        pendingSamples.clear()
    }

    private fun sendConfig(annexB: ByteArray) {
        if (configSent || annexB.isEmpty()) return
        configSent = true
        sender.send(ScreenRecordFrame.build(
            track = ScreenRecordFrame.TRACK_H264,
            flags = ScreenRecordFrame.FLAG_CONFIG,
            channels = 0, ptsUs = 0,
            width = width, height = height,
            sampleRate = 0, durationUs = 0,
            payload = annexB,
        ))
        while (pendingSamples.isNotEmpty()) sender.send(pendingSamples.removeFirst())
    }

    private fun rebasePts(encoderPtsUs: Long): Long {
        if (anchorEncoderPtsUs < 0) {
            anchorEncoderPtsUs = encoderPtsUs
            val candidate = encoderPtsUs - startNanoUs
            val nowElapsed = elapsedUs(startNanoUs)
            anchorOutPtsUs = if (candidate in -2_000_000..nowElapsed + 2_000_000) {
                maxOf(0L, candidate)
            } else {
                maxOf(0L, nowElapsed - frameDurationUs)
            }
        }
        var out = anchorOutPtsUs + (encoderPtsUs - anchorEncoderPtsUs)
        if (out <= lastOutPtsUs) out = lastOutPtsUs + 1000
        lastOutPtsUs = out
        return out
    }
}

/**
 * 实时 AAC 编码上传（MP4 声音）：PCM 来源按所选声音档
 * （shell 整机输出 / 屏幕录制内录，见 [PcmCaptureFactory]），
 * 配置帧 AudioSpecificConfig 先于 raw AAC 样本。
 * 编码在采集线程喂入，stop 停采集后 EOS flush 尾帧再返回。
 */
internal class RealtimeAacEncoder(
    ctx: Context,
    source: ScreenRecordPolicy.AudioSource,
    private val startNanoUs: Long,
    sink: ScreenRecordFrameSink,
) {
    private val sender = StreamSender(sink)
    private val capture = PcmCaptureFactory.open(ctx, source)
    val sampleRate: Int = capture.sampleRate
    val error: String? get() = sender.error ?: codecError ?: capture.error
    val framesSent: Long get() = sender.framesSent

    private val codec: MediaCodec
    @Volatile private var codecError: String? = null
    @Volatile private var peak = 0
    private val stopped = AtomicBoolean(false)
    private val released = AtomicBoolean(false)
    private var configSent = false
    private val pendingSamples = ArrayDeque<ByteArray>()
    private var offsetUs = 0L
    private var samplesFed = 0L

    init {
        var enc: MediaCodec? = null
        try {
            val format = MediaFormat.createAudioFormat(
                MediaFormat.MIMETYPE_AUDIO_AAC, sampleRate, 1).apply {
                setInteger(MediaFormat.KEY_AAC_PROFILE,
                    MediaCodecInfo.CodecProfileLevel.AACObjectLC)
                setInteger(MediaFormat.KEY_BIT_RATE, 128_000)
                setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, 16384)
            }
            enc = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_AUDIO_AAC)
            enc.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            enc.start()
            codec = enc
        } catch (e: Exception) {
            try { enc?.release() } catch (_: Exception) {}
            try { capture.stop() } catch (_: Exception) {}
            throw IllegalStateException(
                "AAC 编码器初始化失败：${e.javaClass.simpleName}: ${e.message}")
        }
    }

    fun start() {
        offsetUs = elapsedUs(startNanoUs)
        capture.start { pcm, n ->
            updatePeak(pcm, n)
            try {
                feed(pcm, n)
                drain(endOfStream = false)
            } catch (e: Exception) {
                if (codecError == null) {
                    codecError = "AAC 编码异常：${e.javaClass.simpleName}: ${e.message}"
                    Diag.log("[录屏] $codecError")
                }
            }
        }
        Diag.log("[录屏] 实时 AAC 已启动（${capture.label}，${sampleRate}Hz）")
    }

    /** 停采集并 flush 编码器（含尾帧）后返回。 */
    fun stopAndFlush() {
        if (!stopped.compareAndSet(false, true)) return
        capture.stop() // 返回后采集线程不再喂编码器，可安全 EOS
        try {
            queueEndOfStream(offsetUs + samplesFed * 1_000_000L / sampleRate)
            drain(endOfStream = true)
        } catch (e: Exception) {
            if (codecError == null) {
                codecError = "AAC 编码异常：${e.javaClass.simpleName}: ${e.message}"
                Diag.log("[录屏] $codecError")
            }
        } finally {
            releaseOnce()
            if (!configSent && pendingSamples.isNotEmpty() && codecError == null) {
                codecError = "AAC 编码器未输出 AudioSpecificConfig，样本无法封装"
                Diag.log("[录屏] $codecError（丢弃 ${pendingSamples.size} 帧）")
            }
            pendingSamples.clear()
        }
        Diag.log("[录屏] 实时 AAC 停止（${capture.label}，发送 $framesSent 帧，peak=$peak）" +
            if (peak == 0) "，全程静音" else "")
    }

    private fun releaseOnce() {
        if (!released.compareAndSet(false, true)) return
        try { codec.stop() } catch (_: Exception) {}
        try { codec.release() } catch (_: Exception) {}
    }

    /** PCM 分块喂入（不超编码器输入缓冲），pts 按已喂采样数推进不漂移。 */
    private fun feed(pcm: ByteArray, n: Int) {
        var off = 0
        while (off < n) {
            val ptsUs = offsetUs + samplesFed * 1_000_000L / sampleRate
            val idx = codec.dequeueInputBuffer(10_000)
            if (idx < 0) {
                // 编码器忙丢弃本块，采样计数仍推进，pts 留空隙不漂移。
                samplesFed += (n - off) / 2
                return
            }
            val input = codec.getInputBuffer(idx)
            if (input == null) {
                samplesFed += (n - off) / 2
                return
            }
            input.clear()
            val size = minOf(n - off, input.capacity())
            input.put(pcm, off, size)
            codec.queueInputBuffer(idx, 0, size, ptsUs, 0)
            samplesFed += size / 2
            off += size
        }
    }

    private fun queueEndOfStream(ptsUs: Long) {
        val deadline = System.currentTimeMillis() + 2000
        while (System.currentTimeMillis() < deadline) {
            val idx = codec.dequeueInputBuffer(100_000)
            if (idx >= 0) {
                codec.queueInputBuffer(
                    idx, 0, 0, ptsUs, MediaCodec.BUFFER_FLAG_END_OF_STREAM)
                return
            }
            drain(endOfStream = false)
        }
        if (codecError == null) codecError = "AAC 编码器 EOS 入队超时"
    }

    private fun drain(endOfStream: Boolean) {
        val info = MediaCodec.BufferInfo()
        val deadline = System.currentTimeMillis() + 3000
        while (true) {
            val idx = codec.dequeueOutputBuffer(info, if (endOfStream) 100_000 else 0)
            when {
                idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> {
                    val csd0 = codec.outputFormat.getByteBuffer("csd-0")?.let { b ->
                        ByteArray(b.remaining()).also { b.get(it) }
                    }
                    if (csd0 != null) sendConfig(csd0)
                }
                idx >= 0 -> {
                    val out = codec.getOutputBuffer(idx)
                    if (out != null && info.size > 0) {
                        out.position(info.offset)
                        out.limit(info.offset + info.size)
                        val bytes = ByteArray(info.size)
                        out.get(bytes)
                        if (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG != 0) {
                            sendConfig(bytes)
                        } else {
                            val frame = ScreenRecordFrame.build(
                                track = ScreenRecordFrame.TRACK_AAC,
                                flags = ScreenRecordFrame.FLAG_KEY,
                                channels = 1,
                                ptsUs = maxOf(0L, info.presentationTimeUs),
                                width = 0, height = 0,
                                sampleRate = sampleRate,
                                durationUs = 1024L * 1_000_000L / sampleRate,
                                payload = bytes,
                            )
                            if (configSent) sender.send(frame) else pendingSamples.add(frame)
                        }
                    }
                    val eos = info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM != 0
                    codec.releaseOutputBuffer(idx, false)
                    if (eos) return
                }
                else -> {
                    if (!endOfStream) return
                    if (System.currentTimeMillis() > deadline) {
                        if (codecError == null) codecError = "AAC 编码器 flush 排空超时"
                        return
                    }
                }
            }
        }
    }

    private fun sendConfig(asc: ByteArray) {
        if (configSent || asc.isEmpty()) return
        configSent = true
        sender.send(ScreenRecordFrame.build(
            track = ScreenRecordFrame.TRACK_AAC,
            flags = ScreenRecordFrame.FLAG_CONFIG,
            channels = 1, ptsUs = 0,
            width = 0, height = 0,
            sampleRate = sampleRate, durationUs = 0,
            payload = asc,
        ))
        while (pendingSamples.isNotEmpty()) sender.send(pendingSamples.removeFirst())
    }

    private fun updatePeak(buf: ByteArray, n: Int) {
        var i = 0
        while (i + 1 < n) {
            val v = ((buf[i + 1].toInt() shl 8) or (buf[i].toInt() and 0xFF))
                .toShort().toInt()
            val a = if (v < 0) -v else v
            if (a > peak) peak = a
            i += 2
        }
    }
}

/**
 * 服务端 GIF JPEG 帧发送：每帧 duration 为到下一帧的实际间隔，
 * 因此押后一帧发送；stop 时 flush 末帧（时长取上一间隔）。
 */
internal class JpegFrameSender(
    private val width: Int,
    private val height: Int,
    private val defaultDurationUs: Long,
    private val startNanoUs: Long,
    sink: ScreenRecordFrameSink,
) {
    private val sender = StreamSender(sink)
    val error: String? get() = sender.error
    val framesSent: Long get() = sender.framesSent

    private var pendingJpeg: ByteArray? = null
    private var pendingPtsUs = 0L
    private var lastDurationUs = defaultDurationUs
    private var offered = 0L

    @Synchronized
    fun offer(jpeg: ByteArray, ptsUs: Long = elapsedUs(startNanoUs)) {
        val pts = maxOf(ptsUs, if (offered == 0L) 0L else pendingPtsUs + 1000)
        pendingJpeg?.let { prev ->
            lastDurationUs = (pts - pendingPtsUs).coerceIn(10_000L, 10_000_000L)
            sendFrame(prev, pendingPtsUs, lastDurationUs)
        }
        pendingJpeg = jpeg
        pendingPtsUs = pts
        offered++
    }

    @Synchronized
    fun flush() {
        pendingJpeg?.let { sendFrame(it, pendingPtsUs, lastDurationUs) }
        pendingJpeg = null
    }

    private fun sendFrame(jpeg: ByteArray, ptsUs: Long, durationUs: Long) {
        sender.send(ScreenRecordFrame.build(
            track = ScreenRecordFrame.TRACK_JPEG,
            flags = ScreenRecordFrame.FLAG_KEY,
            channels = 0, ptsUs = ptsUs,
            width = width, height = height,
            sampleRate = 0, durationUs = durationUs,
            payload = jpeg,
        ))
    }
}
