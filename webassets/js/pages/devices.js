// 设备管理页：设备表格、重命名/删除/切换控制、添加设备信息
import { $, esc, fmtTime } from '../core/dom.js';
import { api } from '../core/auth.js';
import { t, initI18n, onLangChange } from '../core/i18n.js';
import { getDevices, devState, fetchDevices, selectDevice, onDevicesChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';

mountNav('devices');

function renderTable() {
  const tb = $('#devTbody');
  if (!tb) return;
  const devices = getDevices();
  tb.replaceChildren();
  if (!devices.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="5" class="text-secondary">' + t('no_devices') + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const d of devices) {
    const tr = document.createElement('tr');
    const status = d.online
      ? '<span class="badge text-bg-success">' + t('status_online') + '</span>'
      : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>';
    const cur = d.id === devState.currentId
      ? ('<button class="btn btn-sm btn-primary disabled">' + t('act_current') + '</button>')
      : ('<button class="btn btn-sm btn-outline-primary" data-act="use" data-id="' + d.id + '">' + t('act_control') + '</button>');
    tr.innerHTML =
      '<td>' + esc(d.name || d.id.slice(0, 8)) + '</td>' +
      '<td>' + esc(d.model || '-') + '</td>' +
      '<td>' + status + '</td>' +
      '<td class="small text-secondary">' + fmtTime(d.lastSeen) + '</td>' +
      '<td class="text-nowrap">' + cur +
        ' <button class="btn btn-sm btn-outline-secondary" data-act="rename" data-id="' + d.id + '">' + t('act_rename') + '</button>' +
        ' <button class="btn btn-sm btn-outline-danger" data-act="delete" data-id="' + d.id + '">' + t('act_delete') + '</button>' +
      '</td>';
    tb.appendChild(tr);
  }
  tb.querySelectorAll('[data-act]').forEach(b => {
    b.onclick = () => {
      const id = b.dataset.id;
      if (b.dataset.act === 'use') selectDevice(id);
      else if (b.dataset.act === 'rename') renameDevice(id);
      else if (b.dataset.act === 'delete') deleteDevice(id);
    };
  });
}

async function renameDevice(id) {
  const d = getDevices().find(x => x.id === id);
  const name = prompt(t('rename_prompt'), d ? d.name : '');
  if (name == null) return;
  const nm = name.trim();
  if (!nm) return;
  const r = await api('/api/device/rename', { method: 'POST', body: JSON.stringify({ id, name: nm }), headers: { 'Content-Type': 'application/json' } });
  if (r.ok) fetchDevices();
  else alert((await r.json()).reason || 'failed');
}

async function deleteDevice(id) {
  const d = getDevices().find(x => x.id === id);
  if (!confirm(t('confirm_delete', d ? (d.name || d.id.slice(0, 8)) : id))) return;
  const r = await api('/api/device/delete', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
  if (r.ok) {
    if (id === devState.currentId) devState.currentId = '';
    fetchDevices();
  } else alert((await r.json()).reason || 'failed');
}

onDevicesChange(renderTable);
onLangChange(renderTable);
renderTable();

await initI18n();
