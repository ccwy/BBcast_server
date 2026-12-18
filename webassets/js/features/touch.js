// 画布坐标穿透：down/move/up 流式触控（点按 / 滑动 / 长按后拖动）/ 滚轮 + 点击涟漪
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

  // 流式触控：按下即下发 down、移动节流下发 move、松手下发 up，
  // 设备端按真实手指轨迹注入，长按弹出菜单后继续拖动（拖桌面图标）成立；
  // 旧离散 tap/swipe/long 在长按触发后拖动会被吞。
  let ptr = null;
  const onStageUi = e => !!(e.target && e.target.closest && e.target.closest('[data-touch-ignore]'));
  // 播放区禁止鼠标右键菜单（全屏三键浮层除外）；右键按下也不当触控点按
  stage.addEventListener('contextmenu', e => { if (!onStageUi(e)) e.preventDefault(); });
  stage.addEventListener('dragstart', e => e.preventDefault());
  stage.addEventListener('pointerdown', e => {
    if (!ctx.state.livePlaying || onStageUi(e) || ptr) return;
    if (!e.isPrimary || (e.pointerType === 'mouse' && e.button !== 0)) return;
    e.preventDefault(); ripple(e.clientX, e.clientY);
    const p = norm(e.clientX, e.clientY);
    ptr = { id: e.pointerId, x: p.x, y: p.y, sentAt: performance.now() };
    sendTouch({ a: 'down', x: p.x, y: p.y });
    try { stage.setPointerCapture(e.pointerId); } catch (_) {}
  });
  stage.addEventListener('pointermove', e => {
    if (!ptr || e.pointerId !== ptr.id) return;
    const p = norm(e.clientX, e.clientY);
    const now = performance.now();
    // 节流：16ms 内的小移动合并，up 时带最终坐标不丢落点
    if (now - ptr.sentAt < 16 && Math.abs(p.x - ptr.x) < 0.01 && Math.abs(p.y - ptr.y) < 0.01) return;
    ptr.x = p.x; ptr.y = p.y; ptr.sentAt = now;
    sendTouch({ a: 'move', x: p.x, y: p.y });
  });
  const end = (a) => e => {
    if (!ptr || e.pointerId !== ptr.id) return;
    const p = norm(e.clientX, e.clientY);
    ptr = null;
    sendTouch({ a, x: p.x, y: p.y });
  };
  stage.addEventListener('pointerup', end('up'));
  stage.addEventListener('pointercancel', end('cancel'));
  // 按住时切页/关页/失焦：补发 cancel 释放设备端手指，防粘住
  const release = () => { if (ptr) { const p = ptr; ptr = null; sendTouch({ a: 'cancel', x: p.x, y: p.y }); } };
  window.addEventListener('pagehide', release);
  window.addEventListener('blur', release);
  stage.addEventListener('wheel', e => {
    if (!ctx.state.livePlaying || onStageUi(e)) return;
    e.preventDefault();
    const p = norm(e.clientX, e.clientY);
    sendTouch({ a: 'scroll', x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });
}
