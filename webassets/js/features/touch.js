// 画布坐标穿透：短点按走离散 tap、滑动/长按后拖动走 down/move/up 流式触控 / 滚轮 + 点击涟漪
// 兼容两种渲染：
//   - 实时画面：canvas(H.264 WebCodecs) 渲染；
//   - 看屏模式：<img> 渲染 JPEG 截屏。
// 关键修复：
//   1) 事件统一绑定到 stage 容器（看屏模式下 canvas 是 hidden 的，绑在 canvas 上根本收不到事件 → 穿透失效）；
//   2) 归一化坐标按「当前可见媒体元素」的原始尺寸 + object-fit:contain 的实际内容区换算（消除黑边导致的偏移）。
import { $ } from '../core/dom.js';
import { t } from '../core/i18n.js';
import { permOk, accessibilityReady } from './diag.js';

function denyTouchHint(virtual) {
  const el = $('#liveInfo');
  if (el) el.textContent = t(virtual ? 'live_need_adb' : 'live_need_a11y_hint');
}

export function setupTouch(ctx) {
  const stage = ctx.stage;

  // 允许 stage 上的指针事件，禁用浏览器默认手势/滚动，保证滑动不误触发页面滚动
  try { stage.style.touchAction = 'none'; } catch (_) {}

  function sendTouch(obj) {
    // 与三键同一口径：无障碍已绑定或 ADB 已授权才发触控，未上报也不放行
    // 点击后报错；虚拟屏坐标注入只走 ADB，无障碍可用也不能替代。
    const virtual = !!(ctx.state && ctx.state.virtualMode);
    const adb = permOk('adb');
    if (virtual ? adb !== true : (accessibilityReady() !== true && adb !== true)) {
      denyTouchHint(virtual); return;
    }
    ctx.send(JSON.stringify(Object.assign({ type: 'touch' }, obj)));
  }

  // 当前正在显示的媒体元素及其原始像素尺寸（用于 object-fit:contain 的留边换算）
  function visibleMedia() {
    const els = ctx.els || {};
    const img = ctx.img || els.img;
    if (img && !img.hidden && img.naturalWidth > 0) return { el: img, iw: img.naturalWidth, ih: img.naturalHeight };
    const c = ctx.canvas || els.canvas;
    if (c && !c.hidden) return { el: c, iw: c.width || 1, ih: c.height || 1 };
    // 媒体都隐藏/首帧未到：按 stage 本身换算（舞台比例已按画面比例
    // 摆正），不拿隐藏元素的 0 尺寸 rect 算出 NaN/边角坐标。
    return { el: stage, iw: stage.clientWidth || 1, ih: stage.clientHeight || 1 };
  }

  // 内容区快照：按下时定格，拖动中画面尺寸变化坐标不跳变。
  function contentSnap() {
    const { el, iw, ih } = visibleMedia();
    const rect = el.getBoundingClientRect();
    if (!rect.width || !rect.height || !iw || !ih) return null;
    const scale = Math.min(rect.width / iw, rect.height / ih);
    const dispW = iw * scale, dispH = ih * scale;
    return { offX: rect.left + (rect.width - dispW) / 2, offY: rect.top + (rect.height - dispH) / 2, dispW, dispH };
  }
  // 把屏幕坐标映射为相对「画面内容区」的 0~1 归一化坐标；黑边外
  // 标记 outside，点按/滚轮直接忽略不钳到边缘误触，拖动中钳制。
  function norm(clientX, clientY, snap) {
    const s = snap || contentSnap();
    if (!s) return { x: 0.5, y: 0.5, outside: true };
    const rx = (clientX - s.offX) / s.dispW;
    const ry = (clientY - s.offY) / s.dispH;
    return {
      x: Math.min(1, Math.max(0, rx)),
      y: Math.min(1, Math.max(0, ry)),
      outside: rx < 0 || rx > 1 || ry < 0 || ry > 1,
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

  // 先分类再注入：短点按在松手时发离散 tap（设备端原有可靠路径）；
  // 移动超阈值（滑动）或按住超 500ms（长按）才开始 down/move/up 流式触控，
  // 设备端按真实手指轨迹注入，长按弹出菜单后继续拖动（拖桌面图标）成立。
  // 阈值必须对齐 Android 长按超时（500ms）：此前 300ms 就注入 down，
  // 普通单击（按住 300~500ms）也进流式，down/up 两条注入命令的执行时延
  // 把设备端实际按住时长拉过长按线，单击被当成长按（弹菜单、不点击）。
  // 500ms 内松手一律离散 tap，设备端从未收到 down，不可能误判长按。
  const LONG_PRESS_MS = 500;
  let ptr = null;
  const onStageUi = e => !!(e.target && e.target.closest && e.target.closest('[data-touch-ignore]'));
  // 播放区禁止鼠标右键菜单（全屏三键浮层除外）；右键按下也不当触控点按
  stage.addEventListener('contextmenu', e => { if (!onStageUi(e)) e.preventDefault(); });
  stage.addEventListener('dragstart', e => e.preventDefault());
  // 长按选中兜底：CSS user-select/touch-callout 之外再拦 selectstart，
  // 并清掉按下前已存在的选区，防 iOS 弹出拷贝/搜索菜单盖住画面。
  stage.addEventListener('selectstart', e => { if (!onStageUi(e)) e.preventDefault(); });
  const stageImg = stage.querySelector('img');
  if (stageImg) stageImg.draggable = false;
  const startStream = (cur) => {
    // 只认本次按下的会话：旧定时器不得把新一次点击提前拖进流式
    if (!cur || ptr !== cur || cur.streamed) return;
    cur.streamed = true;
    cur.sentAt = performance.now();
    cur.sentX = cur.x; cur.sentY = cur.y;
    sendTouch({ a: 'down', x: cur.x0, y: cur.y0 });
    if (cur.x !== cur.x0 || cur.y !== cur.y0) sendTouch({ a: 'move', x: cur.x, y: cur.y });
  };
  stage.addEventListener('pointerdown', e => {
    if (!ctx.state.livePlaying || onStageUi(e) || ptr) return;
    if (!e.isPrimary || (e.pointerType === 'mouse' && e.button !== 0)) return;
    const snap = contentSnap();
    const p = norm(e.clientX, e.clientY, snap);
    if (p.outside) return; // 黑边点击不发触控
    e.preventDefault(); ripple(e.clientX, e.clientY);
    try { const sel = window.getSelection && window.getSelection(); if (sel) sel.removeAllRanges(); } catch (_) {}
    // t0 用事件发生时刻而非处理时刻：解码占主线程时 pointerup 处理会迟到，
    // 按处理时刻算时长会把短单击误算成长按
    const cur = {
      id: e.pointerId, x0: p.x, y0: p.y, x: p.x, y: p.y, snap,
      t0: e.timeStamp, sentAt: 0, streamed: false, timer: 0,
    };
    cur.timer = setTimeout(() => startStream(cur), LONG_PRESS_MS);
    ptr = cur;
    try { stage.setPointerCapture(e.pointerId); } catch (_) {}
  });
  stage.addEventListener('pointermove', e => {
    if (!ptr || e.pointerId !== ptr.id) return;
    const p = norm(e.clientX, e.clientY, ptr.snap);
    ptr.x = p.x; ptr.y = p.y;
    if (!ptr.streamed) {
      if (Math.abs(p.x - ptr.x0) > 0.025 || Math.abs(p.y - ptr.y0) > 0.025) {
        clearTimeout(ptr.timer);
        startStream(ptr);
      }
      return;
    }
    const now = performance.now();
    // 节流：16ms 内的小移动合并，up 时带最终坐标不丢落点
    if (now - ptr.sentAt < 16 && Math.abs(p.x - ptr.sentX) < 0.01 && Math.abs(p.y - ptr.sentY) < 0.01) return;
    ptr.sentX = p.x; ptr.sentY = p.y; ptr.sentAt = now;
    sendTouch({ a: 'move', x: p.x, y: p.y });
  });
  const end = (a) => e => {
    if (!ptr || e.pointerId !== ptr.id) return;
    const p = norm(e.clientX, e.clientY, ptr.snap);
    const cur = ptr;
    ptr = null;
    clearTimeout(cur.timer);
    if (cur.streamed) {
      sendTouch({ a, x: p.x, y: p.y });
    } else if (a === 'up') {
      const dt = e.timeStamp - cur.t0;
      if (Math.abs(p.x - cur.x0) > 0.025 || Math.abs(p.y - cur.y0) > 0.025) {
        // 极快滑动没等到 pointermove 就松手：离散 swipe 不丢这次滑动
        sendTouch({ a: 'swipe', x: cur.x0, y: cur.y0, x2: p.x, y2: p.y, ms: Math.min(600, Math.max(80, dt)) });
      } else {
        sendTouch({ a: 'tap', x: cur.x0, y: cur.y0 });
      }
    }
    // 未开始流式就 cancel：设备端从未按下，无需补发
  };
  stage.addEventListener('pointerup', end('up'));
  stage.addEventListener('pointercancel', end('cancel'));
  // 按住时切页/关页/失焦：已流式才补发 cancel 释放设备端手指，防粘住
  const release = () => {
    if (!ptr) return;
    const cur = ptr;
    ptr = null;
    clearTimeout(cur.timer);
    if (cur.streamed) sendTouch({ a: 'cancel', x: cur.x, y: cur.y });
  };
  window.addEventListener('pagehide', release);
  window.addEventListener('blur', release);
  stage.addEventListener('wheel', e => {
    if (!ctx.state.livePlaying || onStageUi(e)) return;
    const p = norm(e.clientX, e.clientY);
    if (p.outside) return;
    e.preventDefault();
    sendTouch({ a: 'scroll', x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });
}
