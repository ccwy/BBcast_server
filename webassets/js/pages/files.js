// 文件管理页：浏览设备外部存储目录，下载单个文件（单文件上限 8MB）
import { $, esc, fmtSize } from '../core/dom.js';
import { getData } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('files');

let cur = '';
let items = [];

const msg = s => { const el = $('#filesMsg'); if (el) el.textContent = s; };

function parentOf(p) {
  if (!p || p === '/') return '';
  return p.replace(/\/+$/, '').replace(/\/[^/]+$/, '') || '/';
}

function render() {
  const tb = $('#filesTbody');
  if (!tb) return;
  tb.replaceChildren();
  if (!items.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="4" class="text-secondary">' + esc(t('files_empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of items) {
    const tr = document.createElement('tr');
    const nameTd = document.createElement('td');
    nameTd.className = it.dir ? 'text-primary' : '';
    nameTd.style.cursor = it.dir ? 'pointer' : 'default';
    nameTd.textContent = it.name || '';
    nameTd.title = it.path || '';
    if (it.dir) nameTd.onclick = () => load(it.path);

    const sizeTd = document.createElement('td');
    sizeTd.className = 'small text-secondary';
    sizeTd.textContent = it.dir ? '-' : fmtSize(it.size);

    const typeTd = document.createElement('td');
    typeTd.className = 'small text-secondary';
    typeTd.textContent = it.dir ? t('files_dir') : t('files_file');

    const actTd = document.createElement('td');
    actTd.className = 'text-end';
    if (!it.dir) {
      const btn = document.createElement('button');
      btn.className = 'btn btn-sm btn-outline-primary';
      btn.textContent = t('download');
      btn.onclick = () => download(it);
      actTd.appendChild(btn);
    }
    tr.append(nameTd, sizeTd, typeTd, actTd);
    tb.appendChild(tr);
  }
}

async function load(path) {
  msg(t('loading'));
  try {
    const d = await getData('/api/files', { path: path || '', limit: 200 });
    cur = d.path || path || '';
    items = d.items || [];
    $('#filesPath').value = cur;
    $('#filesUp').disabled = !cur || cur === '/';
    render();
    msg('');
  } catch (e) {
    items = [];
    render();
    msg(t('load_fail', e.message));
  }
}

async function download(it) {
  msg(t('loading'));
  try {
    const d = await getData('/api/files/download', { path: it.path });
    const bin = atob(d.base64 || '');
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const url = URL.createObjectURL(new Blob([bytes]));
    const a = document.createElement('a');
    a.href = url;
    a.download = d.name || it.name || 'file';
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 60000);
    msg(t('download') + ': ' + (d.name || it.name || ''));
  } catch (e) {
    msg(t('action_fail', e.message));
  }
}

$('#filesUp').onclick = () => load(parentOf(cur));
$('#filesRefresh').onclick = () => load(cur);
$('#filesPath').onkeydown = e => { if (e.key === 'Enter') load($('#filesPath').value.trim()); };
onLangChange(() => render());

await initI18n();
await load('');
