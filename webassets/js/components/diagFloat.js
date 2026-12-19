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
  // 默认锚点内联写死：服务端重启后页面重载、CSS 尚未生效的时序下
  // 也固定在右下角，不以静态块流落到左上角；拖动后 applyPos 覆盖。
  root.style.position = 'fixed';
  root.style.right = '16px';
  root.style.bottom = '16px';
  root.style.zIndex = '1200';
  root.innerHTML = `
    <button type="button" class="bb-diag-fab" title="${t('diag_log')}" aria-label="${t('diag_log')}">
      <svg viewBox="0 0 24 24" width="24" height="24" fill="none" stroke="#fff" stroke-width="2.4" stroke-linecap="round"><path d="M8 6h12M8 12h12M8 18h12"/><circle cx="4" cy="6" r="1.3" fill="#fff" stroke="none"/><circle cx="4" cy="12" r="1.3" fill="#fff" stroke="none"/><circle cx="4" cy="18" r="1.3" fill="#fff" stroke="none"/></svg>
    </button>
    <div class="bb-diag-panel" hidden>
      <div class="bb-diag-head">
        <span class="bb-diag-title">${t('diag_log')}</span>
        <span class="bb-diag-actions">
          <button type="button" class="bb-diag-btn" data-act="copy" title="${t('diag_copy')}" aria-label="${t('diag_copy')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/></svg></button>
          <button type="button" class="bb-diag-btn" data-act="expand"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><path class="bb-diag-icon-expand" d="M4 9V4h5M20 9V4h-5M4 15v5h5M20 15v5h-5"/><path class="bb-diag-icon-restore" d="M9 4v5H4M15 4v5h5M9 20v-5H4M15 20v-5h5"/></svg></button>
          <button type="button" class="bb-diag-btn" data-act="collapse" title="${t('diag_collapse')}" aria-label="${t('diag_collapse')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" aria-hidden="true" focusable="false"><path d="M5 12h14"/></svg></button>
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
  const copyBtn = root.querySelector('[data-act="copy"]');
  const collapseBtn = root.querySelector('[data-act="collapse"]');

  const readPos = key => {
    try {
      const pos = JSON.parse(localStorage.getItem(key) || 'null');
      if (pos && isFinite(pos.x) && isFinite(pos.y)) return { x: pos.x, y: pos.y };
    } catch (_) {}
    return null;
  };
  const writePos = (key, pos) => {
    // 视口退化（页面恢复/最小化时宽高为 0）时任何坐标都不可信，不写回覆盖保存位置。
    if (!pos || !(window.innerWidth > 0) || !(window.innerHeight > 0)) return;
    try {
      localStorage.setItem(key, JSON.stringify(pos));
      // 旧版只有一个位置键，无法区分按钮/面板；迁移为按钮位置后删除，避免以后再误读。
      if (key === FAB_POS_KEY) localStorage.removeItem(LEGACY_POS_KEY);
    } catch (_) {}
  };
  // currentPos 是布局视口坐标的唯一基准。移动端键盘会平移/缩小视觉视口，
  // getBoundingClientRect().left/top 此时相对视觉视口偏移，不能拿来钳制或写回，
  // 否则账号弹窗聚焦弹键盘后会把按钮误写成 0,0。矩形只取宽高。
  let currentPos = null;
  const applyPos = pos => {
    currentPos = { x: pos.x, y: pos.y };
    root.style.left = pos.x + 'px';
    root.style.top = pos.y + 'px';
    root.style.right = 'auto';
    root.style.bottom = 'auto';
  };
  const clampPos = pos => {
    if (!pos) return null;
    // 视口退化时钳制只会把保存位置压成 0,0（左上角）并被写回覆盖：
    // 原样显示、不钳制，视口恢复后 resize 再钳。
    if (!(window.innerWidth > 0) || !(window.innerHeight > 0)) {
      applyPos(pos);
      return { x: pos.x, y: pos.y };
    }
    const r = root.getBoundingClientRect();
    const next = {
      x: Math.min(Math.max(0, pos.x), Math.max(0, window.innerWidth - r.width)),
      y: Math.min(Math.max(0, pos.y), Math.max(0, window.innerHeight - r.height)),
    };
    applyPos(next);
    return next;
  };
  const clamp = () => clampPos(currentPos);
  // 回到未拖过的默认状态：清坐标、恢复 right/bottom 锚点（右下角）。
  const clearPos = () => {
    currentPos = null;
    root.style.left = 'auto';
    root.style.top = 'auto';
    root.style.right = '16px';
    root.style.bottom = '16px';
  };
  // 首次打开无保存位置时按钮由 CSS right/bottom:16px 锚定右下角；
  // 需要展开/拖动换算坐标时按同一锚点算，不读视觉视口下的矩形位置。
  const defaultFabPos = () => {
    const r = root.getBoundingClientRect();
    const cs = window.getComputedStyle ? window.getComputedStyle(root) : null;
    const right = cs ? parseFloat(cs.right) : NaN;
    const bottom = cs ? parseFloat(cs.bottom) : NaN;
    // CSS 未生效时 root 是整宽静态块，矩形宽=视口宽，照算 x 会变 0（左下角）：
    // 尺寸不可信时按按钮规格（桌面 52 / 小屏 40）回退。
    const fabSize = window.innerWidth <= 640 ? 40 : 52;
    const w = r.width > 0 && r.width < window.innerWidth ? r.width : fabSize;
    const h = r.height > 0 && r.height < window.innerHeight ? r.height : fabSize;
    return {
      x: Math.max(0, window.innerWidth - w - (isFinite(right) ? right : 16)),
      y: Math.max(0, window.innerHeight - h - (isFinite(bottom) ? bottom : 16)),
    };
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
    clearPos();
    try { localStorage.removeItem(FAB_POS_KEY); } catch (_) {}
  }
  const applyExpanded = () => {
    panel.classList.toggle('bb-diag-expanded', expanded);
    // 图标是内联 SVG 两态路径（iOS 14 缺 ⛶/⤡ 字形会变横条），只切显隐不写文本。
    expandBtn.classList.toggle('is-expanded', expanded);
    const label = t(expanded ? 'diag_restore' : 'diag_expand');
    expandBtn.title = label;
    expandBtn.setAttribute('aria-label', label);
    expandBtn.setAttribute('aria-pressed', expanded ? 'true' : 'false');
  };
  const setExpanded = next => {
    if (next === expanded) return;
    if (next) {
      // 放大前记下普通尺寸位置；放大态只钳制进视口，不覆盖它。
      panelPos = currentPos || panelPos;
      if (panelPos) writePos(PANEL_POS_KEY, panelPos);
      expanded = true;
      applyExpanded();
      if (expandedPos) applyPos(expandedPos);
      saveExpandedPos(clamp());
    } else {
      saveExpandedPos(clamp());
      expanded = false;
      applyExpanded();
      if (panelPos) applyPos(panelPos);
      panelPos = clampPos(panelPos || currentPos);
      if (panelPos) writePos(PANEL_POS_KEY, panelPos);
    }
    try { localStorage.setItem(EXPANDED_KEY, expanded ? '1' : '0'); } catch (_) {}
  };
  applyExpanded();

  // 开/关只切换显示与钳制，不写位置：位置只在用户拖动时保存。
  // 初始化（服务端重启后重载）若把 clamp 结果写回，视口/布局未就绪时
  // 会把保存的右下角坐标覆盖成 0,0，之后每次打开都在左上角；
  // 未拖过的默认锚点也不写死成坐标，关闭时恢复 CSS 右下角锚定。
  const setOpen = open => {
    if (open) {
      if (panel.hidden) {
        const anchor = fabPos || defaultFabPos();
        const fabSize = window.innerWidth <= 640 ? 40 : 52;
        panel.hidden = false;
        fab.hidden = true;
        if (expanded && expandedPos) {
          applyPos(expandedPos);
        } else if (panelPos) {
          applyPos(panelPos);
        } else {
          // 首次展开：面板右下角对齐按钮右下角，再钳制进视口。
          const pr = root.getBoundingClientRect();
          applyPos({
            x: anchor.x + fabSize - pr.width,
            y: anchor.y + fabSize - pr.height,
          });
        }
      }
      clampPos(currentPos || panelPos);
    } else {
      panel.hidden = true;
      fab.hidden = false;
      if (fabPos) clampPos(fabPos);
      else clearPos();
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
      const draggingPanel = !panel.hidden;
      const startPos = currentPos
        ? { x: currentPos.x, y: currentPos.y }
        : ((draggingPanel ? (expanded ? expandedPos : panelPos) : fabPos) || defaultFabPos());
      let moved = false;
      try { handle.setPointerCapture(e.pointerId); } catch (_) {}
      const move = ev => {
        const dx = ev.clientX - startX, dy = ev.clientY - startY;
        if (Math.abs(dx) + Math.abs(dy) > 6) moved = true;
        if (!moved) return;
        applyPos({ x: startPos.x + dx, y: startPos.y + dy });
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
                x: panelPos.x + pos.x - startPos.x,
                y: panelPos.y + pos.y - startPos.y,
              };
              writePos(PANEL_POS_KEY, panelPos);
            }
            if (expandedPos) {
              saveExpandedPos({
                x: expandedPos.x + pos.x - startPos.x,
                y: expandedPos.y + pos.y - startPos.y,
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
  // resize 分两类：旋转/桌面缩放/分屏是真实布局变化，按已保存坐标钳进新视口；
  // 移动端键盘与浏览器栏显隐只改变视觉视口或高度，宽度不变，不能据此改写位置。
  // iOS 键盘表现为 visualViewport 变矮/偏移，Android 键盘表现为 innerHeight
  // 大幅变矮且输入框聚焦；键盘收起的高度恢复同样跳过。宽度变化一律按真实变化处理。
  const viewportState = () => {
    const vv = window.visualViewport;
    return {
      w: window.innerWidth,
      h: window.innerHeight,
      vw: vv ? vv.width : window.innerWidth,
      vh: vv ? vv.height : window.innerHeight,
      ox: vv ? vv.offsetLeft : 0,
      oy: vv ? vv.offsetTop : 0,
    };
  };
  let lastViewport = viewportState();
  let transientViewport = false;
  const editableFocused = () => {
    const a = document.activeElement;
    if (!a) return false;
    if (a.isContentEditable) return true;
    if (a.tagName === 'TEXTAREA' || a.tagName === 'SELECT') return true;
    return a.tagName === 'INPUT' &&
      !/^(button|checkbox|color|file|hidden|image|radio|range|reset|submit)$/.test(a.type || '');
  };
  window.addEventListener('resize', () => {
    const now = viewportState();
    const widthChanged = Math.abs(now.w - lastViewport.w) > 1;
    const heightDelta = now.h - lastViewport.h;
    const visualShift = Math.abs(now.ox) > 1 || Math.abs(now.oy) > 1 ||
      now.vh < now.h - 80 || now.vw < now.w - 80;
    const coarse = !!(window.matchMedia && window.matchMedia('(pointer: coarse)').matches);
    const keyboardResize = !widthChanged && (
      visualShift ||
      (editableFocused() && heightDelta < -80) ||
      (transientViewport && heightDelta > 80) ||
      (coarse && heightDelta !== 0 && Math.abs(heightDelta) <= 120)
    );
    lastViewport = now;
    if (keyboardResize) {
      transientViewport = visualShift || heightDelta < -80
        ? true
        : (heightDelta > 80 ? false : transientViewport);
      return;
    }
    transientViewport = false;
    // 未拖过的按钮仍由 CSS right/bottom 锚定右下角，不把默认位置写死成坐标。
    if (panel.hidden && !fabPos) return;
    let base = panel.hidden
      ? fabPos
      : (expanded ? (expandedPos || currentPos) : (currentPos || panelPos));
    if (!panel.hidden && expanded && window.innerWidth <= 640) base = { x: 0, y: 0 };
    // 只钳制显示、不写回：窗口临时变小/恢复时保存位置保持原值，
    // 视口恢复后仍回拖动位置；新位置只在拖动结束时保存。
    clampPos(base);
  });
  onLangChange(() => {
    root.querySelector('.bb-diag-title').textContent = t('diag_log');
    fab.title = t('diag_log');
    fab.setAttribute('aria-label', t('diag_log'));
    copyBtn.title = t('diag_copy');
    copyBtn.setAttribute('aria-label', t('diag_copy'));
    collapseBtn.title = t('diag_collapse');
    collapseBtn.setAttribute('aria-label', t('diag_collapse'));
    applyExpanded();
  });

  let open = false;
  try { open = localStorage.getItem(OPEN_KEY) === '1'; } catch (_) {}
  setOpen(open);
}
