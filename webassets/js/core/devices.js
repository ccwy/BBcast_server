// 设备列表状态、轮询、切换、顶部状态与设备下拉
import { api } from './auth.js';
import { $ } from './dom.js';
import { t, onLangChange } from './i18n.js';

export const devState = { list: [], currentId: '' };
const devicesListeners = [];
const changeListeners = [];

export const getDevices = () => devState.list;
export const currentDeviceId = () => devState.currentId;
export const onDevicesChange = cb => { devicesListeners.push(cb); };
export const onDeviceChange = cb => { changeListeners.push(cb); };

function notifyDevices() { for (const cb of devicesListeners) { try { cb(); } catch (_) {} } }
function notifyChange() { for (const cb of changeListeners) { try { cb(); } catch (_) {} } }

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
    // 当前设备不存在或已离线、而列表里有在线设备时，自动切到在线设备并同步给服务端
    const cur = devState.list.find(d => d.id === devState.currentId);
    if (!cur || (!cur.online && devState.list.some(d => d.online))) {
      const next = ((devState.list.find(d => d.online)) || devState.list[0] || {}).id || '';
      if (next !== devState.currentId) {
        devState.currentId = next;
        if (next) {
          try {
            await api('/api/select-device', { method: 'POST', body: JSON.stringify({ id: next }), headers: { 'Content-Type': 'application/json' } });
          } catch (_) { /* 下次轮询再同步 */ }
        }
        notifyChange();
      }
    }
    renderDeviceSelect();
    renderStatus();
    notifyDevices();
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
