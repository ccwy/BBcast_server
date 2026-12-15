// 相机页：设备相机实时预览（WS 帧）、拍照/录像并保存到服务端媒体库、浏览与删除。
import { $, fmtTime, fmtSize, fmtSpeed } from '../core/dom.js';
import { streamDownload, downloadProgressText } from '../core/download.js';
import { postData, friendlyError, permGranted } from '../core/remote.js';
import { api } from '../core/auth.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { openMedia } from '../components/media.js';
import { devState, onDevicesChange, fetchDevices } from '../core/devices.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';


mountNav('camera');

const state = { preview: false, recording: false, items: [], gotFrame: false, permDenied: false, permKnown: false };
let camQuery = '';
const camSelected = new Set();
const camRows = () => {
  let rows = camQuery ? state.items.filter(x => ((x.name||'') + ' ' + (x.deviceName||'')).toLowerCase().includes(camQuery)) : state.items;
  const lim = parseInt(($('#camLimit')||{}).value || '50', 10);
  return rows.slice(0, lim);
};
function syncCamBatch() { const rows = camRows(); syncSelectAll($('#camSelectAll'), rows.length, rows.filter(x=>camSelected.has(x.id)).length); syncBatchBtn($('#camBatchDel'), camSelected.size); }
let frameTimer = null;
let frameWaiter = null;
const msg = s => { const el = $('#camMsg'); if (el) el.textContent = s; };

const currentDevice = () => devState.list.find(d => d.id === devState.currentId);
const facing = () => ($('#camFacing') && $('#camFacing').value === 'front') ? 'front' : 'back';

// 无设备 / 设备离线 / 权限异常：与通讯录页一致，提示写在工具栏红色小字消息位置
function renderNotice(extra) {
  const dev = currentDevice();
  let text = extra || '';
  if (!text) {
    if (!devState.list.length || !dev) text = t('err_no_device');
    else if (!dev.online) text = t('err_device_offline');
    // 无相机权限与通讯录页同款红色小字常驻提示，不被按钮状态刷新清掉
    else if (state.permDenied && !state.preview) text = t('camera_perm_tip');
  }
  const el = $('#camMsg');
  if (el) el.textContent = text;
  const usable = !!(dev && dev.online) && state.permKnown && !state.permDenied;
  // 拍照/录像必须先开启预览；已开启的预览/录像停止按钮保留可用
  const previewBtn = $('#camPreviewBtn');
  if (previewBtn) previewBtn.disabled = state.recording || (!state.preview && !usable);
  const shot = $('#camShot');
  if (shot) shot.disabled = !usable || !state.preview || state.recording;
  const rec = $('#camRec');
  if (rec) rec.disabled = !state.recording && (!usable || !state.preview);
  const facing = $('#camFacing');
  if (facing) facing.disabled = !usable || state.recording;
}

// 权限类错误与通讯录页同款：工具栏红色小字
function showCameraError(e) {
  const f = friendlyError(e);
  if (f === t('camera_perm_tip') || f === t('err_permission')) { state.permDenied = true; state.permKnown = true; }
  renderNotice(f);
}

let permCheckBusy = false;
async function refreshPermTip() {
  if (permCheckBusy) return;
  permCheckBusy = true;
  try {
    const g = await permGranted('camera');
    if (g !== null) { state.permKnown = true; state.permDenied = !g; }
    renderNotice();
  } finally { permCheckBusy = false; }
}

function waitFrame(ms) {
  return new Promise((resolve, reject) => {
    // 帧可能在指令返回前就已到达（设备启动成功后立即推送首帧）
    if (state.gotFrame) { resolve(); return; }
    if (frameTimer) { clearTimeout(frameTimer); frameTimer = null; }
    frameWaiter = resolve;
    frameTimer = setTimeout(() => {
      frameWaiter = null;
      frameTimer = null;
      reject(new Error(t('camera_frame_timeout')));
    }, ms);
  });
}

// 相机预览帧经现有浏览器 WS 通道下发（设备 -> 服务端 -> 本页）。
// 帧格式：[0]=4 [1]=flags [2..]=JPEG；浏览器直接用 Blob URL 显示，不再经过 Base64。
let previewUrl = null;
function onCameraFrame(u8) {
  if (!u8 || u8.byteLength < 3 || u8[0] !== 4) return;
  state.gotFrame = true;
  if (frameWaiter) {
    const r = frameWaiter;
    frameWaiter = null;
    if (frameTimer) { clearTimeout(frameTimer); frameTimer = null; }
    r();
  }
  const img = $('#camPreview');
  if (!img) return;
  const blob = new Blob([u8.subarray(2)], { type: 'image/jpeg' });
  const url = URL.createObjectURL(blob);
  const old = previewUrl;
  previewUrl = url;
  img.onload = () => { if (old) URL.revokeObjectURL(old); };
  img.src = url;
  img.classList.remove('d-none');
  $('#camEmpty').classList.add('d-none');
}

const sock = createSocket({
  onMessage(m) {
    if (m instanceof ArrayBuffer) onCameraFrame(new Uint8Array(m));
  },
});

window.addEventListener('beforeunload', () => { if (previewUrl) URL.revokeObjectURL(previewUrl); });

function updateButtons() {
  $('#camPreviewBtn').textContent = t(state.preview ? 'camera_preview_off' : 'camera_preview_on');
  $('#camPreviewBtn').classList.toggle('btn-outline-primary', !state.preview);
  $('#camPreviewBtn').classList.toggle('btn-outline-secondary', state.preview);
  $('#camRec').textContent = t(state.recording ? 'camera_record_stop' : 'camera_record_start');
  $('#camRec').classList.toggle('btn-danger', !state.recording);
  $('#camRec').classList.toggle('btn-outline-danger', state.recording);
  renderNotice();
}

async function togglePreview() {
  if (state.recording) { msg(t('camera_need_stop_record')); return; }
  const btn = $('#camPreviewBtn');
  btn.disabled = true;
  try {
    const on = !state.preview;
    if (!on) {
      await postData('/api/camera/preview', { on: false, fps: 4 });
      state.preview = false;
      state.gotFrame = false;
      $('#camPreview').classList.add('d-none');
      $('#camEmpty').classList.remove('d-none');
      msg('');
    } else {
      msg(t('camera_starting'));
      state.gotFrame = false;
      await postData('/api/camera/preview', { on: true, fps: 4, facing: facing() });
      // 首次使用会在设备上弹出相机授权，等待时间要覆盖授权 + 相机启动首帧
      await waitFrame(45000);
      state.preview = true;
      state.permDenied = false; state.permKnown = true;
      msg(t('camera_previewing'));
      renderNotice();
    }
    updateButtons();
  } catch (e) {
    if (!state.preview) {
      // 启动失败或超时：确保设备端相机已释放，避免一直占用
      postData('/api/camera/preview', { on: false, fps: 4 }).catch(() => {});
      $('#camPreview').classList.add('d-none');
      $('#camEmpty').classList.remove('d-none');
    }
    showCameraError(e);
    updateButtons();
  } finally {
    updateButtons();
  }
}

async function shoot() {
  if (state.recording) { msg(t('camera_need_stop_record')); return; }
  if (!state.preview) { msg(t('camera_need_preview')); return; }
  const btn = $('#camShot');
  btn.disabled = true;
  msg(t('camera_capturing'));
  try {
    const d = await postData('/api/camera/photo', {});
    // 设备拍照后会保留相机并自动恢复预览，这里保持预览状态即可
    msg(t('camera_ok'));
    if (d && d.id) await loadMedia();
// 已保存媒体实时自动刷新：文件夹有变动时卡片自动更新（5 秒轮询，签名不变不重绘）
setInterval(async () => {
  if (document.hidden) return;
  try {
    const r = await api('/api/media?source=camera');
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    const items = (d && d.items) || [];
    const sig = items.map(i => i.id + ':' + (i.size || 0)).join(',');
    if (sig !== state.items.map(i => i.id + ':' + (i.size || 0)).join(',')) {
      state.items = items;
      renderMedia();
    }
  } catch (_) {}
}, 5000);
  } catch (e) {
    showCameraError(e);
  } finally {
    updateButtons();
  }
}

async function toggleRecord() {
  const btn = $('#camRec');
  btn.disabled = true;
  try {
    if (!state.recording) {
      if (!state.preview) { msg(t('camera_need_preview')); return; }
      await postData('/api/camera/record', { action: 'start' });
      state.recording = true;
      // 录像期间保持预览状态与画面可见，不隐藏预览图
      msg(t('camera_recording'));
    } else {
      msg(t('loading'));
      state.gotFrame = false;
      const d = await postData('/api/camera/record', { action: 'stop' });
      state.recording = false;
      msg(t('camera_record_ok'));
      if (d && d.id) await loadMedia();
// 已保存媒体实时自动刷新：文件夹有变动时卡片自动更新（5 秒轮询，签名不变不重绘）
setInterval(async () => {
  if (document.hidden) return;
  try {
    const r = await api('/api/media?source=camera');
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    const items = (d && d.items) || [];
    const sig = items.map(i => i.id + ':' + (i.size || 0)).join(',');
    if (sig !== state.items.map(i => i.id + ':' + (i.size || 0)).join(',')) {
      state.items = items;
      renderMedia();
    }
  } catch (_) {}
}, 5000);
      // 设备停止录像后自动恢复预览，等一帧确认画面回来
      if (state.preview) waitFrame(15000).catch(() => {});
    }
    updateButtons();
  } catch (e) {
    showCameraError(e);
  } finally {
    updateButtons();
  }
}

function tile(it, idx) {
  const col = document.createElement('div');
  col.className = 'col-6 col-md-4 col-lg-3 col-xl-2';
  const box = document.createElement('div');
  box.className = 'cam-media-tile';
  box.title = it.name || '';
  if (it.kind === 'photo') {
    const img = document.createElement('img');
    img.loading = 'lazy';
    img.src = '/api/media/file/' + encodeURIComponent(it.id);
    img.alt = it.name || '';
    box.appendChild(img);
  } else {
    const badge = document.createElement('span');
    badge.className = 'badge text-bg-dark cam-badge';
    badge.textContent = t('gallery_video');
    const play = document.createElement('span');
    play.className = 'display-6';
    play.textContent = '▶';
    box.append(badge, play);
  }
  const time = document.createElement('div');
  time.className = 'cam-media-time';
  const devLabel = it.deviceName || (it.deviceId && it.deviceId !== 'unknown' ? it.deviceId.slice(0, 8) : t('media_device_unknown'));
  time.textContent = devLabel + ' · ' + fmtTime(it.createdAt ? new Date(it.createdAt).getTime() : 0) + ' · ' + fmtSize(it.size);
  box.appendChild(time);

  const acts = document.createElement('div');
  acts.className = 'cam-acts';
  const dl = document.createElement('button');
  dl.className = 'btn btn-sm btn-dark';
  dl.type = 'button';
  dl.textContent = t('download');
  dl.onclick = e => { e.stopPropagation(); downloadMedia(it); };
  acts.appendChild(dl);
  box.appendChild(acts);

  const del = document.createElement('button');
  del.className = 'btn btn-sm btn-outline-danger cam-del';
  del.type = 'button';
  del.textContent = '×';
  del.title = t('camera_delete');
  del.onclick = e => { e.stopPropagation(); removeMedia(it); };
  box.appendChild(del);

  const chk = makeCheck(camSelected.has(it.id), on => { on ? camSelected.add(it.id) : camSelected.delete(it.id); syncCamBatch(); });
  chk.classList.add('bb-check');
  box.appendChild(chk);
  const no = document.createElement('span');
  no.className = 'badge text-bg-dark bb-no';
  no.textContent = String(idx + 1);
  box.appendChild(no);
  box.onclick = () => openMedia('/api/media/file/' + encodeURIComponent(it.id), it.kind === 'video' ? 'video' : 'image', it.name);
  col.appendChild(box);
  return col;
}

// 下载已保存媒体：流式读计数，消息位实时显示已下/总量与自适应速度。
async function downloadMedia(it) {
  const name = it.name || 'media';
  try {
    const { size, avg } = await streamDownload(
      '/api/media/file/' + encodeURIComponent(it.id) + '?download=1', name,
      (loaded, total, speed) => msg(downloadProgressText(name, loaded, total, speed, 'server-browser')),
      it.size || 0);
    msg(t('download') + ': ' + name + ' · ' + fmtSize(size) + ' · ' + fmtSpeed(avg));
  } catch (e) {
    msg(friendlyError(e));
  }
}

async function removeMedia(it) {
  if (!confirm(t('camera_delete_confirm'))) return;
  try {
    await postData('/api/media/delete', { id: it.id });
    await loadMedia();
// 已保存媒体实时自动刷新：文件夹有变动时卡片自动更新（5 秒轮询，签名不变不重绘）
setInterval(async () => {
  if (document.hidden) return;
  try {
    const r = await api('/api/media?source=camera');
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    const items = (d && d.items) || [];
    const sig = items.map(i => i.id + ':' + (i.size || 0)).join(',');
    if (sig !== state.items.map(i => i.id + ':' + (i.size || 0)).join(',')) {
      state.items = items;
      renderMedia();
    }
  } catch (_) {}
}, 5000);
  } catch (e) {
    msg(friendlyError(e));
  }
}

function renderMedia() {
  const grid = $('#camMediaGrid');
  if (!grid) return;
  grid.replaceChildren();
  const rows = camRows();
  $('#camMediaEmpty').classList.toggle('d-none', rows.length > 0);
  rows.forEach((it, idx) => grid.appendChild(tile(it, idx)));
  $('#camCount').textContent = String(rows.length);
  syncCamBatch();
}

async function loadMedia() {
  try {
    // /api/media 直接返回 {items:[...]}（不是 {ok,data} 包装），不能用 getData（它会取 .data，列表恒为空）
    const r = await api('/api/media?source=camera');
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const d = await r.json().catch(() => ({}));
    state.items = (d && d.items) || [];
    renderMedia();
  } catch (e) {
    state.items = [];
    renderMedia();
    msg(friendlyError(e));
  }
}

$('#camPreviewBtn').onclick = togglePreview;
$('#camFacing').onchange = async () => {
  if (!state.preview || state.recording) return;
  msg(t('camera_starting'));
  state.gotFrame = false;
  try {
    await postData('/api/camera/preview', { on: true, fps: 4, facing: facing() });
    await waitFrame(45000);
    msg(t('camera_previewing'));
  } catch (e) {
    state.preview = false;
    $('#camPreview').classList.add('d-none');
    $('#camEmpty').classList.remove('d-none');
    showCameraError(e);
  }
  updateButtons();
};
$('#camShot').onclick = shoot;
bindEnterSearch($('#camSearch'), v => { camQuery = v.toLowerCase(); renderMedia(); });
['input','change'].forEach(ev => $('#camLimit').addEventListener(ev, renderMedia));
$('#camSelectAll').onchange = e => { camRows().forEach(x => e.target.checked ? camSelected.add(x.id) : camSelected.delete(x.id)); renderMedia(); };
$('#camBatchDel').onclick = async () => {
  const sel = state.items.filter(x => camSelected.has(x.id));
  const r = await batchDelete(sel, it => postData('/api/media/delete', { id: it.id }));
  if (!r) return;
  camSelected.clear();
  await loadMedia();
  msg(batchResultText(r));
};
$('#camRec').onclick = toggleRecord;
onLangChange(() => { updateButtons(); renderMedia(); renderNotice(); });
onDevicesChange(() => { renderNotice(); refreshPermTip(); });
window.addEventListener('beforeunload', () => { if (state.preview) postData('/api/camera/preview', { on: false }).catch(() => {}); sock.close(); });

await initI18n();
updateButtons();
await fetchDevices();
renderNotice();
refreshPermTip();
await loadMedia();
// 已保存媒体实时自动刷新：文件夹有变动时卡片自动更新（5 秒轮询，签名不变不重绘）
setInterval(async () => {
  if (document.hidden) return;
  try {
    const r = await api('/api/media?source=camera');
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    const items = (d && d.items) || [];
    const sig = items.map(i => i.id + ':' + (i.size || 0)).join(',');
    if (sig !== state.items.map(i => i.id + ':' + (i.size || 0)).join(',')) {
      state.items = items;
      renderMedia();
    }
  } catch (_) {}
}, 5000);
