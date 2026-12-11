// 导航 HTML 已由服务端随页面返回，这里只绑定交互并同步设备状态，避免每次打开页面都重建导航。
import { logout } from '../core/auth.js';
import { fetchDevices, startDevicePolling, renderDeviceSelect, renderStatus, selectDevice } from '../core/devices.js';
import { toggleLang } from '../core/i18n.js';
import { openAccountModal } from './account.js';

export function mountNav() {
  const langBtn = document.getElementById('langBtn');
  if (langBtn) langBtn.onclick = toggleLang;
  const accountBtn = document.getElementById('accountBtn');
  if (accountBtn) accountBtn.onclick = openAccountModal;
  const logoutBtn = document.getElementById('logoutBtn');
  if (logoutBtn) logoutBtn.onclick = logout;
  const deviceSelect = document.getElementById('deviceSelect');
  if (deviceSelect) deviceSelect.onchange = e => selectDevice(e.target.value);
  renderDeviceSelect();
  renderStatus();
  fetchDevices();
  startDevicePolling();
}
