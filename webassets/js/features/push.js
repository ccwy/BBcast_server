// 文件上传：拖拽/选择、队列与进度、上传记录、重推/取消/删除
import { $, esc } from '../core/dom.js';
import { api, tokenQuery, forget } from '../core/auth.js';
import { currentDeviceId, fetchDevices } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';

let tv = null;
const queue = [];      // { id, file }
const progress = {};   // id -> percent
let current = null;    // { id, xhr }
let inited = false;

export function applyPushState(m) { tv = m; renderPushes(); }
export function resetPushes() { tv = null; renderPushes(); }

const STATUS_KEY = {
  PENDING: 'st_pending', CONFIRMING: 'st_pending', QUEUED: 'st_queued', UPLOADED: 'st_uploaded',
  UPLOADING: 'st_uploading', DOWNLOADING: 'st_downloading', DOWNLOADED: 'st_downloaded',
  INSTALLING: 'st_installing', INSTALLED: 'st_installed', FAILED: 'st_failed', CANCELED: 'st_canceled',
};

export function initPush() {
  if (inited) return;
  inited = true;
  const fileInput = $('#fileInput');
  const drop = $('#drop');

  $('#chooseBtn').onclick = e => { e.stopPropagation(); fileInput.click(); };
  drop.onclick = () => fileInput.click();
  fileInput.onchange = () => { addFiles([...fileInput.files]); fileInput.value = ''; };

  ['dragenter', 'dragover'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.add('dragover'); }));
  ['dragleave', 'drop'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.remove('dragover'); }));
  drop.addEventListener('drop', e => { if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length) addFiles([...e.dataTransfer.files]); });

  $('#clearPushes').onclick = () => { api('/api/pushes/clear', { method: 'POST' }); };

  onLangChange(renderPushes);
}

async function addFiles(files) {
  $('#upHint').textContent = '';
  if (!currentDeviceId()) { $('#upHint').textContent = t('need_device'); return; }
  const valid = files.filter(f => f.size > 0);
  if (!valid.length) return;
  const r = await api('/api/push', {
    method: 'POST',
    body: JSON.stringify({ files: valid.map(f => ({ name: f.name, size: f.size })) }),
    headers: { 'Content-Type': 'application/json' },
  });
  const body = await r.json().catch(() => ({}));
  if (!r.ok) { $('#upHint').textContent = body.reason || ('HTTP ' + r.status); return; }
  (body.ids || []).forEach((id, i) => queue.push({ id, file: valid[i] }));
  pump();
}

function pump() {
  if (current || !queue.length) return;
  const { id, file } = queue.shift();
  const xhr = new XMLHttpRequest();
  current = { id, xhr };
  progress[id] = 0;
  const done = () => { delete progress[id]; current = null; renderPushes(); pump(); };
  xhr.open('POST', '/api/push/' + id + '?' + tokenQuery());
  xhr.upload.onprogress = e => { if (e.total) { progress[id] = Math.floor(e.loaded / e.total * 100); renderPushes(); } };
  xhr.onload = () => { if (xhr.status === 401) { forget(); location.replace('/login'); } done(); };
  xhr.onerror = xhr.onabort = done;
  xhr.send(file);
  renderPushes();
}

function cancelUpload(id) {
  api('/api/push/' + id + '/cancel', { method: 'POST' });
  const i = queue.findIndex(q => q.id === id);
  if (i >= 0) queue.splice(i, 1);
  if (current && current.id === id) current.xhr.abort();
}

async function retryPush(id) {
  const r = await api('/api/push/' + id + '/retry', { method: 'POST' });
  if (r.ok) $('#upHint').textContent = t('re_push_ok');
}

function deletePush(id) {
  api('/api/push/' + id + '/delete', { method: 'POST' }).then(() => fetchDevices());
}

async function pushAction(id, action) {
  await api('/api/push/' + id + '/' + action, { method: 'POST' });
}

function renderPushes() {
  const list = $('#pushList');
  if (!list) return;
  const pushes = (tv && tv.pushes) || [];
  $('#pushHead').hidden = !pushes.length && !Object.keys(progress).length;
  list.replaceChildren();
  // 本页正在上传（进度）
  for (const id of Object.keys(progress)) {
    const item = document.createElement('div');
    item.className = 'list-group-item';
    item.innerHTML = '<div class="push-row"><span class="nm">' + t('uploading', progress[id]) + '</span></div>' +
      '<div class="bar"><i style="width:' + progress[id] + '%"></i></div>';
    list.appendChild(item);
  }
  for (const p of pushes) {
    if (progress[p.id] !== undefined) continue;
    const item = document.createElement('div');
    item.className = 'list-group-item';
    const statusKey = STATUS_KEY[p.status] || 'st_pending';
    let statusTxt = t(statusKey);
    if (p.status === 'FAILED' && p.note) statusTxt += '：' + p.note;
    const isDone = p.status === 'INSTALLED';
    const actions = [];
    if (p.status === 'QUEUED' || p.status === 'UPLOADING') actions.push('<button class="btn btn-sm btn-outline-secondary" data-a="cancel" data-id="' + p.id + '">' + t('act_cancel') + '</button>');
    if (p.action === 'OPEN') actions.push('<button class="btn btn-sm btn-primary" data-a="open" data-id="' + p.id + '">' + t('act_open') + '</button>');
    if (p.action === 'INSTALL') actions.push('<button class="btn btn-sm btn-primary" data-a="install" data-id="' + p.id + '">' + t('act_install') + '</button>');
    if (p.artifactId && p.status !== 'PENDING' && p.status !== 'QUEUED' && p.status !== 'UPLOADING') actions.push('<button class="btn btn-sm btn-outline-secondary" data-a="retry" data-id="' + p.id + '">' + t('act_retry') + '</button>');
    actions.push('<button class="btn btn-sm btn-outline-danger" data-a="delete" data-id="' + p.id + '">' + t('act_del_rec') + '</button>');
    item.innerHTML = '<div class="push-row"><span class="nm">' + esc(p.name || p.id) + '</span>' +
      '<span class="badge ' + (p.status === 'FAILED' ? 'text-bg-danger' : isDone ? 'text-bg-success' : 'text-bg-secondary') + '">' + esc(statusTxt) + '</span>' +
      '<span class="d-flex gap-1">' + actions.join('') + '</span></div>';
    list.appendChild(item);
  }
  list.querySelectorAll('[data-a]').forEach(b => {
    b.onclick = () => {
      const id = b.dataset.id;
      if (b.dataset.a === 'cancel') cancelUpload(id);
      else if (b.dataset.a === 'retry') retryPush(id);
      else if (b.dataset.a === 'delete') deletePush(id);
      else if (b.dataset.a === 'open' || b.dataset.a === 'install') pushAction(id, b.dataset.a);
    };
  });
}
