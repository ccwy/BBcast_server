// 文件管理页：浏览设备目录、下载/预览文件、上传浏览器文件到当前目录（多文件、分片上传、进度条）
import { $, esc, fmtSize, fmtDateTime } from '../core/dom.js';
import { api } from '../core/auth.js';
import { onDeviceChange } from '../core/devices.js';
import { createSocket } from '../features/ws.js';
import { createRtc } from '../features/rtc.js';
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

// ---------- 文件传输通道：优先 RTC DataChannel，失败回退服务端中转 ----------
// RTC 会话按需建立（信令复用 /ws），传输间复用；设备切换/页面卸载即关闭，
// 不常驻占用设备唯一的 RTC 连接。通道状态始终显示在工具栏徽标与上传弹窗里。
const RTC_CHUNK = 64 * 1024;
const RTC_WINDOW = 8 * 1024 * 1024;
let rtcSession = null;
let transferQueue = Promise.resolve();
let channelState = { kind: 'idle', path: '' };

function setChannel(kind, path = '') {
  channelState = { kind, path };
  const suffix = path === 'lan' ? ' · LAN' : path === 'p2p' ? ' · P2P' : path === 'relay' ? ' · TURN' : '';
  const text = kind === 'rtc' ? t('files_channel_rtc', suffix)
    : kind === 'relay' ? t('files_channel_relay')
    : kind === 'connecting' ? t('files_channel_connecting')
    : t('files_channel_idle');
  document.querySelectorAll('.files-channel').forEach(el => {
    el.textContent = text;
    el.className = el.className.replace(/text-bg-\w+/, kind === 'rtc' ? 'text-bg-success' : kind === 'relay' ? 'text-bg-warning' : 'text-bg-secondary');
  });
}

function transportError(message) {
  const e = new Error(message || 'RTC unavailable');
  e.transport = true;
  return e;
}
function deviceError(message) {
  const e = new Error(message || 'device error');
  e.device = true;
  return e;
}

// 串行化所有文件传输：设备端同一时间只接受一个，浏览器侧也避免多下载并发抢通道。
function queueTransfer(fn) {
  const run = transferQueue.then(fn, fn);
  transferQueue = run.catch(() => {});
  return run;
}

function closeRtcSession(session, reason) {
  if (!session || session.closed) return;
  session.closed = true;
  if (rtcSession === session) rtcSession = null;
  if (session.active) {
    const active = session.active;
    session.active = null;
    active.reject(transportError(reason || 'RTC disconnected'));
  }
  if (session.readyReject) session.readyReject(transportError(reason || 'RTC disconnected'));
  try { session.rtc && session.rtc.close(); } catch (_) {}
  try { session.ws && session.ws.shutdown(); } catch (_) {}
}

async function ensureRtc() {
  if (rtcSession && !rtcSession.closed && rtcSession.rtc && rtcSession.rtc.isReady()) return rtcSession;
  if (rtcSession && !rtcSession.closed && rtcSession.readyPromise) {
    await rtcSession.readyPromise;
    return rtcSession;
  }
  // wsonly 设备/离线直接走中转，不白等 answer 超时。
  try {
    const r = await api('/api/state');
    const j = r.ok ? await r.json().catch(() => ({})) : {};
    if (j.caps === 'ws' || j.offline) throw transportError('device ws-only or offline');
  } catch (e) {
    if (e && e.transport) throw e;
  }
  setChannel('connecting');
  const session = { closed: false, active: null, path: '', ws: null, rtc: null, readyPromise: null, readyReject: null };
  rtcSession = session;
  session.readyPromise = new Promise((resolve, reject) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (!settled) { settled = true; reject(transportError('RTC connect timeout')); }
    }, 12000);
    session.readyReject = e => {
      if (!settled) { settled = true; clearTimeout(timer); reject(e); }
    };
    session.ws = createSocket({
      autoReconnect: false,
      onOpen() { try { session.rtc.start(); } catch (_) {} },
      onClose() { closeRtcSession(session, 'signaling closed'); },
      onMessage(m) {
        if (m && typeof m === 'object' && typeof m.type === 'string' && m.type.startsWith('rtc_')) {
          session.rtc && session.rtc.handleSignal(m);
        }
      },
    });
    session.rtc = createRtc({
      mode: 'file',
      maxRetries: 0,
      connectTimeoutMs: 10000,
      sendSignal: m => { if (session.ws) session.ws.send(JSON.stringify(m)); },
      onLog: m => console.debug('[WebRTC]', m),
      onControl: () => {},
      onFileMessage: data => dispatchFileMessage(session, data),
      getIceServers: async () => {
        const r = await api('/api/rtc/config');
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.json();
      },
      onPath: path => {
        session.path = path;
        if (!session.closed) setChannel('rtc', path);
      },
      onState: (up, reason) => {
        if (up) {
          if (!settled) { settled = true; clearTimeout(timer); resolve(session); }
          setChannel('rtc', session.path);
        } else {
          closeRtcSession(session, reason || 'RTC failed');
        }
      },
    });
  });
  try {
    await session.readyPromise;
  } catch (e) {
    closeRtcSession(session, e && e.message);
    throw e && e.transport ? e : transportError(e && e.message);
  }
  return session;
}

function dispatchFileMessage(session, data) {
  const active = session.active;
  if (!active) return;
  if (typeof data === 'string') {
    let m;
    try { m = JSON.parse(data); } catch (_) { return; }
    if (m.id && m.id !== active.id) return;
    active.onText(m);
  } else if (data instanceof ArrayBuffer) {
    active.onBinary(data);
  }
}

// 单个 RTC 传输的公共骨架：注册 active、看门狗、错误分类、清理。
function rtcTransfer(session, id, setup) {
  return new Promise((resolve, reject) => {
    let timer = 0;
    const active = {
      id,
      onText: () => {},
      onBinary: () => {},
      reject: e => finish(e),
    };
    const finish = (err, value) => {
      clearTimeout(timer);
      if (active.cleanup) { try { active.cleanup(); } catch (_) {} }
      if (session.active === active) session.active = null;
      if (err) reject(err); else resolve(value);
    };
    active.finish = finish;
    active.touch = () => {
      clearTimeout(timer);
      timer = setTimeout(() => {
        closeRtcSession(session, 'RTC transfer timeout');
        finish(transportError('RTC transfer timeout'));
      }, 60000);
    };
    session.active = active;
    active.touch();
    try { setup(active); } catch (e) { finish(e); }
  });
}

async function uploadRtc(file, dir, onProgress) {
  const session = await ensureRtc();
  const id = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
  return rtcTransfer(session, id, active => {
    let acked = 0;
    let sent = 0;
    let ready = false;
    const ackWaiters = [];
    const wake = () => { while (ackWaiters.length) ackWaiters.shift()(); };
    active.cleanup = wake;
    active.onText = m => {
      active.touch();
      if (m.type === 'file_upload_ready') { ready = true; wake(); }
      else if (m.type === 'file_upload_ack') { acked = Math.max(acked, m.received || 0); wake(); }
      else if (m.type === 'file_upload_done') {
        if ((m.size || 0) !== file.size) active.finish(transportError('upload size mismatch'));
        else { onProgress(file.size); active.finish(null, 'rtc'); }
      } else if (m.type === 'file_error') active.finish(deviceError(m.reason));
    };
    (async () => {
      if (!session.rtc.sendFile(JSON.stringify({
        type: 'file_upload_start', id, dir: dir || '', name: file.name, size: file.size,
      }))) throw transportError('RTC send failed');
      while (!ready) { await new Promise(r => ackWaiters.push(r)); if (session.closed || session.active !== active) throw transportError('RTC disconnected'); }
      while (sent < file.size) {
        while (sent - acked >= RTC_WINDOW) {
          await new Promise(r => ackWaiters.push(r));
          if (session.closed) throw transportError('RTC disconnected');
        }
        if (session.rtc.fileBufferedAmount() > 4 * 1024 * 1024) {
          if (!await session.rtc.waitFileDrain(1024 * 1024)) throw transportError('RTC drain timeout');
        }
        const end = Math.min(sent + RTC_CHUNK, file.size);
        const buf = await file.slice(sent, end).arrayBuffer();
        if (!session.rtc.sendFile(buf)) throw transportError('RTC send failed');
        sent = end;
        onProgress(sent);
      }
      if (!session.rtc.sendFile(JSON.stringify({ type: 'file_upload_finish', id }))) {
        throw transportError('RTC send failed');
      }
    })().catch(e => active.finish(e && (e.transport || e.device) ? e : transportError(e && e.message)));
  });
}

async function downloadRtc(it, onProgress) {
  const session = await ensureRtc();
  const id = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
  // 优先 OPFS 落盘流式写，避免大文件整份进内存；不支持时退 Blob 分片。
  let opfs = null;
  try {
    if (navigator.storage && navigator.storage.getDirectory) {
      const root = await navigator.storage.getDirectory();
      const handle = await root.getFileHandle('bbcast-dl-' + id, { create: true });
      const writable = await handle.createWritable();
      opfs = { root, handle, writable, name: 'bbcast-dl-' + id };
    }
  } catch (_) { opfs = null; }
  const parts = [];
  const cleanupOpfs = async () => {
    if (!opfs) return;
    try { await opfs.writable.abort(); } catch (_) {}
    try { await opfs.root.removeEntry(opfs.name); } catch (_) {}
    opfs = null;
  };
  try {
    return await rtcTransfer(session, id, active => {
      let size = -1;
      let name = it.name || 'file';
      let received = 0;
      let ackSent = 0;
      let chain = Promise.resolve();
      const enqueue = fn => {
        chain = chain.then(fn).catch(e => active.finish(
          e && (e.transport || e.device) ? e : transportError(e && e.message)));
      };
      active.onBinary = data => enqueue(async () => {
        active.touch();
        if (opfs) await opfs.writable.write(data);
        else parts.push(data);
        received += data.byteLength;
        onProgress(received, size);
        if (received - ackSent >= 1024 * 1024) {
          ackSent = received;
          session.rtc.sendFile(JSON.stringify({ type: 'file_download_ack', id, received }));
        }
      });
      active.onText = m => {
        active.touch();
        if (m.type === 'file_download_meta') {
          size = m.size || 0;
          name = m.name || name;
          onProgress(0, size);
        } else if (m.type === 'file_download_done') enqueue(async () => {
          if (received !== size || (m.size || 0) !== size) {
            throw transportError('download size mismatch');
          }
          session.rtc.sendFile(JSON.stringify({ type: 'file_download_ack', id, received }));
          let blob;
          if (opfs) {
            await opfs.writable.close();
            blob = await opfs.handle.getFile();
          } else {
            blob = new Blob(parts);
          }
          const url = URL.createObjectURL(blob);
          const a = document.createElement('a');
          a.href = url;
          a.download = name;
          document.body.appendChild(a);
          a.click();
          a.remove();
          setTimeout(() => {
            URL.revokeObjectURL(url);
            if (opfs) opfs.root.removeEntry(opfs.name).catch(() => {});
          }, 120000);
          active.finish(null, { name, size });
        });
        else if (m.type === 'file_error') active.finish(deviceError(m.reason));
      };
      if (!session.rtc.sendFile(JSON.stringify({ type: 'file_download_start', id, path: it.path }))) {
        throw transportError('RTC send failed');
      }
    });
  } catch (e) {
    await cleanupOpfs();
    throw e;
  }
}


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
    render();
    msg('');
  } catch (e) {
    items = [];
    render();
    // 无权限与通讯录页同款：工具栏红色小字一条，不再黄条+红字重复
    msg(friendlyError(e));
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
  return queueTransfer(async () => {
    msg(t('loading'));
    try {
      const d = await downloadRtc(it, (received, size) => {
        if (size > 0) msg(t('download') + ': ' + Math.min(100, received / size * 100).toFixed(0) + '% · ' + t('files_channel_rtc', ''));
      });
      setChannel('rtc', rtcSession ? rtcSession.path : '');
      msg(t('download') + ': ' + d.name + ' · ' + t('files_channel_rtc', ''));
    } catch (e) {
      if (e && e.device) { msg(friendlyError(e)); return; }
      setChannel('relay');
      await downloadRelay(it);
    }
  });
}

async function downloadRelay(it) {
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
    msg(t('download') + ': ' + (d.name || it.name || '') + ' · ' + t('files_channel_relay'));
    setTimeout(() => deleteTemp(d.id), 120000);
  } catch (e) {
    msg(friendlyError(e));
  }
}

async function preview(it, kind) {
  // 预览需服务端临时文件做流式播放/拖动，仍走中转并明确显示通道。
  setChannel('relay');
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
  return queueTransfer(async () => {
    try {
      const ch = await uploadRtc(file, dir, onProgress);
      setChannel('rtc', rtcSession ? rtcSession.path : '');
      return ch;
    } catch (e) {
      if (e && e.device) throw e;
      setChannel('relay');
      onProgress(0);
      await uploadOneRelay(file, dir, onProgress);
      return 'relay';
    }
  });
}

async function uploadOneRelay(file, dir, onProgress) {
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
  const channel = document.createElement('div');
  channel.className = 'badge rounded-pill text-bg-secondary files-channel mt-2';
  channel.textContent = t('files_channel_idle');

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

  body.append(dirLabel, input, note, channel, prog);
  setChannel(channelState.kind, channelState.path);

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

    const usedChannels = new Set();
    for (const f of files) {
      const st = rows.get(f);
      try {
        usedChannels.add(await uploadOne(f, cur, loaded => {
          st.loaded = loaded;
          const p = f.size ? Math.min(100, loaded / f.size * 100) : 100;
          st.fill.style.width = p.toFixed(1) + '%';
          st.pct.textContent = p.toFixed(0) + '%';
          refresh();
        }));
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
    await load(cur);
    const chText = [...usedChannels].map(c => c === 'rtc' ? t('files_channel_rtc', '') : t('files_channel_relay')).join(' / ');
    msg(t('files_upload_ok') + (chText ? ' · ' + chText : ''));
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
onLangChange(() => { renderCrumb(); render(); setChannel(channelState.kind, channelState.path); });
onDeviceChange(() => { closeRtcSession(rtcSession, 'device changed'); setChannel('idle'); load(''); });
window.addEventListener('pagehide', () => closeRtcSession(rtcSession, 'page hide'));
await initI18n();
await load('');
