// 相册页：展示设备相册里的图片与视频；图片用缩略图查看，视频按需抓取到服务端后用通用播放器播放。
import { $, fmtSize, fmtSpeed, createSpeedTracker } from '../core/dom.js';
import { openMedia } from '../components/media.js';
import { streamDownload, downloadProgressText } from '../core/download.js';
import { getData, postData, friendlyError, permGrantedAny } from '../core/remote.js';
import { deviceOnline, onDevicesChange, currentDeviceId, devState } from '../core/devices.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;


mountNav('gallery');

let items = [];
let thumbDeviceId = ''; // items 缩略图所属设备：切设备后同 id 是另一张图，不复用
const thumbKey = x => x.type + ':' + x.id + ':' + (x.volume || '');
let galQuery = '';
const galSelected = new Set();
const galKey = x => x.type + ':' + x.id;
const galRows = () => galQuery ? items.filter(x => (x.name||'').toLowerCase().includes(galQuery)) : items;
let permState = null;
const usable = () => deviceOnline() && permState === true;
function syncGalBatch() { const rows = galRows(); syncSelectAll($('#galSelectAll'), rows.length, rows.filter(x=>galSelected.has(galKey(x))).length); syncBatchBtn($('#galBatchDel'), galSelected.size); if (!usable()) { $('#galSelectAll').disabled = true; $('#galBatchDel').disabled = true; } }
let permBusy = false;
async function refreshPerm() {
  if (permBusy) return; permBusy = true;
  try {
    const g = await permGrantedAny(['photos', 'storage']);
    if (g !== null && g !== permState) { const was = permState; permState = g; render(); if (was === false && g) load(); }
  } finally { permBusy = false; }
}
let lastDeviceId = currentDeviceId(), lastOnline = null;
onDevicesChange(() => {
  const id = currentDeviceId(), online = deviceOnline();
  const idChanged = id !== lastDeviceId, cameOnline = lastOnline === false && online, onlineChanged = lastOnline !== null && online !== lastOnline;
  lastDeviceId = id; lastOnline = online;
  if (idChanged) { permState = null; render(); load(); }
  else if (cameOnline) load();
  else if (onlineChanged) render();
  else syncGalBatch();
  refreshPerm();
});
let seq = 0;

// ---------- 多浏览器共享抓取状态 ----------
// 2 秒轮询 /api/share/state：他人（或本用户在别的浏览器）发起的相册抓取
// （kind=gallery）在消息区单独节点显示进度（mine=false 只看进度不显示取消），不写 #galMsg；
// 本页发起的抓取登记 id 排除，本页抓取进行中共享区隐藏，完成刷新相册。
let ownTransferBusy = 0;
const ownTransferKeys = new Set();
let sharePrevKeys = new Set();
let shareLastActive = [];
let sharePollBusy = false;
let shareRefreshPending = false;
let galLoads = 0;
const shareCancelling = new Set();
const seenTerminal = new Set();
let terminalBaselineDone = false;
const shareKey = tr => (tr.kind || '') + ':' + (tr.id || '');
function shareBox() {
  let box = $('#galShareTransfers');
  if (!box) {
    box = document.createElement('span');
    box.id = 'galShareTransfers';
    box.className = 'small text-secondary d-inline-flex flex-wrap align-items-center gap-2';
    const anchor = $('#galMsg');
    if (anchor) anchor.after(box);
  }
  return box;
}
function renderShareTransfers(list) {
  const box = shareBox();
  if (!box) return;
  box.textContent = '';
  if (!list.length || ownTransferBusy > 0) { box.hidden = true; return; }
  box.hidden = false;
  for (const tr of list) {
    const row = document.createElement('span');
    row.className = 'd-inline-flex align-items-center gap-1';
    const received = Number(tr.received || 0), size = Number(tr.size || 0);
    let text = t('gallery_downloading');
    if (tr.name) text += ': ' + tr.name;
    if (tr.deviceId && tr.deviceId !== currentDeviceId()) {
      const dev = devState.list.find(d => d.id === tr.deviceId);
      text += ' (' + (dev ? (dev.name || dev.id.slice(0, 8)) : tr.deviceId.slice(0, 8)) + ')';
    }
    if (size > 0) text += ' · ' + fmtSize(Math.min(received, size)) + ' / ' + fmtSize(size) +
      ' · ' + Math.min(100, Math.floor(received * 100 / size)) + '%';
    else if (received > 0) text += ' · ' + fmtSize(received);
    const label = document.createElement('span');
    label.textContent = text;
    label.title = text;
    // 共享只看进度：别的浏览器发起的抓取（mine=false）不显示取消按钮，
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
        await postData('/api/files/transfer/cancel', { kind: 'gallery', id: tr.id });
      } catch (e) {
        $('#galMsg').textContent = friendlyError(e);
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
      // 只认相册抓取终态；本页发起的排除（预览/下载完成不刷新相册，
      // 否则每次预览都全量重载缩略图）。注意 !tr.kind === 'gallery'
      // 是运算符优先级陷阱（恒 false），必须写 tr.kind !== 'gallery'。
      if (!tr || !tr.id || tr.kind !== 'gallery' || ownTransferKeys.has(shareKey(tr))) continue;
      if (!['done','error','canceled','cancelled','failed'].includes(tr.state)) continue;
      const tk = shareKey(tr)+':'+tr.state+':'+(tr.updatedAt||0);
      if (seenTerminal.has(tk)) continue;
      seenTerminal.add(tk);
      if (!terminalBaselineDone) continue;
      let text = '';
      if (tr.state === 'done') text = t('transfer_done', tr.name || tr.id);
      else if (tr.state === 'canceled' || tr.state === 'cancelled') text = t('st_canceled') + (tr.name ? ': '+tr.name : '');
      else text = friendlyError(new Error(tr.reason || tr.state));
      $('#galMsg').textContent = text;
      shareRefreshPending = true;
    }
    terminalBaselineDone = true;
    const active = all.filter(tr => tr && tr.id && tr.kind === 'gallery' &&
      !['done', 'error', 'canceled', 'cancelled', 'failed'].includes(tr.state) &&
      !ownTransferKeys.has(shareKey(tr)));
    const keys = new Set(active.map(shareKey));
    if ([...sharePrevKeys].some(k => !keys.has(k))) shareRefreshPending = true;
    sharePrevKeys = keys;
    shareLastActive = active;
    renderShareTransfers(active);
    if (shareRefreshPending && !ownTransferBusy && galLoads === 0) {
      shareRefreshPending = false;
      await load({ preserve: true });
    }
  } finally { sharePollBusy = false; }
}

// 相册预览文件在服务端是临时文件（media/tmp/）：预览完成主动删，服务端另有定时清理兜底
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
function cleanupThumbs() {
  for (const it of items) {
    if (it.thumbId) { deleteTemp(it.thumbId); it.thumbId = ''; it.thumbUrl = ''; }
  }
}
window.addEventListener('pagehide', cleanupThumbs);

function fmtDur(ms) {
  if (!ms) return '';
  const s = Math.round(ms / 1000);
  return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
}

function setThumb(it) {
  const box = it._box;
  if (!box || !it.thumbUrl) return;
  box.textContent = '';
  const img = document.createElement('img');
  img.className = 'w-100 h-100';
  img.style.objectFit = 'cover';
  img.src = it.thumbUrl;
  box.appendChild(img);
  if (it.type === 'video') {
    const badge = document.createElement('span');
    badge.className = 'badge text-bg-dark cam-badge';
    badge.textContent = '▶ ' + (fmtDur(it.duration) || t('gallery_video'));
    box.appendChild(badge);
  }
}

function render() {
  const grid = $('#galGrid');
  if (!grid) return;
  grid.textContent = '';
  const rows = galRows();
  $('#galEmpty').classList.toggle('d-none', rows.length > 0);
  rows.forEach((it, idx) => {
    const col = document.createElement('div');
    col.className = 'col-6 col-md-4 col-lg-3 col-xl-2';
    const card = document.createElement('div');
    card.className = 'cam-media-tile';
    card.title = it.name || '';
    const box = document.createElement('div');
    box.className = 'd-flex align-items-center justify-content-center small text-secondary p-2 text-truncate w-100 h-100';
    box.textContent = it.name || '';
    card.appendChild(box);
    const acts = document.createElement('div');
    acts.className = 'cam-acts';
    const dl = document.createElement('button');
    dl.className = 'btn btn-sm btn-outline-dark';
    dl.textContent = t('download');
    dl.disabled = !usable();
    dl.onclick = e => { e.stopPropagation(); downloadItem(it); };
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.disabled = !usable();
    del.onclick = e => { e.stopPropagation(); deleteItem(it); };
    acts.append(dl, del);
    card.appendChild(acts);
    const chk = makeCheck(galSelected.has(galKey(it)), on => { on ? galSelected.add(galKey(it)) : galSelected.delete(galKey(it)); syncGalBatch(); }, !usable());
    chk.classList.add('bb-check');
    card.appendChild(chk);
    const no = document.createElement('span');
    no.className = 'badge text-bg-dark bb-no';
    no.textContent = String(idx + 1);
    card.appendChild(no);
    card.style.cursor = usable() ? 'pointer' : 'default';
    card.onclick = () => { if (usable()) preview(it); };
    col.appendChild(card);
    it._box = box;
    if (it.thumbUrl) setThumb(it);
    grid.appendChild(col);
  });
  syncGalBatch();
  loadThumbs(rows.filter(x => !x.thumbUrl));
}

async function loadThumbs(list) {
  let i = 0;
  const worker = async () => {
    while (i < list.length) {
      const it = list[i++];
      if (it.thumbUrl || it._thumbLoading) continue;
      it._thumbLoading = true;
      try {
        const d = await getData('/api/gallery/thumb', { id: it.id, video: it.type === 'video' ? 1 : '', volume: it.volume || '' });
        if (d.id) {
          // 刷新后 items 已换新对象：缩略图转交同键新项，项已消失则删临时文件，
          // 不挂在脱离列表的旧对象上（否则新项又重新请求一遍）。
          const cur = items.find(x => thumbKey(x) === thumbKey(it));
          if (cur) {
            cur.thumbId = d.id;
            cur.thumbUrl = '/api/media/file/' + encodeURIComponent(d.id);
            setThumb(cur);
          } else deleteTemp(d.id);
        }
      } catch (_) { /* 单张失败不影响其它媒体 */ }
      finally { it._thumbLoading = false; }
    }
  };
  await Promise.all([worker(), worker(), worker()]);
}

// 预览与文件管理/相机已保存媒体同款通用工具 openMedia（components/media.js）：
// 图片 <img> / 视频原生 <video controls>。预览抓原文件（PNG 截图等浏览器原生
// 解码），不再依赖设备端缩略图码；网格缩略图仍走 thumb。
async function preview(it) {
  ownTransferBusy++;
  $('#galMsg').textContent = '';
  try {
    $('#galMsg').textContent = t('gallery_fetching');
    // 预览同下载走异步抓取+轮询：进共享传输列表，别的浏览器只可见进度不能取消，
    // 完成结果 prog.result 带文件 id。
    const fetchId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
    ownTransferKeys.add('gallery:' + fetchId);
    await postData('/api/gallery/fetch', { id: it.id, video: it.type === 'video', volume: it.volume || '', fetchId, name: it.name || '' });
    let d = null;
    for (;;) {
      await new Promise(r => setTimeout(r, 500));
      let prog;
      try { prog = await getData('/api/files/transfer/progress', { kind: 'fetch', op: 'gallery_fetch', id: fetchId }); }
      catch (_) { continue; }
      if (prog.state === 'done') { d = prog.result; break; }
      if (prog.state === 'canceled' || prog.state === 'cancelled') { const e = new Error('cancelled'); e.cancelled = true; throw e; }
      if (prog.state === 'error') throw new Error(prog.reason || 'device error');
    }
    $('#galMsg').textContent = '';
    if (!d || !d.id) throw new Error(t('need_perm'));
    openMedia('/api/media/file/' + encodeURIComponent(d.id), it.type === 'video' ? 'video' : 'image', it.name,
      () => deleteTemp(d.id),
      () => { $('#galMsg').textContent = t('gallery_play_fail', d.codec || it.mime || ''); });
  } catch (e) {
    $('#galMsg').textContent = e && e.cancelled ? t('st_canceled') : friendlyError(e);
  } finally { ownTransferBusy--; pollShareTransfers(); }
}

// 下载串行化：设备→服务端段进度按当前设备最新租约任务读，并行会串进度。
let galDlQueue = Promise.resolve();
function downloadItem(it) {
  ownTransferBusy++;
  const run = galDlQueue.then(() => downloadItemNow(it), () => downloadItemNow(it));
  galDlQueue = run.catch(() => {});
  return run.finally(() => { ownTransferBusy--; pollShareTransfers(); });
}

async function downloadItemNow(it) {
  const name = it.name || 'media';
  const total = it.size || 0;
  const setMsg = text => { $('#galMsg').textContent = text; };
  setMsg(t('gallery_downloading'));
  let tempId = '';
  try {
    // 第一段 设备→服务端：异步抓取 + 轮询已接收字节，实时显示速度，
    // 大视频不再阻塞请求被反代超时断回 504。
    const fetchId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
    ownTransferKeys.add('gallery:' + fetchId);
    // name 供共享状态列表在别的浏览器显示文件名（服务端无从得知相册文件名）。
    await postData('/api/gallery/fetch', { id: it.id, video: it.type === 'video', volume: it.volume || '', fetchId, name: it.name || '' });
    const tracker = createSpeedTracker();
    let d = null;
    for (;;) {
      await new Promise(r => setTimeout(r, 500));
      let prog;
      try {
        prog = await getData('/api/files/transfer/progress', { kind: 'fetch', op: 'gallery_fetch', id: fetchId });
      } catch (_) { continue; }
      if (prog.active) {
        const received = Math.min(prog.received || 0, total || prog.received || 0);
        setMsg(downloadProgressText(name, received, total, tracker.sample(received), 'device-server'));
      }
      if (prog.state === 'done') { d = prog.result; break; }
      if (prog.state === 'canceled' || prog.state === 'cancelled') { const e = new Error('cancelled'); e.cancelled = true; throw e; }
      if (prog.state === 'error') throw new Error(prog.reason || 'device error');
    }
    if (!d || !d.id) throw new Error(t('need_perm'));
    tempId = d.id;
    // 第二段 服务端→浏览器：流式读计数，实时显示速度，读完即删临时文件。
    const { size, avg } = await streamDownload(
      '/api/media/file/' + encodeURIComponent(d.id) + '?download=1', it.name || d.name || 'media',
      (loaded, legTotal, speed) => setMsg(downloadProgressText(name, loaded, legTotal, speed, 'server-browser')),
      total);
    setMsg(t('download') + ': ' + name + ' · ' + fmtSize(size) + ' · ' + fmtSpeed(avg));
  } catch (e) {
    setMsg(e && e.cancelled ? t('st_canceled') : friendlyError(e));
  } finally {
    if (tempId) deleteTemp(tempId);
  }
}

async function deleteItem(it) {
  if (!confirm(t('gallery_delete_confirm'))) return;
  $('#galMsg').textContent = t('loading');
  try {
    await postData('/api/gallery/delete', { id: it.id, video: it.type === 'video', volume: it.volume || '' });
    if (it.thumbId) deleteTemp(it.thumbId);
    items = items.filter(x => x !== it);
    render();
    const photos = items.filter(x => x.type !== 'video').length;
    $('#galCount').textContent = t('gallery_count', items.length) + (items.length ? ' · ' + photos + ' / ' + (items.length - photos) : '');
    $('#galMsg').textContent = t('gallery_deleted');
  } catch (e) {
    $('#galMsg').textContent = friendlyError(e);
  }
}

async function load(opts) {
  // preserve：共享抓取完成后的后台刷新，保留当前消息与勾选。
  // 注意刷新按钮/条数下拉直接把 load 当事件处理器，opts 可能是 Event，只认 preserve 标记。
  const preserve = !!(opts && opts.preserve);
  // 同设备刷新复用已有缩略图（服务端缩略图无缓存，删了要设备重新出图）：
  // 先快照，拿到新列表后按 type:id:volume 转交，只删已消失项的临时文件。
  // 切设备（thumbDeviceId 不符）不复用，全删。
  const devId = currentDeviceId();
  const oldThumbs = new Map();
  if (thumbDeviceId && thumbDeviceId === devId) {
    for (const it of items) if (it.thumbId) oldThumbs.set(thumbKey(it), it);
  } else cleanupThumbs();
  const my = ++seq;
  if (!preserve) $('#galMsg').textContent = '';
  galLoads++;
  try {
    const d = await getData('/api/gallery', { limit: $('#galLimit').value });
    if (my !== seq) return;
    items = d.items || [];
    thumbDeviceId = devId;
    for (const it of items) {
      const old = oldThumbs.get(thumbKey(it));
      if (old) { it.thumbId = old.thumbId; it.thumbUrl = old.thumbUrl; oldThumbs.delete(thumbKey(it)); }
    }
    for (const old of oldThumbs.values()) deleteTemp(old.thumbId);
    if (preserve) {
      const keys = new Set(items.map(galKey));
      for (const k of [...galSelected]) if (!keys.has(k)) galSelected.delete(k);
    } else galSelected.clear();
    render();
    const photos = items.filter(x => x.type !== 'video').length;
    $('#galCount').textContent = t('gallery_count', items.length) + (items.length ? ' · ' + photos + ' / ' + (items.length - photos) : '');
  } catch (e) {
    if (my !== seq) return;
    for (const old of oldThumbs.values()) deleteTemp(old.thumbId);
    items = [];
    render();
    $('#galCount').textContent = '';
    const f = friendlyError(e); if (f === t('gallery_perm_tip')) { permState = false; render(); }
    $('#galMsg').textContent = f;
  } finally { galLoads--; }
}

$('#galRefresh').onclick = load;
bindEnterSearch($('#galSearch'), v => { galQuery = v.toLowerCase(); render(); });
$('#galSelectAll').onchange = e => { galRows().forEach(x => e.target.checked ? galSelected.add(galKey(x)) : galSelected.delete(galKey(x))); render(); };
$('#galBatchDel').onclick = async () => {
  const sel = items.filter(x => galSelected.has(galKey(x)));
  const r = await batchDelete(sel, it => postData('/api/gallery/delete', { id: it.id, video: it.type === 'video', volume: it.volume || '' }));
  if (!r) return;
  galSelected.clear();
  await load();
  $('#galMsg').textContent = batchResultText(r);
};
['input','change'].forEach(ev => $('#galLimit').addEventListener(ev, load));
onLangChange(() => { render(); renderShareTransfers(shareLastActive); });

  await initI18n();
refreshPerm();
pollShareTransfers();
setInterval(pollShareTransfers, 2000);
onWake(() => { void pollShareTransfers(); void load(); }); // 唤醒强制刷新传输/相册
  await load();
})();
