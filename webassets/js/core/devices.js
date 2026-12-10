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

export const devState = { list: [], currentId: savedDevice() };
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
  try {
    const r = await api('/api/devices');
    if (!r.ok) return;
    const data = await r.json();
    devState.list = data.devices || [];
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
  } catch (_) { /* 忽略瞬时错误 */ }
}

export function renderDeviceSelect() {
  const sel = $('#deviceSelect');
  if (!sel) return;
  sel.replaceChildren();
  if (!devState.list.length) {
    const o = document.createElement('option');
    o.textContent = t('status_none');
    o.value = '';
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

export function renderStatus() {
  const el = $('#devStatus');
  if (!el) return;
  const d = devState.list.find(x => x.id === devState.currentId);
  if (!d) { el.className = 'badge rounded-pill text-bg-secondary'; el.textContent = t('status_none'); return; }
  el.className = 'badge rounded-pill ' + (d.online ? 'text-bg-success' : 'text-bg-secondary');
  el.textContent = (d.name || d.id.slice(0, 8)) + ' · ' + (d.online ? t('status_online') : t('status_offline'));
}

export async function selectDevice(id) {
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
