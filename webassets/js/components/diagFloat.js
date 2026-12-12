// 全局悬浮诊断日志：折叠为圆形按钮，展开为可拖动悬浮窗，每个页面都能看设备日志。
// 位置与展开状态存 localStorage；展开时每 2 秒轮询 /api/state 取设备上报日志。
import { api } from '../core/auth.js';
import { t, onLangChange } from '../core/i18n.js';

const POS_KEY = 'bbcast-diag-float-pos';
const OPEN_KEY = 'bbcast-diag-float-open';
let mounted = false;
let timer = null;
let lastSig = '';

export function mountDiagFloat() {
  if (mounted) return;
  mounted = true;

  const root = document.createElement('div');
  root.className = 'bb-diag-float';
  root.innerHTML = `
    <button type="button" class="bb-diag-fab" title="${t('diag_log')}" aria-label="${t('diag_log')}">
      <svg viewBox="0 0 24 24" width="24" height="24" fill="none" stroke="#fff" stroke-width="2.4" stroke-linecap="round"><path d="M8 6h12M8 12h12M8 18h12"/><circle cx="4" cy="6" r="1.3" fill="#fff" stroke="none"/><circle cx="4" cy="12" r="1.3" fill="#fff" stroke="none"/><circle cx="4" cy="18" r="1.3" fill="#fff" stroke="none"/></svg>
    </button>
    <div class="bb-diag-panel" hidden>
      <div class="bb-diag-head">
        <span class="bb-diag-title">${t('diag_log')}</span>
        <span class="bb-diag-actions">
          <button type="button" class="bb-diag-btn" data-act="copy">⧉</button>
          <button type="button" class="bb-diag-btn" data-act="collapse">—</button>
        </span>
      </div>
      <div class="bb-diag-body"></div>
    </div>`;
  document.body.appendChild(root);

  const fab = root.querySelector('.bb-diag-fab');
  const panel = root.querySelector('.bb-diag-panel');
  const head = root.querySelector('.bb-diag-head');
  const body = root.querySelector('.bb-diag-body');

  const clamp = () => {
    const r = root.getBoundingClientRect();
    const x = Math.min(Math.max(0, r.left), Math.max(0, window.innerWidth - r.width));
    const y = Math.min(Math.max(0, r.top), Math.max(0, window.innerHeight - r.height));
    root.style.left = x + 'px';
    root.style.top = y + 'px';
    root.style.right = 'auto';
    root.style.bottom = 'auto';
  };
  const savePos = () => {
    const r = root.getBoundingClientRect();
    try { localStorage.setItem(POS_KEY, JSON.stringify({ x: r.left, y: r.top })); } catch (_) {}
  };
  try {
    const pos = JSON.parse(localStorage.getItem(POS_KEY) || 'null');
    if (pos && isFinite(pos.x) && isFinite(pos.y)) {
      root.style.left = pos.x + 'px';
      root.style.top = pos.y + 'px';
      root.style.right = 'auto';
      root.style.bottom = 'auto';
    }
  } catch (_) {}

  // 按钮位置单独记忆：展开面板被钳制移位后，关闭时按钮精确回到原位，不自动位移
  let fabPos = null;
  const setOpen = open => {
    if (open) {
      const r = root.getBoundingClientRect();
      fabPos = { x: r.left, y: r.top, right: r.right, bottom: r.bottom };
      panel.hidden = false;
      fab.hidden = true;
      // 面板右下角对齐按钮右下角，再钳制进视口
      const pr = root.getBoundingClientRect();
      root.style.left = (fabPos.right - pr.width) + 'px';
      root.style.top = (fabPos.bottom - pr.height) + 'px';
      root.style.right = 'auto';
      root.style.bottom = 'auto';
      clamp();
    } else {
      panel.hidden = true;
      fab.hidden = false;
      if (fabPos) {
        root.style.left = fabPos.x + 'px';
        root.style.top = fabPos.y + 'px';
        root.style.right = 'auto';
        root.style.bottom = 'auto';
        clamp();
        savePos();
      }
    }
    try { localStorage.setItem(OPEN_KEY, open ? '1' : '0'); } catch (_) {}
    if (open) {
      refresh();
      if (!timer) timer = setInterval(refresh, 2000);
    } else if (timer) {
      clearInterval(timer);
      timer = null;
    }
  };

  async function refresh() {
    try {
      const r = await api('/api/state');
      if (!r.ok) return;
      const m = await r.json();
      const logs = (m && m.logs) || [];
      const sig = logs.length + '|' + (logs[logs.length - 1] || '');
      if (sig === lastSig) return;
      lastSig = sig;
      // 默认跟随最新；向上翻看历史时保持位置
      const nearBottom = body.scrollHeight - body.scrollTop - body.clientHeight < 48;
      const oldHeight = body.scrollHeight;
      const oldTop = body.scrollTop;
      body.textContent = logs.slice(-((m && m.diagLogLines) || 500)).join('\n') || t('dev_wait');
      if (nearBottom) body.scrollTop = body.scrollHeight;
      else body.scrollTop = Math.max(0, oldTop + (body.scrollHeight - oldHeight));
    } catch (_) { /* 轮询失败下轮再试 */ }
  }

  // 拖动：圆形按钮与展开面板标题栏都可拖；移动超过阈值视为拖动，不触发点击展开
  const makeDraggable = (handle, onTap) => {
    handle.addEventListener('pointerdown', e => {
      if (e.target.closest('.bb-diag-btn')) return;
      const startX = e.clientX, startY = e.clientY;
      const rect = root.getBoundingClientRect();
      let moved = false;
      handle.setPointerCapture(e.pointerId);
      const move = ev => {
        const dx = ev.clientX - startX, dy = ev.clientY - startY;
        if (Math.abs(dx) + Math.abs(dy) > 6) moved = true;
        if (!moved) return;
        root.style.left = (rect.left + dx) + 'px';
        root.style.top = (rect.top + dy) + 'px';
        root.style.right = 'auto';
        root.style.bottom = 'auto';
        clamp();
      };
      const up = () => {
        handle.removeEventListener('pointermove', move);
        handle.removeEventListener('pointerup', up);
        handle.removeEventListener('pointercancel', up);
        if (moved) savePos();
        else if (onTap) onTap();
      };
      handle.addEventListener('pointermove', move);
      handle.addEventListener('pointerup', up);
      handle.addEventListener('pointercancel', up);
    });
  };
  makeDraggable(fab, () => setOpen(true));
  makeDraggable(head, null);

  root.querySelector('[data-act="collapse"]').onclick = () => setOpen(false);
  root.querySelector('[data-act="copy"]').onclick = async () => {
    try { await navigator.clipboard.writeText(body.textContent); } catch (_) {}
  };
  window.addEventListener('resize', clamp);
  onLangChange(() => {
    root.querySelector('.bb-diag-title').textContent = t('diag_log');
    fab.title = t('diag_log');
    fab.setAttribute('aria-label', t('diag_log'));
  });

  let open = false;
  try { open = localStorage.getItem(OPEN_KEY) === '1'; } catch (_) {}
  setOpen(open);
  clamp();
}
