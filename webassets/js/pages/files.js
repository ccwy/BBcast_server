// 文件管理页：浏览设备目录、下载/预览文件、上传浏览器文件到当前目录（多文件、分片上传、进度条）
import { $, esc, fmtSize, fmtDateTime, fmtSpeed, fmtDuration, createSpeedTracker, modalHead } from '../core/dom.js';
import { api } from '../core/auth.js';
import { onDeviceChange, onDevicesChange, deviceOnline, deviceNoticeKey, devState, currentDeviceId } from '../core/devices.js';
import { getData, postData, friendlyError, permGranted } from '../core/remote.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { openMedia, mediaKind } from '../components/media.js';
import { createDownloadSink, blobBytes, hasStreamBody } from '../core/download.js';
import { onWake } from '../features/ws.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;


// 分片上传：每片 2MB，整体文件大小不设上限；服务端逐片转发给设备追加写入
const CHUNK = 2 * 1024 * 1024;

mountNav('files');

let cur = '';
let items = [];
let filesQuery = '';
const filesSelected = new Set();
// 剪贴板：{mode:'copy'|'move', paths:[...]}。点顶部复制/移动
// 后隐藏复制/移动、显示粘贴+取消；到目标目录点粘贴才下发命令给设备执行。
let clipboard = null;
let pasting = false;
const filesRows = () => {
  let rows = filesQuery ? items.filter(x => (x.name||'').toLowerCase().includes(filesQuery)) : items;
  return rows.slice(0, parseInt(($('#filesLimit')||{}).value || '200', 10));
};
function syncFilesBatch() { const rows = filesRows(); syncSelectAll($('#filesSelectAll'), rows.length, rows.filter(x=>filesSelected.has(x.path)).length); syncBatchBtn($('#filesBatchDel'), filesSelected.size); if (filesBlocked()) { const b = $('#filesBatchDel'); if (b) b.disabled = true; } syncClipboardButtons(); }
function syncClipboardButtons() {
  const blocked = filesBlocked();
  const copy = $('#filesCopy'), move = $('#filesMove'), paste = $('#filesPaste'), cancel = $('#filesPasteCancel');
  if (copy) {
    copy.hidden = !!clipboard;
    copy.disabled = blocked || pasting || filesSelected.size === 0;
    copy.textContent = filesSelected.size ? t('files_copy') + ' (' + filesSelected.size + ')' : t('files_copy');
  }
  if (move) {
    move.hidden = !!clipboard;
    move.disabled = blocked || pasting || filesSelected.size === 0;
    move.textContent = filesSelected.size ? t('files_move') + ' (' + filesSelected.size + ')' : t('files_move');
  }
  if (paste) {
    paste.hidden = !clipboard;
    paste.disabled = blocked || pasting;
    if (clipboard) paste.textContent = t('files_paste') + ' (' + clipboard.paths.length + ')';
  }
  if (cancel) { cancel.hidden = !clipboard; cancel.disabled = pasting; }
}

const msg = s => { const el = $('#filesMsg'); if (el) el.textContent = s; };

// 无所有文件访问权限：与通讯录页同款工具栏红色小字提示，上传/下载/预览/重命名/删除/批量删除
// 一并禁用（刷新保留，设备上开启后点刷新恢复）；权限状态读设备上报，5 秒轮询跟随授权变化。
let permDenied = false;
let permKnown = false;
let permNoticeText = '';
// 无设备/离线/无权限（或权限状态未上报）：上传等操作按钮一并禁用，刷新保留。
const filesBlocked = () => !deviceOnline() || !permKnown || permDenied;
function syncPermButtons() {
  const blocked = filesBlocked();
  const up = $('#filesUpload'); if (up) up.disabled = blocked;
  const upServer = $('#filesUploadServer'); if (upServer) upServer.disabled = blocked;
  const upBtn = $('#filesUp'); if (upBtn) upBtn.disabled = blocked || !cur || cur === '/';
  const selAll = $('#filesSelectAll'); if (selAll) selAll.disabled = blocked;
  syncFilesBatch();
  syncClipboardButtons();
}
function renderPermNotice() {
  const el = $('#filesMsg');
  if (!el) return;
  const tip = permDenied ? t('files_perm_tip') : '';
  // 只接管空消息或自己上次写的提示，不覆盖传输进度等临时消息
  if (el.textContent === '' || el.textContent === permNoticeText) msg(tip);
  permNoticeText = tip;
}
let permCheckBusy = false;
async function refreshPermTip() {
  if (permCheckBusy) return;
  permCheckBusy = true;
  try {
    const g = await permGranted('storage');
    if (g !== null) {
      const wasBlocked = filesBlocked();
      permKnown = true;
      permDenied = !g;
      if (wasBlocked !== filesBlocked()) { render(); renderCrumb(); }
    }
    syncPermButtons();
    renderPermNotice();
  } finally { permCheckBusy = false; }
}
function guardPerm() {
  if (!filesBlocked()) return false;
  const notice = deviceNoticeKey();
  const text = notice ? t(notice) : t('files_perm_tip');
  msg(text);
  permNoticeText = text === t('files_perm_tip') ? text : permNoticeText;
  return true;
}

// ---------- 传输速度/进度显示（服务端中转） ----------
// phase: browser-server / server-device / device-server / server-browser。
// 中转分两段串行，每段单独显示该段已传/总量、实时速度与剩余时间。
const PHASE_KEYS = {
  'browser-server': 'files_phase_browser_server',
  'server-device': 'files_phase_server_device',
  'device-server': 'files_phase_device_server',
  'server-browser': 'files_phase_server_browser',
};
function progressText(loaded, total, speed, phase, remaining) {
  const parts = [];
  if (phase && PHASE_KEYS[phase]) parts.push(t(PHASE_KEYS[phase]));
  if (total > 0) {
    parts.push(fmtSize(loaded) + ' / ' + fmtSize(total));
    parts.push(Math.min(100, loaded / total * 100).toFixed(0) + '%');
  } else {
    parts.push(fmtSize(loaded));
  }
  if (speed > 0) {
    parts.push(fmtSpeed(speed));
    const rem = remaining != null ? remaining : (total > 0 ? total - loaded : 0);
    if (rem > 0) parts.push(t('files_eta', fmtDuration(rem / speed)));
  }
  return parts.join(' · ');
}
const sleep = ms => new Promise(r => setTimeout(r, ms));

// 文件上传/下载只走服务端中转（RTC 直传实测比中转慢，已移除）。
let transferQueue = Promise.resolve();

// 用户主动取消：独立标记，取消就是真取消，不再继续传输。
function cancelledError(remote) {
  const e = new Error('cancelled');
  e.cancelled = true;
  if (remote) e.remoteCancelled = true; // 别的浏览器取消：本地收尾即可，不再发取消指令误伤新任务
  return e;
}
const isCancelled = (e, signal) => !!((e && e.cancelled) || (signal && signal.aborted));
function throwIfCancelled(signal) { if (signal && signal.aborted) throw cancelledError(); }
// 与 abort 竞速：取消时立即抛 cancelledError，不等底层操作自己结束。
async function raceAbort(promise, signal, onAbort) {
  if (!signal) return promise;
  throwIfCancelled(signal);
  let rejectAbort;
  const aborted = new Promise((_, r) => { rejectAbort = r; });
  const handler = () => { try { onAbort && onAbort(); } catch (_) {} rejectAbort(cancelledError()); };
  signal.addEventListener('abort', handler, { once: true });
  try { return await Promise.race([promise, aborted]); }
  finally { signal.removeEventListener('abort', handler); }
}
// 通知服务端取消中转并清理临时数据（spool/制品/租约任务）；失败不阻塞本地取消。
function cancelRelay(kind, id) {
  const payload = JSON.stringify({ kind, id: id || '' });
  // Safari 14 fetch keepalive 不可靠：优先 sendBeacon（pagehide 也能发）。
  if (navigator.sendBeacon && navigator.sendBeacon('/api/files/transfer/cancel', new Blob([payload], { type: 'application/json' }))) return;
  fetch('/api/files/transfer/cancel', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: payload, keepalive: true,
  }).catch(() => {});
}

// 串行化所有文件传输：设备端同一时间只接受一个，浏览器侧也避免多下载并发。
function queueTransfer(fn) {
  const run = transferQueue.then(fn, fn);
  transferQueue = run.catch(() => {});
  return run;
}

// ---------- 多浏览器共享传输状态 ----------
// 2 秒轮询 /api/share/state：他人（或本用户在别的浏览器/本页之外）发起的进行中
// 传输在消息区单独节点显示进度（mine=false 只看进度不显示取消），不写 #filesMsg；
// 本页发起的传输登记 id 排除（会话内保留，服务端终态条目滞留也不重复显示），
// 本页传输进行中（ownTransferBusy/pasting）共享区隐藏，完成后再显示/刷新。
let ownTransferBusy = 0;
const ownTransferKeys = new Set();
let sharePrevKeys = new Set();
let shareLastActive = [];
let sharePollBusy = false;
let shareRefreshPending = false;
let filesLoading = false;
const shareCancelling = new Set();
const seenTerminal = new Set();
let terminalBaselineDone = false;
const shareKey = tr => (tr.kind || '') + ':' + (tr.id || '');
const SHARE_LABEL_KEYS = {
  fetch: 'download', upload: 'files_uploading', paste: 'files_paste', gallery: 'gallery_downloading',
};
function shareBox() {
  let box = $('#filesShareTransfers');
  if (!box) {
    box = document.createElement('span');
    box.id = 'filesShareTransfers';
    box.className = 'small text-secondary d-inline-flex flex-wrap align-items-center gap-2';
    const anchor = $('#filesMsg');
    if (anchor) anchor.after(box);
  }
  return box;
}
function renderShareTransfers(list) {
  const box = shareBox();
  if (!box) return;
  box.textContent = '';
  if (!list.length || ownTransferBusy > 0 || pasting) { box.hidden = true; return; }
  box.hidden = false;
  for (const tr of list) {
    const row = document.createElement('span');
    row.className = 'd-inline-flex align-items-center gap-1';
    const received = Number(tr.received || 0), served = Number(tr.served || 0), size = Number(tr.size || 0);
    // upload 看服务端→设备已发字节（还没开始发时退到已收字节）；fetch/gallery 看已接收。
    let loaded = tr.kind === 'upload' ? (served || received) : Math.max(received, served);
    if (tr.kind === 'fetch' || tr.kind === 'gallery') loaded = received;
    let text = t(SHARE_LABEL_KEYS[tr.kind] || 'loading');
    if (tr.name) text += ': ' + tr.name;
    if (tr.deviceId && tr.deviceId !== currentDeviceId()) {
      const dev = devState.list.find(d => d.id === tr.deviceId);
      text += ' (' + (dev ? (dev.name || dev.id.slice(0, 8)) : tr.deviceId.slice(0, 8)) + ')';
    }
    if (size > 0) text += ' · ' + fmtSize(Math.min(loaded, size)) + ' / ' + fmtSize(size) +
      ' · ' + Math.min(100, Math.floor(loaded * 100 / size)) + '%';
    else if (loaded > 0) text += ' · ' + fmtSize(loaded);
    const label = document.createElement('span');
    label.textContent = text;
    label.title = text;
    // 共享只看进度：别的浏览器发起的任务（mine=false）不显示取消按钮，
    // 取消绑发起浏览器；mine 缺失（旧服务端）按旧逻辑显示。
    if (tr.mine === false) { row.appendChild(label); box.appendChild(row); continue; }
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'btn btn-sm btn-outline-danger py-0';
    btn.textContent = t('cancel');
    btn.disabled = shareCancelling.has(shareKey(tr));
    btn.onclick = async () => {
      const key = shareKey(tr);
      if (shareCancelling.has(key)) return;
      shareCancelling.add(key);
      btn.disabled = true;
      try {
        // gallery 传输 kind=gallery，其余 fetch/upload/paste 原样传。
        const d = await postData('/api/files/transfer/cancel', { kind: tr.kind, id: tr.id });
        // paste 设备端无法真正取消时服务端回 note 明示，不能让用户以为已停掉。
        if (d && d.note) msg(d.note);
      } catch (e) {
        msg(friendlyError(e));
      } finally {
        shareCancelling.delete(key);
        pollShareTransfers();
      }
    };
    row.append(label, btn);
    box.appendChild(row);
  }
}
async function pollShareTransfers() {
  if (sharePollBusy) return;
  sharePollBusy = true;
  try {
    let data;
    try { data = await getData('/api/share/state'); } catch (_) { return; }
    const all = data && Array.isArray(data.transfers) ? data.transfers : [];
    for (const tr of all) {
      if (!tr || !tr.id || !tr.op !== 'rec_stop' && ownTransferKeys.has(shareKey(tr))) continue;
      if (!['done','error','canceled','cancelled','failed'].includes(tr.state)) continue;
      const tk = shareKey(tr)+':'+tr.state+':'+(tr.updatedAt||0);
      if (seenTerminal.has(tk)) continue;
      seenTerminal.add(tk);
      if (!terminalBaselineDone) continue;
      let text = '';
      if (tr.state === 'done' && tr.reason && tr.reason.startsWith('partial_failed:')) {
        const [okN, failN] = tr.reason.slice(15).split('/');
        text = t('files_paste_partial', okN, failN, tr.name || '');
      } else if (tr.state === 'done') text = t('transfer_done', tr.name || tr.id);
      else if (tr.state === 'canceled' || tr.state === 'cancelled') text = t('st_canceled') + (tr.name ? ': '+tr.name : '');
      else text = friendlyError(new Error(tr.reason || tr.state));
      msg(text);
      shareRefreshPending = true;
    }
    terminalBaselineDone = true;
    const active = all.filter(tr => tr && tr.id && tr.kind &&
      !['done', 'error', 'canceled', 'cancelled', 'failed'].includes(tr.state) &&
      !ownTransferKeys.has(shareKey(tr)));
    const keys = new Set(active.map(shareKey));
    // 上一轮还在、本轮消失 = 已完成（或被取消）：刷新列表。
    if ([...sharePrevKeys].some(k => !keys.has(k))) shareRefreshPending = true;
    sharePrevKeys = keys;
    shareLastActive = active;
    renderShareTransfers(active);
    if (shareRefreshPending && !ownTransferBusy && !pasting && !filesLoading) {
      shareRefreshPending = false;
      await load(cur, { preserve: true });
    }
  } finally { sharePollBusy = false; }
}

function parentOf(p) {
  if (!p || p === '/') return '';
  return p.replace(/\/+$/, '').replace(/\/[^/]+$/, '') || '/';
}

// 路径面包屑：每一级都可点击跳转，不再使用输入框
function renderCrumb() {
  const el = $('#filesCrumb');
  if (!el) return;
  el.textContent = '';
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
    b.disabled = last || filesBlocked();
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
  tb.textContent = '';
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
    chkTd.appendChild(makeCheck(filesSelected.has(it.path), on => { on ? filesSelected.add(it.path) : filesSelected.delete(it.path); syncFilesBatch(); }, filesBlocked()));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const nameTd = document.createElement('td');
    nameTd.className = it.dir ? 'text-primary' : '';
    nameTd.style.cursor = it.dir && !filesBlocked() ? 'pointer' : 'default';
    nameTd.textContent = it.name || '';
    nameTd.title = it.path || '';
    if (it.dir && !filesBlocked()) nameTd.onclick = () => load(it.path);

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
        pv.disabled = filesBlocked();
        pv.onclick = () => preview(it, kind);
        acts.appendChild(pv);
      }
      const btn = document.createElement('button');
      btn.className = 'btn btn-sm btn-outline-primary';
      btn.textContent = t('download');
      btn.disabled = filesBlocked();
      btn.onclick = () => download(it);
      acts.appendChild(btn);
    }
    const rn = document.createElement('button');
    rn.className = 'btn btn-sm btn-outline-secondary';
    rn.textContent = t('files_rename');
    rn.disabled = filesBlocked();
    rn.onclick = () => renameItem(it);
    acts.appendChild(rn);
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.disabled = filesBlocked();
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

async function load(path, opts) {
  // preserve：共享传输完成后的后台刷新，保留当前消息与勾选，不打扰正在看的页面。
  const preserve = !!(opts && opts.preserve);
  const prevSelected = preserve ? new Set(filesSelected) : null;
  if (!preserve) msg(t('loading'));
  filesLoading = true;
  try {
    const d = await getData('/api/files', { path: path || '', limit: parseInt(($('#filesLimit')||{}).value || '200', 10) });
    cur = d.path || path || '';
    items = d.items || [];
    filesSelected.clear();
    if (preserve) items.forEach(it => { if (prevSelected.has(it.path)) filesSelected.add(it.path); });
    renderCrumb();
    render();
    if (d.truncated) msg(t('files_truncated', d.total, items.length));
    else if (!preserve) msg('');
    syncPermButtons();
    renderPermNotice();
  } catch (e) {
    items = [];
    const f = friendlyError(e);
    if (f === t('files_perm_tip')) { permDenied = true; permKnown = true; }
    render();
    // 无权限与通讯录页同款：工具栏红色小字一条，不再黄条+红字重复
    msg(f);
    permNoticeText = f === t('files_perm_tip') ? f : permNoticeText;
    renderCrumb();
    syncPermButtons();
  } finally { filesLoading = false; }
}

// 设备文件抓取到服务端的是临时文件（media/tmp/）：下载/预览完成主动删，服务端定时清理兜底
function deleteTemp(id) {
  if (!id) return;
  const payload = JSON.stringify({ id });
  // Safari 14 fetch keepalive 不可靠：优先 sendBeacon（pagehide 也能发）。
  if (navigator.sendBeacon && navigator.sendBeacon('/api/media/delete', new Blob([payload], { type: 'application/json' }))) return;
  fetch('/api/media/delete', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: payload, keepalive: true,
  }).catch(() => {});
}

async function download(it) {
  if (guardPerm()) return;
  ownTransferBusy++;
  try {
    return await queueTransfer(async () => {
    const ctl = new AbortController();
    const cancelBtn = $('#filesCancelTransfer');
    if (cancelBtn) {
      cancelBtn.hidden = false;
      cancelBtn.disabled = false;
      cancelBtn.onclick = () => { cancelBtn.disabled = true; ctl.abort(); };
    }
    try {
      await downloadRelay(it, ctl.signal);
    } catch (e) {
      if (isCancelled(e, ctl.signal)) msg(t('files_transfer_cancelled'));
      else throw e;
    } finally {
      if (cancelBtn) { cancelBtn.hidden = true; cancelBtn.onclick = null; }
    }
    });
  } finally { ownTransferBusy--; pollShareTransfers(); }
}

// 中转抓取（设备→服务端）：请求只登记任务立即返回，轮询 state 收尾。
// 旧实现请求阻塞等抓取完成，大文件会被反代超时断回 504（文件其实已到服务端）。
async function fetchRelayFile(path, signal, onReceived) {
  const fetchId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
  ownTransferKeys.add('fetch:' + fetchId);
  await postData('/api/files/fetch', { path, id: fetchId }, signal);
  for (;;) {
    throwIfCancelled(signal);
    await sleep(500);
    throwIfCancelled(signal);
    let d;
    try {
      d = await getData('/api/files/transfer/progress', { kind: 'fetch', id: fetchId });
    } catch (_) { continue; }
    if (onReceived && d.active) onReceived(d.received || 0);
    if (d.state === 'done') {
      if (!d.result || !d.result.id) throw new Error(t('need_perm'));
      return d.result;
    }
    if (d.state === 'canceled' || d.state === 'cancelled') throw cancelledError(true);
    if (d.state === 'error') throw new Error(d.reason || 'device error');
  }
}

async function downloadRelay(it, signal) {
  msg(t('loading'));
  const started = performance.now();
  const total = it.size || 0;
  let tracker = createSpeedTracker();
  let phase = 'device-server';
  const show = (loaded, legTotal) => {
    const speed = tracker.sample(loaded);
    msg(t('download') + ': ' + (it.name || '') + ' · ' +
      progressText(loaded, legTotal, speed, phase, (legTotal > loaded ? legTotal - loaded : 0) + (phase === 'device-server' ? total : 0)));
  };
  let d;
  try {
    // 设备把文件直传服务端媒体库，再按 id 下载：不再受 base64/中继大小限制
    d = await fetchRelayFile(it.path, signal,
      received => show(Math.min(received, total || received), total));
  } catch (e) {
    if (isCancelled(e, signal)) { if (!e.remoteCancelled) cancelRelay('fetch'); throw cancelledError(); }
    msg(friendlyError(e));
    return;
  }
  if (signal && signal.aborted) { deleteTemp(d.id); throw cancelledError(); }
  // 第二段 服务端→浏览器：fetch 流式读计数（原生 <a> 下载页面拿不到进度），OPFS 落盘。
  phase = 'server-browser';
  tracker = createSpeedTracker();
  const sink = await createDownloadSink(Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10));
  try {
    const r = await api('/api/media/file/' + encodeURIComponent(d.id) + '?download=1', { signal });
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const legTotal = Number(r.headers.get('Content-Length')) || d.size || total;
    let received = 0;
    let lastUi = 0;
    if (!hasStreamBody(r)) {
      // iOS 14 无 fetch 流式 body：整包 blob 回退，进度完成时报一次。
      const bytes = await blobBytes(await r.blob());
      await sink.write(bytes);
      received = bytes.byteLength;
      show(received, legTotal);
    } else {
    const reader = r.body.getReader();
    // 停滞衰减：无新分片时定时以同一累计值采样，速度不冻结。
    const stallTimer = setInterval(() => show(received, legTotal), 500);
    try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      await sink.write(value);
      received += value.byteLength;
      const now = performance.now();
      if (now - lastUi >= 200 || received >= legTotal) { lastUi = now; show(received, legTotal); }
      else tracker.sample(received);
    }
    } finally { clearInterval(stallTimer); }
    }
    const name = d.name || it.name || 'file';
    await sink.save(name);
    const size = legTotal || received;
    const avg = size / Math.max(0.001, (performance.now() - started) / 1000);
    msg(t('download') + ': ' + name + ' · ' + fmtSize(size) + ' · ' + fmtSpeed(avg));
    setTimeout(() => deleteTemp(d.id), 120000);
  } catch (e) {
    await sink.abort();
    deleteTemp(d.id);
    if (isCancelled(e, signal)) throw cancelledError();
    msg(friendlyError(e));
  }
}

async function preview(it, kind) {
  if (guardPerm()) return;
  // 预览需服务端临时文件做流式播放/拖动，走服务端中转。
  ownTransferBusy++;
  msg(t('loading'));
  try {
    const d = await fetchRelayFile(it.path);
    openMedia('/api/media/file/' + encodeURIComponent(d.id), kind, d.name || it.name, () => deleteTemp(d.id));
    msg('');
  } catch (e) {
    msg(isCancelled(e) ? t('files_transfer_cancelled') : friendlyError(e));
  } finally { ownTransferBusy--; pollShareTransfers(); }
}

async function renameItem(it) {
  if (guardPerm()) return;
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
  if (guardPerm()) return;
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

// 复制/移动只登记剪贴板（不下发命令）：复制/移动按钮隐藏，粘贴+取消出现，
// 用户浏览到目标目录点粘贴才真正下发，设备端执行并逐项回传结果。
function startClipboard(mode, sel) {
  if (guardPerm() || pasting || !sel.length) return;
  clipboard = { mode, paths: sel.map(x => x.path) };
  syncClipboardButtons();
  msg(t(mode === 'copy' ? 'files_clipboard_copy' : 'files_clipboard_move', sel.length));
}

function cancelClipboard() {
  if (pasting) return;
  clipboard = null;
  syncClipboardButtons();
  msg('');
}

async function pasteClipboard() {
  if (guardPerm() || pasting || !clipboard) return;
  const { mode, paths } = clipboard;
  pasting = true;
  syncClipboardButtons();
  msg(t('files_pasting'));
  try {
    // 异步任务+轮询收尾（同文件抓取）：复制大文件/目录不阻塞请求被反代 504。
    const jobId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
    ownTransferKeys.add('paste:' + jobId);
    await postData('/api/files/paste', { id: jobId, mode, paths, dest: cur || '/' });
    let result = null;
    for (;;) {
      await sleep(500);
      let d;
      try { d = await getData('/api/files/transfer/progress', { kind: 'paste', id: jobId }); }
      catch (_) { continue; }
      if (d.state === 'done') { result = d.result || {}; break; }
      if (d.state === 'canceled' || d.state === 'cancelled') {
        // 保留服务端 reason（如设备端可能继续执行），不能只报已取消误导用户
        const e = new Error(d.reason || '');
        e.cancelled = true;
        throw e;
      }
      if (d.state === 'error') throw new Error(d.reason || 'device error');
    }
    const results = Array.isArray(result.results) ? result.results : [];
    const failed = results.filter(x => !x.ok);
    const okCount = typeof result.okCount === 'number' ? result.okCount : results.length - failed.length;
    // 失败项留在剪贴板可换目录重试；全部成功清空剪贴板、复制/移动按钮恢复。
    clipboard = failed.length ? { mode, paths: failed.map(x => x.path) } : null;
    await load(cur);
    if (failed.length) {
      const f = failed[0];
      msg(t('files_paste_partial', okCount, failed.length,
        (f.name || f.path || '') + ': ' + friendlyError(new Error(f.reason || ''))));
    } else {
      msg(t(mode === 'copy' ? 'files_copied' : 'files_moved', okCount));
    }
  } catch (e) {
    // 整体失败/被取消（离线/无权限/目标目录无效/别的浏览器取消）：剪贴板保留可重试，明确报错不静默。
    msg(isCancelled(e) ? (e.message || t('files_transfer_cancelled')) : friendlyError(e));
  } finally {
    pasting = false;
    syncClipboardButtons();
    pollShareTransfers();
  }
}

function postChunkBinary(dir, name, uploadId, chunk, append, finish, onProgress, signal) {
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
    const onAbort = () => { try { xhr.abort(); } catch (_) {} };
    if (signal) {
      if (signal.aborted) { reject(cancelledError()); return; }
      signal.addEventListener('abort', onAbort, { once: true });
    }
    const settle = fn => v => { if (signal) signal.removeEventListener('abort', onAbort); fn(v); };
    xhr.onload = settle(xhr.onload);
    xhr.onerror = settle(() => reject(new Error('network error')));
    xhr.onabort = settle(() => reject(cancelledError()));
    xhr.send(chunk);
  });
}

// onProgress(displayLoaded, info)：displayLoaded 是进度条口径（中转两段各占一半，
// 不会第二段从 0 重来让进度条倒退）；info={phase, legLoaded, legTotal, remaining}
// 是当前段的真实字节口径，速度/ETA 按它算。
async function uploadOne(file, dir, onProgress, signal) {
  // raceAbort：排队等其他传输时点取消也立即响应；排到的 fn 会先查 signal 直接放弃。
  return raceAbort(queueTransfer(async () => {
    throwIfCancelled(signal);
    onProgress(0, { phase: 'browser-server', legLoaded: 0, legTotal: file.size, remaining: file.size * 2 });
    await uploadOneRelay(file, dir, (legLoaded, phase) => {
      if (phase === 'browser-server') {
        onProgress(legLoaded / 2, {
          phase, legLoaded, legTotal: file.size, remaining: (file.size - legLoaded) + file.size,
        });
      } else {
        onProgress(file.size / 2 + legLoaded / 2, {
          phase, legLoaded, legTotal: file.size, remaining: file.size - legLoaded,
        });
      }
    }, signal);
  }), signal);
}

async function uploadOneRelay(file, dir, onLegProgress, signal) {
  const uploadId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 8);
  ownTransferKeys.add('upload:' + uploadId);
  // 第二段 服务端→设备：最后一片只登记任务立即返回（阻塞等设备下载会被反代
  // 超时断回 504，文件其实已写入），轮询服务端已发字节与最终 state 收尾。
  let devicePhase = false;
  let polling = true;
  let finalState = null;
  let finalReason = '';
  const poller = (async () => {
    while (polling) {
      await sleep(500);
      if (!polling) break;
      try {
        const d = await getData('/api/files/transfer/progress', { kind: 'upload', id: uploadId });
        if (polling && d.active) {
          devicePhase = true;
          onLegProgress(Math.min(d.served || 0, file.size), 'server-device');
        }
        if (polling && (d.state === 'done' || d.state === 'error' || d.state === 'canceled' || d.state === 'cancelled')) {
          finalState = d.state;
          finalReason = d.reason || '';
        }
      } catch (_) {}
    }
  })();
  try {
    let offset = 0;
    while (offset < file.size) {
      const end = Math.min(offset + CHUNK, file.size);
      const chunk = file.slice(offset, end);
      const base = offset;
      const chunkLen = end - offset;
      await postChunkBinary(dir, file.name, uploadId, chunk, base > 0, end === file.size, (loaded, total) => {
        if (devicePhase) return;
        const part = total ? Math.min(loaded, total) / total : 1;
        onLegProgress(base + part * chunkLen, 'browser-server');
      }, signal);
      offset = end;
      if (!devicePhase) onLegProgress(offset, 'browser-server');
    }
    // 等设备下载写入完成（state=done）才算成功；error 明确报错，不误报成功。
    while (!finalState) {
      throwIfCancelled(signal);
      await sleep(300);
    }
    if (finalState === 'canceled' || finalState === 'cancelled') throw cancelledError(true);
    if (finalState === 'error') throw new Error(finalReason || 'device error');
    onLegProgress(file.size, 'server-device');
  } catch (e) {
    // 取消：通知服务端删 spool/切断设备下载并清中转制品，不留临时文件。
    if (isCancelled(e, signal)) cancelRelay('upload', uploadId);
    throw e;
  } finally {
    polling = false;
    await poller.catch(() => {});
  }
}

function showUploadModal() {
  if (guardPerm()) return;
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  let uploading = false;
  let uploadCtl = null;
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };
  // 右上角 × 与底部「取消」同语义：上传中先中止上传（弹窗留显已取消），空闲才关弹窗。
  const cancelOrClose = () => {
    if (uploading && uploadCtl) { cancel.disabled = true; uploadCtl.abort(); }
    else if (!uploading) close();
  };
  const head = modalHead(t('files_upload_title'), cancelOrClose, 'cancel');
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const dirLabel = document.createElement('div');
  dirLabel.className = 'small text-secondary';
  dirLabel.textContent = t('files_upload_to') + ': ' + (cur || '/');
  // 自定义文件选择：原生 file input 文案不随页面语言，隐藏原生 input，按钮/文件名走 i18n。
  const input = document.createElement('input');
  input.type = 'file';
  input.multiple = true;
  input.hidden = true;
  const pickRow = document.createElement('div');
  pickRow.className = 'd-flex align-items-center gap-2';
  const pickBtn = document.createElement('button');
  pickBtn.type = 'button';
  pickBtn.className = 'btn btn-sm btn-outline-secondary text-nowrap';
  pickBtn.textContent = t('file_choose');
  const pickName = document.createElement('span');
  pickName.className = 'small text-secondary text-truncate';
  pickName.textContent = t('file_none');
  pickBtn.onclick = () => input.click();
  input.onchange = () => {
    const n = input.files ? input.files.length : 0;
    pickName.textContent = !n ? t('file_none')
      : n === 1 ? input.files[0].name : t('file_selected_n', n);
    pickName.title = n === 1 ? input.files[0].name : '';
  };
  pickRow.append(pickBtn, pickName, input);
  const note = document.createElement('div');
  note.className = 'small text-secondary';
  note.textContent = t('files_upload_note');
  const prog = document.createElement('div');
  prog.className = 'mt-3';
  prog.hidden = true;
  const overall = document.createElement('div');
  overall.className = 'd-flex flex-column gap-1 mb-2';
  const overallBar = document.createElement('div');
  overallBar.className = 'progress flex-grow-1';
  overallBar.style.height = '8px';
  const overallFill = document.createElement('div');
  overallFill.className = 'progress-bar';
  overallFill.style.width = '0%';
  overallBar.appendChild(overallFill);
  const overallPct = document.createElement('span');
  overallPct.className = 'small text-secondary';
  overallPct.textContent = '0%';
  overall.append(overallBar, overallPct);
  const fileList = document.createElement('div');
  fileList.className = 'small';
  prog.append(overall, fileList);

  body.append(dirLabel, pickRow, note, prog);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-outline-primary';
  ok.textContent = t('files_upload');
  const doUpload = async () => {
    if (uploading) return;
    const files = input.files ? [...input.files].filter(f => f.size > 0) : [];
    if (!files.length) { msg(t('files_choose')); return; }
    uploading = true;
    ownTransferBusy++;
    uploadCtl = new AbortController();
    ok.disabled = true;
    cancel.disabled = false;
    input.disabled = true;
    pickBtn.disabled = true;
    prog.hidden = false;
    fileList.textContent = '';
    msg(t('files_uploading'));

    const total = files.reduce((n, f) => n + f.size, 0) || 1;
    const rows = new Map();
    for (const f of files) {
      const row = document.createElement('div');
      row.className = 'd-flex flex-column gap-1 mb-2';
      const head = document.createElement('div');
      head.className = 'd-flex align-items-center gap-2';
      const nameEl = document.createElement('span');
      nameEl.className = 'text-truncate flex-grow-1';
      nameEl.textContent = f.name;
      nameEl.title = f.name;
      const pct = document.createElement('span');
      pct.className = 'text-secondary text-nowrap';
      pct.textContent = '0%';
      head.append(nameEl, pct);
      const bar = document.createElement('div');
      bar.className = 'progress';
      bar.style.height = '6px';
      const fill = document.createElement('div');
      fill.className = 'progress-bar';
      fill.style.width = '0%';
      bar.appendChild(fill);
      const detail = document.createElement('div');
      detail.className = 'text-secondary';
      row.append(head, bar, detail);
      fileList.appendChild(row);
      rows.set(f, { fill, pct, detail, loaded: 0, tracker: createSpeedTracker(), phase: '', lastUi: 0 });
    }
    const refresh = (speed, remaining) => {
      let sum = 0;
      for (const st of rows.values()) sum += st.loaded;
      const p = Math.min(100, sum / total * 100);
      overallFill.style.width = p.toFixed(1) + '%';
      let text = fmtSize(sum) + ' / ' + fmtSize(total) + ' · ' + p.toFixed(0) + '%';
      if (speed > 0) {
        text += ' · ' + fmtSpeed(speed);
        if (remaining > 0) text += ' · ' + t('files_eta', fmtDuration(remaining / speed));
      }
      overallPct.textContent = text;
    };

    const doneFiles = new Set();
    for (const f of files) {
      const st = rows.get(f);
      const fileStarted = performance.now();
      try {
        await uploadOne(f, cur, (loaded, info) => {
          st.loaded = loaded;
          if (info.phase !== st.phase) { st.phase = info.phase; st.tracker.reset(); }
          const speed = st.tracker.sample(info.legLoaded);
          // 进度回调可达每秒数百次（小分片），DOM 更新节流到 200ms，避免 UI 抢占传输。
          const now = performance.now();
          if (now - st.lastUi < 200 && loaded < f.size) return;
          st.lastUi = now;
          const p = f.size ? Math.min(100, loaded / f.size * 100) : 100;
          st.fill.style.width = p.toFixed(1) + '%';
          st.pct.textContent = p.toFixed(0) + '%';
          st.detail.textContent = progressText(info.legLoaded, info.legTotal, speed, info.phase, info.remaining);
          // 总剩余：当前文件剩余字节 + 后续文件按中转两段口径估算。
          let remaining = info.remaining;
          for (const [of, ost] of rows) if (of !== f) remaining += Math.max(0, of.size - ost.loaded);
          refresh(speed, remaining);
        }, uploadCtl.signal);
        st.loaded = f.size;
        st.fill.style.width = '100%';
        st.pct.textContent = '100%';
        const avg = f.size / Math.max(0.001, (performance.now() - fileStarted) / 1000);
        st.detail.textContent = fmtSize(f.size) + ' · ' + fmtSpeed(avg);
        doneFiles.add(f);
        refresh(0, 0);
      } catch (e) {
        uploading = false;
        ownTransferBusy--;
        pollShareTransfers();
        uploadCtl = null;
        ok.disabled = false;
        cancel.disabled = false;
        input.disabled = false;
        pickBtn.disabled = false;
        if (isCancelled(e)) {
          // 当前与未开始的文件都标已取消；已完成的不动。
          for (const [of, ost] of rows) {
            if (!doneFiles.has(of)) { ost.detail.textContent = t('files_transfer_cancelled'); ost.detail.className = 'text-secondary'; }
          }
          msg(t('files_transfer_cancelled'));
        } else {
          st.detail.textContent = friendlyError(e);
          st.detail.className = 'text-danger';
        }
        return;
      }
    }
    uploading = false;
    uploadCtl = null;
    close();
    await load(cur);
    msg(t('files_upload_ok'));
    ownTransferBusy--;
    pollShareTransfers();
  };

  cancel.onclick = cancelOrClose;
  ok.onclick = doUpload;
  mask.onclick = e => { if (e.target === mask && !uploading) close(); };
  foot.append(cancel, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
}


// 上传服务端文件：弹窗浏览 data/downloads，勾选文件/文件夹后逐文件经既有
// files_write_url 中转上传到当前设备目录，进度/速度读 transfer progress。
function showServerUploadModal() {
  if (guardPerm()) return;
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal bb-modal-wide';
  let uploading = false;
  let cancelRequested = false;
  let currentUploadId = '';
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };
  const cancelOrClose = () => {
    if (uploading) {
      cancelRequested = true;
      cancel.disabled = true;
      if (currentUploadId) cancelRelay('upload', currentUploadId);
    } else close();
  };
  const head = modalHead(t('files_upload_server_title'), cancelOrClose, 'cancel');
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const dirLabel = document.createElement('div');
  dirLabel.className = 'small text-secondary';
  dirLabel.textContent = t('files_upload_to') + ': ' + (cur || '/');
  const hint = document.createElement('div');
  hint.className = 'small text-secondary';
  hint.textContent = t('files_upload_server_hint');

  const tools = document.createElement('div');
  tools.className = 'd-flex flex-wrap align-items-center gap-2';
  const upBtn = document.createElement('button');
  upBtn.type = 'button';
  upBtn.className = 'btn btn-sm btn-outline-secondary';
  upBtn.textContent = t('files_up');
  const crumb = document.createElement('span');
  crumb.className = 'small text-secondary text-truncate';
  const selectedLabel = document.createElement('span');
  selectedLabel.className = 'small text-secondary ms-auto';
  tools.append(upBtn, crumb, selectedLabel);

  const list = document.createElement('div');
  list.className = 'bb-device-pick-list border rounded p-1';
  list.style.maxHeight = '320px';

  const prog = document.createElement('div');
  prog.hidden = true;
  const bar = document.createElement('div');
  bar.className = 'progress';
  bar.style.height = '8px';
  const fill = document.createElement('div');
  fill.className = 'progress-bar';
  fill.style.width = '0%';
  bar.appendChild(fill);
  const detail = document.createElement('div');
  detail.className = 'small text-secondary mt-1';
  const current = document.createElement('div');
  current.className = 'small text-truncate';
  prog.append(bar, detail, current);

  body.append(dirLabel, hint, tools, list, prog);
  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-outline-primary';
  ok.textContent = t('files_upload_server');
  cancel.onclick = cancelOrClose;
  foot.append(cancel, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  mask.onclick = e => { if (e.target === mask && !uploading) close(); };

  let serverCur = '';
  let serverEntries = [];
  const picked = new Set();

  async function reqJson(url, opts) {
    const r = await api(url, opts || {});
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
    return j;
  }
  const postJson = (url, body) => reqJson(url, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
  });

  function renderList() {
    crumb.textContent = '/' + serverCur;
    crumb.title = crumb.textContent;
    upBtn.disabled = uploading || !serverCur;
    selectedLabel.textContent = t('files_upload_server_selected', picked.size);
    ok.disabled = uploading || picked.size === 0;
    list.textContent = '';
    if (!serverEntries.length) {
      const empty = document.createElement('div');
      empty.className = 'small text-secondary p-2';
      empty.textContent = t('files_upload_server_empty');
      list.appendChild(empty);
      return;
    }
    for (const it of serverEntries) {
      const row = document.createElement('div');
      row.className = 'bb-device-pick-item';
      const check = document.createElement('input');
      check.type = 'checkbox';
      check.className = 'form-check-input';
      check.checked = picked.has(it.path);
      check.disabled = uploading;
      check.onchange = () => {
        check.checked ? picked.add(it.path) : picked.delete(it.path);
        renderList();
      };
      const name = document.createElement('span');
      name.className = 'bb-device-pick-name flex-grow-1' + (it.dir ? ' text-primary' : '');
      name.textContent = it.name + (it.dir ? '/' : '（' + fmtSize(it.size || 0) + '）');
      name.title = it.path;
      name.style.cursor = it.dir && !uploading ? 'pointer' : 'default';
      if (it.dir) name.onclick = () => { if (!uploading) loadServer(it.path); };
      row.append(check, name);
      list.appendChild(row);
    }
  }

  async function loadServer(path) {
    try {
      const d = await reqJson('/api/server-files?path=' + encodeURIComponent(path || ''));
      serverCur = d.path || '';
      serverEntries = d.entries || [];
      renderList();
    } catch (e) {
      list.textContent = '';
      const err = document.createElement('div');
      err.className = 'small text-danger p-2';
      err.textContent = friendlyError(e);
      list.appendChild(err);
    }
  }
  upBtn.onclick = () => {
    const parent = serverCur.includes('/') ? serverCur.slice(0, serverCur.lastIndexOf('/')) : '';
    loadServer(parent);
  };

  ok.onclick = async () => {
    if (uploading || !picked.size) return;
    uploading = true;
    cancelRequested = false;
    ownTransferBusy++;
    ok.disabled = true;
    cancel.disabled = false;
    prog.hidden = false;
    renderList();
    msg(t('files_uploading'));
    try {
      await queueTransfer(async () => {
        const expanded = await postJson('/api/server-files/expand', { paths: [...picked] });
        const files = expanded.files || [];
        if (!files.length) throw new Error(t('files_upload_server_no_files'));
        const total = Number(expanded.total || 0);
        let doneBytes = 0;
        let doneFiles = 0;
        const failures = [];
        const tracker = createSpeedTracker();
        const show = loaded => {
          const speed = tracker.sample(loaded);
          const pct = total > 0 ? Math.min(100, loaded / total * 100) : 100;
          fill.style.width = pct.toFixed(1) + '%';
          detail.textContent = progressText(loaded, total, speed, 'server-device',
            total > loaded ? total - loaded : 0);
        };
        show(0);
        for (const file of files) {
          if (cancelRequested) break;
          current.textContent = file.relative;
          current.title = file.relative;
          const uploadId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
          currentUploadId = uploadId;
          ownTransferKeys.add('upload:' + uploadId);
          try {
            await postJson('/api/server-files/upload-to-device', {
              path: file.path, relative: file.relative, dir: cur || '/', uploadId,
            });
            for (;;) {
              if (cancelRequested) {
                cancelRelay('upload', uploadId);
                throw cancelledError();
              }
              await sleep(500);
              let d;
              try { d = await getData('/api/files/transfer/progress', { kind: 'upload', id: uploadId }); }
              catch (_) { continue; }
              if (d.active) show(doneBytes + Math.min(d.served || 0, file.size || 0));
              if (d.state === 'done') break;
              if (d.state === 'canceled' || d.state === 'cancelled') throw cancelledError(true);
              if (d.state === 'error') throw new Error(d.reason || 'device error');
            }
            doneBytes += file.size || 0;
            doneFiles++;
            show(doneBytes);
          } catch (e) {
            if (isCancelled(e) || cancelRequested) throw cancelledError();
            failures.push(file.relative + ': ' + friendlyError(e));
            doneBytes += file.size || 0;
            show(doneBytes);
          } finally {
            currentUploadId = '';
          }
        }
        if (cancelRequested) throw cancelledError();
        let text = failures.length
          ? t('files_upload_server_partial', doneFiles, failures.length, failures[0])
          : t('files_upload_server_done', doneFiles);
        if (expanded.emptyDirs > 0) text += '；' + t('files_upload_server_empty_dirs', expanded.emptyDirs);
        detail.textContent = text;
        detail.className = 'small mt-1 ' + (failures.length ? 'text-danger' : 'text-success');
        msg(text);
      });
      uploading = false;
      ownTransferBusy--;
      pollShareTransfers();
      close();
      await load(cur);
    } catch (e) {
      uploading = false;
      ownTransferBusy--;
      pollShareTransfers();
      cancel.disabled = false;
      const text = isCancelled(e) ? t('files_transfer_cancelled') : friendlyError(e);
      detail.textContent = text;
      detail.className = 'small text-danger mt-1';
      msg(text);
      renderList();
      await load(cur);
    }
  };

  loadServer('');
}

$('#filesUp').onclick = () => load(parentOf(cur));
$('#filesRefresh').onclick = async () => { await refreshPermTip(); load(cur); };
bindEnterSearch($('#filesSearch'), v => { filesQuery = v.toLowerCase(); render(); });
['input','change'].forEach(ev => $('#filesLimit').addEventListener(ev, () => load(cur)));
$('#filesSelectAll').onchange = e => { filesRows().forEach(x => e.target.checked ? filesSelected.add(x.path) : filesSelected.delete(x.path)); render(); };
$('#filesBatchDel').onclick = async () => {
  if (guardPerm()) return;
  const sel = items.filter(x => filesSelected.has(x.path));
  const r = await batchDelete(sel, it => postData('/api/files/delete', { path: it.path }));
  if (!r) return;
  filesSelected.clear();
  await load(cur);
  msg(batchResultText(r));
};
$('#filesUpload').onclick = showUploadModal;
$('#filesUploadServer').onclick = showServerUploadModal;
$('#filesCopy').onclick = () => startClipboard('copy', items.filter(x => filesSelected.has(x.path)));
$('#filesMove').onclick = () => startClipboard('move', items.filter(x => filesSelected.has(x.path)));
$('#filesPaste').onclick = pasteClipboard;
$('#filesPasteCancel').onclick = cancelClipboard;
onLangChange(() => { permNoticeText = ''; renderCrumb(); render(); renderPermNotice(); syncClipboardButtons(); renderShareTransfers(shareLastActive); });
let lastOnline = null;
onDevicesChange(() => {
  const online = deviceOnline();
  if (lastOnline !== null && online !== lastOnline) { render(); renderCrumb(); }
  lastOnline = online;
  syncPermButtons();
  refreshPermTip();
});
onDeviceChange(() => { permDenied = false; permKnown = false; clipboard = null; syncPermButtons(); refreshPermTip(); load(''); });
  await initI18n();
syncPermButtons();
refreshPermTip();
setInterval(refreshPermTip, 5000);
pollShareTransfers();
setInterval(pollShareTransfers, 2000);
onWake(() => { void pollShareTransfers(); void refreshPermTip(); void load(cur); }); // 唤醒强制刷新传输/权限/当前目录
  await load('');
})();
