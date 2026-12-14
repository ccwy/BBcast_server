// 文件管理页：浏览设备目录、下载/预览文件、上传浏览器文件到当前目录（多文件、分片上传、进度条）
import { $, esc, fmtSize, fmtDateTime, fmtSpeed, fmtDuration, createSpeedTracker } from '../core/dom.js';
import { api } from '../core/auth.js';
import { onDeviceChange } from '../core/devices.js';
import { createSocket } from '../features/ws.js';
import { createRtc } from '../features/rtc.js';
import { getData, postData, friendlyError, permGranted } from '../core/remote.js';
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
function syncFilesBatch() { const rows = filesRows(); syncSelectAll($('#filesSelectAll'), rows.length, rows.filter(x=>filesSelected.has(x.path)).length); syncBatchBtn($('#filesBatchDel'), filesSelected.size); if (permDenied) { const b = $('#filesBatchDel'); if (b) b.disabled = true; } }

const msg = s => { const el = $('#filesMsg'); if (el) el.textContent = s; };

// 无所有文件访问权限：与通讯录页同款工具栏红色小字提示，上传/下载/预览/重命名/删除/批量删除
// 一并禁用（刷新保留，设备上开启后点刷新恢复）；权限状态读设备上报，5 秒轮询跟随授权变化。
let permDenied = false;
let permNoticeText = '';
function syncPermButtons() {
  const up = $('#filesUpload'); if (up) up.disabled = permDenied;
  const upBtn = $('#filesUp'); if (upBtn) upBtn.disabled = permDenied || !cur || cur === '/';
  const selAll = $('#filesSelectAll'); if (selAll) selAll.disabled = permDenied;
  syncFilesBatch();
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
    if (g !== null && permDenied === g) { // g=true 已授权 / g=false 未授权
      permDenied = !g;
      render();
      renderCrumb();
    }
    syncPermButtons();
    renderPermNotice();
  } finally { permCheckBusy = false; }
}
function guardPerm() {
  if (!permDenied) return false;
  msg(t('files_perm_tip'));
  permNoticeText = t('files_perm_tip');
  return true;
}

// ---------- 传输速度/进度显示（RTC 与中转两通道共用） ----------
// phase: rtc / browser-server / server-device / device-server / server-browser。
// 中转分两段串行，每段单独显示该段已传/总量、实时速度与剩余时间。
const PHASE_KEYS = {
  'rtc': 'files_phase_rtc',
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

// ---------- 文件传输通道：下拉可选优先 RTC（默认，失败回退中转）/ WS 中转（直接中转不试 RTC） ----------
// RTC 会话按需建立（信令复用 /ws），传输间复用；设备切换/页面卸载即关闭，
// 不常驻占用设备唯一的 RTC 连接。通道状态始终显示在工具栏徽标与上传弹窗里。
// 分片按协商 maxMessageSize 定（16KB~256KB）：64KB 小分片时每片一次 Blob 读+
// JS→native 发送+设备落盘，千兆下容易被每片固定开销压到百兆量级。
// 背压只靠发送缓冲（bufferedAmount）：SCTP 本身有序可靠、自带接收窗口流控，
// 再叠一层应用 ack 窗口等于双重流控，吞吐被 ack 往返（RTT+对端落盘延迟）卡住，
// 实测比中转慢数倍。ack 只作进度/看门狗，不再阻塞发送。
// 低水位贴近上限（6/8MB）：旧实现排空到 2MB 才续发，队列锯齿排空会让 SCTP
// 发送队列周期性见底、拥塞窗口反复收缩；保持队列常满才能把 cwnd 顶上去。
const RTC_BUFFERED_MAX = 8 * 1024 * 1024;
const RTC_BUFFERED_LOW = 6 * 1024 * 1024;
const RTC_READ_BLOCK = 2 * 1024 * 1024;
function rtcChunkSize(session) {
  const max = session.rtc.fileMaxMessageSize ? session.rtc.fileMaxMessageSize() : 0;
  if (!max) return 64 * 1024;
  return Math.max(16 * 1024, Math.min(256 * 1024, max));
}
let rtcSession = null;
let transferQueue = Promise.resolve();
let channelState = { kind: 'idle', path: '' };
let channelMode = 'rtc'; // rtc=优先 RTC 失败回退中转；ws=直接服务端中转，不建 RTC
const channelModeWs = () => channelMode === 'ws';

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
// 用户主动取消：独立标记，绝不回退中转重传（取消就是真取消）。
function cancelledError() {
  const e = new Error('cancelled');
  e.cancelled = true;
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
  fetch('/api/files/transfer/cancel', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ kind, id: id || '' }), keepalive: true,
  }).catch(() => {});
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

async function ensureRtc(signal) {
  throwIfCancelled(signal);
  if (rtcSession && !rtcSession.closed && rtcSession.rtc && rtcSession.rtc.isReady()) return rtcSession;
  if (rtcSession && !rtcSession.closed && rtcSession.readyPromise) {
    await raceAbort(rtcSession.readyPromise, signal, () => closeRtcSession(rtcSession, 'cancelled'));
    return rtcSession;
  }
  // wsonly 设备/离线直接走中转，不白等 answer 超时。
  try {
    const r = await api('/api/state', { signal });
    const j = r.ok ? await r.json().catch(() => ({})) : {};
    if (j.caps === 'ws' || j.offline) throw transportError('device ws-only or offline');
  } catch (e) {
    if (isCancelled(e, signal)) throw cancelledError();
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
    await raceAbort(session.readyPromise, signal, () => closeRtcSession(session, 'cancelled'));
  } catch (e) {
    closeRtcSession(session, e && e.message);
    if (isCancelled(e, signal)) throw cancelledError();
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
function rtcTransfer(session, id, setup, signal) {
  return new Promise((resolve, reject) => {
    let timer = 0;
    let settled = false;
    const active = {
      id,
      onText: () => {},
      onBinary: () => {},
      reject: e => finish(e),
    };
    const onAbort = () => {
      // 通知设备取消：设备停下载/删上传临时文件；同通道保序，取消前的分片先到也一并清掉。
      try { session.rtc && session.rtc.sendFile(JSON.stringify({ type: 'file_cancel', id })); } catch (_) {}
      finish(cancelledError());
    };
    const finish = (err, value) => {
      if (settled) return;
      settled = true;
      if (signal) signal.removeEventListener('abort', onAbort);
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
    if (signal && signal.aborted) { finish(cancelledError()); return; }
    if (signal) signal.addEventListener('abort', onAbort, { once: true });
    try { setup(active); } catch (e) { finish(e); }
  });
}

async function uploadRtc(file, dir, onProgress, signal) {
  const session = await ensureRtc(signal);
  const id = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
  return rtcTransfer(session, id, active => {
    let sent = 0;
    let ready = false;
    const ackWaiters = [];
    const wake = () => { while (ackWaiters.length) ackWaiters.shift()(); };
    active.cleanup = wake;
    let lastUi = 0;
    active.onText = m => {
      active.touch();
      if (m.type === 'file_upload_ready') { ready = true; wake(); }
      else if (m.type === 'file_upload_ack') { /* 只喂看门狗，不阻塞发送（见 RTC_BUFFERED_MAX 注释） */ }
      else if (m.type === 'file_upload_done') {
        if ((m.size || 0) !== file.size) active.finish(transportError('upload size mismatch'));
        else { onProgress(file.size); active.finish(null, 'rtc'); }
      } else if (m.type === 'file_error') active.finish(deviceError(m.reason));
    };
    (async () => {
      if (!session.rtc.sendFile(JSON.stringify({
        type: 'file_upload_start', id, dir: dir || '', name: file.name, size: file.size,
      }))) throw transportError('RTC send failed');
      while (!ready) { await new Promise(r => ackWaiters.push(r)); throwIfCancelled(signal); if (session.closed || session.active !== active) throw transportError('RTC disconnected'); }
      const chunkSize = rtcChunkSize(session);
      console.debug('[WebRTC] 文件上传分片', chunkSize, '路径', session.path || '?');
      // 双缓冲预读：发当前块时下一块已在读，Blob arrayBuffer() 的异步延迟不串进发送路径，
      // 否则每 2MB 停一次等读盘，发送队列见底、SCTP 拥塞窗口反复收缩。
      let readAt = 0;
      const readBlock = () => {
        if (readAt >= file.size) return null;
        const end = Math.min(readAt + RTC_READ_BLOCK, file.size);
        const p = file.slice(readAt, end).arrayBuffer();
        readAt = end;
        return p;
      };
      let nextBlock = readBlock();
      while (nextBlock) {
        const block = await nextBlock;
        nextBlock = readBlock();
        let off = 0;
        while (off < block.byteLength) {
          throwIfCancelled(signal);
          if (session.rtc.fileBufferedAmount() > RTC_BUFFERED_MAX) {
            if (!await raceAbort(session.rtc.waitFileDrain(RTC_BUFFERED_LOW), signal)) throw transportError('RTC drain timeout');
          }
          const n = Math.min(chunkSize, block.byteLength - off);
          if (!session.rtc.sendFile(new Uint8Array(block, off, n))) throw transportError('RTC send failed');
          off += n;
          sent += n;
          const now = performance.now();
          if (now - lastUi >= 200 || sent >= file.size) { lastUi = now; onProgress(sent); }
        }
      }
      if (!session.rtc.sendFile(JSON.stringify({ type: 'file_upload_finish', id }))) {
        throw transportError('RTC send failed');
      }
    })().catch(e => active.finish(e && (e.transport || e.device || e.cancelled) ? e : transportError(e && e.message)));
  }, signal);
}

// 下载落盘 sink：优先 OPFS 流式写，避免大文件整份进内存；不支持时退 Blob 分片。
// 写入按 4MB 批量合并：逐分片 await writable.write() 时每片一次 OPFS 异步写，
// 写延迟直接串行限速。push() 同步入队不阻塞消息处理，flush 在后台串行执行；
// pending 上限由调用方按 received-waiting 节流（见 downloadRtc），不会无界涨内存。
async function createDownloadSink(id) {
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
  let pending = [];
  let pendingBytes = 0;
  let queuedBytes = 0; // 已入队未落盘字节，调用方据此防内存无界涨
  let flushing = Promise.resolve();
  let flushError = null;
  const flush = () => {
    if (!pending.length) return flushing;
    const batch = pending;
    const bytes = pendingBytes;
    pending = [];
    pendingBytes = 0;
    flushing = flushing.then(async () => {
      if (opfs) await opfs.writable.write(new Blob(batch));
      else parts.push(...batch);
      queuedBytes -= bytes;
    }).catch(e => { flushError = flushError || e; });
    return flushing;
  };
  return {
    // 同步入队；攒够 4MB 触发后台 flush，返回当前 flush 链（调用方需要节流时再 await）。
    push(data) {
      pending.push(data);
      pendingBytes += data.byteLength;
      queuedBytes += data.byteLength;
      if (pendingBytes >= 4 * 1024 * 1024) flush();
      return flushing;
    },
    get queuedBytes() { return queuedBytes; },
    async write(data) {
      // 中转下载沿用 await 语义：reader 读一块写一块，天然背压。
      this.push(data);
      if (pendingBytes === 0) await flushing;
      if (flushError) throw flushError;
    },
    get error() { return flushError; },
    async save(name) {
      flush();
      await flushing;
      if (flushError) throw flushError;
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
    },
    async abort() {
      pending = [];
      pendingBytes = 0;
      parts.length = 0;
      if (!opfs) return;
      try { await opfs.writable.abort(); } catch (_) {}
      try { await opfs.root.removeEntry(opfs.name); } catch (_) {}
      opfs = null;
    },
  };
}

async function downloadRtc(it, onProgress, signal) {
  const session = await ensureRtc(signal);
  const id = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
  const sink = await createDownloadSink(id);
  try {
    return await rtcTransfer(session, id, active => {
      let size = -1;
      let name = it.name || 'file';
      let received = 0;
      let ackSent = 0;
      let lastUi = 0;
      // 分片同步入队落盘，不再逐片串 Promise 链 await OPFS：旧实现每片排队等
      // 上一片落盘，ack 又绑在落盘后才发，吞吐被 OPFS 写延迟+RTT 双重卡住。
      // ack 按已接收字节发（只喂设备看门狗，设备不再按 ack 窗口阻塞发送）。
      active.onBinary = data => {
        active.touch();
        received += data.byteLength;
        sink.push(data);
        if (sink.error) { active.finish(transportError('download write failed')); return; }
        // 落盘远慢于接收时内存队列无界涨：超限明确失败回退中转，不静默吃内存。
        if (sink.queuedBytes > 128 * 1024 * 1024) { active.finish(transportError('download sink too slow')); return; }
        if (received - ackSent >= 4 * 1024 * 1024) {
          ackSent = received;
          session.rtc.sendFile(JSON.stringify({ type: 'file_download_ack', id, received }));
        }
        const now = performance.now();
        if (now - lastUi >= 200 || received >= size) { lastUi = now; onProgress(received, size); }
      };
      active.onText = m => {
        active.touch();
        if (m.type === 'file_download_meta') {
          size = m.size || 0;
          name = m.name || name;
          console.debug('[WebRTC] 文件下载分片', rtcChunkSize(session), '路径', session.path || '?');
          onProgress(0, size);
        } else if (m.type === 'file_download_done') {
          (async () => {
            if (received !== size || (m.size || 0) !== size) {
              throw transportError('download size mismatch');
            }
            session.rtc.sendFile(JSON.stringify({ type: 'file_download_ack', id, received }));
            await sink.save(name);
            active.finish(null, { name, size });
          })().catch(e => active.finish(
            e && (e.transport || e.device) ? e : transportError(e && e.message)));
        }
        else if (m.type === 'file_error') active.finish(deviceError(m.reason));
      };
      // chunk 告诉设备按浏览器协商上限发分片（Safari 上限小则自动降档，不发超限消息）。
      if (!session.rtc.sendFile(JSON.stringify({
        type: 'file_download_start', id, path: it.path, chunk: rtcChunkSize(session),
      }))) {
        throw transportError('RTC send failed');
      }
    }, signal);
  } catch (e) {
    await sink.abort();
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
    b.disabled = last || permDenied;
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
    chkTd.appendChild(makeCheck(filesSelected.has(it.path), on => { on ? filesSelected.add(it.path) : filesSelected.delete(it.path); syncFilesBatch(); }, permDenied));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const nameTd = document.createElement('td');
    nameTd.className = it.dir ? 'text-primary' : '';
    nameTd.style.cursor = it.dir && !permDenied ? 'pointer' : 'default';
    nameTd.textContent = it.name || '';
    nameTd.title = it.path || '';
    if (it.dir && !permDenied) nameTd.onclick = () => load(it.path);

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
        pv.disabled = permDenied;
        pv.onclick = () => preview(it, kind);
        acts.appendChild(pv);
      }
      const btn = document.createElement('button');
      btn.className = 'btn btn-sm btn-outline-primary';
      btn.textContent = t('download');
      btn.disabled = permDenied;
      btn.onclick = () => download(it);
      acts.appendChild(btn);
    }
    const rn = document.createElement('button');
    rn.className = 'btn btn-sm btn-outline-secondary';
    rn.textContent = t('files_rename');
    rn.disabled = permDenied;
    rn.onclick = () => renameItem(it);
    acts.appendChild(rn);
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.disabled = permDenied;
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
    render();
    msg('');
    syncPermButtons();
    renderPermNotice();
  } catch (e) {
    items = [];
    const f = friendlyError(e);
    if (f === t('files_perm_tip')) permDenied = true;
    render();
    // 无权限与通讯录页同款：工具栏红色小字一条，不再黄条+红字重复
    msg(f);
    permNoticeText = f === t('files_perm_tip') ? f : permNoticeText;
    renderCrumb();
    syncPermButtons();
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
  if (guardPerm()) return;
  return queueTransfer(async () => {
    const ctl = new AbortController();
    const cancelBtn = $('#filesCancelTransfer');
    if (cancelBtn) {
      cancelBtn.hidden = false;
      cancelBtn.disabled = false;
      cancelBtn.onclick = () => { cancelBtn.disabled = true; ctl.abort(); };
    }
    try {
    msg(t('loading'));
    const started = performance.now();
    const tracker = createSpeedTracker();
    let lastUi = 0;
    if (channelModeWs()) {
      setChannel('relay');
      try { await downloadRelay(it, ctl.signal); }
      catch (e) { if (isCancelled(e, ctl.signal)) msg(t('files_transfer_cancelled')); else throw e; }
      return;
    }
    try {
      const d = await downloadRtc(it, (received, size) => {
        const speed = tracker.sample(received);
        const now = performance.now();
        if (now - lastUi < 200 && received < size) return;
        lastUi = now;
        msg(t('download') + ': ' + (it.name || '') + ' · ' + progressText(received, size, speed, 'rtc'));
      }, ctl.signal);
      setChannel('rtc', rtcSession ? rtcSession.path : '');
      const avg = d.size / Math.max(0.001, (performance.now() - started) / 1000);
      msg(t('download') + ': ' + d.name + ' · ' + fmtSize(d.size) + ' · ' + fmtSpeed(avg) + ' · ' + t('files_channel_rtc', ''));
    } catch (e) {
      if (isCancelled(e, ctl.signal)) { msg(t('files_transfer_cancelled')); return; }
      if (e && e.device) { msg(friendlyError(e)); return; }
      setChannel('relay');
      try {
        await downloadRelay(it, ctl.signal);
      } catch (e2) {
        if (isCancelled(e2, ctl.signal)) msg(t('files_transfer_cancelled'));
        else throw e2;
      }
    }
    } finally {
      if (cancelBtn) { cancelBtn.hidden = true; cancelBtn.onclick = null; }
    }
  });
}

// 中转抓取（设备→服务端）：请求只登记任务立即返回，轮询 state 收尾。
// 旧实现请求阻塞等抓取完成，大文件会被反代超时断回 504（文件其实已到服务端）。
async function fetchRelayFile(path, signal, onReceived) {
  const fetchId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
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
    if (isCancelled(e, signal)) { cancelRelay('fetch'); throw cancelledError(); }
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
    if (!r.ok || !r.body) throw new Error('HTTP ' + r.status);
    const legTotal = Number(r.headers.get('Content-Length')) || d.size || total;
    const reader = r.body.getReader();
    let received = 0;
    let lastUi = 0;
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      await sink.write(value);
      received += value.byteLength;
      const now = performance.now();
      if (now - lastUi >= 200 || received >= legTotal) { lastUi = now; show(received, legTotal); }
      else tracker.sample(received);
    }
    const name = d.name || it.name || 'file';
    await sink.save(name);
    const size = legTotal || received;
    const avg = size / Math.max(0.001, (performance.now() - started) / 1000);
    msg(t('download') + ': ' + name + ' · ' + fmtSize(size) + ' · ' + fmtSpeed(avg) + ' · ' + t('files_channel_relay'));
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
  // 预览需服务端临时文件做流式播放/拖动，仍走中转并明确显示通道。
  setChannel('relay');
  msg(t('loading'));
  try {
    const d = await fetchRelayFile(it.path);
    openMedia('/api/media/file/' + encodeURIComponent(d.id), kind, d.name || it.name, () => deleteTemp(d.id));
    msg('');
  } catch (e) {
    msg(friendlyError(e));
  }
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
  const relay = async () => {
    setChannel('relay');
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
    return 'relay';
  };
  return raceAbort(queueTransfer(async () => {
    throwIfCancelled(signal);
    if (channelModeWs()) return relay();
    try {
      const ch = await uploadRtc(file, dir, sent => onProgress(sent, {
        phase: 'rtc', legLoaded: sent, legTotal: file.size, remaining: file.size - sent,
      }), signal);
      setChannel('rtc', rtcSession ? rtcSession.path : '');
      return ch;
    } catch (e) {
      if (isCancelled(e, signal)) throw cancelledError();
      if (e && e.device) throw e;
      return relay();
    }
  }), signal);
}

async function uploadOneRelay(file, dir, onLegProgress, signal) {
  const uploadId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 8);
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
          if (d.state === 'done' || d.state === 'error') {
            finalState = d.state;
            finalReason = d.reason || '';
          }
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
  let uploadCtl = null;
  const doUpload = async () => {
    if (uploading) return;
    const files = input.files ? [...input.files].filter(f => f.size > 0) : [];
    if (!files.length) { msg(t('files_choose')); return; }
    uploading = true;
    uploadCtl = new AbortController();
    ok.disabled = true;
    cancel.disabled = false;
    input.disabled = true;
    prog.hidden = false;
    fileList.replaceChildren();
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

    const usedChannels = new Set();
    const doneFiles = new Set();
    for (const f of files) {
      const st = rows.get(f);
      const fileStarted = performance.now();
      try {
        usedChannels.add(await uploadOne(f, cur, (loaded, info) => {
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
          // 总剩余：当前文件剩余字节 + 后续文件按两段口径估算（中转两段/RTC 一段未知，取一段下限）。
          let remaining = info.remaining;
          for (const [of, ost] of rows) if (of !== f) remaining += Math.max(0, of.size - ost.loaded);
          refresh(speed, remaining);
        }, uploadCtl.signal));
        st.loaded = f.size;
        st.fill.style.width = '100%';
        st.pct.textContent = '100%';
        const avg = f.size / Math.max(0.001, (performance.now() - fileStarted) / 1000);
        st.detail.textContent = fmtSize(f.size) + ' · ' + fmtSpeed(avg);
        doneFiles.add(f);
        refresh(0, 0);
      } catch (e) {
        uploading = false;
        uploadCtl = null;
        ok.disabled = false;
        cancel.disabled = false;
        input.disabled = false;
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
    const chText = [...usedChannels].map(c => c === 'rtc' ? t('files_channel_rtc', '') : t('files_channel_relay')).join(' / ');
    msg(t('files_upload_ok') + (chText ? ' · ' + chText : ''));
  };

  cancel.onclick = () => { if (uploading && uploadCtl) { cancel.disabled = true; uploadCtl.abort(); } else if (!uploading) close(); };
  ok.onclick = doUpload;
  mask.onclick = e => { if (e.target === mask && !uploading) close(); };
  foot.append(cancel, ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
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
$('#filesChannelMode').onchange = e => {
  channelMode = e.target.value === 'ws' ? 'ws' : 'rtc';
  if (channelModeWs()) { closeRtcSession(rtcSession, 'channel ws'); setChannel('relay'); }
  else setChannel('idle');
};
onLangChange(() => { permNoticeText = ''; renderCrumb(); render(); setChannel(channelState.kind, channelState.path); renderPermNotice(); });
onDeviceChange(() => { closeRtcSession(rtcSession, 'device changed'); setChannel(channelModeWs() ? 'relay' : 'idle'); permDenied = false; syncPermButtons(); refreshPermTip(); load(''); });
window.addEventListener('pagehide', () => closeRtcSession(rtcSession, 'page hide'));
await initI18n();
refreshPermTip();
setInterval(refreshPermTip, 5000);
await load('');
