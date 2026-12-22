package com.bbcast.tv.screenrecord

import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaExtractor
import android.media.MediaFormat
import android.media.MediaMuxer
import com.bbcast.tv.Diag
import java.io.File
import java.io.FileInputStream
import java.nio.ByteBuffer

/**
 * 把声音侧车 PCM 编 AAC 混入无声 MP4：视频轨样本原样复制（不重编码），
 * 音频轨 MediaCodec AAC-LC，两轨按 PTS 交织写入新 MP4。
 */
object Mp4AudioMuxer {

    fun mux(videoFile: File, pcmFile: File, sampleRate: Int, outFile: File) {
        val extractor = MediaExtractor()
        var muxer: MediaMuxer? = null
        var encoder: MediaCodec? = null
        try {
            try {
                extractor.setDataSource(videoFile.absolutePath)
            } catch (e: Exception) {
                throw IllegalStateException(
                    "录屏 MP4 无法打开混音（${videoFile.length()} 字节，" +
                        "文件未收尾或无权读取）：${e.message}")
            }
            var videoTrack = -1
            var videoFormat: MediaFormat? = null
            for (i in 0 until extractor.trackCount) {
                val f = extractor.getTrackFormat(i)
                if (f.getString(MediaFormat.KEY_MIME)?.startsWith("video/") == true) {
                    videoTrack = i
                    videoFormat = f
                    break
                }
            }
            if (videoTrack < 0 || videoFormat == null) {
                throw IllegalStateException("录屏 MP4 无视频轨，无法混入声音")
            }
            extractor.selectTrack(videoTrack)

            val audioFormat = MediaFormat.createAudioFormat(
                MediaFormat.MIMETYPE_AUDIO_AAC, sampleRate, 1).apply {
                setInteger(MediaFormat.KEY_AAC_PROFILE,
                    MediaCodecInfo.CodecProfileLevel.AACObjectLC)
                setInteger(MediaFormat.KEY_BIT_RATE, 128_000)
                setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, 64 * 1024)
            }
            encoder = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_AUDIO_AAC)
            encoder.configure(audioFormat, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
            encoder.start()

            muxer = MediaMuxer(outFile.absolutePath, MediaMuxer.OutputFormat.MUXER_OUTPUT_MPEG_4)
            val muxVideo = muxer.addTrack(videoFormat)
            var muxAudio = -1
            var muxerStarted = false

            val pcm = FileInputStream(pcmFile)
            var pcmPtsUs = 0L
            var inputDone = false
            var outputDone = false
            // 待写音频样本队列（PTS 递增）：与视频样本按 PTS 交织。
            data class AudioSample(val data: ByteArray, val ptsUs: Long, val flags: Int)
            val audioQueue = ArrayDeque<AudioSample>()
            val info = MediaCodec.BufferInfo()
            val videoBuf = ByteBuffer.allocate(2 * 1024 * 1024)
            var videoDone = false
            var videoPtsUs = extractor.sampleTime

            fun drainEncoder(block: Boolean) {
                while (!outputDone) {
                    val idx = encoder.dequeueOutputBuffer(info, if (block) 10_000 else 0)
                    when {
                        idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> {
                            if (muxAudio < 0) {
                                muxAudio = muxer.addTrack(encoder.outputFormat)
                                muxer.start()
                                muxerStarted = true
                            }
                        }
                        idx >= 0 -> {
                            val buf = encoder.getOutputBuffer(idx)
                            if (buf != null && info.size > 0 &&
                                info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG == 0) {
                                val bytes = ByteArray(info.size)
                                buf.position(info.offset)
                                buf.limit(info.offset + info.size)
                                buf.get(bytes)
                                audioQueue.addLast(AudioSample(bytes, info.presentationTimeUs, info.flags))
                            }
                            if (info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM != 0) outputDone = true
                            encoder.releaseOutputBuffer(idx, false)
                            if (!block) return
                        }
                        else -> return
                    }
                }
            }

            fun feedEncoder() {
                if (inputDone) return
                val idx = encoder.dequeueInputBuffer(10_000)
                if (idx < 0) return
                val buf = encoder.getInputBuffer(idx) ?: return
                buf.clear()
                val chunk = ByteArray(minOf(buf.capacity(), 8192))
                val n = pcm.read(chunk)
                if (n < 0) {
                    encoder.queueInputBuffer(idx, 0, 0, pcmPtsUs,
                        MediaCodec.BUFFER_FLAG_END_OF_STREAM)
                    inputDone = true
                } else {
                    buf.put(chunk, 0, n)
                    encoder.queueInputBuffer(idx, 0, n, pcmPtsUs, 0)
                    // PCM16 单声道：每样本 2 字节
                    pcmPtsUs += n * 1_000_000L / (sampleRate * 2L)
                }
            }

            // 先喂出编码器格式变更，muxer 才能 start。
            while (!muxerStarted) {
                feedEncoder()
                drainEncoder(block = true)
                if (outputDone && !muxerStarted) throw IllegalStateException("AAC 编码器无输出格式")
            }

            while (!videoDone || !outputDone || audioQueue.isNotEmpty()) {
                if (!inputDone) feedEncoder()
                drainEncoder(block = false)
                val nextAudioPts = audioQueue.firstOrNull()?.ptsUs
                val writeVideo = !videoDone &&
                    (nextAudioPts == null || videoPtsUs <= nextAudioPts)
                if (writeVideo) {
                    videoBuf.clear()
                    val size = extractor.readSampleData(videoBuf, 0)
                    if (size < 0) {
                        videoDone = true
                    } else {
                        val vInfo = MediaCodec.BufferInfo().apply {
                            offset = 0
                            this.size = size
                            presentationTimeUs = extractor.sampleTime
                            flags = if (extractor.sampleFlags and MediaExtractor.SAMPLE_FLAG_SYNC != 0)
                                MediaCodec.BUFFER_FLAG_KEY_FRAME else 0
                        }
                        muxer.writeSampleData(muxVideo, videoBuf, vInfo)
                        extractor.advance()
                        videoPtsUs = extractor.sampleTime
                        if (videoPtsUs < 0) videoDone = true
                    }
                } else if (audioQueue.isNotEmpty()) {
                    val s = audioQueue.removeFirst()
                    val aInfo = MediaCodec.BufferInfo().apply {
                        offset = 0
                        size = s.data.size
                        presentationTimeUs = s.ptsUs
                        flags = s.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM.inv()
                    }
                    muxer.writeSampleData(muxAudio, ByteBuffer.wrap(s.data), aInfo)
                } else if (!outputDone) {
                    drainEncoder(block = true)
                }
            }
            pcm.close()
            Diag.log("[录屏] 声音已混入 MP4（${outFile.length()} 字节）")
        } finally {
            try { encoder?.stop() } catch (_: Exception) {}
            try { encoder?.release() } catch (_: Exception) {}
            try { muxer?.stop() } catch (_: Exception) {}
            try { muxer?.release() } catch (_: Exception) {}
            extractor.release()
        }
    }
}
