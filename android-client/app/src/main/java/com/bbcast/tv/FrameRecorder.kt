package com.bbcast.tv

import android.content.Context
import android.media.AudioRecord
import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaFormat
import android.media.MediaMuxer
import android.os.SystemClock
import java.io.File
import java.nio.ByteBuffer
import kotlin.concurrent.thread

/**
 * 从预览 NV21 帧直接编码录像（MediaCodec AVC + 可选 AAC 音频 + MediaMuxer）。
 * 不走 MediaRecorder Surface 双流：部分 HAL/模拟器双流时给录像面喂空帧（绿幕），
 * 预览帧编码保证录到的就是预览看到的真实画面，且录像期间预览不中断。
 */
class FrameRecorder(
    private val ctx: Context,
    private val file: File,
    private val width: Int,
    private val height: Int,
    withAudio: Boolean,
) {
    // 麦克风打开失败（全源静音等）时降为纯视频，不让 muxer 等不到音轨整段作废
    private var withAudio = withAudio
    private var micRecord: AudioRecord? = null
    private var micSampleRate = 44100
    @Volatile private var running = false
    private var videoCodec: MediaCodec? = null
    private var audioCodec: MediaCodec? = null
    private var muxer: MediaMuxer? = null
    private var videoTrack = -1
    private var audioTrack = -1
    private var muxerStarted = false
    private val muxerLock = Any()
    private var startPtsUs = 0L
    @Volatile var framesWritten = 0L
        private set

    fun start() {
        if (withAudio) {
            // 麦克风直接由系统处理：VOICE_COMMUNICATION 首选、静音逐源回退
            // （MicCapture 实测选源并记诊断日志采用音源）；先打开拿到实际
            // 采样率再配 AAC 编码器，避免采样率不一致变速变调。
            val (opened, reason) = MicCapture.open(ctx, "相机录像")
            if (opened == null) {
                Diag.log("[相机录像] 麦克风不可用（$reason），纯视频录像")
                withAudio = false
            } else {
                micRecord = opened.record
                micSampleRate = opened.sampleRate
            }
        }
        try {
            val vFormat = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height).apply {
                setInteger(MediaFormat.KEY_COLOR_FORMAT, MediaCodecInfo.CodecCapabilities.COLOR_FormatYUV420SemiPlanar)
                setInteger(MediaFormat.KEY_BIT_RATE, 2_500_000)
                setInteger(MediaFormat.KEY_FRAME_RATE, 15)
                setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, 2)
            }
            videoCodec = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_AVC)
            videoCodec!!.configure(vFormat, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            videoCodec!!.start()
            if (withAudio) {
                val aFormat = MediaFormat.createAudioFormat(MediaFormat.MIMETYPE_AUDIO_AAC, micSampleRate, 1).apply {
                    setInteger(MediaFormat.KEY_AAC_PROFILE, MediaCodecInfo.CodecProfileLevel.AACObjectLC)
                    setInteger(MediaFormat.KEY_BIT_RATE, 96_000)
                    setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, 16384)
                }
                audioCodec = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_AUDIO_AAC)
                audioCodec!!.configure(aFormat, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
                audioCodec!!.start()
            }
            muxer = MediaMuxer(file.absolutePath, MediaMuxer.OutputFormat.MUXER_OUTPUT_MPEG_4)
        } catch (e: Exception) {
            // 任一步失败释放已创建的编码器/muxer：调用方拿到异常不会再调 stop()，
            // 不释放就泄漏硬件编码器实例
            try { muxer?.release() } catch (_: Exception) {}
            try { videoCodec?.release() } catch (_: Exception) {}
            try { audioCodec?.release() } catch (_: Exception) {}
            muxer = null; videoCodec = null; audioCodec = null
            try { micRecord?.stop() } catch (_: Exception) {}
            try { micRecord?.release() } catch (_: Exception) {}
            micRecord = null
            throw e
        }
        running = true
        startPtsUs = SystemClock.elapsedRealtime() * 1000
        thread(name = "bbcast-rec-video") { drainVideo() }
        thread(name = "bbcast-rec-feed") { feedVideo() }
        if (withAudio) thread(name = "bbcast-rec-audio") { recordAudio() }
    }

    private val frameQueue = java.util.concurrent.ArrayBlockingQueue<ByteArray>(2)

    /** 喂一帧 NV21：只入队不阻塞相机回调线程，转换/编码在独立线程做，避免抢音频 CPU */
    fun offerFrame(nv21: ByteArray) {
        if (!running) return
        if (!frameQueue.offer(nv21)) {
            frameQueue.poll() // 满则丢最旧帧，保实时
            frameQueue.offer(nv21)
        }
    }

    private fun feedVideo() {
        while (running || frameQueue.isNotEmpty()) {
            val nv21 = try { frameQueue.poll(100, java.util.concurrent.TimeUnit.MILLISECONDS) } catch (_: Exception) { null } ?: continue
            encodeFrame(nv21)
        }
    }

    private fun encodeFrame(nv21: ByteArray) {
        val codec = videoCodec ?: return
        if (!running && frameQueue.isNotEmpty()) { /* 停止后仍排空队列帧 */ }
        val idx = try { codec.dequeueInputBuffer(0) } catch (_: Exception) { -1 }
        if (idx < 0) return
        val buf = codec.getInputBuffer(idx) ?: return
        buf.clear()
        val ySize = width * height
        if (nv21.size < ySize * 3 / 2) { codec.queueInputBuffer(idx, 0, 0, 0, 0); return }
        buf.put(nv21, 0, ySize)
        // NV21 的 VU 交织 -> NV12 的 UV 交织
        var i = ySize
        while (i + 1 < nv21.size) {
            buf.put(nv21[i + 1]); buf.put(nv21[i]); i += 2
        }
        val pts = SystemClock.elapsedRealtime() * 1000 - startPtsUs
        try { codec.queueInputBuffer(idx, 0, ySize * 3 / 2, pts, 0) } catch (_: Exception) {}
    }

    private fun recordAudio() {
        // 音频线程最高优先级 + 大缓冲 + 独立排空线程，避免读/编码互相阻塞丢帧导致断断续续
        try { android.os.Process.setThreadPriority(android.os.Process.THREAD_PRIORITY_URGENT_AUDIO) } catch (_: Exception) {}
        // start() 已用 MicCapture 打开（VOICE_COMMUNICATION 系统处理优先、
        // 静音回退）并进入 RECORDING，这里直接读。
        val rec = micRecord
        if (rec == null || rec.state != AudioRecord.STATE_INITIALIZED) {
            try { rec?.release() } catch (_: Exception) {}
            drainAudio()
            return
        }
        thread(name = "bbcast-rec-audio-drain") { drainAudio() }
        val pcm = ByteArray(2048)
        var samplesSent = 0L // 采样计数算 PTS，连续无抖动，不用墙钟
        try {
            while (running) {
                val n = rec.read(pcm, 0, pcm.size)
                if (n <= 0) continue
                val codec = audioCodec ?: break
                // 阻塞等编码输入缓冲，绝不丢 PCM（丢一包就是一处断音）
                var idx = -1
                while (running && idx < 0) {
                    idx = try { codec.dequeueInputBuffer(50_000) } catch (_: Exception) { -1 }
                }
                if (idx < 0) break
                val buf = codec.getInputBuffer(idx)
                if (buf != null) {
                    buf.clear(); buf.put(pcm, 0, n)
                    val pts = samplesSent * 1_000_000L / micSampleRate
                    try { codec.queueInputBuffer(idx, 0, n, pts, 0) } catch (_: Exception) {}
                    samplesSent += n / 2
                }
            }
        } catch (_: Exception) {
        } finally {
            try { rec.stop() } catch (_: Exception) {}
            try { rec.release() } catch (_: Exception) {}
            try {
                val codec = audioCodec
                if (codec != null) {
                    val idx = codec.dequeueInputBuffer(100_000)
                    if (idx >= 0) codec.queueInputBuffer(idx, 0, 0,
                        samplesSent * 1_000_000L / micSampleRate,
                        MediaCodec.BUFFER_FLAG_END_OF_STREAM)
                }
            } catch (_: Exception) {}
        }
    }

    private fun drainAudio() {
        while (true) { if (!drainAudioOnce()) break }
    }

    private fun drainAudioOnce(): Boolean {
        val codec = audioCodec ?: return false
        val info = MediaCodec.BufferInfo()
        val idx = try { codec.dequeueOutputBuffer(info, 10_000) } catch (_: Exception) { return false }
        when {
            idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> {
                synchronized(muxerLock) {
                    audioTrack = muxer?.addTrack(codec.outputFormat) ?: -1
                    maybeStartMuxer()
                }
                return true
            }
            idx >= 0 -> {
                val buf = codec.getOutputBuffer(idx)
                if (buf != null && info.size > 0 && (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0) {
                    writeSample(audioTrack, buf, info)
                }
                try { codec.releaseOutputBuffer(idx, false) } catch (_: Exception) {}
                return (info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM) == 0
            }
            else -> return running
        }
    }

    private fun drainVideo() {
        val codec = videoCodec ?: return
        val info = MediaCodec.BufferInfo()
        while (true) {
            val idx = try { codec.dequeueOutputBuffer(info, 10_000) } catch (_: Exception) { break }
            when {
                idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> {
                    synchronized(muxerLock) {
                        videoTrack = muxer?.addTrack(codec.outputFormat) ?: -1
                        maybeStartMuxer()
                    }
                }
                idx >= 0 -> {
                    val buf = codec.getOutputBuffer(idx)
                    if (buf != null && info.size > 0 && (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0) {
                        if (writeSample(videoTrack, buf, info)) framesWritten++
                    }
                    try { codec.releaseOutputBuffer(idx, false) } catch (_: Exception) {}
                    if ((info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM) != 0) break
                }
                else -> if (!running && framesWritten > 0) {
                    // 停止后等 EOS；超时兜底退出
                    if (SystemClock.elapsedRealtime() * 1000 - startPtsUs > 0 && eosSentAt > 0 &&
                        SystemClock.elapsedRealtime() - eosSentAt > 3000) break
                }
            }
        }
    }

    @Volatile private var eosSentAt = 0L

    private fun maybeStartMuxer() {
        if (muxerStarted) return
        if (videoTrack < 0) return
        if (withAudio && audioTrack < 0) return
        muxer?.start()
        muxerStarted = true
    }

    private fun writeSample(track: Int, buf: ByteBuffer, info: MediaCodec.BufferInfo): Boolean {
        if (track < 0) return false
        synchronized(muxerLock) {
            if (!muxerStarted) return false
            buf.position(info.offset)
            buf.limit(info.offset + info.size)
            return try {
                muxer?.writeSampleData(track, buf, info)
                true
            } catch (_: Exception) { false }
        }
    }

    /** 停止并收尾，返回是否生成有效文件 */
    fun stop(): Boolean {
        running = false
        // 视频 EOS
        try {
            val codec = videoCodec
            if (codec != null) {
                val idx = codec.dequeueInputBuffer(100_000)
                if (idx >= 0) codec.queueInputBuffer(idx, 0, 0,
                    SystemClock.elapsedRealtime() * 1000 - startPtsUs,
                    MediaCodec.BUFFER_FLAG_END_OF_STREAM)
            }
        } catch (_: Exception) {}
        eosSentAt = SystemClock.elapsedRealtime()
        SystemClock.sleep(600)
        var ok = framesWritten > 0
        synchronized(muxerLock) {
            try { if (muxerStarted) muxer?.stop() } catch (_: Exception) { ok = false }
            try { muxer?.release() } catch (_: Exception) {}
            muxer = null; muxerStarted = false
        }
        try { videoCodec?.stop() } catch (_: Exception) {}
        try { videoCodec?.release() } catch (_: Exception) {}
        try { audioCodec?.stop() } catch (_: Exception) {}
        try { audioCodec?.release() } catch (_: Exception) {}
        videoCodec = null; audioCodec = null
        return ok && file.isFile && file.length() > 0
    }
}
