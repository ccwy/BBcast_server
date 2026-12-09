// 短信页：读取设备短信记录（只读）
import { $, esc, fmtTime } from '../core/dom.js';
import { getData } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('sms');

let items = [];

function render() {
  const tb = $('#smsTbody');
  if (!tb) return;
  tb.replaceChildren();
  if (!items.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="3" class="text-secondary">' + esc(t('empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of items) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="small text-secondary text-nowrap">' + esc(fmtTime(it.date)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.address || '-') + '</td>' +
      '<td class="text-break">' + esc(it.body || '') + '</td>';
    tb.appendChild(tr);
  }
}

async function load() {
  $('#smsMsg').textContent = '';
  try {
    const d = await getData('/api/sms', { limit: $('#smsLimit').value });
    items = d.items || [];
    render();
  } catch (e) {
    items = [];
    render();
    $('#smsMsg').textContent = t('load_fail', e.message);
  }
}

$('#smsRefresh').onclick = load;
$('#smsLimit').onchange = load;
onLangChange(() => render());

await initI18n();
await load();
