// 截屏帧解析、WebCodecs H.264 解码、关键帧请求、画面表面切换
import { $ } from '../core/dom.js';
import { t } from '../core/i18n.js';

let ctx = null;
let paint = null;
const hasWebCodecs = ('VideoDecoder' in window);
let vdec = null, vConfigured = false, vTs = 0, lastKFReq = 0, vDecoded = 0, vErrors = 0, vCodec = null, vNeedKey = true;
let burstTimer = null;

export function initScreen(c) {
  ctx = c;
  paint = ctx.canvas.getContext('2d');
}

/** 让舞台宽高比跟随设备实际画面：竖屏设备 9:16，横屏设备 16:9，CSS 再按可用高度等比缩放。 */
function applyStageAspect(w, h) {
  if (!ctx || !ctx.stage || !w || !h) return;
  const ratio = w / h;
  if (!isFinite(ratio) || ratio <= 0) return;
  if (Math.abs((ctx.stage.__bbRatio || 0) - ratio) < 0.005) return;
  ctx.stage.__bbRatio = ratio;
  ctx.stage.style.setProperty('--live-ratio', String(ratio));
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
        if (ctx.canvas.width !== frame.displayWidth || ctx.canvas.height !== frame.displayHeight) {
          ctx.canvas.width = frame.displayWidth;
          ctx.canvas.height = frame.displayHeight;
        }
        applyStageAspect(frame.displayWidth, frame.displayHeight);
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
    if (!ctx.img.__bbLoadHooked) {
      ctx.img.__bbLoadHooked = true;
      ctx.img.addEventListener('load', function () {
        applyStageAspect(this.naturalWidth, this.naturalHeight);
      });
    }
    ctx.img.src = url;
    ctx.img.hidden = false;
    ctx.canvas.hidden = true;
    ctx.placeholder.hidden = true;
  } else if (paint) {
    const im = new Image();
    im.onload = function () {
      if (ctx.canvas.width !== im.naturalWidth || ctx.canvas.height !== im.naturalHeight) {
        ctx.canvas.width = im.naturalWidth; ctx.canvas.height = im.naturalHeight;
      }
      applyStageAspect(im.naturalWidth, im.naturalHeight);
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
