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
  let fallbackSr = 0; // 当前 decodeAudioData 兜底采样率（0=未走兜底）
  let failedSr = 0; // AudioDecoder 在此采样率已失败，同采样率不再每帧重试
  let timestamp = 0; // 微秒，按帧时长累加
  let chain = Promise.resolve(); // decodeAudioData 兜底路径串行化
  let chainLen = 0;
  let generation = 0;
  // 兜底攒批：单帧 ADTS 逐帧 decodeAudioData，Safari 每帧带解码器
  // priming/填充样本，buffer 时长远超帧时长（23ms），排程推进过快
  // 后被 playBuffer 拉回重叠播放，听感变音/回声。攒 8 帧拼一段
  // ADTS 一次解码，再裁到期望样本数，时长与真实帧数对齐。
  let batch = [];
  let batchSr = 0;
  let batchTimer = null;

  // 真正失效在途帧：停/重启、采样率切换、解码器报错切兜底时才调用。
  // 无 AudioDecoder 的浏览器（iOS 14）每帧 ensureDecoder 若都 reset，
  // generation 每帧递增会把兜底链里在途 decodeAudioData 全部作废、无声。
  function invalidate() {
    if (decoder) { try { decoder.close(); } catch (_) {} decoder = null; }
    decoderSr = 0;
    timestamp = 0;
    batch = [];
    batchSr = 0;
    if (batchTimer) { clearTimeout(batchTimer); batchTimer = null; }
    generation++; // 兜底链里旧帧失效，停/重启后不串音
  }

  function flushBatch() {
    if (batchTimer) { clearTimeout(batchTimer); batchTimer = null; }
    if (!batch.length) return;
    const frames = batch;
    const rate = batchSr;
    batch = [];
    batchSr = 0;
    if (chainLen > 12) return; // 解码慢于实时丢批，宁丢勿迟
    let total = 0;
    const parts = frames.map(f => { const a = adtsFrame(f, rate); total += a.byteLength; return a; });
    const adts = new Uint8Array(total);
    let off = 0;
    for (const p of parts) { adts.set(p, off); off += p.byteLength; }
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
        if (gen !== generation || !buf) return;
        // 裁 priming/填充：期望样本=帧数*1024（按解码后采样率换算），
        // 多出部分优先从头部 priming 扣（至多一帧），余量从尾部裁。
        const expected = Math.round(frames.length * 1024 * buf.sampleRate / rate);
        if (buf.length <= expected) { playBuffer(buf); return; }
        const excess = buf.length - expected;
        const headSkip = Math.min(excess, Math.round(1024 * buf.sampleRate / rate));
        const trimmed = c.createBuffer(buf.numberOfChannels, expected, buf.sampleRate);
        for (let ch = 0; ch < buf.numberOfChannels; ch++) {
          trimmed.getChannelData(ch).set(buf.getChannelData(ch).subarray(headSkip, headSkip + expected));
        }
        playBuffer(trimmed);
      } catch (_) {}
    });
  }

  function reset() {
    invalidate();
    fallbackSr = 0;
    failedSr = 0; // 重启后允许重新尝试 AudioDecoder
  }

  function ensureDecoder(sr) {
    if (decoder && decoderSr === sr) return decoder;
    // 同采样率已在走兜底（无 AudioDecoder 或其已失败）：直接兜底，
    // 不 reset、不动 generation，在途帧照常出声。
    if (!decoder && fallbackSr === sr) return null;
    // 首次使用或采样率真正切换：旧解码器/旧采样率在途帧只失效一次，
    // 新采样率兜底帧以新 ADTS 头重新入链。
    if (decoder || fallbackSr) invalidate();
    fallbackSr = 0;
    if (failedSr !== sr) failedSr = 0;
    if (typeof AudioDecoder === 'undefined' || failedSr === sr) {
      fallbackSr = sr;
      return null;
    }
    try {
      const dec = new AudioDecoder({
        output: data => {
          try {
            if (decoder !== dec) return; // 已停/已切换的迟到输出不串音
            const c = getCtx();
            if (!c) return;
            const buf = c.createBuffer(data.numberOfChannels, data.numberOfFrames, data.sampleRate);
            for (let ch = 0; ch < data.numberOfChannels; ch++) {
              data.copyTo(buf.getChannelData(ch), { planeIndex: ch, format: 'f32-planar' });
            }
            playBuffer(buf);
          } catch (_) {
            // Safari AudioDecoder 能 configure 却在 copyTo/建缓冲时逐帧
            // 抛错且不触发 error 回调：不切兜底就全程无声。失效一次切
            // decodeAudioData 兜底，后续帧照常出声。
            if (decoder === dec) { invalidate(); failedSr = sr; fallbackSr = sr; }
          } finally { try { data.close(); } catch (_) {} }
        },
        error: () => {
          if (decoder !== dec) return; // 旧解码器迟到 error 不误杀新路径
          invalidate();
          failedSr = sr;
          fallbackSr = sr; // 此后同采样率走兜底，不再每帧重建/失效
        },
      });
      dec.configure({
        codec: 'mp4a.40.2',
        sampleRate: sr,
        numberOfChannels: 1,
        description: ascBytes(sr),
      });
      decoder = dec;
      decoderSr = sr;
      return decoder;
    } catch (_) {
      decoder = null;
      decoderSr = 0;
      failedSr = sr;
      fallbackSr = sr;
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
      } catch (_) {
        // 解码器当帧抛错：只失效一次并切兜底，本帧随即以新代次入兜底链；
        // 后续同采样率帧走 fallbackSr 分支，不再反复重建误杀在途帧。
        invalidate();
        failedSr = rate;
        fallbackSr = rate;
      }
    }
    // 兜底：攒批 ADTS + decodeAudioData（见 flushBatch）。采样率
    // 变化先刷旧批；满 8 帧立即刷，稀疏帧 200ms 定时刷不滞留。
    if (batchSr && batchSr !== rate) flushBatch();
    batchSr = rate;
    batch.push(frame);
    if (batch.length >= 8) flushBatch();
    else if (!batchTimer) batchTimer = setTimeout(flushBatch, 200);
  }

  return { push, reset };
}
