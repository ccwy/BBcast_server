// 短信页：读取设备短信记录，并可发送短信（号码 + 内容）
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError, permGranted } from '../core/remote.js';
import { deviceOnline, onDevicesChange, currentDeviceId } from '../core/devices.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;


mountNav('sms');

let items = [];
let query = '';
const selected = new Set();
const rowsOf = () => query ? items.filter(x => (x.name||'').toLowerCase().includes(query) || (x.address||'').includes(query) || (x.body||'').toLowerCase().includes(query)) : items;
let permState = null;
const usable = () => deviceOnline() && permState === true;
function syncButtons() { const b = $('#smsSendBtn'); if (b) b.disabled = !usable(); }
function syncBatch() { const rows = rowsOf(); syncSelectAll($('#smsSelectAll'), rows.length, rows.filter(x=>selected.has(x.id)).length); syncBatchBtn($('#smsBatchDel'), selected.size); if (!usable()) { $('#smsSelectAll').disabled = true; $('#smsBatchDel').disabled = true; } syncButtons(); }
let permBusy = false;
async function refreshPerm() {
  if (permBusy) return; permBusy = true;
  try {
    const g = await permGranted('sms');
    if (g !== null && g !== permState) { const was = permState; permState = g; render(); if (was === false && g) load(); }
    else syncButtons();
  } finally { permBusy = false; }
}
let lastDeviceId = currentDeviceId(), lastOnline = null;
onDevicesChange(() => {
  const id = currentDeviceId(), online = deviceOnline();
  const idChanged = id !== lastDeviceId, cameOnline = lastOnline === false && online, onlineChanged = lastOnline !== null && online !== lastOnline;
  lastDeviceId = id; lastOnline = online;
  if (idChanged) { permState = null; render(); load(); }
  else if (cameOnline) load();
  else if (onlineChanged) render();
  else syncBatch();
  refreshPerm();
});

function render() {
  const tb = $('#smsTbody');
  if (!tb) return;
  tb.replaceChildren();
  const rows = rowsOf();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="6" class="text-secondary">' + esc(t('empty')) + '</td>';
    tb.appendChild(tr);
    syncBatch();
    return;
  }
  rows.forEach((it, idx) => {
    const tr = document.createElement('tr');
    const chkTd = document.createElement('td');
    chkTd.appendChild(makeCheck(selected.has(it.id), on => { on ? selected.add(it.id) : selected.delete(it.id); syncBatch(); }, !usable()));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const cells = document.createElement('template');
    cells.innerHTML =
      '<td class="small text-secondary text-nowrap">' + esc(fmtDateTime(it.date)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.name ? it.name + ' (' + (it.address || '-') + ')' : (it.address || '-')) + '</td>' +
      '<td class="text-break">' + esc(it.body || '') + '</td>';
    tr.append(...cells.content.childNodes);
    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    const acts = document.createElement('span');
    acts.className = 'act-btns';
    const view = document.createElement('button');
    view.className = 'btn btn-sm btn-outline-secondary';
    view.textContent = t('sms_view');
    view.onclick = () => showViewModal(it);
    const reply = document.createElement('button');
    reply.className = 'btn btn-sm btn-outline-primary';
    reply.textContent = t('sms_reply');
    reply.disabled = !usable();
    reply.onclick = () => showSendModal(it.address || '');
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.disabled = !usable();
    del.onclick = () => deleteItem(it);
    acts.append(view, reply, del);
    actTd.appendChild(acts);
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
  syncBatch();
}

async function deleteItem(it) {
  if (!confirm(t('sms_delete_confirm'))) return;
  $('#smsMsg').textContent = t('loading');
  try {
    await postData('/api/sms/delete', { id: it.id });
    items = items.filter(x => x.id !== it.id);
    render();
    $('#smsMsg').textContent = t('sms_deleted');
  } catch (e) {
    $('#smsMsg').textContent = friendlyError(e);
  }
}

async function load() {
  $('#smsMsg').textContent = '';
  try {
    const d = await getData('/api/sms', { limit: $('#smsLimit').value });
    items = d.items || [];
    selected.clear();
    render();
  } catch (e) {
    items = [];
    render();
    const f = friendlyError(e); if (f === t('sms_perm_tip')) { permState = false; render(); }
    $('#smsMsg').textContent = f;
  }
}

// prefill 有值时作为「回复短信」模态框：号码固定为该条短信的号码
function showSendModal(prefill) {
  const reply = !!prefill;
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  const head = document.createElement('div');
  head.className = 'bb-modal-head';
  head.textContent = t(reply ? 'sms_reply_title' : 'sms_send_title');
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const num = document.createElement('input');
  num.type = 'tel';
  num.className = 'form-control';
  num.placeholder = t('sms_number_ph');
  num.value = prefill || '';
  num.readOnly = reply;
  const content = document.createElement('textarea');
  content.className = 'form-control';
  content.rows = 5;
  content.placeholder = t('sms_body_ph');
  body.append(num, content);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const send = document.createElement('button');
  send.className = 'btn btn-sm btn-primary';
  send.textContent = t('sms_send');
  send.disabled = !usable();
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };

  send.onclick = async () => {
    const number = num.value.trim();
    const text = content.value.trim();
    if (!number || !text) { $('#smsMsg').textContent = t('sms_required'); return; }
    send.disabled = true;
    try {
      await postData('/api/sms/send', { number, body: text });
      close();
      $('#smsMsg').textContent = t('sms_send_ok');
      await load();
    } catch (e) {
      $('#smsMsg').textContent = friendlyError(e);
    } finally {
      send.disabled = false;
    }
  };
  cancel.onclick = close;
  mask.onclick = e => { if (e.target === mask) close(); };
  foot.append(cancel, send);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  (reply ? content : num).focus();
}

$('#smsRefresh').onclick = load;
bindEnterSearch($('#smsSearch'), v => { query = v.toLowerCase(); render(); });
$('#smsSelectAll').onchange = e => { rowsOf().forEach(x => e.target.checked ? selected.add(x.id) : selected.delete(x.id)); render(); };
$('#smsBatchDel').onclick = async () => {
  const sel = items.filter(x => selected.has(x.id));
  const r = await batchDelete(sel, it => postData('/api/sms/delete', { id: it.id }));
  if (!r) return;
  selected.clear();
  await load();
  $('#smsMsg').textContent = batchResultText(r);
};
['input','change'].forEach(ev => $('#smsLimit').addEventListener(ev, load));
$('#smsSendBtn').onclick = () => showSendModal('');
onLangChange(() => render());

  await initI18n();
syncButtons(); refreshPerm();
  await load();

/** 查看短信全文模态框 */
function showViewModal(it) {
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  const head = document.createElement('div');
  head.className = 'bb-modal-head';
  head.textContent = (it.name ? it.name + ' (' + (it.address || '') + ')' : (it.address || '')) + ' · ' + fmtDateTime(it.date);
  const body = document.createElement('div');
  body.className = 'bb-modal-body';
  body.style.whiteSpace = 'pre-wrap';
  body.style.wordBreak = 'break-word';
  body.textContent = it.body || '';
  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };
  const reply = document.createElement('button');
  reply.className = 'btn btn-sm btn-outline-primary';
  reply.textContent = t('sms_reply');
  reply.disabled = !usable();
  reply.onclick = () => { close(); showSendModal(it.address || ''); };
  const del = document.createElement('button');
  del.className = 'btn btn-sm btn-outline-danger';
  del.textContent = t('act_delete');
  del.disabled = !usable();
  del.onclick = () => { close(); deleteItem(it); };
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-primary';
  ok.textContent = t('close');
  ok.onclick = close;
  foot.append(reply, del, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  mask.onclick = e => { if (e.target === mask) close(); };
  document.body.appendChild(mask);
}
onWake(() => { void load(); }); // 唤醒强制刷新状态
})();
