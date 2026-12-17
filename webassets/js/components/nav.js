// 导航 HTML 已由服务端随页面返回，这里只绑定交互并同步设备状态，避免每次打开页面都重建导航。
import { logout } from '../core/auth.js';
import { fetchDevices, startDevicePolling, renderDeviceSelect, renderStatus, selectDevice } from '../core/devices.js';
import { toggleLang } from '../core/i18n.js';
import { loadAccountButtonUsername, openAccountModal } from './account.js';
import { openTasksModal } from './tasks.js';
import { mountTheme } from '../core/theme.js';
import { mountDiagFloat } from './diagFloat.js';

export function mountNav() {
  mountTheme();
  const langBtn = document.getElementById('langBtn');
  if (langBtn) langBtn.onclick = toggleLang;
  const accountBtn = document.getElementById('accountBtn');
  if (accountBtn) {
    accountBtn.onclick = openAccountModal;
    loadAccountButtonUsername();
  }
  const tasksBtn = document.getElementById('tasksBtn');
  if (tasksBtn) tasksBtn.onclick = openTasksModal;
  const logoutBtn = document.getElementById('logoutBtn');
  if (logoutBtn) logoutBtn.onclick = logout;
  const deviceSelect = document.getElementById('deviceSelect');
  if (deviceSelect) deviceSelect.onchange = e => selectDevice(e.target.value);

  // 手机端“⋯”菜单：账号/语言/退出收进浮层，避免顶部换行占掉半屏。
  const moreBtn = document.getElementById('navMoreBtn');
  const actions = document.getElementById('navActions');
  if (moreBtn && actions) {
    const closeMenu = () => {
      actions.classList.remove('show');
      moreBtn.setAttribute('aria-expanded', 'false');
    };
    moreBtn.onclick = e => {
      e.stopPropagation();
      const open = !actions.classList.contains('show');
      actions.classList.toggle('show', open);
      moreBtn.setAttribute('aria-expanded', open ? 'true' : 'false');
    };
    actions.querySelectorAll('button').forEach(b => b.addEventListener('click', closeMenu));
    document.addEventListener('click', e => {
      if (!actions.classList.contains('show')) return;
      if (actions.contains(e.target) || moreBtn.contains(e.target)) return;
      closeMenu();
    });
    document.addEventListener('keydown', e => { if (e.key === 'Escape') closeMenu(); });
    window.addEventListener('resize', () => {
      if (window.innerWidth > 820) closeMenu();
    }, { passive: true });
  }

  // 移动端导航横向滚动：切换页面后自动滚到当前页标签居中，不回到最左
  const activeLink = document.querySelector('.navbar .nav-tabs .nav-link.active');
  if (activeLink) {
    requestAnimationFrame(() => {
      try { activeLink.scrollIntoView({ block: 'nearest', inline: 'center', behavior: 'instant' }); } catch (_) {
        activeLink.scrollIntoView();
      }
    });
  }

  mountDiagFloat();
  renderDeviceSelect();
  renderStatus();
  fetchDevices();
  startDevicePolling();
}
