// AAC 裸帧（AAC-LC 单声道）流式解码：设备麦克风监听/对讲编码传输用。
// 优先 WebCodecs AudioDecoder（低延迟、逐帧）；不支持时给裸帧套 ADTS 头走
// decodeAudioData，并用 Promise 链串行化保证帧序。解出的 AudioBuffer 交给调用方排程播放。

const SR_INDEX = { 96000: 0, 88200: 1, 64000: 2, 48000: 3, 44100: 4, 32000: 5, 24000: 6, 22050: 7, 16000: 8, 12000: 9, 11025: 10, 8000: 11 };

/** AudioSpecificConfig：AAC-LC(2) + 采样率索引 + 单声道(1)。 */
function ascBytes(sr) {
  const idx = SR_INDEX[sr] ?? 4;
  const v = (2 << 11) | (idx << 7) | (1 << 3);
  return new Uint8Array([(v >> 8) & 0xff, v & 0xff]);
}

/** 给 AAC 裸帧套 7 字节 ADTS 头（无 CRC），供 decodeAudioData 识别。 */
function adtsFrame(frame, sr) {
  const idx = SR_INDEX[sr] ?? 4;
  const len = frame.byteLength + 7;
  const out = new Uint8Array(len);
  out[0] = 0xff;
  out[1] = 0xf1; // MPEG-4, 无 CRC
  out[2] = (1 << 6) | (idx << 2) | (1 >> 2); // profile=AAC-LC(1), 采样率索引, 声道高位
  out[3] = ((1 & 3) << 6) | ((len >> 11) & 3);
  out[4] = (len >> 3) & 0xff;
  out[5] = ((len & 7) << 5) | 0x1f;
  out[6] = 0xfc;
  out.set(frame, 7);
  return out;
}

/**
 * 创建一个 AAC 流解码器。
 * getCtx: () => AudioContext；playBuffer: (AudioBuffer) => void（调用方负责抖动缓冲排程）。
 */
export function createAacDecoder(getCtx, playBuffer) {
  let decoder = null;
  let decoderSr = 0;
  let timestamp = 0; // 微秒，按帧时长累加
  let chain = Promise.resolve(); // decodeAudioData 兜底路径串行化
  let chainLen = 0;
  let generation = 0;

  function reset() {
    if (decoder) { try { decoder.close(); } catch (_) {} decoder = null; }
    decoderSr = 0;
    timestamp = 0;
    generation++; // 兜底链里旧帧失效，停/重启后不串音
  }

  function ensureDecoder(sr) {
    if (decoder && decoderSr === sr) return decoder;
    reset();
    if (typeof AudioDecoder === 'undefined') return null;
    try {
      decoder = new AudioDecoder({
        output: data => {
          try {
            const c = getCtx();
            if (!c) return;
            const buf = c.createBuffer(data.numberOfChannels, data.numberOfFrames, data.sampleRate);
            for (let ch = 0; ch < data.numberOfChannels; ch++) {
              data.copyTo(buf.getChannelData(ch), { planeIndex: ch, format: 'f32-planar' });
            }
            playBuffer(buf);
          } catch (_) {} finally { try { data.close(); } catch (_) {} }
        },
        error: () => reset(),
      });
      decoder.configure({
        codec: 'mp4a.40.2',
        sampleRate: sr,
        numberOfChannels: 1,
        description: ascBytes(sr),
      });
      decoderSr = sr;
      return decoder;
    } catch (_) {
      decoder = null;
      return null;
    }
  }

  function push(frame, sr) {
    if (!frame || !frame.byteLength) return;
    const rate = sr || 44100;
    const dec = ensureDecoder(rate);
    if (dec) {
      try {
        dec.decode(new EncodedAudioChunk({
          type: 'key',
          timestamp,
          duration: Math.round(1024 * 1e6 / rate),
          data: frame,
        }));
        timestamp += Math.round(1024 * 1e6 / rate);
        return;
      } catch (_) { reset(); }
    }
    // 兜底：ADTS + decodeAudioData，串行解码保序。链长封顶防
    // 解码慢于实时时无限积压延迟/内存，超限丢帧（音频宁丢勿迟）。
    if (chainLen > 50) return;
    const adts = adtsFrame(frame, rate);
    const gen = generation;
    chainLen++;
    chain = chain.then(async () => {
      chainLen--;
      if (gen !== generation) return;
      const c = getCtx();
      if (!c) return;
      try {
        const raw = adts.buffer.slice(adts.byteOffset, adts.byteOffset + adts.byteLength);
        // Promise 形式 decodeAudioData iOS 14.5+/mac Safari 14.1+ 才有，
        // 更早只支持回调且返回 undefined：统一回调包装兼容两代。
        const buf = await new Promise((res, rej) => {
          const p = c.decodeAudioData(raw, res, rej);
          if (p && p.catch) p.catch(rej);
        });
        if (gen === generation && buf) playBuffer(buf);
      } catch (_) {}
    });
  }

  return { push, reset };
}
