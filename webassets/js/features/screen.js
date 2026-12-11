// 截屏帧解析、WebCodecs H.264 解码、关键帧请求、画面表面切换
import { $ } from '../core/dom.js';
import { t } from '../core/i18n.js';

let ctx = null;
let paint = null;
const hasWebCodecs = ('VideoDecoder' in window);
let vdec = null, vConfigured = false, vTs = 0, lastKFReq = 0, vDecoded = 0, vErrors = 0, vCodec = null, vNeedKey = true;
let burstTimer = null;

// 舞台按“画面真实比例 + 当前可视区域”计算尺寸，避免手机横屏时固定 16:9
// 比浏览器可视高度还高，画面被挤出屏幕或只剩一截。
let stageRatio = 16 / 9;
let stageFitBound = false;
let fitRaf = 0;
let fitTimer = 0;

function setStageRatio(w, h) {
  if (!w || !h) return;
  const r = w / h;
  // 过滤异常帧尺寸，避免把舞台拉成一条线
  if (!isFinite(r) || r < 0.2 || r > 5) return;
  if (Math.abs(r - stageRatio) < 0.002) return;
  stageRatio = r;
  scheduleStageFit();
}

function fitStage() {
  fitRaf = 0;
  const stage = ctx && ctx.stage;
  if (!stage || !stage.isConnected) return;
  if (document.fullscreenElement === stage || stage.webkitDisplayingFullscreen) return;
  const parent = stage.parentElement;
  if (!parent) return;
  const vv = window.visualViewport;
  const vh = (vv && vv.height) ? vv.height : window.innerHeight;
  const rect = stage.getBoundingClientRect();
  // 用文档内偏移而不是滚动后的 top：页面滚动时舞台尺寸保持稳定，不会忽大忽小
  const top = Math.max(0, rect.top + (window.scrollY || document.documentElement.scrollTop || 0));
  // 只按视口剩余高度缩放；手机横屏地址栏/导航占用更多高度时也随之变小
  const availH = Math.max(120, vh - top - 12);
  const availW = parent.clientWidth;
  if (!availW) return;
  const w = Math.max(1, Math.min(availW, availH * stageRatio));
  stage.style.setProperty('aspect-ratio', String(stageRatio));
  stage.style.width = Math.floor(w) + 'px';
  stage.style.maxWidth = '100%';
}

function scheduleStageFit() {
  if (fitRaf) return;
  fitRaf = requestAnimationFrame(fitStage);
}

function bindStageFit() {
  if (stageFitBound) return;
  stageFitBound = true;
  const later = function () {
    clearTimeout(fitTimer);
    fitTimer = setTimeout(scheduleStageFit, 120);
  };
  window.addEventListener('resize', later, { passive: true });
  window.addEventListener('orientationchange', later, { passive: true });
  if (window.visualViewport) {
    window.visualViewport.addEventListener('resize', later, { passive: true });
  }
  document.addEventListener('fullscreenchange', function () {
    const stage = ctx && ctx.stage;
    if (stage && document.fullscreenElement === stage) {
      stage.style.width = '';
      stage.style.maxWidth = '';
      stage.style.aspectRatio = '';
    } else {
      scheduleStageFit();
    }
  });
  // 页面内面板展开/收起会改变舞台上方高度，重新量一次
  if (window.ResizeObserver && ctx.stage && ctx.stage.parentElement) {
    try { new ResizeObserver(scheduleStageFit).observe(ctx.stage.parentElement); } catch (_) {}
  }
}

export function initScreen(c) {
  ctx = c;
  paint = ctx.canvas.getContext('2d');
  bindStageFit();
  // 首帧前先按当前视口约束一次，避免固定 16:9 在手机横屏撑出首屏
  scheduleStageFit();
}

export function resetScreen() {
  vConfigured = false; vDecoded = 0; vErrors = 0; vCodec = null; vNeedKey = true;
  try { vdec && vdec.reset(); } catch (_) {}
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
    error: () => { vErrors++; vConfigured = false; vNeedKey = true; requestKeyframe(); try { vdec.reset(); } catch (_) {} },
  });
}

export function requestKeyframe() {
  const now = performance.now();
  if (now - lastKFReq < 500) return;
  lastKFReq = now;
  ctx.sendRaw('keyframe');
}

// 重开时立即连发关键帧请求，覆盖 durationMs（默认 2s≈2 个 GOP），催促设备尽快出 IDR
export function burstKeyframes(durationMs) {
  stopBurst();
  const end = Date.now() + (durationMs || 2000);
  try { ctx.sendRaw('keyframe'); } catch (_) {}
  burstTimer = setInterval(() => {
    if (!ctx.state.livePlaying || Date.now() > end) { stopBurst(); return; }
    try { ctx.sendRaw('keyframe'); } catch (_) {}
  }, 300);
}

export function stopBurst() {
  if (burstTimer) { clearInterval(burstTimer); burstTimer = null; }
}

export function showSurface() {
  ctx.canvas.hidden = false;
  ctx.img.hidden = true;
  ctx.placeholder.hidden = true;
}

export function onConfig(cfg) {
  if (!cfg || !cfg.codec) return;
  if (!hasWebCodecs) { $('#liveInfo').textContent = t('live_unsupported'); return; }
  // 已用同一编码配置过就跳过（设备每个关键帧都会带 config，避免重复 configure 反复重置解码器）
  if (vConfigured && cfg.codec === vCodec) return;
  initDecoder();
  // 同步 configure：避免异步 isConfigSupported 期间到达的首个关键帧被丢弃
  try { vdec.configure({ codec: cfg.codec, optimizeForLatency: true }); vConfigured = true; vCodec = cfg.codec; }
  catch (_) { vConfigured = false; vCodec = null; }
  if (window.VideoDecoder && VideoDecoder.isConfigSupported) {
    VideoDecoder.isConfigSupported({ codec: cfg.codec, optimizeForLatency: true }).then(r => {
      if (!r.supported) $('#liveInfo').textContent = t('live_unsupported');
    }).catch(() => {});
  }
}

function noteFrame(source) {
  ctx.state.liveFrames++;
  if (source === 'rtc') {
    ctx.setTransport('rtc', (ctx.state.transportPath || 'WebRTC 直连') + ' · 已收 ' + ctx.state.liveFrames + ' 帧');
  } else {
    ctx.setTransport('ws', 'WS 中继 · 已收 ' + ctx.state.liveFrames + ' 帧');
  }
}

// 直接把 H.264 Annex-B 字节送进 WebCodecs 解码（二进制路径省去 base64 解码）
function decodeH264(bytes, key) {
  if (!hasWebCodecs) return;
  if (!vConfigured || !vdec) { requestKeyframe(); return; }
  // 重同步中：上游丢过帧，delta 引用已断裂 → 跳过，等关键帧再恢复
  if (!key && vNeedKey) { requestKeyframe(); return; }
  if (key) vNeedKey = false;
  try { vdec.decode(new EncodedVideoChunk({ type: key ? 'key' : 'delta', timestamp: (vTs += 1000), data: bytes })); }
  catch (_) { vNeedKey = true; requestKeyframe(); }
  if (ctx.state.liveFrames % 20 === 0) $('#liveInfo').textContent = t('live_frames_dec', ctx.state.liveFrames, vDecoded, vErrors);
}

// 服务端缓冲满丢弃视频帧（参考链断裂）→ 进入重同步：跳过 delta，请求并等待下一个关键帧
export function onResync() {
  vNeedKey = true;
  requestKeyframe();
  $('#liveInfo').textContent = '画面丢帧，等待关键帧重同步…';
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
        if (li) li.textContent = '画面解码失败：收到的 JPEG 无效';
      });
    }
    if (!ctx.img.__bbRatioHooked) {
      ctx.img.__bbRatioHooked = true;
      ctx.img.addEventListener('load', function () { setStageRatio(ctx.img.naturalWidth, ctx.img.naturalHeight); });
    }
    ctx.img.src = url;
    ctx.img.hidden = false;
    ctx.canvas.hidden = true;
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
    noteFrame('ws');
    decodeH264(u8.subarray(2), (u8[1] & 1) !== 0);
  } else if (u8[0] === 2) {
    noteFrame('ws');
    showJpegBytes(u8.subarray(2));
  }
}

/** RTC DataChannel 重组后的 H.264 负载；与 WS 路径共用同一个 WebCodecs 解码器。 */
export function onRtcVideo(bytes, key) {
  if (!ctx || !ctx.state.livePlaying || !bytes || !bytes.length) return;
  noteFrame('rtc');
  decodeH264(bytes, key);
}
