// 画布坐标穿透：点按 / 滑动 / 长按 / 滚轮 + 点击涟漪
import { $ } from '../core/dom.js';
import { t } from '../core/i18n.js';
import { permOk } from './diag.js';

function denyTouchHint() {
  const el = $('#liveInfo');
  if (el) el.textContent = t('live_need_a11y_hint');
}

export function setupTouch(ctx) {
  const canvas = ctx.canvas, stage = ctx.stage;

  function sendTouch(obj) {
    if (permOk('accessibility') === false) { denyTouchHint(); return; }
    ctx.send(JSON.stringify(Object.assign({ type: 'touch' }, obj)));
  }

  function norm(clientX, clientY) {
    const rect = canvas.getBoundingClientRect();
    const cw = canvas.width || 1, ch = canvas.height || 1;
    const scale = Math.min(rect.width / cw, rect.height / ch);
    const dispW = cw * scale, dispH = ch * scale;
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

  canvas.addEventListener('pointerdown', e => {
    if (!ctx.state.livePlaying) return;
    e.preventDefault(); ripple(e.clientX, e.clientY);
    const p = norm(e.clientX, e.clientY);
    ptr = { x0: p.x, y0: p.y, t0: performance.now(), moved: false, longFired: false };
    cancelLong();
    longTimer = setTimeout(() => { if (ptr && !ptr.moved) { ptr.longFired = true; sendTouch({ a: 'long', x: ptr.x0, y: ptr.y0 }); } }, 650);
    try { canvas.setPointerCapture(e.pointerId); } catch (_) {}
  });
  canvas.addEventListener('pointermove', e => {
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
  canvas.addEventListener('pointerup', end);
  canvas.addEventListener('pointercancel', () => { cancelLong(); ptr = null; });
  canvas.addEventListener('wheel', e => {
    if (!ctx.state.livePlaying) return;
    e.preventDefault();
    const p = norm(e.clientX, e.clientY);
    sendTouch({ a: 'scroll', x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });
}
