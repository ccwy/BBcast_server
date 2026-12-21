// 文件上传：拖拽/选择、队列与进度、安装记录表格，支持重推/取消/删除
import { $, esc, fmtDateTime, fmtSize, fmtSpeed, createSpeedTracker } from '../core/dom.js';
import { api, forget } from '../core/auth.js';
import { postData, friendlyError, permGranted } from '../core/remote.js';
import { currentDeviceId, fetchDevices, onDevicesChange, devState, deviceOnline } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';


let tv = null;
const queue = [];      // { id, file }
const progress = {};   // id -> { pct, name, size, speed, sent, tracker }
// 行元素缓存：进度/速度高频变化只局部更新进度条与文本，不整表重建（防闪烁跳动）
const uploadRowEls = new Map();  // id -> { tr, bar, text, sig }
const pushRowEls = new Map();    // id -> { tr, bar, text, sig }
let current = null;
const remoteCancelled = new Set();
let inited = false;
let pushQuery = '';
const pushSelected = new Set();
const pushRows = () => {
  let rows = ((tv && tv.pushes) || []).filter(p => progress[p.id] === undefined);
  if (pushQuery) rows = rows.filter(p => (p.name||'').toLowerCase().includes(pushQuery));
  return rows.slice(0, parseInt(($('#pushLimit')||{}).value || '50', 10));
};
function syncPushBatch() {
  // 记录已消失（删除/清除/刷新后不存在）的勾选残留清掉，批量删除按实际勾选禁用
  const ids = new Set(((tv && tv.pushes) || []).map(p => p.id));
  for (const id of [...pushSelected]) if (!ids.has(id)) pushSelected.delete(id);
  const rows = pushRows();
  syncSelectAll($('#pushSelectAll'), rows.length, rows.filter(p=>pushSelected.has(p.id)).length);
  syncBatchBtn($('#pushBatchDel'), pushSelected.size);
}

export function applyPushState(m) { tv = m; checkRemoteCancel((m && m.pushes) || [], ''); renderPushes(); }
function checkRemoteCancel(pushes, authoritativeDeviceId) {
  const byId = new Map(pushes.map(p => [p.id, p]));
  const drop = (id) => { remoteCancelled.add(id); delete progress[id]; };
  for (let i = queue.length - 1; i >= 0; i--) {
    const q = queue[i], rec = byId.get(q.id);
    if ((rec && rec.status === 'CANCELED') || (!rec && authoritativeDeviceId && q.deviceId === authoritativeDeviceId)) { queue.splice(i,1); drop(q.id); }
  }
  if (current) {
    const rec = byId.get(current.id);
    if ((rec && rec.status === 'CANCELED') || (!rec && authoritativeDeviceId && current.deviceId === authoritativeDeviceId)) {
      drop(current.id);
      if (current.xhr) current.xhr.abort();
      const h=$('#upHint'); if(h) h.textContent=t('st_canceled');
    }
  }
}
export function resetPushes() { tv = null; pushSelected.clear(); renderPushes(); refreshPushes(); }

const STATUS_KEY = {
  PENDING: 'st_pending', CONFIRMING: 'st_pending', QUEUED: 'st_queued', WAITING: 'st_waiting_install',
  UPLOADED: 'st_uploaded', UPLOADING: 'st_uploading', DOWNLOADING: 'st_downloading',
  DOWNLOADED: 'st_downloaded', INSTALLING: 'st_installing', INSTALLED: 'st_installed',
  FAILED: 'st_failed', CANCELED: 'st_canceled',
};
const ACTIVE = new Set(['PENDING', 'CONFIRMING', 'QUEUED', 'UPLOADING', 'UPLOADED', 'DOWNLOADING', 'DOWNLOADED', 'WAITING', 'INSTALLING']);
const METHOD_KEY = {
  adb: 'method_adb', root: 'method_root', accessibility: 'method_accessibility',
  manual: 'method_manual', self_no_action: 'method_self_no_action',
  system_silent: 'method_system_silent', silent: 'method_silent',
};

// 无设备 / 设备离线：与通讯录页同款，操作行红色小字一条，上线自动清除。
let deviceNoticeShown = '';
// 无设备/离线/无安装权限：选择文件与拖拽上传保持禁用；打开应用只需在线。
let installPermState = null;
export const isInstallUsable = () => deviceOnline() && installPermState === true;
function syncChoose() {
  const b = $('#chooseBtn'); if (b) b.disabled = !isInstallUsable();
  const drop = $('#drop'); if (drop) { drop.classList.toggle('opacity-50', !isInstallUsable()); drop.setAttribute('aria-disabled', String(!isInstallUsable())); }
}
let installPermBusy = false;
async function refreshInstallPerm() {
  if (installPermBusy) return; installPermBusy = true;
  try {
    const g = await permGranted('install');
    if (g !== null && g !== installPermState) { installPermState = g; renderPushes(); }
    syncChoose();
    if (deviceOnline() && installPermState === false) { const h = $('#upHint'); if (h && !h.textContent) h.textContent = t('install_perm_tip'); }
  } finally { installPermBusy = false; }
}
function renderDeviceNotice() {
  const h = $('#upHint'); if (!h) return;
  const dev = devState.list.find(d => d.id === devState.currentId);
  const text = (!currentDeviceId() || (devState.loaded && !dev)) ? t('err_no_device')
    : (dev && !dev.online) ? t('err_device_offline') : '';
  if (text) { h.textContent = text; deviceNoticeShown = text; }
  else if (deviceNoticeShown && h.textContent === deviceNoticeShown) { h.textContent = ''; deviceNoticeShown = ''; }
}

export function initPush() {
  if (inited) return;
  inited = true;
  let lastOnline = null, lastDeviceId = currentDeviceId();
  onDevicesChange(() => {
    const online = deviceOnline(), id = currentDeviceId();
    if (id !== lastDeviceId) { installPermState = null; lastDeviceId = id; }
    if (lastOnline !== null && online !== lastOnline) renderPushes();
    lastOnline = online;
    renderDeviceNotice(); syncChoose(); refreshInstallPerm();
  });
  const fileInput = $('#fileInput');
  const drop = $('#drop');

  $('#chooseBtn').onclick = e => { e.stopPropagation(); if (isInstallUsable()) fileInput.click(); };
  drop.onclick = () => { if (isInstallUsable()) fileInput.click(); };
  fileInput.onchange = () => { addFiles([...fileInput.files]); fileInput.value = ''; };

  ['dragenter', 'dragover'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.add('dragover'); }));
  ['dragleave', 'drop'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.remove('dragover'); }));
  drop.addEventListener('drop', e => { if (isInstallUsable() && e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length) addFiles([...e.dataTransfer.files]); });

  $('#clearPushes').onclick = () => { api('/api/pushes/clear', { method: 'POST' }).then(refreshPushes).catch(() => {}); };
  bindEnterSearch($('#pushSearch'), v => { pushQuery = v.toLowerCase(); renderPushes(); });
  ['input','change'].forEach(ev => $('#pushLimit').addEventListener(ev, renderPushes));
  $('#pushSelectAll').onchange = e => { pushRows().forEach(p => e.target.checked ? pushSelected.add(p.id) : pushSelected.delete(p.id)); renderPushes(); };
  $('#pushBatchDel').onclick = async () => {
    const sel = ((tv && tv.pushes) || []).filter(p => pushSelected.has(p.id));
    const r = await batchDelete(sel, async p => {
      const rr = await api('/api/push/' + p.id + '/delete', { method: 'POST' });
      if (!rr.ok) throw new Error('HTTP ' + rr.status);
    });
    if (!r) return;
    pushSelected.clear();
    fetchDevices();
    await refreshPushes();
    $('#upHint').textContent = batchResultText(r);
  };

  onLangChange(() => { renderPushes(); deviceNoticeShown = ''; renderDeviceNotice(); syncChoose(); });
  syncChoose(); refreshInstallPerm();

  // 安装记录打开页面查一次；只有存在进行中的推送时才轮询，全部结束即停。
  refreshPushes();
  setInterval(() => {
    const active = ((tv && tv.pushes) || []).some(p =>
      !['INSTALLED', 'FAILED', 'CANCELED'].includes(p.status));
    if (active || current || queue.length) refreshPushes();
  }, 2500);
}

async function refreshPushes() {
  if (document.hidden) return;
  const deviceId = currentDeviceId();
  try {
    const r = await api('/api/pushes');
    if (!r.ok || deviceId !== currentDeviceId()) return;
    const d = await r.json();
    const items = (d && d.items) || [];
    const byId = new Map(((tv && tv.pushes) || []).map(p => [p.id, p]));
    const merged = items.map(s => {
      const old = byId.get(s.id) || {};
      return { ...old, ...s, action: old.action || 'NONE', held: !!old.held, size: s.size || old.size || 0 };
    });
    tv = { ...(tv || {}), pushes: merged };
    checkRemoteCancel(merged, deviceId);
    renderPushes();
  } catch (_) {
    // 轮询失败不打断上传/WS 状态
  }
}

async function addFiles(files) {
  $('#upHint').textContent = ''; deviceNoticeShown = '';
  const dev = devState.list.find(d => d.id === devState.currentId);
  if (!currentDeviceId() || (devState.loaded && !dev)) { $('#upHint').textContent = t('err_no_device'); return; }
  if (dev && !dev.online) { $('#upHint').textContent = t('err_device_offline'); return; }
  if (!isInstallUsable()) { $('#upHint').textContent = t('install_perm_tip'); return; }
  const valid = files.filter(f => f.size > 0);
  if (!valid.length) return;
  const r = await api('/api/push', {
    method: 'POST',
    body: JSON.stringify({
      files: valid.map(f => ({ name: f.name, size: f.size })),
      silent: true, // 静默与否由看门狗 silentInstall 开关控制，前端恒请求静默链
    }),
    headers: { 'Content-Type': 'application/json' },
  });
  const body = await r.json().catch(() => ({}));
  if (!r.ok) { $('#upHint').textContent = friendlyError(body.reason || ('HTTP ' + r.status)); return; }
  (body.ids || []).forEach((id, i) => queue.push({ id, file: valid[i], deviceId: currentDeviceId() }));
  pump();
}

// 安装包分片上传：每片 2MB，避免大 APK 超过网关单请求限制后记录一直停在“排队中”
const PUSH_CHUNK = 2 * 1024 * 1024;

function sendChunk(id, blob, append, finish, onProgress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    current = { ...(current || {}), id, xhr };
    xhr.open('POST', '/api/push/' + id + '/chunk?append=' + (append ? 1 : 0) +
      '&finish=' + (finish ? 1 : 0));
    xhr.upload.onprogress = e => { if (e.lengthComputable) onProgress(e.loaded, e.total); };
    xhr.onload = () => {
      if (xhr.status === 401) { forget(); location.replace('/login'); reject(new Error('401')); return; }
      if (xhr.status >= 200 && xhr.status < 300) { resolve(); return; }
      let j = null;
      try { j = JSON.parse(xhr.responseText); } catch (_) {}
      reject(new Error((j && (j.reason || j.message)) || ('HTTP ' + xhr.status)));
    };
    xhr.onerror = () => reject(new Error('network error'));
    xhr.onabort = () => reject(new Error('aborted'));
    xhr.send(blob);
  });
}

async function pump() {
  if (current || !queue.length) return;
  const { id, file, deviceId } = queue.shift();
  current = { id, deviceId };
  progress[id] = { pct: 0, name: file.name, size: file.size, speed: 0, sent: 0, tracker: createSpeedTracker() };
  renderPushes();
  // 停滞衰减：XHR 无进度事件时定时以同一累计值采样，速度不冻结。
  const stallTimer = setInterval(() => {
    const pr = progress[id];
    if (!pr) return;
    pr.speed = pr.tracker.sample(pr.sent);
    updateUploadRow(id);
  }, 500);
  try {
    let offset = 0;
    while (offset < file.size) {
      const end = Math.min(offset + PUSH_CHUNK, file.size);
      const base = offset;
      const len = end - offset;
      await sendChunk(id, file.slice(offset, end), base > 0, end === file.size, (loaded, total) => {
        const pr = progress[id];
        if (!pr) return;
        const part = total ? Math.min(loaded, total) / total : 1;
        const sent = base + part * len;
        pr.pct = Math.min(99, Math.floor(sent / file.size * 100));
        pr.sent = sent;
        pr.speed = pr.tracker.sample(sent);
        updateUploadRow(id);
      });
      offset = end;
      // 分片完成只推进到本片末尾（旧代码无条件写 100，多片文件进度一直 100%）；
      // 只有最后一片完成才是 100。sent 同步推进，速度采样基线与已传量一致。
      const pr = progress[id];
      if (pr) {
        pr.sent = offset;
        pr.pct = offset >= file.size ? 100 : Math.min(99, Math.floor(offset / file.size * 100));
        pr.speed = pr.tracker.sample(offset);
        updateUploadRow(id);
      }
    }
  } catch (e) {
    if (remoteCancelled.has(id) || (e && /push canceled|HTTP 409|HTTP 404/.test(e.message || ''))) {
      remoteCancelled.add(id);
      $('#upHint').textContent = t('st_canceled');
    } else {
      $('#upHint').textContent = t('push_upload_fail') + '：' + ((e && e.message) || '');
      api('/api/push/' + id + '/cancel', { method: 'POST' }).catch(() => {});
    }
  } finally {
    clearInterval(stallTimer);
    delete progress[id];
    current = null;
    renderPushes();
    refreshPushes();
    pump();
  }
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
  refreshPushes();
}

function deletePush(id) {
  api('/api/push/' + id + '/delete', { method: 'POST' }).then(() => { fetchDevices(); refreshPushes(); });
}

async function pushAction(id, action) {
  try {
    await postData('/api/push/' + id + '/' + action, {});
  } catch (e) {
    // 以前这里忽略响应和错误：设备端启动失败时页面上完全没反馈，看起来像“按钮没反应”
    alert(friendlyError(e));
  }
}

// 上传进度行局部更新：只改进度条宽度与文本（值没变不碰 DOM），
// 高频 onprogress/停滞定时器不再整表重建，记录不闪烁跳动。
function updateUploadRow(id) {
  const st = progress[id], el = uploadRowEls.get(id);
  if (!st || !el) return;
  const w = st.pct + '%';
  if (el.bar.style.width !== w) el.bar.style.width = w;
  const txt = t('uploading', st.pct) + (st.speed > 0 ? ' · ' + fmtSpeed(st.speed) : '');
  if (el.text.textContent !== txt) el.text.textContent = txt;
}

function renderPushes() {
  const tb = $('#pushTbody');
  if (!tb) return;
  const pushes = (tv && tv.pushes) || [];
  const uploading = Object.keys(progress);
  $('#pushHead').hidden = !pushes.length && !uploading.length;

  // 行复用：已在正确位置的行不移动、不重建；内容签名变化才重建该行，
  // 下载中/上传中的百分比与速度只局部更新进度条和文本。
  const desired = new Set();
  let idx = 0;
  const place = tr => {
    desired.add(tr);
    if (tb.children[idx] !== tr) tb.insertBefore(tr, tb.children[idx] || null);
    idx++;
  };

  let rowNo = 0;
  // 本页正在上传（进度行）
  for (const id of uploading) {
    rowNo++;
    const st = progress[id];
    const sig = [rowNo, st.name, st.size, t('act_cancel'), t('uploading', 0)].join('|');
    let el = uploadRowEls.get(id);
    if (!el || el.sig !== sig) {
      const tr = el ? el.tr : document.createElement('tr');
      tr.innerHTML =
        '<td></td><td class="small text-secondary">' + rowNo + '</td>' +
        '<td class="cell-ellipsis" title="' + esc(st.name || id) + '">' + esc(st.name || id) + '</td>' +
        '<td class="small text-secondary text-nowrap">' + (st.size > 0 ? fmtSize(st.size) : '-') + '</td>' +
        '<td class="small text-secondary text-nowrap">-</td>' +
        '<td class="small text-secondary text-nowrap">-</td>' +
        '<td><div class="d-flex align-items-center gap-2 push-progress">' +
          '<div class="progress flex-grow-1" style="height:6px"><div class="progress-bar"></div></div>' +
          '<span class="small text-secondary text-nowrap push-progress-text"></span>' +
        '</div></td>' +
        '<td class="text-end text-nowrap"><span class="act-btns"><button class="btn btn-sm btn-outline-secondary" data-a="cancel" data-id="' + esc(id) + '">' + t('act_cancel') + '</button></span></td>';
      el = { tr, bar: tr.querySelector('.progress-bar'), text: tr.querySelector('.push-progress-text'), sig };
      uploadRowEls.set(id, el);
    }
    place(el.tr);
    updateUploadRow(id);
  }
  for (const id of [...uploadRowEls.keys()]) if (!progress[id]) uploadRowEls.delete(id);

  const rows = pushRows();
  for (const p of rows) {
    rowNo++;
    const statusKey = STATUS_KEY[p.status] || 'st_pending';
    let statusTxt = t(statusKey);
    if (p.status === 'FAILED' && p.note) statusTxt += '：' + friendlyError(p.note);
    // held：重启恢复的 WAITING 等服务端同步补偿才安装（防离线已取消
    // 先装）；24 小时未同步客户端自动放弃，也可点取消手动放弃。
    if (p.held) statusTxt += '：' + t('st_held_waiting_sync');
    const badgeClass = p.status === 'FAILED' ? 'text-bg-danger'
      : p.status === 'INSTALLED' ? 'text-bg-success'
      : p.status === 'WAITING' || p.status === 'QUEUED' ? 'text-bg-warning'
      : 'text-bg-secondary';
    const actions = [];
    if (p.status === 'QUEUED' || p.status === 'UPLOADING' || p.held) {
      actions.push('<button class="btn btn-sm btn-outline-secondary" data-a="cancel" data-id="' + esc(p.id) + '">' + t('act_cancel') + '</button>');
    }
    if (p.action === 'OPEN') actions.push('<button class="btn btn-sm btn-outline-primary" data-a="open" data-id="' + esc(p.id) + '"' + (deviceOnline() ? '' : ' disabled') + '>' + t('act_open') + '</button>');
    if (p.action === 'INSTALL') actions.push('<button class="btn btn-sm btn-outline-primary" data-a="install" data-id="' + esc(p.id) + '"' + (isInstallUsable() ? '' : ' disabled') + '>' + t('act_install') + '</button>');
    if (p.artifactId && p.artifactAvailable && !ACTIVE.has(p.status)) {
      actions.push('<button class="btn btn-sm btn-outline-primary" data-a="retry" data-id="' + esc(p.id) + '"' + (isInstallUsable() ? '' : ' disabled') + '>' + t('act_retry') + '</button>');
    }
    actions.push('<button class="btn btn-sm btn-outline-danger" data-a="delete" data-id="' + esc(p.id) + '">' + t('act_del_rec') + '</button>');
    // 客户端下载安装包中：进度条+百分比+实时速度，状态随回报实时更新
    // （下载中→已下载→安装中→已安装/失败）。百分比/速度不进签名，局部更新。
    let statusCell = '<span class="badge ' + badgeClass + '">' + esc(statusTxt) + '</span>';
    if (p.status === 'DOWNLOADING') {
      statusCell = '<div class="d-flex align-items-center gap-2 push-progress">' +
        '<div class="progress flex-grow-1" style="height:6px"><div class="progress-bar"></div></div>' +
        '<span class="small text-secondary text-nowrap push-progress-text"></span></div>';
    }
    const methodTxt = METHOD_KEY[p.method] ? t(METHOD_KEY[p.method]) : '-';
    const sig = JSON.stringify([rowNo, p.name, p.size, p.time, p.method, methodTxt, p.status, statusTxt, badgeClass, actions.join(''), pushSelected.has(p.id)]);
    let el = pushRowEls.get(p.id);
    if (!el) {
      el = { tr: document.createElement('tr'), bar: null, text: null, sig: null };
      pushRowEls.set(p.id, el);
    }
    if (el.sig !== sig) {
      el.tr.innerHTML =
        '<td data-chk></td>' +
        '<td class="small text-secondary">' + rowNo + '</td>' +
        '<td class="cell-ellipsis" title="' + esc(p.name || p.id) + '">' + esc(p.name || p.id) + '</td>' +
        '<td class="small text-secondary text-nowrap">' + (p.size > 0 ? fmtSize(p.size) : '-') + '</td>' +
        '<td class="small text-secondary text-nowrap">' + fmtDateTime(p.time) + '</td>' +
        '<td class="small text-secondary text-nowrap">' + esc(methodTxt) + '</td>' +
        '<td class="text-nowrap">' + statusCell + '</td>' +
        '<td class="text-end text-nowrap"><span class="act-btns">' + actions.join('') + '</span></td>';
      el.tr.querySelector('[data-chk]').appendChild(makeCheck(pushSelected.has(p.id), on => { on ? pushSelected.add(p.id) : pushSelected.delete(p.id); syncPushBatch(); }));
      el.bar = el.tr.querySelector('.progress-bar');
      el.text = el.tr.querySelector('.push-progress-text');
      el.sig = sig;
    }
    place(el.tr);
    if (p.status === 'DOWNLOADING' && el.bar && el.text) {
      const loaded = Math.min(p.loaded || 0, p.size || p.loaded || 0);
      const pct = p.size > 0 ? Math.min(100, Math.floor(loaded / p.size * 100)) : 0;
      const w = pct + '%';
      if (el.bar.style.width !== w) el.bar.style.width = w;
      const txt = statusTxt + ' ' + pct + '%' + (p.speed > 0 ? ' · ' + fmtSpeed(p.speed) : '');
      if (el.text.textContent !== txt) el.text.textContent = txt;
    }
  }
  const rowIds = new Set(rows.map(p => p.id));
  for (const id of [...pushRowEls.keys()]) if (!rowIds.has(id)) pushRowEls.delete(id);
  for (const tr of [...tb.children]) if (!desired.has(tr)) tr.remove();
  syncPushBatch();

  tb.querySelectorAll('[data-a]').forEach(b => {
    b.onclick = () => {
      const id = b.dataset.id;
      if (b.dataset.a === 'cancel') cancelUpload(id);
      else if (b.dataset.a === 'retry') retryPush(id);
      else if (b.dataset.a === 'delete') deletePush(id);
      else if (b.dataset.a === 'open' || b.dataset.a === 'install') pushAction(id, b.dataset.a);
    };
  });
}
