// SPDX-FileCopyrightText: 2026 ybblab
// SPDX-License-Identifier: Apache-2.0

package com.bbcast.tv.virtual;

import java.io.ByteArrayOutputStream;
import java.util.Arrays;

/**
 * Rewrites H.264 SPS VUI parameters to set {@code max_num_reorder_frames = 0}.
 * Without this flag, Apple WebKit's WebCodecs VideoDecoder (VideoToolbox) buffers up to 5 frames
 * before outputting the first picture, causing static screens to stay stuck waiting.
 */
public final class H264SpsPatcher {
    private H264SpsPatcher() {}

    public static byte[] patchAnnexB(byte[] annexB) {
        if (annexB == null || annexB.length < 5) return annexB;
        int firstStart = findStartCode(annexB, 0);
        if (firstStart < 0) return annexB;

        ByteArrayOutputStream out = new ByteArrayOutputStream(annexB.length + 16);
        boolean modified = false;
        int pos = firstStart;
        if (firstStart > 0) out.write(annexB, 0, firstStart);

        while (pos >= 0 && pos < annexB.length) {
            int prefixLen = startCodeLen(annexB, pos);
            int nalStart = pos + prefixLen;
            int nextStart = findStartCode(annexB, nalStart);
            int nalEnd = nextStart >= 0 ? nextStart : annexB.length;

            if (nalStart < nalEnd && (annexB[nalStart] & 0x1F) == 7) {
                byte[] origNal = Arrays.copyOfRange(annexB, nalStart, nalEnd);
                byte[] patched = patchSpsNal(origNal);
                out.write(annexB, pos, prefixLen);
                out.write(patched, 0, patched.length);
                if (!Arrays.equals(origNal, patched)) modified = true;
            } else {
                out.write(annexB, pos, nalEnd - pos);
            }
            pos = nextStart;
        }
        return modified ? out.toByteArray() : annexB;
    }

    public static byte[] patchSpsNal(byte[] nal) {
        if (nal == null || nal.length < 4 || (nal[0] & 0x1F) != 7) return nal;
        try {
            byte[] rbsp = removeEmulationPrevention(nal);
            BitReader reader = new BitReader(rbsp);
            int rbspDataBits = stripTrailingBitsCount(rbsp);
            if (rbspDataBits <= 32) return nal;

            reader.readBits(8); // nal header
            int profileIdc = reader.readBits(8);
            reader.readBits(8); // constraint flags
            reader.readBits(8); // level_idc
            reader.readUe(); // seq_parameter_set_id

            if (isHighProfile(profileIdc)) {
                int chromaFormatIdc = reader.readUe();
                if (chromaFormatIdc == 3) reader.readBits(1);
                reader.readUe(); // bit_depth_luma_minus8
                reader.readUe(); // bit_depth_chroma_minus8
                reader.readBits(1); // qpprime_y_zero_transform_bypass_flag
                if (reader.readBits(1) == 1) {
                    int count = chromaFormatIdc != 3 ? 8 : 12;
                    for (int i = 0; i < count; i++) {
                        if (reader.readBits(1) == 1) {
                            skipScalingList(reader, i < 6 ? 16 : 64);
                        }
                    }
                }
            }

            reader.readUe(); // log2_max_frame_num_minus4
            int pocType = reader.readUe();
            if (pocType == 0) {
                reader.readUe(); // log2_max_pic_order_cnt_lsb_minus4
            } else if (pocType == 1) {
                reader.readBits(1);
                reader.readSe();
                reader.readSe();
                int numRefFramesInPocCycle = reader.readUe();
                for (int i = 0; i < numRefFramesInPocCycle; i++) reader.readSe();
            }

            int maxNumRefFrames = reader.readUe();
            reader.readBits(1); // gaps_in_frame_num_value_allowed_flag
            reader.readUe(); // pic_width_in_mbs_minus1
            reader.readUe(); // pic_height_in_map_units_minus1
            int frameMbsOnly = reader.readBits(1);
            if (frameMbsOnly == 0) reader.readBits(1);
            reader.readBits(1); // direct_8x8_inference_flag
            if (reader.readBits(1) == 1) {
                reader.readUe();
                reader.readUe();
                reader.readUe();
                reader.readUe();
            }

            int vuiFlagPos = reader.bitPos();
            if (vuiFlagPos >= rbspDataBits) return nal;
            int vuiPresent = reader.readBits(1);
            int minDecBuffering = Math.max(1, maxNumRefFrames);

            BitWriter outBits = new BitWriter();
            if (vuiPresent == 0) {
                copyBits(rbsp, 0, vuiFlagPos, outBits);
                outBits.writeBit(1); // vui_parameters_present_flag = 1
                outBits.writeBits(0, 8); // aspect, overscan, video_sig, chroma_loc, timing, nal_hrd, vcl_hrd, pic_struct = 0
                outBits.writeBit(1); // bitstream_restriction_flag = 1
                writeBitstreamRestrictionTail(outBits, minDecBuffering);
            } else {
                if (reader.readBits(1) == 1) { // aspect_ratio_info_present_flag
                    int idc = reader.readBits(8);
                    if (idc == 255) reader.readBits(32);
                }
                if (reader.readBits(1) == 1) reader.readBits(1); // overscan
                if (reader.readBits(1) == 1) { // video_signal_type
                    reader.readBits(4);
                    if (reader.readBits(1) == 1) reader.readBits(24);
                }
                if (reader.readBits(1) == 1) { // chroma_loc
                    reader.readUe();
                    reader.readUe();
                }
                if (reader.readBits(1) == 1) { // timing_info
                    reader.readBits(32);
                    reader.readBits(32);
                    reader.readBits(1);
                }
                boolean nalHrd = reader.readBits(1) == 1;
                if (nalHrd) skipHrd(reader);
                boolean vclHrd = reader.readBits(1) == 1;
                if (vclHrd) skipHrd(reader);
                if (nalHrd || vclHrd) reader.readBits(1);
                reader.readBits(1); // pic_struct_present_flag

                int brFlagPos = reader.bitPos();
                if (brFlagPos > rbspDataBits) return nal;
                int brPresent = brFlagPos < rbspDataBits ? reader.readBits(1) : 0;
                if (brPresent == 0) {
                    copyBits(rbsp, 0, brFlagPos, outBits);
                    outBits.writeBit(1); // bitstream_restriction_flag = 1
                    writeBitstreamRestrictionTail(outBits, minDecBuffering);
                } else {
                    reader.readBits(1); // motion_vectors_over_pic_boundaries_flag
                    reader.readUe(); // max_bytes_per_pic_denom
                    reader.readUe(); // max_bits_per_mb_denom
                    reader.readUe(); // log2_max_mv_length_horizontal
                    reader.readUe(); // log2_max_mv_length_vertical
                    int reorderPos = reader.bitPos();
                    if (reorderPos > rbspDataBits) return nal;
                    int oldReorder = reader.readUe();
                    int oldDecBuf = reader.bitPos() < rbspDataBits ? reader.readUe() : minDecBuffering;
                    if (oldReorder == 0) return nal;
                    copyBits(rbsp, 0, reorderPos, outBits);
                    outBits.writeUe(0);
                    outBits.writeUe(Math.max(1, oldDecBuf));
                }
            }

            if (reader.overflowed()) return nal;
            outBits.writeRbspTrailing();
            return addEmulationPrevention(outBits.toByteArray());
        } catch (Throwable ignored) {
            return nal;
        }
    }

    private static void writeBitstreamRestrictionTail(BitWriter w, int decBuffering) {
        w.writeBit(1); // motion_vectors_over_pic_boundaries_flag
        w.writeUe(0); // max_bytes_per_pic_denom
        w.writeUe(0); // max_bits_per_mb_denom
        w.writeUe(10); // log2_max_mv_length_horizontal
        w.writeUe(10); // log2_max_mv_length_vertical
        w.writeUe(0); // max_num_reorder_frames = 0
        w.writeUe(decBuffering); // max_dec_frame_buffering
    }

    private static void skipHrd(BitReader r) {
        int cpbCnt = r.readUe();
        r.readBits(8); // bit_rate_scale + cpb_size_scale
        for (int i = 0; i <= cpbCnt; i++) {
            r.readUe();
            r.readUe();
            r.readBits(1);
        }
        r.readBits(20);
    }

    private static void skipScalingList(BitReader r, int size) {
        int last = 8;
        int next = 8;
        for (int j = 0; j < size; j++) {
            if (next != 0) {
                int delta = r.readSe();
                next = (last + delta + 256) % 256;
            }
            last = next == 0 ? last : next;
        }
    }

    private static boolean isHighProfile(int profileIdc) {
        return profileIdc == 100 || profileIdc == 110 || profileIdc == 122 || profileIdc == 244
                || profileIdc == 44 || profileIdc == 83 || profileIdc == 86 || profileIdc == 118
                || profileIdc == 128 || profileIdc == 138 || profileIdc == 139
                || profileIdc == 134 || profileIdc == 135;
    }

    private static int findStartCode(byte[] data, int from) {
        for (int i = from; i + 3 < data.length; i++) {
            if (data[i] == 0 && data[i + 1] == 0) {
                if (data[i + 2] == 1) return i;
                if (i + 3 < data.length && data[i + 2] == 0 && data[i + 3] == 1) return i;
            }
        }
        return -1;
    }

    private static int startCodeLen(byte[] data, int pos) {
        return (pos + 3 < data.length && data[pos + 2] == 0 && data[pos + 3] == 1) ? 4 : 3;
    }

    private static int stripTrailingBitsCount(byte[] rbsp) {
        int totalBits = rbsp.length * 8;
        int idx = totalBits - 1;
        while (idx >= 0 && bitAt(rbsp, idx) == 0) idx--;
        return idx; // stop bit itself is at idx, so payload bits = 0..idx-1
    }

    private static int bitAt(byte[] data, int bitPos) {
        return (data[bitPos >>> 3] >>> (7 - (bitPos & 7))) & 1;
    }

    private static void copyBits(byte[] src, int fromBit, int toBit, BitWriter dst) {
        for (int i = fromBit; i < toBit; i++) dst.writeBit(bitAt(src, i));
    }

    private static byte[] removeEmulationPrevention(byte[] nal) {
        ByteArrayOutputStream out = new ByteArrayOutputStream(nal.length);
        int zeros = 0;
        for (byte b : nal) {
            int ub = b & 0xFF;
            if (zeros == 2 && ub == 3) {
                zeros = 0;
                continue;
            }
            out.write(ub);
            zeros = ub == 0 ? zeros + 1 : 0;
        }
        return out.toByteArray();
    }

    private static byte[] addEmulationPrevention(byte[] rbsp) {
        ByteArrayOutputStream out = new ByteArrayOutputStream(rbsp.length + 4);
        int zeros = 0;
        for (byte b : rbsp) {
            int ub = b & 0xFF;
            if (zeros == 2 && ub <= 3) {
                out.write(3);
                zeros = 0;
            }
            out.write(ub);
            zeros = ub == 0 ? zeros + 1 : 0;
        }
        return out.toByteArray();
    }

    private static final class BitReader {
        private final byte[] data;
        private final int totalBits;
        private int pos;
        private boolean overflow;

        BitReader(byte[] data) {
            this.data = data;
            this.totalBits = data.length * 8;
        }

        int bitPos() { return pos; }
        boolean overflowed() { return overflow; }

        int readBits(int n) {
            int val = 0;
            for (int i = 0; i < n; i++) {
                if (pos >= totalBits) {
                    overflow = true;
                    return 0;
                }
                val = (val << 1) | bitAt(data, pos++);
            }
            return val;
        }

        int readUe() {
            int zeros = 0;
            while (pos < totalBits && bitAt(data, pos) == 0) {
                pos++;
                zeros++;
                if (zeros > 30) {
                    overflow = true;
                    return 0;
                }
            }
            if (pos >= totalBits) {
                overflow = true;
                return 0;
            }
            pos++; // skip leading 1
            return zeros == 0 ? 0 : ((1 << zeros) - 1) + readBits(zeros);
        }

        int readSe() {
            int code = readUe();
            return (code & 1) == 1 ? (code + 1) >>> 1 : -(code >>> 1);
        }
    }

    private static final class BitWriter {
        private final ByteArrayOutputStream bytes = new ByteArrayOutputStream();
        private int current;
        private int bits;

        void writeBit(int bit) {
            current = (current << 1) | (bit & 1);
            bits++;
            if (bits == 8) {
                bytes.write(current);
                current = 0;
                bits = 0;
            }
        }

        void writeBits(int value, int count) {
            for (int i = count - 1; i >= 0; i--) writeBit((value >>> i) & 1);
        }

        void writeUe(int value) {
            int code = value + 1;
            int len = 32 - Integer.numberOfLeadingZeros(code);
            for (int i = 0; i < len - 1; i++) writeBit(0);
            writeBits(code, len);
        }

        void writeRbspTrailing() {
            writeBit(1);
            while (bits != 0) writeBit(0);
        }

        byte[] toByteArray() { return bytes.toByteArray(); }
    }
}
