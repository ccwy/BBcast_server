// 文件管理页：浏览设备目录、下载/预览文件、上传浏览器文件到当前目录（单文件上限 16MB）
import { $, esc, fmtSize } from '../core/dom.js';
import { getData, postData } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { openMedia, mediaKind } from '../components/media.js';

const UPLOAD_LIMIT = 10 * 1024 * 1024;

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
      const kind = mediaKind(it.name);
      if (kind) {
        const pv = document.createElement('button');
        pv.className = 'btn btn-sm btn-outline-secondary me-1';
        pv.textContent = t('files_preview');
        pv.onclick = () => preview(it, kind);
        actTd.appendChild(pv);
      }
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

async function preview(it, kind) {
  msg(t('loading'));
  try {
    const d = await postData('/api/files/fetch', { path: it.path });
    if (!d || !d.id) throw new Error(t('need_perm'));
    openMedia('/api/media/file/' + encodeURIComponent(d.id), kind, d.name || it.name);
    msg('');
  } catch (e) {
    msg(t('action_fail', e.message));
  }
}

function showUploadModal() {
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  const head = document.createElement('div');
  head.className = 'bb-modal-head';
  head.textContent = t('files_upload_title');
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const dirLabel = document.createElement('div');
  dirLabel.className = 'small text-secondary';
  dirLabel.textContent = t('files_upload_to') + ': ' + (cur || '/');
  const input = document.createElement('input');
  input.type = 'file';
  input.className = 'form-control';
  const nameInput = document.createElement('input');
  nameInput.type = 'text';
  nameInput.className = 'form-control';
  nameInput.placeholder = t('files_upload_filename');
  input.onchange = () => { if (input.files && input.files[0]) nameInput.value = input.files[0].name; };
  const note = document.createElement('div');
  note.className = 'small text-secondary';
  note.textContent = t('files_upload_note');
  body.append(dirLabel, input, nameInput, note);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-primary';
  ok.textContent = t('files_upload');
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };

  const doUpload = async () => {
    const f = input.files && input.files[0];
    if (!f) { msg(t('files_choose')); return; }
    if (f.size > UPLOAD_LIMIT) { msg(t('files_upload_note')); return; }
    const name = (nameInput.value || f.name || '').trim();
    if (!name || name.includes('/') || name.includes('\\')) { msg(t('action_fail', 'bad name')); return; }
    ok.disabled = true;
    msg(t('files_uploading'));
    try {
      const dataUrl = await new Promise((resolve, reject) => {
        const r = new FileReader();
        r.onload = () => resolve(String(r.result || ''));
        r.onerror = () => reject(new Error('read failed'));
        r.readAsDataURL(f);
      });
      const b64 = dataUrl.split(',')[1] || '';
      await postData('/api/files/upload', { path: cur, name, base64: b64 });
      close();
      msg(t('files_upload_ok'));
      await load(cur);
    } catch (e) {
      msg(t('action_fail', e.message));
    } finally {
      ok.disabled = false;
    }
  };

  cancel.onclick = close;
  ok.onclick = doUpload;
  mask.onclick = e => { if (e.target === mask) close(); };
  foot.append(cancel, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
}

$('#filesUp').onclick = () => load(parentOf(cur));
$('#filesRefresh').onclick = () => load(cur);
$('#filesUpload').onclick = showUploadModal;
$('#filesPath').onkeydown = e => { if (e.key === 'Enter') load($('#filesPath').value.trim()); };
onLangChange(() => render());

await initI18n();
await load('');
