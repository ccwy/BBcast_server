// 统一顶部导航：品牌 + tab + 面包屑 + 设备下拉 + 语言/退出
import { MODULES, moduleById } from '../core/modules.js';
import { logout } from '../core/auth.js';
import { fetchDevices, startDevicePolling, renderDeviceSelect, renderStatus, selectDevice } from '../core/devices.js';
import { toggleLang } from '../core/i18n.js';

export function mountNav(activeId) {
  const el = document.getElementById('appNav');
  if (!el) return;
  const cur = moduleById(activeId) || MODULES[0];
  const tabs = MODULES.map(m =>
    '<li class="nav-item"><a class="nav-link' + (m.id === cur.id ? ' active' : '') + '" href="' + m.path + '" data-i18n="' + m.i18nKey + '"></a></li>'
  ).join('');
  el.innerHTML =
    '<nav class="navbar bg-body-tertiary border-bottom sticky-top">' +
      '<div class="container-fluid flex-wrap gap-2">' +
        '<a class="navbar-brand mb-0 fw-bold" href="/">BB <span class="text-primary">Cast</span></a>' +
        '<div class="d-flex align-items-center gap-2 flex-wrap">' +
          '<span id="devStatus" class="badge rounded-pill text-bg-secondary">—</span>' +
          '<select id="deviceSelect" class="form-select form-select-sm w-auto" data-i18n-title="select_device"></select>' +
          '<button id="langBtn" class="btn btn-sm btn-outline-secondary">EN</button>' +
          '<button id="logoutBtn" class="btn btn-sm btn-outline-secondary" data-i18n="logout">退出</button>' +
        '</div>' +
      '</div>' +
      '<div class="container-fluid">' +
        '<div class="bb-crumb text-secondary small mb-1"><a class="text-secondary" href="/" data-i18n="home">首页</a> / <span data-i18n="' + cur.i18nKey + '"></span></div>' +
        '<ul class="nav nav-tabs mb-3 flex-wrap">' + tabs + '</ul>' +
      '</div>' +
    '</nav>';
  document.getElementById('langBtn').onclick = () => toggleLang();
  document.getElementById('logoutBtn').onclick = logout;
  document.getElementById('deviceSelect').onchange = e => selectDevice(e.target.value);
  renderDeviceSelect();
  renderStatus();
  fetchDevices();
  startDevicePolling();
}
