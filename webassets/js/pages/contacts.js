// 通讯录页：读取设备联系人，支持过滤、添加联系人与删除联系人
import { $, esc } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('contacts');

let items = [];

const msg = s => { const el = $('#contactsMsg'); if (el) el.textContent = s; };

function render() {
  const tb = $('#contactsTbody');
  if (!tb) return;
  const q = ($('#contactsSearch').value || '').trim().toLowerCase();
  const numsOf = x => x.numbers && x.numbers.length ? x.numbers : (x.number ? [x.number] : []);
  const rows = q
    ? items.filter(x => (x.name || '').toLowerCase().includes(q) || numsOf(x).some(n => n.includes(q)))
    : items;
  tb.replaceChildren();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="3" class="text-secondary">' + esc(t('contacts_empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of rows) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td>' + esc(it.name || '-') + '</td>' +
      '<td>' + esc(numsOf(it).join(' / ') || '-') + '</td>' +
      '<td class="text-end"></td>';
    const edit = document.createElement('button');
    edit.className = 'btn btn-sm btn-outline-secondary me-1';
    edit.textContent = t('contacts_edit');
    edit.onclick = () => showContactModal(it);
    tr.lastElementChild.appendChild(edit);
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('contacts_delete');
    del.onclick = () => removeContact(it, del);
    tr.lastElementChild.appendChild(del);
    tb.appendChild(tr);
  }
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
    rm.className = 'btn btn-sm btn-outline-danger';
    rm.textContent = '✕';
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
    render();
  } catch (e) {
    items = [];
    render();
    msg(friendlyError(e));
  }
}

$('#contactsSearch').oninput = render;
$('#contactsRefresh').onclick = load;
$('#contactsLimit').onchange = load;
$('#contactsAdd').onclick = () => showContactModal(null);
onLangChange(() => render());

await initI18n();
await load();
