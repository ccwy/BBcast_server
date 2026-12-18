// 全局悬浮诊断日志：折叠为圆形按钮，展开为可拖动悬浮窗，每个页面都能看设备日志。
// 按钮与展开面板的位置分别存 localStorage，避免切页时把面板左上角误当按钮位置再次对齐偏移；
// 展开时每 2 秒轮询 /api/state 取设备上报日志。
import { api } from '../core/auth.js';
import { t, onLangChange } from '../core/i18n.js';

const LEGACY_POS_KEY = 'bbcast-diag-float-pos';
const FAB_POS_KEY = 'bbcast-diag-float-fab-pos';
const PANEL_POS_KEY = 'bbcast-diag-float-panel-pos';
const EXPANDED_POS_KEY = 'bbcast-diag-float-expanded-pos';
const OPEN_KEY = 'bbcast-diag-float-open';
const EXPANDED_KEY = 'bbcast-diag-float-expanded';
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
          <button type="button" class="bb-diag-btn" data-act="expand">⛶</button>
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
  const expandBtn = root.querySelector('[data-act="expand"]');

  const readPos = key => {
    try {
      const pos = JSON.parse(localStorage.getItem(key) || 'null');
      if (pos && isFinite(pos.x) && isFinite(pos.y)) return { x: pos.x, y: pos.y };
    } catch (_) {}
    return null;
  };
  const writePos = (key, pos) => {
    try {
      localStorage.setItem(key, JSON.stringify(pos));
      // 旧版只有一个位置键，无法区分按钮/面板；迁移为按钮位置后删除，避免以后再误读。
      if (key === FAB_POS_KEY) localStorage.removeItem(LEGACY_POS_KEY);
    } catch (_) {}
  };
  const applyPos = pos => {
    root.style.left = pos.x + 'px';
    root.style.top = pos.y + 'px';
    root.style.right = 'auto';
    root.style.bottom = 'auto';
  };
  const clamp = () => {
    const r = root.getBoundingClientRect();
    const pos = {
      x: Math.min(Math.max(0, r.left), Math.max(0, window.innerWidth - r.width)),
      y: Math.min(Math.max(0, r.top), Math.max(0, window.innerHeight - r.height)),
    };
    applyPos(pos);
    return pos;
  };

  // 按钮位置单独记忆：展开面板被钳制移位后，关闭时按钮精确回到原位，不自动位移。
  // 面板位置也单独记忆：切页重建时直接恢复面板左上角，不再拿它当按钮位置做右下角对齐。
  let fabPos = readPos(FAB_POS_KEY) || readPos(LEGACY_POS_KEY);
  // panelPos 是未放大位置，expandedPos 是放大位置，两者分别记忆：
  // 放大后拖到哪里，切页重建就恢复到哪里，不再拿未放大位置钳制后靠右贴边；
  // 还原时仍精确回到未放大位置。
  let panelPos = readPos(PANEL_POS_KEY);
  let expandedPos = readPos(EXPANDED_POS_KEY);
  // 小屏放大铺满全屏，位置恒为 0,0，不写回以免覆盖中大屏记住的放大位置。
  const saveExpandedPos = pos => {
    if (window.innerWidth <= 640) return;
    expandedPos = pos;
    writePos(EXPANDED_POS_KEY, expandedPos);
  };
  if (fabPos) applyPos(fabPos);

  let expanded = false;
  try { expanded = localStorage.getItem(EXPANDED_KEY) === '1'; } catch (_) {}
  if (expanded && window.innerWidth <= 640 && fabPos && fabPos.x === 0 && fabPos.y === 0) {
    fabPos = null;
    root.style.left = root.style.top = root.style.right = root.style.bottom = '';
    try { localStorage.removeItem(FAB_POS_KEY); } catch (_) {}
  }
  const applyExpanded = () => {
    panel.classList.toggle('bb-diag-expanded', expanded);
    expandBtn.textContent = expanded ? '⤡' : '⛶';
    const label = t(expanded ? 'diag_restore' : 'diag_expand');
    expandBtn.title = label;
    expandBtn.setAttribute('aria-label', label);
    expandBtn.setAttribute('aria-pressed', expanded ? 'true' : 'false');
  };
  const setExpanded = next => {
    if (next === expanded) return;
    if (next) {
      // 放大前记下普通尺寸位置；放大态只钳制进视口，不覆盖它。
      const r = root.getBoundingClientRect();
      panelPos = { x: r.left, y: r.top };
      writePos(PANEL_POS_KEY, panelPos);
      expanded = true;
      applyExpanded();
      if (expandedPos) applyPos(expandedPos);
      saveExpandedPos(clamp());
    } else {
      saveExpandedPos(clamp());
      expanded = false;
      applyExpanded();
      if (panelPos) applyPos(panelPos);
      panelPos = clamp();
      writePos(PANEL_POS_KEY, panelPos);
    }
    try { localStorage.setItem(EXPANDED_KEY, expanded ? '1' : '0'); } catch (_) {}
  };
  applyExpanded();

  const setOpen = open => {
    if (open) {
      if (panel.hidden) {
        const r = root.getBoundingClientRect();
        fabPos = { x: r.left, y: r.top };
        writePos(FAB_POS_KEY, fabPos);
        panel.hidden = false;
        fab.hidden = true;
        if (expanded && expandedPos) {
          applyPos(expandedPos);
        } else if (panelPos) {
          applyPos(panelPos);
        } else {
          // 首次展开：面板右下角对齐按钮右下角，再钳制进视口。
          const pr = root.getBoundingClientRect();
          applyPos({ x: r.right - pr.width, y: r.bottom - pr.height });
        }
      }
      if (expanded) {
        saveExpandedPos(clamp());
      } else {
        panelPos = clamp();
        writePos(PANEL_POS_KEY, panelPos);
      }
    } else {
      panel.hidden = true;
      fab.hidden = false;
      if (fabPos) {
        applyPos(fabPos);
        fabPos = clamp();
        writePos(FAB_POS_KEY, fabPos);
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
      const r = await api('/api/state?scope=logs');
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
      body.textContent = logs.slice(-((m && m.diagLogLines) || 200)).join('\n') || t('dev_wait');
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
      const draggingPanel = !panel.hidden;
      let moved = false;
      try { handle.setPointerCapture(e.pointerId); } catch (_) {}
      const move = ev => {
        const dx = ev.clientX - startX, dy = ev.clientY - startY;
        if (Math.abs(dx) + Math.abs(dy) > 6) moved = true;
        if (!moved) return;
        applyPos({ x: rect.left + dx, y: rect.top + dy });
        clamp();
      };
      const up = () => {
        handle.removeEventListener('pointermove', move);
        handle.removeEventListener('pointerup', up);
        handle.removeEventListener('pointercancel', up);
        if (moved) {
          if (draggingPanel && expanded && window.innerWidth <= 640) applyPos({ x: 0, y: 0 });
          const pos = clamp();
          if (draggingPanel) {
            // 放大态拖动写入放大位置（切页恢复），不覆盖未放大位置，还原仍回原位。
            if (expanded) {
              saveExpandedPos(pos);
            } else {
              panelPos = pos;
              writePos(PANEL_POS_KEY, panelPos);
            }
          } else {
            fabPos = pos;
            writePos(FAB_POS_KEY, fabPos);
            // 按钮被拖走后，面板保持与按钮的相对位置；下次展开仍在按钮附近，
            // 同时面板自身保存的位置不会在切页时被重新解释。
            if (panelPos) {
              panelPos = {
                x: panelPos.x + pos.x - rect.left,
                y: panelPos.y + pos.y - rect.top,
              };
              writePos(PANEL_POS_KEY, panelPos);
            }
            if (expandedPos) {
              saveExpandedPos({
                x: expandedPos.x + pos.x - rect.left,
                y: expandedPos.y + pos.y - rect.top,
              });
            }
          }
        } else if (onTap) onTap();
      };
      handle.addEventListener('pointermove', move);
      handle.addEventListener('pointerup', up);
      handle.addEventListener('pointercancel', up);
    });
  };
  makeDraggable(fab, () => setOpen(true));
  makeDraggable(head, null);

  expandBtn.onclick = () => setExpanded(!expanded);
  root.querySelector('[data-act="collapse"]').onclick = () => setOpen(false);
  root.querySelector('[data-act="copy"]').onclick = async () => {
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) await navigator.clipboard.writeText(body.textContent);
      else {
        const ta = document.createElement('textarea');
        ta.value = body.textContent; ta.style.cssText = 'position:fixed;opacity:0';
        document.body.appendChild(ta); ta.select();
        if (document.execCommand) document.execCommand('copy');
        ta.remove();
      }
    } catch (_) {}
  };
  window.addEventListener('resize', () => {
    // 未拖过的按钮仍由 CSS right/bottom 锚定，不把默认位置写死成坐标。
    if (panel.hidden && !fabPos) return;
    if (!panel.hidden && expanded && window.innerWidth <= 640) applyPos({ x: 0, y: 0 });
    const pos = clamp();
    if (panel.hidden) {
      fabPos = pos;
      writePos(FAB_POS_KEY, fabPos);
    } else if (expanded) {
      saveExpandedPos(pos);
    } else {
      panelPos = pos;
      writePos(PANEL_POS_KEY, panelPos);
    }
  });
  onLangChange(() => {
    root.querySelector('.bb-diag-title').textContent = t('diag_log');
    fab.title = t('diag_log');
    fab.setAttribute('aria-label', t('diag_log'));
    applyExpanded();
  });

  let open = false;
  try { open = localStorage.getItem(OPEN_KEY) === '1'; } catch (_) {}
  setOpen(open);
}
