// 设备列表状态、轮询、切换、顶部状态与设备下拉
import { api } from './auth.js';
import { $ } from './dom.js';
import { t, onLangChange } from './i18n.js';

// 设备选择同时存服务端会话和 localStorage：
// - 服务端会话保证切换页面后 /api/state、/ws 仍然指向同一台设备；
// - localStorage 只做服务端会话丢失时的兜底，不能反过来覆盖服务端的选择。
const DEVICE_KEY = 'bbcast-device-id';
const savedDevice = () => { try { return localStorage.getItem(DEVICE_KEY) || ''; } catch (_) { return ''; } };
const rememberDevice = id => { try { if (id) localStorage.setItem(DEVICE_KEY, id); else localStorage.removeItem(DEVICE_KEY); } catch (_) {} };

export const devState = { list: [], currentId: savedDevice(), loaded: false, loading: false, error: '' };
const devicesListeners = [];
const changeListeners = [];

export const getDevices = () => devState.list;
export const currentDeviceId = () => devState.currentId;
export const onDevicesChange = cb => { devicesListeners.push(cb); };
export const onDeviceChange = cb => { changeListeners.push(cb); };

function notifyDevices() { for (const cb of devicesListeners) { try { cb(); } catch (_) {} } }
function notifyChange() { for (const cb of changeListeners) { try { cb(); } catch (_) {} } }

async function syncSelection(id) {
  try {
    await api('/api/select-device', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
    return true;
  } catch (_) { return false; }
}

export async function fetchDevices() {
  if (devState.loading) return;
  devState.loading = true;
  try {
    const r = await api('/api/devices');
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const data = await r.json();
    devState.list = data.devices || [];
    devState.loaded = true;
    devState.error = '';
    if (data.fingerprint) {
      const addr = document.getElementById('srvAddr');
      const fp = document.getElementById('caFp');
      if (addr) addr.textContent = location.host;
      if (fp) fp.textContent = data.fingerprint;
    }

    const exists = id => !!id && devState.list.some(d => d.id === id);
    const serverSelected = data.currentDeviceId || '';
    let changed = false;

    // 服务端显式选择优先：另一标签页/另一个浏览器选过设备时，本页跟随服务端。
    if (exists(serverSelected)) {
      if (devState.currentId !== serverSelected) {
        devState.currentId = serverSelected;
        rememberDevice(serverSelected);
        changed = true;
      }
    } else if (devState.currentId && !exists(devState.currentId)) {
      // 设备已被删除或不属于当前租户，清掉本地缓存。
      devState.currentId = '';
      rememberDevice('');
    }

    // 只有完全没有有效选择时才自动挑一台；已选设备离线也保持锁定，不再偷偷切走。
    if (!devState.currentId) {
      const next = ((devState.list.find(d => d.online)) || devState.list[0] || {}).id || '';
      if (next) {
        devState.currentId = next;
        rememberDevice(next);
        changed = true;
        await syncSelection(next);
      }
    } else if (!serverSelected) {
      // 本地有选择但服务端会话没有（例如服务重启/换页丢了内存会话），把本地选择补回服务端；
      // 同步成功后通知页面重连，避免 WS 已经按服务端回退到另一台设备。
      if (await syncSelection(devState.currentId)) changed = true;
    }

    renderDeviceSelect();
    renderStatus();
    notifyDevices();
    if (changed) notifyChange();
  } catch (e) {
    // 以前这里静默吞异常，接口 500/401 时下拉框会一直空白，现场无法判断是没设备还是没加载成功。
    devState.error = (e && e.message) ? e.message : 'network';
    devState.loaded = true;
    console.warn('[devices] 设备列表加载失败', e);
    renderDeviceSelect();
    renderStatus();
  } finally {
    devState.loading = false;
  }
}

export function renderDeviceSelect() {
  const sel = $('#deviceSelect');
  if (!sel) return;
  sel.replaceChildren();
  if (!devState.list.length) {
    const o = document.createElement('option');
    if (devState.error) {
      o.textContent = t('status_load_failed');
      o.value = '__retry__';
    } else if (!devState.loaded) {
      o.textContent = t('status_loading');
      o.value = '';
    } else {
      o.textContent = t('status_none');
      o.value = '';
    }
    sel.appendChild(o);
    return;
  }
  for (const d of devState.list) {
    const o = document.createElement('option');
    o.value = d.id;
    o.textContent = (d.name || d.id.slice(0, 8)) + (d.online ? '' : ' (' + t('status_offline') + ')');
    if (d.id === devState.currentId) o.selected = true;
    sel.appendChild(o);
  }
}

// 全页面统一通知：无设备 / 当前设备离线时在导航下显示横幅
function renderDeviceBanner() {
  let el = document.getElementById('devBanner');
  if (!el) {
    const nav = document.querySelector('.navbar');
    if (!nav) return;
    el = document.createElement('div');
    el.id = 'devBanner';
    el.className = 'alert alert-warning py-2 px-3 mb-0 rounded-0 small text-center';
    el.hidden = true;
    nav.after(el);
  }
  if (!devState.loaded || devState.error) { el.hidden = true; return; }
  const d = devState.list.find(x => x.id === devState.currentId);
  if (!devState.list.length || !d) {
    el.textContent = t('need_device');
    el.hidden = false;
  } else if (!d.online) {
    el.textContent = t('err_device_offline');
    el.hidden = false;
  } else {
    el.hidden = true;
  }
}

export function renderStatus() {
  renderDeviceBanner();
  const el = $('#devStatus');
  if (!el) return;
  if (devState.error) {
    el.className = 'badge rounded-pill text-bg-danger';
    el.textContent = t('status_load_failed');
    el.title = devState.error;
    return;
  }
  if (!devState.loaded) {
    el.className = 'badge rounded-pill text-bg-secondary';
    el.textContent = t('status_loading');
    return;
  }
  const d = devState.list.find(x => x.id === devState.currentId);
  el.title = '';
  if (!d) { el.className = 'badge rounded-pill text-bg-secondary'; el.textContent = t('status_none'); return; }
  el.className = 'badge rounded-pill ' + (d.online ? 'text-bg-success' : 'text-bg-secondary');
  el.textContent = (d.name || d.id.slice(0, 8)) + ' · ' + (d.online ? t('status_online') : t('status_offline'));
}

export async function selectDevice(id) {
  if (id === '__retry__') { fetchDevices(); return; }
  if (!id || id === devState.currentId) return;
  await api('/api/select-device', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
  devState.currentId = id;
  rememberDevice(id);
  renderDeviceSelect();
  renderStatus();
  notifyChange();
  notifyDevices();
}

let pollTimer = null;
export function startDevicePolling(ms = 5000) {
  if (pollTimer) return;
  pollTimer = setInterval(fetchDevices, ms);
}

onLangChange(() => { renderDeviceSelect(); renderStatus(); });
