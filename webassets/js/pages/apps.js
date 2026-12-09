// 应用列表页：查看设备已安装应用并远程启动
import { $, esc } from '../core/dom.js';
import { getData, postData } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('apps');

let items = [];

const msg = s => { const el = $('#appsMsg'); if (el) el.textContent = s; };

function render() {
  const tb = $('#appsTbody');
  if (!tb) return;
  const q = ($('#appsSearch').value || '').trim().toLowerCase();
  const rows = q
    ? items.filter(x => (x.label || '').toLowerCase().includes(q) || (x.package || '').toLowerCase().includes(q))
    : items;
  tb.replaceChildren();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="5" class="text-secondary">' + esc(t('apps_empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of rows) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td>' + esc(it.label || '-') + '</td>' +
      '<td class="small text-secondary text-break">' + esc(it.package || '') + '</td>' +
      '<td class="small text-secondary">' + esc(it.version || '-') + '</td>' +
      '<td><span class="badge ' + (it.system ? 'text-bg-secondary' : 'text-bg-info') + '">' +
        esc(it.system ? t('apps_system') : t('apps_user')) + '</span></td>' +
      '<td class="text-end"></td>';
    if (it.launchable) {
      const btn = document.createElement('button');
      btn.className = 'btn btn-sm btn-outline-primary me-1';
      btn.textContent = t('apps_open');
      btn.onclick = () => openApp(it);
      tr.lastElementChild.appendChild(btn);
    }
    if (!it.system) {
      const del = document.createElement('button');
      del.className = 'btn btn-sm btn-outline-danger';
      del.textContent = t('apps_uninstall');
      del.onclick = () => uninstall(it);
      tr.lastElementChild.appendChild(del);
    }
    tb.appendChild(tr);
  }
}

async function openApp(it) {
  msg(t('loading'));
  try {
    await postData('/api/apps/open', { package: it.package });
    msg(t('apps_opened') + ': ' + (it.label || it.package));
  } catch (e) {
    msg(t('action_fail', e.message));
  }
}

async function uninstall(it) {
  const name = it.label || it.package;
  if (!confirm(t('apps_uninstall_confirm', name))) return;
  msg(t('loading'));
  try {
    const d = await postData('/api/apps/uninstall', { package: it.package });
    msg(d && d.silent ? t('apps_uninstall_silent') : t('apps_uninstall_confirm_dev'));
    await load();
  } catch (e) {
    msg(t('action_fail', e.message));
  }
}

async function load() {
  msg(t('loading'));
  try {
    const d = await getData('/api/apps', { limit: $('#appsLimit').value });
    items = d.items || [];
    render();
    msg('');
  } catch (e) {
    items = [];
    render();
    msg(t('load_fail', e.message));
  }
}

$('#appsSearch').oninput = render;
$('#appsRefresh').onclick = load;
$('#appsLimit').onchange = load;
onLangChange(() => render());

await initI18n();
await load();
