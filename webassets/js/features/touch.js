// 画布坐标穿透：点按 / 滑动 / 长按 / 滚轮 + 点击涟漪
// 兼容两种渲染：
//   - 实时画面：canvas(H.264 WebCodecs) 渲染；
//   - 看屏模式：<img> 渲染 JPEG 截屏。
// 关键修复：
//   1) 事件统一绑定到 stage 容器（看屏模式下 canvas 是 hidden 的，绑在 canvas 上根本收不到事件 → 穿透失效）；
//   2) 归一化坐标按「当前可见媒体元素」的原始尺寸 + object-fit:contain 的实际内容区换算（消除黑边导致的偏移）。
import { $ } from '../core/dom.js';
import { t } from '../core/i18n.js';
import { permOk } from './diag.js';

function denyTouchHint() {
  const el = $('#liveInfo');
  if (el) el.textContent = t('live_need_a11y_hint');
}

export function setupTouch(ctx) {
  const stage = ctx.stage;

  // 允许 stage 上的指针事件，禁用浏览器默认手势/滚动，保证滑动不误触发页面滚动
  try { stage.style.touchAction = 'none'; } catch (_) {}

  function sendTouch(obj) {
    // ADB 触控不依赖无障碍；无障碍被阻止时只要 ADB 已授权仍然可以点按/滑动
    const a11y = permOk('accessibility');
    const adb = permOk('adb');
    if (a11y === false && adb !== true) { denyTouchHint(); return; }
    ctx.send(JSON.stringify(Object.assign({ type: 'touch' }, obj)));
  }

  // 当前正在显示的媒体元素及其原始像素尺寸（用于 object-fit:contain 的留边换算）
  function visibleMedia() {
    const els = ctx.els || {};
    const img = ctx.img || els.img;
    if (img && !img.hidden && img.naturalWidth > 0) return { el: img, iw: img.naturalWidth, ih: img.naturalHeight };
    const c = ctx.canvas || els.canvas;
    return { el: c, iw: c ? (c.width || 1) : 1, ih: c ? (c.height || 1) : 1 };
  }

  // 把屏幕坐标映射为相对「画面内容区」的 0~1 归一化坐标（与元素大小、黑边、letterbox 无关）
  function norm(clientX, clientY) {
    const { el, iw, ih } = visibleMedia();
    const rect = el.getBoundingClientRect();
    const scale = Math.min(rect.width / iw, rect.height / ih);
    const dispW = iw * scale, dispH = ih * scale;
    const offX = rect.left + (rect.width - dispW) / 2;
    const offY = rect.top + (rect.height - dispH) / 2;
    return {
      x: Math.min(1, Math.max(0, (clientX - offX) / dispW)),
      y: Math.min(1, Math.max(0, (clientY - offY) / dispH)),
    };
  }

  function ripple(clientX, clientY) {
    const rect = stage.getBoundingClientRect();
    const el = document.createElement('div');
    el.className = 'ripple';
    el.style.left = (clientX - rect.left) + 'px';
    el.style.top = (clientY - rect.top) + 'px';
    stage.appendChild(el);
    setTimeout(() => el.remove(), 430);
  }

  let ptr = null, longTimer = null;
  const cancelLong = () => { if (longTimer) { clearTimeout(longTimer); longTimer = null; } };

  const onStageUi = e => !!(e.target && e.target.closest && e.target.closest('[data-touch-ignore]'));
  stage.addEventListener('pointerdown', e => {
    if (!ctx.state.livePlaying || onStageUi(e)) return;
    e.preventDefault(); ripple(e.clientX, e.clientY);
    const p = norm(e.clientX, e.clientY);
    ptr = { x0: p.x, y0: p.y, t0: performance.now(), moved: false, longFired: false };
    cancelLong();
    longTimer = setTimeout(() => { if (ptr && !ptr.moved) { ptr.longFired = true; sendTouch({ a: 'long', x: ptr.x0, y: ptr.y0 }); } }, 650);
    try { stage.setPointerCapture(e.pointerId); } catch (_) {}
  });
  stage.addEventListener('pointermove', e => {
    if (!ptr) return;
    const p = norm(e.clientX, e.clientY);
    if (Math.abs(p.x - ptr.x0) > 0.02 || Math.abs(p.y - ptr.y0) > 0.02) { ptr.moved = true; cancelLong(); }
  });
  const end = e => {
    if (!ptr) return;
    cancelLong();
    const p = norm(e.clientX, e.clientY);
    const dt = performance.now() - ptr.t0;
    if (!ptr.longFired) {
      if (!ptr.moved && dt < 350) sendTouch({ a: 'tap', x: ptr.x0, y: ptr.y0 });
      else if (ptr.moved) sendTouch({ a: 'swipe', x: ptr.x0, y: ptr.y0, x2: p.x, y2: p.y, ms: Math.min(600, Math.max(80, dt)) });
    }
    ptr = null;
  };
  stage.addEventListener('pointerup', end);
  stage.addEventListener('pointercancel', () => { cancelLong(); ptr = null; });
  stage.addEventListener('wheel', e => {
    if (!ctx.state.livePlaying || onStageUi(e)) return;
    e.preventDefault();
    const p = norm(e.clientX, e.clientY);
    sendTouch({ a: 'scroll', x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });
}
