// MSE 回退解码：无 WebCodecs 时把设备 Annex-B H.264 裸帧在浏览器内封装成
// fMP4（init segment + moof/mdat）喂给 <video> 的 MediaSource 硬解。
// 适用面（版本分流见 hls.js）：
//   - Safari/iOS >=16.4 走 WebCodecs，<16.4 只能走服务端 HLS，
//     本路径不服务 Safari（iPhone 无经典 MSE，MMS 17.1+ 更高）；
//   - Firefox Android / 旧版桌面浏览器无 WebCodecs 但有 MSE，靠本路径可用。
// 延迟高于 WebCodecs（攒批 + <video> 缓冲），故只作回退，不替代优先路径。

const TIMESCALE = 90000;
// 待封装/待 append 上限：解码慢、后台标签、autoplay 被拒、
// SourceBuffer 卡住时不无限累积 JS 堆；超限丢弃并等关键帧重同步。
const MSE_PENDING_MAX_SAMPLES = 120;
const MSE_PENDING_MAX_BYTES = 8 << 20;
const MSE_QUEUE_MAX_SEGMENTS = 32;
const MSE_QUEUE_MAX_BYTES = 16 << 20;

// ---------- Annex-B 解析 ----------
export function parseNals(bytes) {
  const nals = [];
  let i = 0;
  const starts = [];
  while (i + 3 <= bytes.length) {
    if (bytes[i] === 0 && bytes[i + 1] === 0 && bytes[i + 2] === 1) { starts.push([i, 3]); i += 3; }
    else if (i + 4 <= bytes.length && bytes[i] === 0 && bytes[i + 1] === 0 && bytes[i + 2] === 0 && bytes[i + 3] === 1) { starts.push([i, 4]); i += 4; }
    else i++;
  }
  for (let s = 0; s < starts.length; s++) {
    const from = starts[s][0] + starts[s][1];
    const to = s + 1 < starts.length ? starts[s + 1][0] : bytes.length;
    if (to > from) nals.push(bytes.subarray(from, to));
  }
  return nals;
}

function b64ToBytes(b64) {
  try {
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  } catch (_) { return null; }
}

// SPS 解析宽高（Exp-Golomb），供 avc1/tkhd 填写；解析失败回退 1280x720，
// <video> 仍按码流实际尺寸解码，舞台比例另由 videoWidth 校正。
export function spsSize(sps) {
  try {
    const rbsp = [];
    for (let i = 1; i < sps.length; i++) {
      if (i + 2 < sps.length && sps[i] === 0 && sps[i + 1] === 0 && sps[i + 2] === 3) { rbsp.push(0, 0); i += 2; }
      else rbsp.push(sps[i]);
    }
    let pos = 0;
    const bit = () => (rbsp[pos >> 3] >> (7 - (pos++ & 7))) & 1;
    const bits = n => { let v = 0; for (let k = 0; k < n; k++) v = v * 2 + bit(); return v; };
    const ue = () => { let z = 0; while (!bit()) z++; return (1 << z) - 1 + bits(z); };
    const se = () => { const v = ue(); return (v & 1) ? (v + 1) / 2 : -v / 2; };
    const profile = bits(8); bits(8); bits(8); ue(); // profile/constraint/level/sps_id
    let chroma = 1;
    if ([100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135].includes(profile)) {
      chroma = ue();
      if (chroma === 3) bit();
      ue(); ue(); bit();
      if (bit()) { // seq_scaling_matrix_present
        const n = chroma !== 3 ? 8 : 12;
        for (let k = 0; k < n; k++) if (bit()) {
          const size = k < 6 ? 16 : 64;
          let last = 8, next = 8;
          for (let j = 0; j < size; j++) { if (next) next = (last + se() + 256) % 256; last = next || last; }
        }
      }
    }
    ue(); // log2_max_frame_num_minus4
    const pocType = ue();
    if (pocType === 0) ue();
    else if (pocType === 1) { bit(); se(); se(); const c = ue(); for (let k = 0; k < c; k++) se(); }
    ue(); bit(); // max_num_ref_frames, gaps
    const wMbs = ue() + 1;
    const hMap = ue() + 1;
    const frameMbsOnly = bit();
    if (!frameMbsOnly) bit();
    bit(); // direct_8x8
    let cropL = 0, cropR = 0, cropT = 0, cropB = 0;
    if (bit()) { cropL = ue(); cropR = ue(); cropT = ue(); cropB = ue(); }
    const subW = chroma === 1 || chroma === 2 ? 2 : 1;
    const subH = chroma === 1 ? 2 : 1;
    const cropUnitX = chroma === 0 ? 1 : subW;
    const cropUnitY = chroma === 0 ? 2 - frameMbsOnly : subH * (2 - frameMbsOnly);
    const width = wMbs * 16 - (cropL + cropR) * cropUnitX;
    const height = (2 - frameMbsOnly) * hMap * 16 - (cropT + cropB) * cropUnitY;
    if (width > 0 && height > 0 && width <= 8192 && height <= 8192) return { width, height };
  } catch (_) {}
  return { width: 1280, height: 720 };
}

// ---------- fMP4 封装 ----------
function concat(parts) {
  let len = 0;
  for (const p of parts) len += p.length;
  const out = new Uint8Array(len);
  let off = 0;
  for (const p of parts) { out.set(p, off); off += p.length; }
  return out;
}
const u8 = (...v) => new Uint8Array(v);
const u16 = v => new Uint8Array([(v >> 8) & 255, v & 255]);
const u32 = v => new Uint8Array([(v >>> 24) & 255, (v >>> 16) & 255, (v >>> 8) & 255, v & 255]);
const u64 = v => concat([u32(Math.floor(v / 4294967296)), u32(v >>> 0)]);
const str = s => new TextEncoder().encode(s);
function box(type, ...payload) {
  const body = concat(payload);
  return concat([u32(body.length + 8), str(type), body]);
}
const fullBox = (type, version, flags, ...payload) =>
  box(type, u8(version, (flags >> 16) & 255, (flags >> 8) & 255, flags & 255), ...payload);
const MATRIX = concat([u32(0x00010000), u32(0), u32(0), u32(0), u32(0x00010000), u32(0), u32(0), u32(0), u32(0x40000000)]);

export function buildInitSegment(sps, pps) {
  const { width, height } = spsSize(sps);
  const avcC = box('avcC', u8(1, sps[1], sps[2], sps[3], 0xff, 0xe1), u16(sps.length), sps, u8(1), u16(pps.length), pps);
  const avc1 = box('avc1',
    u8(0, 0, 0, 0, 0, 0), u16(1), u16(0), u16(0), u32(0), u32(0), u32(0),
    u16(width), u16(height), u32(0x00480000), u32(0x00480000), u32(0), u16(1),
    new Uint8Array(32), u16(0x0018), u16(0xffff), avcC);
  const stbl = box('stbl',
    fullBox('stsd', 0, 0, u32(1), avc1),
    fullBox('stts', 0, 0, u32(0)), fullBox('stsc', 0, 0, u32(0)),
    fullBox('stsz', 0, 0, u32(0), u32(0)), fullBox('stco', 0, 0, u32(0)));
  const minf = box('minf',
    fullBox('vmhd', 0, 1, u16(0), u16(0), u16(0), u16(0)),
    box('dinf', fullBox('dref', 0, 0, u32(1), fullBox('url ', 0, 1))),
    stbl);
  const mdia = box('mdia',
    fullBox('mdhd', 0, 0, u32(0), u32(0), u32(TIMESCALE), u32(0), u16(0x55c4), u16(0)),
    fullBox('hdlr', 0, 0, u32(0), str('vide'), u32(0), u32(0), u32(0), str('VideoHandler\0')),
    minf);
  const trak = box('trak',
    fullBox('tkhd', 0, 3, u32(0), u32(0), u32(1), u32(0), u32(0), u32(0), u32(0),
      u16(0), u16(0), u16(0), u16(0), MATRIX, u32(width << 16), u32(height << 16)),
    mdia);
  const moov = box('moov',
    fullBox('mvhd', 0, 0, u32(0), u32(0), u32(1000), u32(0), u32(0x00010000), u16(0x0100), u16(0),
      u32(0), u32(0), MATRIX, u32(0), u32(0), u32(0), u32(0), u32(0), u32(0), u32(2)),
    trak,
    box('mvex', fullBox('trex', 0, 0, u32(1), u32(1), u32(0), u32(0), u32(0))));
  return concat([box('ftyp', str('isom'), u32(0x200), str('isom'), str('iso6'), str('avc1'), str('mp41')), moov]);
}

// samples: [{data:Uint8Array(AVCC), duration, key}]
export function buildMediaSegment(seq, decodeTime, samples) {
  const trunSize = 8 + 4 + 4 + 4 + samples.length * 12;
  const moofSize = 8 + 16 + (8 + 16 + 20 + trunSize);
  const trunParts = [u32(samples.length), u32(moofSize + 8)];
  for (const s of samples) {
    trunParts.push(u32(s.duration), u32(s.data.length), u32(s.key ? 0x02000000 : 0x01010000));
  }
  const moof = box('moof',
    fullBox('mfhd', 0, 0, u32(seq)),
    box('traf',
      fullBox('tfhd', 0, 0x020000, u32(1)),
      fullBox('tfdt', 1, 0, u64(decodeTime)),
      fullBox('trun', 0, 0x701, ...trunParts)));
  return concat([moof, box('mdat', ...samples.map(s => s.data))]);
}

// Annex-B 一帧 → AVCC sample；顺带回 SPS/PPS（关键帧内嵌）。无 slice 返回 null。
export function frameToSample(bytes) {
  const slices = [];
  let sps = null, pps = null;
  for (const nal of parseNals(bytes)) {
    const type = nal[0] & 31;
    // SPS 至少含 profile/constraint/level 三字节且长度须能进 avcC
    // 的 u16；异常短/超长 SPS/PPS 不采信，防拼 codec/建 init 崩。
    if (type === 7 && nal.length >= 4 && nal.length <= 65535) sps = nal;
    else if (type === 8 && nal.length >= 1 && nal.length <= 65535) pps = nal;
    else if (type === 1 || type === 5) slices.push(nal);
    // AUD/SEI/SPS扩展等不进 sample
  }
  if (!slices.length) return { sample: null, sps, pps };
  const parts = [];
  for (const nal of slices) parts.push(u32(nal.length), nal);
  return { sample: concat(parts), sps, pps };
}

// ---------- 播放器 ----------
function spsKey(sps) { // 全 SPS 哈希：旋转/分辨率变化时 SPS 后段变、头 8 字节可能不变
  let h = sps.length;
  for (const b of sps) h = ((h * 31) + b) >>> 0;
  return h.toString(16);
}

function mediaSourceCtor() {
  // 经典 MSE 优先（缓冲可控、低延迟）；无经典时用 ManagedMediaSource（iPhone 17.1+）。
  return window.MediaSource || window.ManagedMediaSource || null;
}

export function mseSupported(codec) {
  const Ctor = mediaSourceCtor();
  if (!Ctor || typeof Ctor.isTypeSupported !== 'function') return false;
  try { return Ctor.isTypeSupported('video/mp4; codecs="' + (codec || 'avc1.42E01F') + '"'); }
  catch (_) { return false; }
}

export function createMsePlayer(opts) {
  const video = opts.video;
  let ms = null, sb = null, url = null, mime = '', configKey = '';
  let queue = [];           // 待 append 的 segment（Uint8Array）或 {remove:[a,b]}
  let queueBytes = 0;
  let pending = [];         // 待封装 sample
  let pendingBytes = 0;
  let flushTimer = null;
  let seq = 1, decodeTime = 0, needKey = true, firstFrameFired = false;
  let generation = 0, errors = 0, decoded = 0;
  let failTimes = [], lastFailAt = 0, lastFeedAt = 0, lastTimeAt = 0, lastVideoTime = -1, prevFeedAt = 0;
  let oversizeKeyFails = 0; // 超大关键帧连败计数，单次超大不降级
  let lastSps = null, lastPps = null, lastCodec = ''; // resync 重建用，teardown 不清、reset 清
  let buildAt = 0, pausedSince = 0, playAttemptAt = 0, playPending = false, playRejects = 0;
  let failing = false;

  function bufferedEnd() {
    try {
      if (video && video.buffered && video.buffered.length) return video.buffered.end(video.buffered.length - 1);
    } catch (_) {}
    return -1;
  }

  // 节流尝试播放：feed 每帧/看门狗每秒都调时不刷 play()；
  // 只有明确 autoplay 拒绝（NotAllowedError）计数，AbortError 是
  // load/pause 打断的正常拒绝不计数。连拒 3 次 fail 走重建/降级终态，
  // 不永久 paused 假装连接中。
  function tryPlay() {
    if (!ms || !video || !video.paused || playPending) return;
    const now = Date.now();
    if (now - playAttemptAt < 1500) return;
    playAttemptAt = now;
    const gen = generation;
    let p = null;
    try { p = video.play(); } catch (_) { return; }
    if (!p || !p.then) return;
    playPending = true;
    p.then(() => {
      playPending = false;
      if (gen === generation) playRejects = 0;
    }, e => {
      playPending = false;
      if (gen !== generation || !ms) return;
      if (e && e.name === 'NotAllowedError' && ++playRejects >= 3) fail();
    });
  }

  // 看门狗：覆盖此前 paused 盲区——
  // - sourceopen 5 秒不来（SourceBuffer 建不起来）fail 重建；
  // - 持续喂帧 10 秒仍无首帧（解码不出画）fail 重建；
  // - paused 且有缓冲：节流重试 play，连拒/久 paused fail；
  // - 播放中 currentTime 3 秒不动且缓冲有数据 = 解码卡死 fail。
  // 静止画面不产帧时不误判（要求近期有帧到达）；后台标签不判
  // （浏览器暂停/节流播放是常态，回前台再看）。
  const watchdog = setInterval(() => {
    if (!ms || !video) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    const now = Date.now();
    if (!firstFrameFired && sb && !video.paused && video.readyState >= 2 && video.videoWidth > 0) noteFirstFrame();
    if (!sb) {
      if (buildAt && now - buildAt > 5000) fail();
      return;
    }
    if (!firstFrameFired && buildAt && now - buildAt > 10000 &&
        lastFeedAt > buildAt && now - lastFeedAt < 3000) { fail(); return; }
    const end = bufferedEnd();
    if (video.paused) {
      if (end > video.currentTime + 0.2) {
        if (!pausedSince) pausedSince = now;
        tryPlay();
        if (now - pausedSince > 6000 && now - lastFeedAt < 6000) fail();
      } else pausedSince = 0;
      return;
    }
    pausedSince = 0;
    playRejects = 0;
    if (Math.abs(video.currentTime - lastVideoTime) > 0.01) { lastVideoTime = video.currentTime; lastTimeAt = now; return; }
    if (lastTimeAt && now - lastTimeAt > 3000 && now - lastFeedAt < 3000 && end > video.currentTime + 0.5) {
      lastTimeAt = now;
      fail();
    }
  }, 1000);

  function teardown() {
    generation++;
    if (flushTimer) { clearTimeout(flushTimer); flushTimer = null; }
    queue = []; queueBytes = 0; pending = []; pendingBytes = 0; sb = null; configKey = ''; needKey = true;
    decodeTime = 0; seq = 1; firstFrameFired = false;
    buildAt = 0; pausedSince = 0; playPending = false; prevFeedAt = 0;
    if (ms) { try { if (ms.readyState === 'open') ms.endOfStream(); } catch (_) {} ms = null; }
    if (video) {
      try { video.pause(); video.playbackRate = 1; } catch (_) {}
      try { video.removeAttribute('src'); video.load(); } catch (_) {}
    }
    if (url) { try { URL.revokeObjectURL(url); } catch (_) {} url = null; }
  }

  function fail() {
    if (failing) return; // sb/video error 同轮双报只计一次
    failing = true;
    try {
      errors++;
      const now = Date.now();
      lastFailAt = now;
      failTimes = failTimes.filter(t => now - t < 30000);
      failTimes.push(now);
      teardown();
      if (opts.onError) opts.onError(errors);
      // 30 秒内连败 3 次（成功出帧清账，故为无成功连败）：上报
      // 上层降级通道，不无限重建闪烁耗电。窗口须大于看门狗
      // 单轮超时（5~10 秒），否则慢失败永远凑不满 3 次无终态。
      // 成功出帧清 failTimes（见 noteFirstFrame），瞬断恢复后不背旧账。
      if (failTimes.length >= 3 && opts.onRepeatedError) opts.onRepeatedError(errors);
      if (opts.requestKeyframe) opts.requestKeyframe();
    } finally { failing = false; }
  }

  function pump() {
    if (!sb || sb.updating || !queue.length) return;
    const item = queue.shift();
    if (item && !item.remove) queueBytes = Math.max(0, queueBytes - item.length);
    try {
      if (item && item.remove) sb.remove(item.remove[0], item.remove[1]);
      else sb.appendBuffer(item);
    } catch (e) {
      // 配额满：已 build 段丢弃会让 decodeTime 留洞、播放卡洞口，
      // 直接整路 fail 重建（关键帧内嵌 SPS/PPS 自愈），不留洞硬撑。
      fail();
    }
  }

  function prune(force) {
    if (!sb || !video || !video.buffered || !video.buffered.length) return;
    try {
      const start = video.buffered.start(0);
      const keepFrom = Math.max(start, video.currentTime - (force ? 1 : 5));
      if (keepFrom > start + 0.5) {
        const old = queue.find(q => q && q.remove);
        if (old) old.remove = [Math.min(old.remove[0], start), Math.max(old.remove[1], keepFrom)];
        else queue.unshift({ remove: [start, keepFrom] }); // remove 插队首，先腾配额再 append
        pump();
      }
    } catch (_) {}
  }

  function chaseLiveEdge() {
    if (!video || !video.buffered || !video.buffered.length) return;
    try {
      const end = video.buffered.end(video.buffered.length - 1);
      const lag = end - video.currentTime;
      // 追赶别太激进：跳到距边缘 0.3 秒极易再缓冲卡顿；落后
      // 4 秒以上才跳（留 1 秒缓冲），2 秒以上小幅倍速追。
      if (lag > 4) { video.currentTime = Math.max(0, end - 1); video.playbackRate = 1; }
      else video.playbackRate = lag > 2 ? 1.1 : 1;
    } catch (_) {}
  }

  function flush() {
    if (flushTimer) { clearTimeout(flushTimer); flushTimer = null; }
    if (!pending.length || !sb) return;
    const samples = pending;
    pending = []; pendingBytes = 0;
    const seg = buildMediaSegment(seq++, decodeTime, samples);
    for (const s of samples) decodeTime += s.duration;
    if (queue.length >= MSE_QUEUE_MAX_SEGMENTS || queueBytes + seg.length > MSE_QUEUE_MAX_BYTES) {
      // append 跟不上（后台/解码卡死）：整路重同步，不无限堆 segment；
      // 下一关键帧经 feed 内嵌 SPS/PPS 重建。
      fail();
      return;
    }
    queue.push(seg);
    queueBytes += seg.length;
    pump();
  }

  function scheduleFlush() {
    if (pending.length >= 4) { flush(); return; }
    if (!flushTimer) flushTimer = setTimeout(flush, 120);
  }

  // 返回 'ok' / 'backoff'（连败退避中，丢帧等下一关键帧再试，
  // 不是不支持）/ 'unsupported'（codec 真不支持，上层降级）。
  // 此前退避也返回 false，feed 当不支持降级且回不来。
  function build(sps, pps, codec, force) {
    if (!mseSupported(codec)) return 'unsupported';
    // 连败退避：刚 fail 完不立即重建，等下一关键帧（feed 再试）。
    // force=resync 重建（非失败路径）不吃退避。
    if (!force && failTimes.length >= 2 && Date.now() - lastFailAt < 1500) return 'backoff';
    teardown();
    const gen = generation;
    mime = 'video/mp4; codecs="' + codec + '"';
    const Ctor = mediaSourceCtor();
    ms = new Ctor();
    configKey = codec + ':' + spsKey(sps) + ':' + spsKey(pps);
    lastSps = sps; lastPps = pps; lastCodec = codec;
    buildAt = Date.now();
    lastTimeAt = buildAt; lastVideoTime = -1; playRejects = 0; playAttemptAt = 0;
    video.muted = true;
    video.playsInline = true;
    // ManagedMediaSource 前提：禁用远程播放（或提供 AirPlay 替代源），否则不开始流
    try { video.disableRemotePlayback = true; } catch (_) {}
    url = URL.createObjectURL(ms);
    video.src = url;
    ms.addEventListener('sourceopen', () => {
      if (gen !== generation || !ms) return;
      try {
        sb = ms.addSourceBuffer(mime);
        try { sb.mode = 'segments'; } catch (_) {}
        sb.addEventListener('updateend', () => { pump(); chaseLiveEdge(); prune(false); });
        sb.addEventListener('error', () => { if (gen === generation) fail(); });
        const init = buildInitSegment(sps, pps);
        queue.unshift(init); queueBytes += init.length;
        pump();
        flush();
      } catch (_) { fail(); }
    }, { once: true });
    tryPlay();
    return 'ok';
  }

  function noteFirstFrame() {
    if (firstFrameFired || !video || !video.videoWidth) return; // 无尺寸不算出帧
    firstFrameFired = true;
    // 成功出帧清连败账：此后瞬断重新计数，不背旧 failTimes/退避。
    failTimes = []; lastFailAt = 0; oversizeKeyFails = 0; playRejects = 0;
    if (opts.onFirstFrame) opts.onFirstFrame(video.videoWidth, video.videoHeight);
  }
  if (video) {
    // 事件带 src 代次校验：快速重建时旧 src 迟到事件不误杀新播放器。
    // playing 时 videoWidth 可能仍为 0：loadeddata/resize/看门狗补判。
    const maybeFirst = () => { if (url && video.src === url) noteFirstFrame(); };
    video.addEventListener('playing', maybeFirst);
    video.addEventListener('loadeddata', maybeFirst);
    video.addEventListener('resize', maybeFirst);
    video.addEventListener('error', () => { if (ms && url && video.src === url) fail(); });
  }

  return {
    get errors() { return errors; },
    get decoded() { return decoded; },
    get active() { return !!ms; },
    // cfg: {codec, spsPps(base64 Annex-B)}；同配置重复下发不重建。
    // 返回 true=已建/同配置，'backoff'=退避等下一关键帧，
    // 'unsupported'=codec 不支持，false=无 SPS/PPS 等关键帧内嵌。
    setConfig(cfg) {
      if (!cfg || !cfg.codec) return false;
      const raw = cfg.spsPps ? b64ToBytes(cfg.spsPps) : null;
      let sps = null, pps = null;
      if (raw) for (const nal of parseNals(raw)) {
        if ((nal[0] & 31) === 7 && nal.length >= 4 && nal.length <= 65535) sps = nal;
        else if ((nal[0] & 31) === 8 && nal.length >= 1 && nal.length <= 65535) pps = nal;
      }
      if (!sps || !pps) return false; // 无 SPS/PPS 无法建 avcC，等关键帧内嵌再建
      // 键含 PPS、codec 统一由 SPS 拼（与 avcC 一致，防 mime/avcC 不一致被拒）
      const codec = 'avc1.' + [sps[1], sps[2], sps[3]].map(v => v.toString(16).padStart(2, '0')).join('');
      const key = codec + ':' + spsKey(sps) + ':' + spsKey(pps);
      if (ms && key === configKey) return true;
      const r = build(sps, pps, codec);
      return r === 'ok' ? true : r;
    },
    feed(bytes, key) {
      const { sample, sps, pps } = frameToSample(bytes);
      // 已建播放器但关键帧内嵌 SPS/PPS 变了（config 消息丢失的旋转/
      // 分辨率变化）：按新配置重建，不等解码报错。退避时丢本帧等
      // 下一关键帧再建（旧配置播放器不喂新配置帧），不支持才降级。
      if (ms && key && sps && pps) {
        const codec = 'avc1.' + [sps[1], sps[2], sps[3]].map(v => v.toString(16).padStart(2, '0')).join('');
        if (codec + ':' + spsKey(sps) + ':' + spsKey(pps) !== configKey) {
          const r = build(sps, pps, codec);
          if (r === 'unsupported') { if (opts.onUnsupported) opts.onUnsupported(); return; }
          if (r === 'backoff') {
            pending = []; pendingBytes = 0; needKey = true;
            if (opts.requestKeyframe) opts.requestKeyframe();
            return;
          }
        }
      }
      if (!ms && sps && pps && key) {
        // config 未到/已失败重建：用关键帧内嵌 SPS/PPS 建，codec 由 SPS 拼
        const codec = 'avc1.' + [sps[1], sps[2], sps[3]].map(v => v.toString(16).padStart(2, '0')).join('');
        const r = build(sps, pps, codec);
        if (r === 'unsupported') { if (opts.onUnsupported) opts.onUnsupported(); return; }
        if (r === 'backoff') { // 退避只丢帧等下一关键帧，不误判不支持降级
          needKey = true;
          if (opts.requestKeyframe) opts.requestKeyframe();
          return;
        }
      }
      if (!sample) return;
      lastFeedAt = Date.now();
      if (sample.length > MSE_PENDING_MAX_BYTES) {
        // 单帧超上限：丢弃等关键帧，不入 pending 绕过内存上限。
        // 关键帧本身超限单次不降级（偶发大 IDR 下一帧可能正常），
        // 连败 3 次才上报不支持；正常关键帧/成功出帧清计数。
        needKey = true;
        pending = []; pendingBytes = 0;
        if (key && ++oversizeKeyFails >= 3 && opts.onUnsupported) opts.onUnsupported();
        if (opts.requestKeyframe) opts.requestKeyframe();
        return;
      }
      if (!key && needKey) { if (opts.requestKeyframe) opts.requestKeyframe(); return; }
      if (key) { needKey = false; oversizeKeyFails = 0; }
      if (pending.length >= MSE_PENDING_MAX_SAMPLES || pendingBytes + sample.length > MSE_PENDING_MAX_BYTES) {
        // SourceBuffer 未就绪/封装跟不上：丢弃积压等下一关键帧，
        // 不让 pending 在 JS 堆无限增长。
        pending = []; pendingBytes = 0; needKey = !key;
        if (opts.requestKeyframe) opts.requestKeyframe();
        if (!key) return;
      }
      // 时长按实际到达间隔（钳制 5~200ms），不用目标 fps 硬算：
      // 实际帧率偏离目标时时间轴不跑快/跑慢累积延迟。
      const nowMs = Date.now();
      let durMs = 1000 / Math.max(1, Math.min(120, opts.getFps ? opts.getFps() : 24));
      if (prevFeedAt) durMs = Math.max(5, Math.min(200, nowMs - prevFeedAt));
      prevFeedAt = nowMs;
      pending.push({ data: sample, duration: Math.round(TIMESCALE * durMs / 1000), key: !!key });
      pendingBytes += sample.length;
      decoded++;
      // onFrame 是“已显示”口径（上层据此计 fps/清失败计数）：
      // 首帧未出或 paused 时喂帧不算显示，不假报。
      if (opts.onFrame && firstFrameFired && video && !video.paused) opts.onFrame(decoded, errors);
      scheduleFlush();
      tryPlay();
    },
    noteResync() {
      // 参考链断裂：旧段丢弃后 decodeTime 已含被丢段时长，继续用
      // 旧播放器会在时间轴留洞、播放卡在洞口。整路以已存 SPS/PPS
      // 重建（新时间轴从 0 起、无洞），等下一关键帧恢复；无已存
      // 配置则 teardown 等关键帧内嵌重建。未建播放器时只标 needKey，
      // 不凭空拉起（停止后迟到 resync 不复活）。
      if (!ms) {
        needKey = true; pending = []; pendingBytes = 0; prevFeedAt = 0;
        if (opts.requestKeyframe) opts.requestKeyframe();
        return;
      }
      if (!lastSps || !lastPps || !lastCodec || build(lastSps, lastPps, lastCodec, true) !== 'ok') teardown();
      needKey = true;
      if (opts.requestKeyframe) opts.requestKeyframe();
    },
    reset() {
      // 会话边界（停/重开/降级离开）：连败账一并清，重开不背旧退避。
      teardown();
      failTimes = []; lastFailAt = 0; oversizeKeyFails = 0;
      errors = 0; decoded = 0; playRejects = 0;
      lastSps = null; lastPps = null; lastCodec = '';
    },
  };
}
