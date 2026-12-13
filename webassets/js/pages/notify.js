// 通知页：实时显示设备通知栏消息（轮询 relay，不存储），可清理/复制；
// 发送通知到设备（可选弹窗/通知栏），已发送记录在服务端内存，可远程关闭。
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { onDevicesChange, currentDeviceId } from '../core/devices.js';

mountNav('notify');

let items = [];
let sent = [];

async function copyText(text, btn) {
  try {
    await navigator.clipboard.writeText(text);
    if (btn) { const old = btn.textContent; btn.textContent = t('notify_copied'); setTimeout(() => { btn.textContent = old; }, 1200); }
  } catch (_) {
    $('#notifyMsg').textContent = t('notify_copy_fail');
  }
}

function render() {
  const tb = $('#notifyTbody');
  tb.replaceChildren();
  if (!items.length) {
    tb.innerHTML = '<tr><td colspan="5" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  items.forEach((it, idx) => {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="small text-secondary">' + (idx + 1) + '</td>' +
      '<td class="small text-secondary text-nowrap">' + esc(fmtDateTime(it.time)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.app || it.pkg || '-') + '</td>' +
      '<td class="text-break"><strong>' + esc(it.title || '') + '</strong>' +
        (it.body ? '<div class="small text-secondary">' + esc(it.body) + '</div>' : '') + '</td>';
    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    const copy = document.createElement('button');
    copy.className = 'btn btn-sm btn-outline-secondary';
    copy.textContent = t('notify_copy');
    copy.onclick = () => copyText([it.app, it.title, it.body].filter(Boolean).join('\n'), copy);
    actTd.appendChild(copy);
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
}

function renderSent() {
  const tb = $('#notifySentTbody');
  tb.replaceChildren();
  if (!sent.length) {
    tb.innerHTML = '<tr><td colspan="4" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  sent.forEach(it => {
    const tr = document.createElement('tr');
    const mode = [it.popup ? t('notify_popup') : '', it.bar ? t('notify_bar') : ''].filter(Boolean).join(' + ');
    tr.innerHTML =
      '<td class="small text-secondary text-nowrap">' + esc(fmtDateTime(it.time)) + '</td>' +
      '<td class="text-break"><strong>' + esc(it.title || '') + '</strong>' +
        (it.body ? '<div class="small text-secondary">' + esc(it.body) + '</div>' : '') + '</td>' +
      '<td class="text-nowrap small">' + esc(mode) + (it.closed ? ' · ' + esc(t('notify_closed')) : '') + '</td>';
    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    if (!it.closed) {
      const close = document.createElement('button');
      close.className = 'btn btn-sm btn-outline-danger';
      close.textContent = t('notify_close_btn');
      close.onclick = async () => {
        close.disabled = true;
        try {
          await postData('/api/notify/close', { id: it.id });
          it.closed = true;
          renderSent();
        } catch (e) {
          $('#notifySendMsg').textContent = friendlyError(e);
          close.disabled = false;
        }
      };
      actTd.appendChild(close);
    }
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
}

async function loadList() {
  if (!currentDeviceId()) { $('#notifyMsg').textContent = t('need_device'); return; }
  try {
    const d = await getData('/api/notify/list', { limit: 100 });
    items = d.items || [];
    const badge = $('#notifyListener');
    badge.textContent = d.listenerOn ? t('notify_listener_on') : t('notify_listener_off');
    badge.className = 'badge ' + (d.listenerOn ? 'text-bg-success' : 'text-bg-warning');
    $('#notifyMsg').textContent = '';
    render();
  } catch (e) {
    $('#notifyMsg').textContent = friendlyError(e);
  }
}

async function loadSent() {
  try {
    const d = await getData('/api/notify/sent');
    sent = d.items || [];
    renderSent();
  } catch (_) { /* 已发送记录失败不打扰实时列表 */ }
}

$('#notifyRefresh').onclick = loadList;
$('#notifyCopyAll').onclick = e => copyText(
  items.map(it => [fmtDateTime(it.time), it.app, it.title, it.body].filter(Boolean).join(' ')).join('\n'), e.target);
$('#notifyClear').onclick = async () => {
  if (!confirm(t('notify_clear_confirm'))) return;
  try {
    await postData('/api/notify/clear', {});
    items = [];
    render();
  } catch (e) {
    $('#notifyMsg').textContent = friendlyError(e);
  }
};
$('#notifySend').onclick = async () => {
  const title = $('#notifyTitle').value.trim();
  const body = $('#notifyBody').value.trim();
  if (!title && !body) { $('#notifySendMsg').textContent = t('notify_need_text'); return; }
  $('#notifySend').disabled = true;
  $('#notifySendMsg').textContent = t('loading');
  try {
    await postData('/api/notify/send', {
      title, body,
      popup: $('#notifyPopup').checked,
      bar: $('#notifyBar').checked,
    });
    $('#notifySendMsg').textContent = t('notify_sent_ok');
    await loadSent();
  } catch (e) {
    $('#notifySendMsg').textContent = friendlyError(e);
  } finally {
    $('#notifySend').disabled = false;
  }
};

onLangChange(() => { render(); renderSent(); });
onDevicesChange(() => { loadList(); });
await initI18n();
loadList();
loadSent();
// 实时显示：页面可见时每 5 秒轮询设备通知栏
setInterval(() => { if (!document.hidden) loadList(); }, 5000);
