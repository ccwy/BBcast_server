// 通讯录页：读取设备联系人，支持过滤、添加联系人与删除联系人
import { $, esc } from '../core/dom.js';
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


mountNav('contacts');

let items = [];
let query = '';
const selected = new Set();
const keyOf = x => x.id || ((x.name||'') + '|' + (x.number||''));
let permState = null;
const usable = () => deviceOnline() && permState === true;
function syncButtons() { const b = $('#contactsAdd'); if (b) b.disabled = !usable(); }
function syncBatch(rows) { syncSelectAll($('#contactsSelectAll'), rows.length, rows.filter(x=>selected.has(keyOf(x))).length); syncBatchBtn($('#contactsBatchDel'), selected.size); if (!usable()) { $('#contactsSelectAll').disabled = true; $('#contactsBatchDel').disabled = true; } syncButtons(); }
let permBusy = false;
async function refreshPerm() {
  if (permBusy) return; permBusy = true;
  try {
    const g = await permGranted('contacts');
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
  else syncButtons();
  refreshPerm();
});

const msg = s => { const el = $('#contactsMsg'); if (el) el.textContent = s; };

function render() {
  const tb = $('#contactsTbody');
  if (!tb) return;
  const q = query;
  const numsOf = x => x.numbers && x.numbers.length ? x.numbers : (x.number ? [x.number] : []);
  const rows = q
    ? items.filter(x => (x.name || '').toLowerCase().includes(q) || numsOf(x).some(n => n.includes(q)))
    : items;
  tb.textContent = '';
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="5" class="text-secondary">' + esc(t('contacts_empty')) + '</td>';
    tb.appendChild(tr);
    syncBatch(rows);
    return;
  }
  rows.forEach((it, idx) => {
    const tr = document.createElement('tr');
    const chkTd = document.createElement('td');
    chkTd.appendChild(makeCheck(selected.has(keyOf(it)), on => { on ? selected.add(keyOf(it)) : selected.delete(keyOf(it)); syncBatch(rows); }, !usable()));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const cells = document.createElement('template');
    cells.innerHTML =
      '<td>' + esc(it.name || '-') + '</td>' +
      '<td>' + esc(numsOf(it).join(' / ') || '-') + '</td>' +
      '<td class="text-end"></td>';
    tr.append(...cells.content.childNodes);
    const edit = document.createElement('button');
    edit.className = 'btn btn-sm btn-outline-secondary me-1';
    edit.textContent = t('contacts_edit');
    edit.disabled = !usable();
    edit.onclick = () => showContactModal(it);
    tr.lastElementChild.appendChild(edit);
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('contacts_delete');
    del.disabled = !usable();
    del.onclick = () => removeContact(it, del);
    tr.lastElementChild.appendChild(del);
    tb.appendChild(tr);
  });
  syncBatch(rows);
}

function showContactModal(existing) {
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  const head = document.createElement('div');
  head.className = 'bb-modal-head';
  head.textContent = existing ? t('contacts_edit') : t('contacts_add');
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const nameInput = document.createElement('input');
  nameInput.className = 'form-control mb-2';
  nameInput.placeholder = t('contacts_name');
  if (existing) nameInput.value = existing.name || '';
  body.append(nameInput);
  const numBox = document.createElement('div');
  body.append(numBox);
  const addNumRow = (val) => {
    const row = document.createElement('div');
    row.className = 'd-flex gap-1 mb-1';
    const inp = document.createElement('input');
    inp.className = 'form-control';
    inp.placeholder = t('contacts_number');
    inp.value = val || '';
    const rm = document.createElement('button');
    rm.className = 'btn btn-sm btn-outline-danger bb-btn-icon-only';
    rm.title = t('contacts_delete');
    rm.setAttribute('aria-label', t('contacts_delete'));
    // 内联 SVG：✕ 在 iOS 14 缺字形会变横条
    rm.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" aria-hidden="true" focusable="false"><path d="M6 6l12 12M18 6L6 18"/></svg>';
    rm.onclick = () => row.remove();
    row.append(inp, rm);
    numBox.appendChild(row);
    return inp;
  };
  const initNums = existing ? (existing.numbers && existing.numbers.length ? existing.numbers : [existing.number || '']) : [''];
  initNums.forEach(n => addNumRow(n));
  const addNum = document.createElement('button');
  addNum.className = 'btn btn-sm btn-outline-secondary';
  addNum.textContent = t('contacts_add_number');
  addNum.onclick = () => addNumRow('').focus();
  body.append(addNum);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-primary';
  ok.textContent = t('contacts_save');
  ok.disabled = !usable();
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };

  ok.onclick = async () => {
    const name = nameInput.value.trim();
    const numbers = [...numBox.querySelectorAll('input')].map(i => i.value.trim()).filter(Boolean);
    if (!name || !numbers.length) { msg(t('contacts_required')); return; }
    ok.disabled = true;
    msg(t('loading'));
    try {
      if (existing) await postData('/api/contacts/edit', { id: existing.id, name, numbers });
      else await postData('/api/contacts/add', { name, numbers });
      close();
      msg(t('contacts_added'));
      await load();
    } catch (e) {
      msg(friendlyError(e));
      ok.disabled = false;
    }
  };
  cancel.onclick = close;
  mask.onclick = e => { if (e.target === mask) close(); };
  foot.append(cancel, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  nameInput.focus();
}

async function removeContact(it, btn) {
  const name = it.name || it.number || '';
  if (!confirm(t('contacts_delete_confirm', name))) return;
  if (btn) btn.disabled = true;
  msg(t('loading'));
  try {
    await postData('/api/contacts/delete', { id: it.id || 0, name: it.name || '', number: it.number || '' });
    msg(t('contacts_deleted'));
    await load();
  } catch (e) {
    msg(friendlyError(e));
    if (btn) btn.disabled = false;
  }
}

async function load() {
  try {
    const d = await getData('/api/contacts', { limit: $('#contactsLimit').value });
    items = d.items || [];
    selected.clear();
    render();
  } catch (e) {
    items = [];
    render();
    const f = friendlyError(e); if (f === t('contacts_perm_tip')) { permState = false; render(); }
    msg(f);
  }
}

bindEnterSearch($('#contactsSearch'), v => { query = v.toLowerCase(); render(); });
$('#contactsSelectAll').onchange = e => {
  const q = query;
  const numsOf = x => x.numbers && x.numbers.length ? x.numbers : (x.number ? [x.number] : []);
  const rows = q ? items.filter(x => (x.name||'').toLowerCase().includes(q) || numsOf(x).some(n=>n.includes(q))) : items;
  rows.forEach(x => e.target.checked ? selected.add(keyOf(x)) : selected.delete(keyOf(x)));
  render();
};
$('#contactsBatchDel').onclick = async () => {
  const sel = items.filter(x => selected.has(keyOf(x)));
  const r = await batchDelete(sel, it => postData('/api/contacts/delete', { id: it.id || 0, name: it.name || '', number: it.number || '' }));
  if (!r) return;
  selected.clear();
  await load();
  msg(batchResultText(r));
};
$('#contactsRefresh').onclick = load;
['input','change'].forEach(ev => $('#contactsLimit').addEventListener(ev, load));
$('#contactsAdd').onclick = () => showContactModal(null);
onLangChange(() => render());

  await initI18n();
syncButtons(); refreshPerm();
  await load();
onWake(() => { void load(); }); // 唤醒强制刷新状态
})();
