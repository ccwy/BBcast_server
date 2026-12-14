// 文件管理页：浏览设备目录、下载/预览文件、上传浏览器文件到当前目录（多文件、分片上传、进度条）
import { $, esc, fmtSize, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { openMedia, mediaKind } from '../components/media.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';


// 分片上传：每片 2MB，整体文件大小不设上限；服务端逐片转发给设备追加写入
const CHUNK = 2 * 1024 * 1024;

mountNav('files');

let cur = '';
let items = [];
let filesQuery = '';
const filesSelected = new Set();
const filesRows = () => {
  let rows = filesQuery ? items.filter(x => (x.name||'').toLowerCase().includes(filesQuery)) : items;
  return rows.slice(0, parseInt(($('#filesLimit')||{}).value || '200', 10));
};
function syncFilesBatch() { const rows = filesRows(); syncSelectAll($('#filesSelectAll'), rows.length, rows.filter(x=>filesSelected.has(x.path)).length); syncBatchBtn($('#filesBatchDel'), filesSelected.size); }

const msg = s => { const el = $('#filesMsg'); if (el) el.textContent = s; };

function parentOf(p) {
  if (!p || p === '/') return '';
  return p.replace(/\/+$/, '').replace(/\/[^/]+$/, '') || '/';
}

// 路径面包屑：每一级都可点击跳转，不再使用输入框
function renderCrumb() {
  const el = $('#filesCrumb');
  if (!el) return;
  el.replaceChildren();
  const parts = (cur || '').split('/').filter(Boolean);
  const add = (label, path, last) => {
    if (label !== t('files_root')) {
      const sep = document.createElement('span');
      sep.className = 'crumb-sep';
      sep.textContent = '›';
      el.appendChild(sep);
    }
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'btn btn-link btn-sm p-0 files-crumb-link' + (last ? ' text-secondary' : '');
    b.textContent = label;
    b.disabled = last;
    if (!last) b.onclick = () => load(path);
    el.appendChild(b);
  };
  add(t('files_root'), '', parts.length === 0);
  let acc = '';
  parts.forEach((p, i) => {
    acc += '/' + p;
    add(p, acc, i === parts.length - 1);
  });
}

function render() {
  const tb = $('#filesTbody');
  if (!tb) return;
  tb.replaceChildren();
  const rows = filesRows();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="7" class="text-secondary">' + esc(t('files_empty')) + '</td>';
    tb.appendChild(tr);
    syncFilesBatch();
    return;
  }
  rows.forEach((it, idx) => {
    const tr = document.createElement('tr');
    const chkTd = document.createElement('td');
    chkTd.appendChild(makeCheck(filesSelected.has(it.path), on => { on ? filesSelected.add(it.path) : filesSelected.delete(it.path); syncFilesBatch(); }));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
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
    actTd.className = 'text-end text-nowrap';
    const acts = document.createElement('span');
    acts.className = 'act-btns';
    if (!it.dir) {
      const kind = mediaKind(it.name);
      if (kind) {
        const pv = document.createElement('button');
        pv.className = 'btn btn-sm btn-outline-secondary';
        pv.textContent = t('files_preview');
        pv.onclick = () => preview(it, kind);
        acts.appendChild(pv);
      }
      const btn = document.createElement('button');
      btn.className = 'btn btn-sm btn-outline-primary';
      btn.textContent = t('download');
      btn.onclick = () => download(it);
      acts.appendChild(btn);
    }
    const rn = document.createElement('button');
    rn.className = 'btn btn-sm btn-outline-secondary';
    rn.textContent = t('files_rename');
    rn.onclick = () => renameItem(it);
    acts.appendChild(rn);
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.onclick = () => deleteItem(it);
    acts.appendChild(del);
    actTd.appendChild(acts);
    const modTd = document.createElement('td');
    modTd.className = 'small text-secondary text-nowrap';
    modTd.textContent = it.modified ? fmtDateTime(it.modified) : '-';
    tr.append(nameTd, sizeTd, typeTd, modTd, actTd);
    tb.appendChild(tr);
  });
  syncFilesBatch();
}

async function load(path) {
  msg(t('loading'));
  try {
    const d = await getData('/api/files', { path: path || '', limit: parseInt(($('#filesLimit')||{}).value || '200', 10) });
    cur = d.path || path || '';
    items = d.items || [];
    filesSelected.clear();
    renderCrumb();
    $('#filesUp').disabled = !cur || cur === '/';
    $('#filesGrant').hidden = true;
    $('#filesPermTip').hidden = true;
    render();
    msg('');
  } catch (e) {
    items = [];
    render();
    const f = friendlyError(e);
    msg(f);
    // 设备端可能返回“设备未授予「所有文件访问权限」”等中文原因，统一识别为权限问题并给出授权入口
    const denied = f === t('err_permission') || /权限|permission|未授予|授权/i.test(f);
    $('#filesGrant').hidden = !denied;
    $('#filesPermTip').hidden = !denied;
    renderCrumb();
  }
}

// 设备文件抓取到服务端的是临时文件（media/tmp/）：下载/预览完成主动删，服务端定时清理兜底
function deleteTemp(id) {
  if (!id) return;
  fetch('/api/media/delete', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ id }), keepalive: true,
  }).catch(() => {});
}

async function download(it) {
  msg(t('loading'));
  try {
    // 设备把文件直传服务端媒体库，再按 id 下载：不再受 base64/中继大小限制
    const d = await postData('/api/files/fetch', { path: it.path });
    if (!d || !d.id) throw new Error(t('need_perm'));
    const a = document.createElement('a');
    a.href = '/api/media/file/' + encodeURIComponent(d.id) + '?download=1';
    a.download = d.name || it.name || 'file';
    document.body.appendChild(a);
    a.click();
    a.remove();
    msg(t('download') + ': ' + (d.name || it.name || ''));
    setTimeout(() => deleteTemp(d.id), 120000);
  } catch (e) {
    msg(friendlyError(e));
  }
}

async function preview(it, kind) {
  msg(t('loading'));
  try {
    const d = await postData('/api/files/fetch', { path: it.path });
    if (!d || !d.id) throw new Error(t('need_perm'));
    openMedia('/api/media/file/' + encodeURIComponent(d.id), kind, d.name || it.name, () => deleteTemp(d.id));
    msg('');
  } catch (e) {
    msg(friendlyError(e));
  }
}

async function renameItem(it) {
  const name = prompt(t('files_rename_prompt'), it.name || '');
  if (name === null) return;
  const newName = name.trim();
  if (!newName || newName === it.name) return;
  msg(t('loading'));
  try {
    await postData('/api/files/rename', { path: it.path, name: newName });
    msg(t('files_renamed') + ': ' + newName);
    await load(cur);
  } catch (e) {
    msg(friendlyError(e));
  }
}

async function deleteItem(it) {
  if (!confirm(t('files_delete_confirm', it.name || ''))) return;
  msg(t('loading'));
  try {
    await postData('/api/files/delete', { path: it.path });
    msg(t('files_deleted') + ': ' + (it.name || ''));
    await load(cur);
  } catch (e) {
    msg(friendlyError(e));
  }
}

function postChunkBinary(dir, name, uploadId, chunk, append, finish, onProgress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    const params = new URLSearchParams({
      path: dir || '', name, upload: uploadId,
      append: append ? '1' : '0', finish: finish ? '1' : '0',
    });
    xhr.open('POST', '/api/files/upload?' + params.toString());
    xhr.setRequestHeader('Content-Type', 'application/octet-stream');
    xhr.upload.onprogress = e => { if (e.lengthComputable) onProgress(e.loaded, e.total); };
    xhr.onload = () => {
      let j = null;
      try { j = JSON.parse(xhr.responseText); } catch (_) {}
      if (xhr.status >= 200 && xhr.status < 300 && j && j.ok !== false) resolve(j.data || {});
      else reject(new Error((j && j.reason) || ('HTTP ' + xhr.status)));
    };
    xhr.onerror = () => reject(new Error('network error'));
    xhr.send(chunk);
  });
}

async function uploadOne(file, dir, onProgress) {
  const uploadId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 8);
  let offset = 0;
  while (offset < file.size) {
    const end = Math.min(offset + CHUNK, file.size);
    const chunk = file.slice(offset, end);
    const base = offset;
    const chunkLen = end - offset;
    await postChunkBinary(dir, file.name, uploadId, chunk, base > 0, end === file.size, (loaded, total) => {
      const part = total ? Math.min(loaded, total) / total : 1;
      onProgress(base + part * chunkLen);
    });
    offset = end;
    onProgress(offset);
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
  input.multiple = true;
  input.className = 'form-control';
  const note = document.createElement('div');
  note.className = 'small text-secondary';
  note.textContent = t('files_upload_note');

  const prog = document.createElement('div');
  prog.className = 'mt-3';
  prog.hidden = true;
  const overall = document.createElement('div');
  overall.className = 'd-flex align-items-center gap-2 mb-2';
  const overallBar = document.createElement('div');
  overallBar.className = 'progress flex-grow-1';
  overallBar.style.height = '8px';
  const overallFill = document.createElement('div');
  overallFill.className = 'progress-bar';
  overallFill.style.width = '0%';
  overallBar.appendChild(overallFill);
  const overallPct = document.createElement('span');
  overallPct.className = 'small text-secondary text-nowrap';
  overallPct.textContent = '0%';
  overall.append(overallBar, overallPct);
  const fileList = document.createElement('div');
  fileList.className = 'small';
  prog.append(overall, fileList);

  body.append(dirLabel, input, note, prog);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-primary';
  ok.textContent = t('files_upload');
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };

  let uploading = false;
  const doUpload = async () => {
    if (uploading) return;
    const files = input.files ? [...input.files].filter(f => f.size > 0) : [];
    if (!files.length) { msg(t('files_choose')); return; }
    uploading = true;
    ok.disabled = true;
    cancel.disabled = true;
    input.disabled = true;
    prog.hidden = false;
    fileList.replaceChildren();
    msg(t('files_uploading'));

    const total = files.reduce((n, f) => n + f.size, 0) || 1;
    const rows = new Map();
    for (const f of files) {
      const row = document.createElement('div');
      row.className = 'd-flex align-items-center gap-2 mb-1';
      const nameEl = document.createElement('span');
      nameEl.className = 'text-truncate';
      nameEl.style.maxWidth = '45%';
      nameEl.textContent = f.name;
      const bar = document.createElement('div');
      bar.className = 'progress flex-grow-1';
      bar.style.height = '6px';
      const fill = document.createElement('div');
      fill.className = 'progress-bar';
      fill.style.width = '0%';
      bar.appendChild(fill);
      const pct = document.createElement('span');
      pct.className = 'text-secondary text-nowrap';
      pct.textContent = '0%';
      row.append(nameEl, bar, pct);
      fileList.appendChild(row);
      rows.set(f, { fill, pct, loaded: 0 });
    }
    const refresh = () => {
      let sum = 0;
      for (const st of rows.values()) sum += st.loaded;
      const p = Math.min(100, sum / total * 100);
      overallFill.style.width = p.toFixed(1) + '%';
      overallPct.textContent = p.toFixed(0) + '%';
    };

    for (const f of files) {
      const st = rows.get(f);
      try {
        await uploadOne(f, cur, loaded => {
          st.loaded = loaded;
          const p = f.size ? Math.min(100, loaded / f.size * 100) : 100;
          st.fill.style.width = p.toFixed(1) + '%';
          st.pct.textContent = p.toFixed(0) + '%';
          refresh();
        });
        st.loaded = f.size;
        st.fill.style.width = '100%';
        st.pct.textContent = '100%';
        refresh();
      } catch (e) {
        st.pct.textContent = friendlyError(e);
        st.pct.className = 'text-danger text-nowrap';
        uploading = false;
        ok.disabled = false;
        cancel.disabled = false;
        input.disabled = false;
        return;
      }
    }
    uploading = false;
    close();
    msg(t('files_upload_ok'));
    await load(cur);
  };

  cancel.onclick = () => { if (!uploading) close(); };
  ok.onclick = doUpload;
  mask.onclick = e => { if (e.target === mask && !uploading) close(); };
  foot.append(cancel, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
}

$('#filesUp').onclick = () => load(parentOf(cur));
$('#filesRefresh').onclick = () => load(cur);
bindEnterSearch($('#filesSearch'), v => { filesQuery = v.toLowerCase(); render(); });
['input','change'].forEach(ev => $('#filesLimit').addEventListener(ev, () => load(cur)));
$('#filesSelectAll').onchange = e => { filesRows().forEach(x => e.target.checked ? filesSelected.add(x.path) : filesSelected.delete(x.path)); render(); };
$('#filesBatchDel').onclick = async () => {
  const sel = items.filter(x => filesSelected.has(x.path));
  const r = await batchDelete(sel, it => postData('/api/files/delete', { path: it.path }));
  if (!r) return;
  filesSelected.clear();
  await load(cur);
  msg(batchResultText(r));
};
$('#filesUpload').onclick = showUploadModal;
$('#filesGrant').onclick = async () => {
  try {
    await postData('/api/files/permission', {});
    msg(t('files_grant_sent'));
  } catch (e) {
    msg(friendlyError(e));
  }
};
onLangChange(() => { renderCrumb(); render(); });
await initI18n();
await load('');
