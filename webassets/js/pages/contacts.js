// 通讯录页：读取设备联系人，支持前端按姓名/号码过滤
import { $, esc } from '../core/dom.js';
import { getData } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('contacts');

let items = [];

function render() {
  const tb = $('#contactsTbody');
  if (!tb) return;
  const q = ($('#contactsSearch').value || '').trim().toLowerCase();
  const rows = q
    ? items.filter(x => (x.name || '').toLowerCase().includes(q) || (x.number || '').includes(q))
    : items;
  tb.replaceChildren();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="2" class="text-secondary">' + esc(t('contacts_empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of rows) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td>' + esc(it.name || '-') + '</td>' +
      '<td class="text-nowrap">' + esc(it.number || '-') + '</td>';
    tb.appendChild(tr);
  }
}

async function load() {
  $('#contactsMsg').textContent = '';
  try {
    const d = await getData('/api/contacts', { limit: $('#contactsLimit').value });
    items = d.items || [];
    render();
  } catch (e) {
    items = [];
    render();
    $('#contactsMsg').textContent = t('load_fail', e.message);
  }
}

$('#contactsSearch').oninput = render;
$('#contactsRefresh').onclick = load;
$('#contactsLimit').onchange = load;
onLangChange(() => render());

await initI18n();
await load();
