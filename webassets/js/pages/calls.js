// 通话记录页：读取设备通话记录（只读）
import { $, esc, fmtTime } from '../core/dom.js';
import { getData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('calls');

let items = [];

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
  if (!items.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="4" class="text-secondary">' + esc(t('empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of items) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="small text-secondary text-nowrap">' + esc(fmtTime(it.date)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.number || '-') + '</td>' +
      '<td>' + esc(t(typeKey(it.type))) + '</td>' +
      '<td class="small text-secondary">' + esc(dur(it.duration)) + '</td>';
    tb.appendChild(tr);
  }
}

async function load() {
  $('#callsMsg').textContent = '';
  try {
    const d = await getData('/api/calls', { limit: $('#callsLimit').value });
    items = d.items || [];
    render();
  } catch (e) {
    items = [];
    render();
    $('#callsMsg').textContent = friendlyError(e);
  }
}

$('#callsRefresh').onclick = load;
$('#callsLimit').onchange = load;
onLangChange(() => render());

await initI18n();
await load();
