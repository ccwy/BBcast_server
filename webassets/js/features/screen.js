// 截屏帧解析、H.264 解码（按浏览器版本分流：Safari/iOS >=16.4 WebCodecs、
// <16.4 服务端 HLS、非 Safari 无 WebCodecs 时 MSE 回退，见 hls.js）、关键帧请求、画面表面切换
import { $ } from '../core/dom.js';
import { t } from '../core/i18n.js';
import { createMsePlayer, mseSupported } from './mse.js';
import { createHlsPlayer, detectLiveChannel, nativeHlsSupported } from './hls.js';

let ctx = null;
let paint = null;
const hasWebCodecs = ('VideoDecoder' in window);
let mse = null;
let hls = null;
// 解码通道按浏览器版本分流（hls.js detectLiveChannel）：
// Safari/iOS >=16.4 WebCodecs 原通道，<16.4 只能 HLS，
// 非 Safari 无 WebCodecs 时 MSE 回退。
let liveChannel = detectLiveChannel(hasWebCodecs, mseSupported());
let channelFailures = 0;
// 通道降级：当前通道连续失败（codec 不支持/解码连败/HLS 反复错误）
// 按 webcodecs→mse→hls、mse→hls、hls→mse 降一级重建，不一次定终身。
function downgradeChannel() {
  const order = liveChannel === 'webcodecs' ? ['mse', 'hls']
    : liveChannel === 'mse' ? ['hls']
    : liveChannel === 'hls' ? ['mse'] : [];
  for (const next of order) {
    if (next === 'mse' && !mseSupported()) continue;
    if (next === 'hls' && !nativeHlsSupported()) continue;
    const prev = liveChannel;
    liveChannel = next;
    channelFailures = 0;
    vConfigured = false; vCodec = null; vNeedKey = true;
    try { vdec && vdec.reset(); } catch (_) {}
    if (mse) mse.reset();
    if (hls) hls.reset();
    if (ctx) {
      ctx.canvas.hidden = true; ctx.img.hidden = true;
      if (ctx.video) ctx.video.hidden = true;
      ctx.placeholder.hidden = false;
      if (ctx.onChannelChange) ctx.onChannelChange(prev, next);
    }
    $('#liveInfo').textContent = t('live_resync');
    requestKeyframe();
    return true;
  }
  liveChannel = 'none';
  $('#liveInfo').textContent = t('live_unsupported');
  return false;
}
function noteChannelFailure() {
  if (++channelFailures >= 3) downgradeChannel();
}
export function liveDecodeSupported() { return liveChannel !== 'none'; }
export function usingMseDecode() { return liveChannel === 'mse'; }
export function usingHlsDecode() { return liveChannel === 'hls'; }
let vdec = null, vConfigured = false, vTs = 0, lastKFReq = 0, vDecoded = 0, vErrors = 0, vCodec = null, vNeedKey = true;
let burstTimer = null;

// 舞台可用高度 = 100svh - 顶部导航 - 画面下方控制区。
// 宽度只由这个稳定高度和画面比例算一次写入 --live-w，不用 innerHeight/visualViewport：
// 滚动、地址栏收起、输入框展开都不会反过来改变舞台尺寸，避免画面反复跳大跳小。
let stageRatio = 16 / 9;
let stageFitBound = false;
let fitRaf = 0;

function setStageRatio(w, h) {
  if (!w || !h) return;
  const r = w / h;
  // 过滤异常帧尺寸，避免把舞台拉成一条线
  if (!isFinite(r) || r < 0.2 || r > 5) return;
  if (Math.abs(r - stageRatio) < 0.002) return;
  stageRatio = r;
  scheduleStageFit();
}

// 100svh：浏览器地址栏展开时的“最小可视高度”，滚动/地址栏收起都不会变化，
// 用它算舞台尺寸可避免小屏上画面随地址栏来回跳大跳小。
function smallViewportHeight() {
  try {
    const probe = document.createElement('div');
    probe.style.cssText = 'position:fixed;left:-9999px;top:0;width:1px;height:100svh;visibility:hidden;pointer-events:none';
    document.body.appendChild(probe);
    const h = probe.getBoundingClientRect().height;
    probe.remove();
    if (h > 0) return h;
  } catch (_) {}
  return window.innerHeight;
}

function boxHeight(el) {
  if (!el || el.hidden) return 0;
  const cs = getComputedStyle(el);
  if (cs.display === 'none' || cs.visibility === 'hidden') return 0;
  const r = el.getBoundingClientRect();
  return r.height + (parseFloat(cs.marginTop) || 0) + (parseFloat(cs.marginBottom) || 0);
}

function measureStage() {
  fitRaf = 0;
  const stage = ctx && ctx.stage;
  if (!stage || !stage.isConnected) return;
  const parent = stage.parentElement;
  if (!parent) return;
  const rect = stage.getBoundingClientRect();
  // 文档内偏移，不受页面滚动影响
  const top = Math.max(0, rect.top + (window.scrollY || document.documentElement.scrollTop || 0));
  // 同列下方所有可见内容（控制按钮、输入框、说明）都算进预留高度，保证三键不被挡住
  let below = 0;
  for (const el of parent.children) {
    if (el !== stage) below += boxHeight(el);
  }
  // 16px 底部留白，避免贴住浏览器工具栏
  const chrome = Math.round(top + below + 16);
  const vh = smallViewportHeight();
  const availH = Math.max(96, vh - chrome);
  const availW = parent.clientWidth || 0;
  if (availW > 0) {
    const w = Math.max(1, Math.min(availW, availH * stageRatio));
    stage.style.setProperty('--live-w', Math.floor(w) + 'px');
    stage.style.setProperty('--live-h', Math.floor(w / stageRatio) + 'px');
  }
  stage.style.setProperty('--live-ratio', String(stageRatio));
}

function scheduleStageFit() {
  if (fitRaf) return;
  fitRaf = requestAnimationFrame(measureStage);
}

function bindStageFit() {
  if (stageFitBound) return;
  stageFitBound = true;
  window.addEventListener('resize', scheduleStageFit, { passive: true });
  window.addEventListener('orientationchange', scheduleStageFit, { passive: true });
  document.addEventListener('fullscreenchange', scheduleStageFit);
  if (window.ResizeObserver && ctx.stage) {
    const ro = new ResizeObserver(scheduleStageFit);
    // 只观察导航和画面下方控制区，它们的高度不受舞台尺寸影响，不会形成回环
    const nav = document.querySelector('.navbar');
    if (nav) ro.observe(nav);
    const parent = ctx.stage.parentElement;
    if (parent) {
      for (const el of parent.children) if (el !== ctx.stage) ro.observe(el);
    }
  }
}

export function initScreen(c) {
  ctx = c;
  paint = ctx.canvas.getContext('2d');
  if (ctx.video && !mse) {
    mse = createMsePlayer({
      video: ctx.video,
      getFps: () => ctx.state.liveFps,
      requestKeyframe: () => requestKeyframe(),
      onFirstFrame: (w, h) => {
        if (w && h) setStageRatio(w, h);
        ctx.state.liveShown++;
        window.__hadFrame = true;
        if (window.__waitingFirstFrame) {
          window.__waitingFirstFrame = false;
          const li = document.getElementById('liveInfo');
          if (li) li.textContent = '';
        }
        showMseSurface();
      },
      onFrame: (decoded, errors) => {
        ctx.state.liveShown++; // fps 按已显示帧差分，MSE 不增会恒显 0
        channelFailures = 0;
        if (ctx.state.liveFrames % 20 === 0) $('#liveInfo').textContent = t('live_frames_dec', ctx.state.liveFrames, decoded, errors);
      },
      onError: () => { $('#liveInfo').textContent = t('live_resync'); },
      onRepeatedError: () => { if (liveChannel === 'mse') downgradeChannel(); },
      onUnsupported: () => { if (liveChannel === 'mse') downgradeChannel(); },
    });
  }
  if (ctx.video && !hls) {
    // HLS 播放器轮询观看状态启停（ctx.hlsActive/hlsDeviceId 由
    // live.js 提供）；帧不经 WS 解码，首帧/帧数由 <video> 回报。
    hls = createHlsPlayer({
      video: ctx.video,
      isActive: () => liveChannel === 'hls' && !!(ctx.hlsActive && ctx.hlsActive()),
      getDeviceId: () => (ctx.hlsDeviceId ? ctx.hlsDeviceId() : ''),
      getViewerId: () => (ctx.hlsViewerId ? ctx.hlsViewerId() : ''),
      onFirstFrame: (w, h) => {
        channelFailures = 0;
        if (w && h) setStageRatio(w, h);
        ctx.state.liveShown++;
        window.__hadFrame = true;
        if (window.__waitingFirstFrame) {
          window.__waitingFirstFrame = false;
          const li = document.getElementById('liveInfo');
          if (li) li.textContent = '';
        }
        showMseSurface();
      },
      onFrames: delta => {
        ctx.state.liveFrames += delta;
        ctx.state.liveShown += delta;
        if (ctx.state.liveFrames % 20 < delta) $('#liveInfo').textContent = t('live_frames', ctx.state.liveFrames);
      },
      onError: () => { $('#liveInfo').textContent = t('live_resync'); if (liveChannel === 'hls') noteChannelFailure(); },
      onPlayRejected: () => { $('#liveInfo').textContent = t('live_unsupported'); },
    });
  }
  bindStageFit();
  scheduleStageFit();
}

export function resetScreen() {
  vConfigured = false; vDecoded = 0; vErrors = 0; vCodec = null; vNeedKey = true;
  try { vdec && vdec.reset(); } catch (_) {}
  if (mse) mse.reset();
  if (hls) hls.reset();
}

function initDecoder() {
  if (vdec || !hasWebCodecs) return;
  vdec = new VideoDecoder({
    output: frame => {
      try {
        setStageRatio(frame.displayWidth, frame.displayHeight);
        if (ctx.canvas.width !== frame.displayWidth || ctx.canvas.height !== frame.displayHeight) {
          ctx.canvas.width = frame.displayWidth;
          ctx.canvas.height = frame.displayHeight;
        }
        paint.drawImage(frame, 0, 0);
        vDecoded++;
        ctx.state.liveShown++;
        window.__hadFrame = true;
        if (window.__waitingFirstFrame) {
          window.__waitingFirstFrame = false;
          const li = document.getElementById('liveInfo');
          if (li) li.textContent = '';
        }
        showSurface();
      } finally { frame.close(); }
    },
    error: () => { vErrors++; vConfigured = false; vNeedKey = true; requestKeyframe(); try { vdec.reset(); } catch (_) {} if (liveChannel === 'webcodecs') noteChannelFailure(); },
  });
}

export function requestKeyframe() {
  const now = performance.now();
  if (now - lastKFReq < 500) return;
  lastKFReq = now;
  ctx.sendRaw('keyframe');
}

// 重开/切 WS 时立即连发关键帧请求，覆盖 durationMs（默认 2s≈2 个 GOP），
// 催促设备尽快出 IDR。此后若仍一帧未到（首个 IDR 被 RTC 路由吞掉、
// 编码器合并催帧、静止画面不产帧），降为每秒一次持续催帧直到有帧
// 到达：此前连发结束就停，无帧时 decodeH264 的 vNeedKey 催帧也无从
// 触发，页面永久 0fps 卡“连接中（正在请求关键帧）”，只能靠切换
// 设备画面产帧恢复。最长持续 2 分钟，设备真死时不无限发。
export function burstKeyframes(durationMs) {
  stopBurst();
  const start = Date.now();
  const end = start + (durationMs || 2000);
  const framesAtStart = ctx.state.liveFrames;
  let tick = 0;
  try { ctx.sendRaw('keyframe'); } catch (_) {}
  burstTimer = setInterval(() => {
    tick++;
    if (!ctx.state.livePlaying || Date.now() - start > 120000) { stopBurst(); return; }
    if (Date.now() <= end) {
      try { ctx.sendRaw('keyframe'); } catch (_) {}
      return;
    }
    // HLS 首帧延迟 3~5 秒是固有延迟：首轮后不再持续催 IDR，
    // 免设备频繁关键帧损码率/分片质量（服务端 playlist 轮询会催）。
    if (liveChannel === 'hls') { stopBurst(); return; }
    if (ctx.state.liveFrames !== framesAtStart) { stopBurst(); return; }
    if (tick % 3 === 0) { try { ctx.sendRaw('keyframe'); } catch (_) {} }
  }, 300);
}

export function stopBurst() {
  if (burstTimer) { clearInterval(burstTimer); burstTimer = null; }
}

export function showSurface() {
  ctx.canvas.hidden = false;
  ctx.img.hidden = true;
  if (ctx.video) ctx.video.hidden = true;
  ctx.placeholder.hidden = true;
}

function showMseSurface() {
  if (ctx.video) ctx.video.hidden = false;
  ctx.canvas.hidden = true;
  ctx.img.hidden = true;
  ctx.placeholder.hidden = true;
}

export function onConfig(cfg) {
  if (!cfg || !cfg.codec) return;
  if (ctx && ctx.state && !ctx.state.livePlaying) return; // 停止后迟到 config 不重建播放器
  // 编码配置里带真实输出宽高：虚拟屏/不同分辨率设备在首帧解码前就能把舞台比例摆正，
  // 避免先按上一块屏幕的比例显示、首帧到达后再跳一下。
  if (cfg.width && cfg.height) setStageRatio(cfg.width, cfg.height);
  if (liveChannel === 'hls') return; // HLS 由服务端封装，config 不参与解码
  if (liveChannel === 'none') { $('#liveInfo').textContent = t('live_unsupported'); return; }
  if (liveChannel === 'mse') {
    // MSE 回退：用 config 的 SPS/PPS 建 fMP4 init；建不了明确报不支持，不假装连接中
    if (!mseSupported(cfg.codec)) { downgradeChannel(); return; }
    if (mse && !mse.setConfig(cfg)) {
      // SPS/PPS 缺失等关键帧内嵌；5 秒仍建不起来明确降级/报错，不永久连接中
      setTimeout(() => {
        if (liveChannel === 'mse' && ctx.state.livePlaying && mse && !mse.active) downgradeChannel();
      }, 5000);
    }
    return;
  }
  // 已用同一编码配置过就跳过（设备每个关键帧都会带 config，避免重复 configure 反复重置解码器）
  if (vConfigured && cfg.codec === vCodec) return;
  initDecoder();
  // 同步 configure：避免异步 isConfigSupported 期间到达的首个关键帧被丢弃。
  // 手机浏览器对 optimizeForLatency 的支持不一致，带它 configure 抛错时
  // 退回基础配置再试，不能直接判未配置黑屏等下一轮 config（同 codec
  // 重发会被上面的跳过逻辑挡住、永远恢复不了）。
  vConfigured = false;
  for (const conf of [{ codec: cfg.codec, optimizeForLatency: true }, { codec: cfg.codec }]) {
    try { vdec.configure(conf); vConfigured = true; vCodec = cfg.codec; break; } catch (_) {}
  }
  if (!vConfigured) { vCodec = null; requestKeyframe(); }
  if (window.VideoDecoder && VideoDecoder.isConfigSupported) {
    VideoDecoder.isConfigSupported({ codec: cfg.codec, optimizeForLatency: true }).then(r => {
      if (!r.supported && liveChannel === 'webcodecs') downgradeChannel();
    }).catch(() => {});
  }
}

function noteFrame(source, bytes) {
  ctx.state.liveFrames++;
  ctx.state.liveBytes = (ctx.state.liveBytes || 0) + (bytes || 0);
  if (source === 'rtc') {
    ctx.setTransport('rtc', { k: 'xport_detail_frames_rtc', a: [{ k: 'xport_path_' + (ctx.state.transportPath || 'direct') }, ctx.state.liveFrames] });
  } else {
    ctx.setTransport('ws', { k: 'xport_detail_frames_ws', a: [ctx.state.liveFrames] });
  }
}

// 直接把 H.264 Annex-B 字节送进 WebCodecs 解码（二进制路径省去 base64 解码）
function decodeH264(bytes, key) {
  if (liveChannel === 'hls') return; // HLS 帧走服务端分片，WS 视频帧不解码
  if (liveChannel === 'mse') { if (mse) mse.feed(bytes, key); return; }
  if (!vConfigured || !vdec) { requestKeyframe(); return; }
  // 重同步中：上游丢过帧，delta 引用已断裂 → 跳过，等关键帧再恢复
  if (!key && vNeedKey) { requestKeyframe(); return; }
  // 解码背压：手机解码/绘制跟不上帧率时 decodeQueueSize 无限积压，
  // 延迟越拉越大直至解码器报错黑屏（电脑解码快不易撞上）。积压超限
  // 丢 delta 并要关键帧，队列排空后从 IDR 恢复；关键帧到时队列仍
  // 严重积压则 reset+重 configure 清掉过期帧再解这一帧。
  const queued = typeof vdec.decodeQueueSize === 'number' ? vdec.decodeQueueSize : 0;
  if (!key && queued > 10) { vNeedKey = true; requestKeyframe(); return; }
  if (key && queued > 30 && vCodec) {
    try { vdec.reset(); vdec.configure({ codec: vCodec, optimizeForLatency: true }); } catch (_) {
      try { vdec.configure({ codec: vCodec }); } catch (_) { vConfigured = false; }
    }
  }
  if (key) vNeedKey = false;
  try { vdec.decode(new EncodedVideoChunk({ type: key ? 'key' : 'delta', timestamp: (vTs += 1000), data: bytes })); }
  catch (_) { vNeedKey = true; requestKeyframe(); }
  if (ctx.state.liveFrames % 20 === 0) $('#liveInfo').textContent = t('live_frames_dec', ctx.state.liveFrames, vDecoded, vErrors);
}

// 服务端缓冲满丢弃视频帧（参考链断裂）→ 进入重同步：跳过 delta，请求并等待下一个关键帧
export function onResync() {
  if (ctx && ctx.state && !ctx.state.livePlaying) return;
  if (liveChannel === 'hls') return; // HLS 参考链在服务端分片内，与 WS 队列无关
  vNeedKey = true;
  if (mse) mse.noteResync();
  requestKeyframe();
  $('#liveInfo').textContent = t('live_resync');
}

// 用 Blob URL 渲染 JPEG，避免把 JPEG 再转成 base64 data URL
let jpegUrl = null;
function showJpegBytes(bytes) {
  if (!bytes || !bytes.length) return;
  const url = URL.createObjectURL(new Blob([bytes], { type: 'image/jpeg' }));
  const old = jpegUrl;
  jpegUrl = url;
  // 旧 URL 延迟释放，避免正在解码的 <img> 立刻断源
  if (old) setTimeout(function () { URL.revokeObjectURL(old); }, 2000);
  if (ctx.img) {
    if (!ctx.img.__bbErrHooked) {
      ctx.img.__bbErrHooked = true;
      ctx.img.addEventListener('error', function () {
        const li = document.getElementById('liveInfo');
        if (li) li.textContent = t('live_jpeg_invalid');
      });
    }
    if (!ctx.img.__bbRatioHooked) {
      ctx.img.__bbRatioHooked = true;
      ctx.img.addEventListener('load', function () { setStageRatio(ctx.img.naturalWidth, ctx.img.naturalHeight); });
    }
    ctx.img.src = url;
    ctx.img.hidden = false;
    ctx.canvas.hidden = true;
    if (ctx.video) ctx.video.hidden = true;
    ctx.placeholder.hidden = true;
  } else if (paint) {
    const im = new Image();
    im.onload = function () {
      setStageRatio(im.naturalWidth, im.naturalHeight);
      if (ctx.canvas.width !== im.naturalWidth || ctx.canvas.height !== im.naturalHeight) {
        ctx.canvas.width = im.naturalWidth; ctx.canvas.height = im.naturalHeight;
      }
      paint.drawImage(im, 0, 0);
      ctx.canvas.hidden = false;
      ctx.placeholder.hidden = true;
    };
    im.src = url;
  }
  ctx.state.liveShown++;
  window.__hadFrame = true;
  if (window.__waitingFirstFrame) {
    window.__waitingFirstFrame = false;
    const li = document.getElementById('liveInfo');
    if (li) li.textContent = '';
  }
  if (ctx.state.liveFrames % 10 === 0) $('#liveInfo').textContent = t('live_frames', ctx.state.liveFrames);
}

// 二进制媒体帧：byte0=kind(1=视频帧, 2=JPEG 截屏), byte1=flags(视频 bit0=关键帧), 其余为负载
export function onBinary(u8) {
  if (!ctx.state.livePlaying || !u8 || u8.length < 2) return;
  if (u8[0] === 1) {
    // RTC 已接管视频后，迟到的 WS 视频帧直接丢弃，避免两路参考链交叉花屏。
    if (ctx.state.transport === 'rtc') return;
    noteFrame('ws', u8.length);
    decodeH264(u8.subarray(2), (u8[1] & 1) !== 0);
  } else if (u8[0] === 2) {
    noteFrame('ws', u8.length);
    showJpegBytes(u8.subarray(2));
  }
}

/** RTC DataChannel 重组后的 H.264 负载；与 WS 路径共用同一个 WebCodecs 解码器。 */
export function onRtcVideo(bytes, key) {
  if (!ctx || !ctx.state.livePlaying || !bytes || !bytes.length) return;
  noteFrame('rtc', bytes.length);
  decodeH264(bytes, key);
}
