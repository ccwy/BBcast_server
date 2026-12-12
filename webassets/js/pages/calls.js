// 通话记录页：读取设备通话记录，支持删除单条记录
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';


mountNav('calls');

let items = [];
let query = '';
const selected = new Set();
const rowsOf = () => query ? items.filter(x => (x.name||'').toLowerCase().includes(query) || (x.number||'').includes(query)) : items;
function syncBatch() { const rows = rowsOf(); syncSelectAll($('#callsSelectAll'), rows.length, rows.filter(x=>selected.has(x.id)).length); syncBatchBtn($('#callsBatchDel'), selected.size); }

const typeKey = type => {
  if (type === 1) return 'call_in';
  if (type === 2) return 'call_out';
  if (type === 3) return 'call_missed';
  return 'call_other';
};

const dur = s => {
  s = Math.max(0, s || 0);
  const m = Math.floor(s / 60), r = s % 60;
  return m + ':' + String(r).padStart(2, '0');
};

function render() {
  const tb = $('#callsTbody');
  if (!tb) return;
  tb.replaceChildren();
  const rows = rowsOf();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="7" class="text-secondary">' + esc(t('empty')) + '</td>';
    tb.appendChild(tr);
    syncBatch();
    return;
  }
  rows.forEach((it, idx) => {
    const tr = document.createElement('tr');
    const chkTd = document.createElement('td');
    chkTd.appendChild(makeCheck(selected.has(it.id), on => { on ? selected.add(it.id) : selected.delete(it.id); syncBatch(); }));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const cells = document.createElement('template');
    cells.innerHTML =
      '<td class="small text-secondary text-nowrap">' + esc(fmtDateTime(it.date)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.name ? it.name + ' (' + (it.number || '-') + ')' : (it.number || '-')) + '</td>' +
      '<td>' + esc(t(typeKey(it.type))) + '</td>' +
      '<td class="small text-secondary">' + esc(dur(it.duration)) + '</td>';
    tr.append(...cells.content.childNodes);
    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    const acts = document.createElement('span');
    acts.className = 'act-btns';
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.onclick = () => deleteItem(it);
    acts.appendChild(del);
    actTd.appendChild(acts);
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
  syncBatch();
}

async function deleteItem(it) {
  if (!confirm(t('calls_delete_confirm'))) return;
  $('#callsMsg').textContent = t('loading');
  try {
    await postData('/api/calls/delete', { id: it.id });
    items = items.filter(x => x.id !== it.id);
    render();
    $('#callsMsg').textContent = t('calls_deleted');
  } catch (e) {
    $('#callsMsg').textContent = friendlyError(e);
  }
}

async function load() {
  $('#callsMsg').textContent = '';
  try {
    const d = await getData('/api/calls', { limit: $('#callsLimit').value });
    items = d.items || [];
    selected.clear();
    render();
  } catch (e) {
    items = [];
    render();
    $('#callsMsg').textContent = friendlyError(e);
  }
}

$('#callsRefresh').onclick = load;
bindEnterSearch($('#callsSearch'), v => { query = v.toLowerCase(); render(); });
$('#callsSelectAll').onchange = e => { rowsOf().forEach(x => e.target.checked ? selected.add(x.id) : selected.delete(x.id)); render(); };
$('#callsBatchDel').onclick = async () => {
  const sel = items.filter(x => selected.has(x.id));
  const r = await batchDelete(sel, it => postData('/api/calls/delete', { id: it.id }));
  if (!r) return;
  selected.clear();
  await load();
  $('#callsMsg').textContent = batchResultText(r);
};
['input','change'].forEach(ev => $('#callsLimit').addEventListener(ev, load));
onLangChange(() => render());

await initI18n();
await load();
