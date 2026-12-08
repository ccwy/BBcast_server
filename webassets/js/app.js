// ===== BB Cast 控制台 · 精简前端逻辑 =====
// 仅保留：实时画面（含坐标穿透点按控制）、文件上传、设备列表/设备管理。中/英双语。

// ---------- 认证守卫 ----------
const TOKEN_KEY = 'bbcast-token';
if (!localStorage.getItem(TOKEN_KEY)) {
  location.replace('/login');
  throw new Error('no token');
}
const token = () => localStorage.getItem(TOKEN_KEY);
function forget() { localStorage.removeItem(TOKEN_KEY); }
async function api(url, opts = {}) {
  const r = await fetch(url, { ...opts, headers: { ...(opts.headers || {}), 'X-BB-Token': token() } });
  if (r.status === 401) { forget(); location.replace('/login'); throw new Error('unauthorized'); }
  return r;
}
const tokenQuery = () => 't=' + encodeURIComponent(token() || '');

// ---------- i18n（仅中文 / 英文） ----------
const I18N = {
  zh: {
    logout: '退出', select_device: '选择设备',
    status_online: '在线', status_offline: '离线', status_none: '无设备',
    tab_live: '实时画面', tab_upload: '文件上传', tab_devices: '设备管理',
    live_start: '开启实时画面', live_stop: '停止实时画面',
    live_placeholder: '点击“开启实时画面”开始', live_loading: '加载中…',
    live_note: '在画面上点按/滑动/长按即可远程操作设备（坐标定位穿透）。实时画面通过设备持续截屏实现，帧率越高越流畅但越耗电。',
    live_noframes: '未收到画面：请先在设备上开启屏幕共享授权',
    live_frames: '已接收 {0} 帧', fps: '帧率', need_device: '请先选择一台在线设备',
    upload_drop: '把文件拖到这里，或点击选择', choose_file: '选择文件',
    upload_records: '上传记录', clear: '清除记录',
    up_note: '文件经服务端中转后传递给设备。',
    col_name: '名称', col_model: '型号', col_status: '状态', col_lastseen: '最后在线', col_actions: '操作',
    add_device: '添加设备', add_device_hint: '在设备端填入服务器地址、核对 CA 指纹后即可入网。',
    server_addr: '服务器地址', ca_fp: 'CA 指纹', no_devices: '暂无设备',
    act_control: '控制', act_current: '当前', act_rename: '重命名', act_delete: '删除',
    act_install: '安装', act_open: '打开', act_retry: '重推', act_cancel: '取消', act_del_rec: '删除',
    rename_prompt: '输入新的设备名称', confirm_delete: '确认删除设备「{0}」？',
    uploading: '上传中 {0}%', re_push_ok: '已重新推送',
    st_pending: '等待确认', st_queued: '排队中', st_uploaded: '已上传', st_uploading: '上传中',
    st_downloading: '下载中', st_downloaded: '已下载', st_installing: '安装中', st_installed: '已完成',
    st_failed: '失败', st_canceled: '已取消', yesterday: '昨天',
    login_needed: '请先登录',
  },
  en: {
    logout: 'Logout', select_device: 'Select device',
    status_online: 'Online', status_offline: 'Offline', status_none: 'No device',
    tab_live: 'Live', tab_upload: 'Upload', tab_devices: 'Devices',
    live_start: 'Start live', live_stop: 'Stop live',
    live_placeholder: 'Click “Start live” to begin', live_loading: 'Loading…',
    live_note: 'Tap / swipe / long-press on the video to control the device (coordinate pass-through). Live view is continuous screen capture; higher FPS is smoother but uses more power.',
    live_noframes: 'No frames: please enable screen sharing on the device first',
    live_frames: '{0} frames received', fps: 'FPS', need_device: 'Select an online device first',
    upload_drop: 'Drop files here, or click to choose', choose_file: 'Choose files',
    upload_records: 'Uploads', clear: 'Clear',
    up_note: 'Files are relayed to the device via the server.',
    col_name: 'Name', col_model: 'Model', col_status: 'Status', col_lastseen: 'Last seen', col_actions: 'Actions',
    add_device: 'Add device', add_device_hint: 'On the device, enter the server address and verify the CA fingerprint to enroll.',
    server_addr: 'Server address', ca_fp: 'CA fingerprint', no_devices: 'No devices',
    act_control: 'Control', act_current: 'Current', act_rename: 'Rename', act_delete: 'Delete',
    act_install: 'Install', act_open: 'Open', act_retry: 'Re-push', act_cancel: 'Cancel', act_del_rec: 'Delete',
    rename_prompt: 'Enter new device name', confirm_delete: 'Delete device “{0}”?',
    uploading: 'Uploading {0}%', re_push_ok: 'Re-pushed',
    st_pending: 'Pending', st_queued: 'Queued', st_uploaded: 'Uploaded', st_uploading: 'Uploading',
    st_downloading: 'Downloading', st_downloaded: 'Downloaded', st_installing: 'Installing', st_installed: 'Done',
    st_failed: 'Failed', st_canceled: 'Canceled', yesterday: 'Yesterday',
    login_needed: 'Please login',
  },
};
let lang = localStorage.getItem('bbcast-lang') || ((navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en');
function t(k, ...a) {
  const s = (I18N[lang] && I18N[lang][k]) ?? I18N.zh[k] ?? k;
  return String(s).replace(/\{(\d)\}/g, (_, i) => (a[i] ?? ''));
}
function applyI18n() {
  document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
  document.querySelectorAll('[data-i18n]').forEach(el => { el.textContent = t(el.dataset.i18n); });
  document.querySelectorAll('[data-i18n-title]').forEach(el => { el.title = t(el.dataset.i18nTitle); });
  document.getElementById('langBtn').textContent = lang === 'zh' ? 'EN' : '中文';
}

// ---------- 全局状态 ----------
const $ = s => document.querySelector(s);
let devices = [];
let currentDeviceId = '';
let ws = null;
let tv = null;
const state = { livePlaying: false, liveFps: 24, liveFrames: 0, online: false };

// ---------- 标签页 ----------
function showTab(name) {
  document.querySelectorAll('[data-tab]').forEach(b => b.classList.toggle('active', b.dataset.tab === name));
  for (const id of ['live', 'upload', 'devices']) {
    const el = document.getElementById('tab-' + id);
    if (el) el.hidden = (id !== name);
  }
  if (name !== 'live' && state.livePlaying) stopLive();
}
document.querySelectorAll('[data-tab]').forEach(b => b.onclick = () => showTab(b.dataset.tab));

// ---------- 语言切换 / 退出 ----------
$('#langBtn').onclick = () => { lang = lang === 'zh' ? 'en' : 'zh'; localStorage.setItem('bbcast-lang', lang); applyI18n(); renderDevices(); renderStatus(); };
$('#logoutBtn').onclick = async () => { try { await api('/api/logout', { method: 'POST' }); } catch (_) {} forget(); location.replace('/login'); };

// ---------- 设备列表 ----------
async function fetchDevices() {
  try {
    const r = await api('/api/devices');
    if (!r.ok) return;
    const data = await r.json();
    devices = data.devices || [];
    if (!devices.find(d => d.id === currentDeviceId)) {
      const online = devices.find(d => d.online);
      currentDeviceId = (online || devices[0] || {}).id || '';
    }
    renderDevices();
    renderStatus();
  } catch (_) { /* 忽略瞬时错误 */ }
}

function renderDevices() {
  // 顶部下拉选择
  const sel = $('#deviceSelect');
  sel.replaceChildren();
  if (!devices.length) {
    const o = document.createElement('option'); o.textContent = t('status_none'); o.value = ''; sel.appendChild(o);
  } else {
    for (const d of devices) {
      const o = document.createElement('option');
      o.value = d.id;
      o.textContent = (d.name || d.id.slice(0, 8)) + (d.online ? '' : ' (' + t('status_offline') + ')');
      if (d.id === currentDeviceId) o.selected = true;
      sel.appendChild(o);
    }
  }
  // 设备管理表格
  const tb = $('#devTbody');
  tb.replaceChildren();
  if (!devices.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="5" class="text-secondary">' + t('no_devices') + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const d of devices) {
    const tr = document.createElement('tr');
    const status = d.online
      ? '<span class="badge text-bg-success">' + t('status_online') + '</span>'
      : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>';
    const cur = d.id === currentDeviceId ? ('<button class="btn btn-sm btn-primary disabled">' + t('act_current') + '</button>')
      : ('<button class="btn btn-sm btn-outline-primary" data-act="use" data-id="' + d.id + '">' + t('act_control') + '</button>');
    tr.innerHTML =
      '<td>' + esc(d.name || d.id.slice(0, 8)) + '</td>' +
      '<td>' + esc(d.model || '-') + '</td>' +
      '<td>' + status + '</td>' +
      '<td class="small text-secondary">' + fmtTime(d.lastSeen) + '</td>' +
      '<td class="text-nowrap">' + cur +
        ' <button class="btn btn-sm btn-outline-secondary" data-act="rename" data-id="' + d.id + '">' + t('act_rename') + '</button>' +
        ' <button class="btn btn-sm btn-outline-danger" data-act="delete" data-id="' + d.id + '">' + t('act_delete') + '</button>' +
      '</td>';
    tb.appendChild(tr);
  }
  tb.querySelectorAll('[data-act]').forEach(b => {
    b.onclick = () => {
      const id = b.dataset.id;
      if (b.dataset.act === 'use') selectDevice(id);
      else if (b.dataset.act === 'rename') renameDevice(id);
      else if (b.dataset.act === 'delete') deleteDevice(id);
    };
  });
}

async function selectDevice(id) {
  if (!id || id === currentDeviceId) return;
  await api('/api/select-device', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
  currentDeviceId = id;
  renderDevices(); renderStatus();
  if (ws) { try { ws.close(); } catch (_) {} } // 重连以切到新设备
}

async function renameDevice(id) {
  const d = devices.find(x => x.id === id);
  const name = prompt(t('rename_prompt'), d ? d.name : '');
  if (name == null) return;
  const nm = name.trim();
  if (!nm) return;
  const r = await api('/api/device/rename', { method: 'POST', body: JSON.stringify({ id, name: nm }), headers: { 'Content-Type': 'application/json' } });
  if (r.ok) fetchDevices();
  else alert((await r.json()).reason || 'failed');
}

async function deleteDevice(id) {
  const d = devices.find(x => x.id === id);
  if (!confirm(t('confirm_delete', d ? (d.name || d.id.slice(0, 8)) : id))) return;
  const r = await api('/api/device/delete', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
  if (r.ok) { if (id === currentDeviceId) currentDeviceId = ''; fetchDevices(); }
  else alert((await r.json()).reason || 'failed');
}

$('#deviceSelect').onchange = e => selectDevice(e.target.value);

function renderStatus() {
  const d = devices.find(x => x.id === currentDeviceId);
  const el = $('#devStatus');
  if (!d) { el.className = 'badge rounded-pill text-bg-secondary'; el.textContent = t('status_none'); return; }
  el.className = 'badge rounded-pill ' + (d.online ? 'text-bg-success' : 'text-bg-secondary');
  el.textContent = (d.name || d.id.slice(0, 8)) + ' · ' + (d.online ? t('status_online') : t('status_offline'));
}

// ---------- 服务器信息（CA 指纹等） ----------
async function loadServerInfo() {
  try {
    const r = await api('/api/server-info');
    if (!r.ok) return;
    const j = await r.json();
    $('#srvAddr').textContent = location.host;
    $('#caFp').textContent = j.fingerprint || '-';
  } catch (_) {}
}

// ---------- 实时画面 WebSocket ----------
function wsURL() {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  return proto + '//' + location.host + '/ws?' + tokenQuery();
}
function connectWS() {
  ws = new WebSocket(wsURL());
  ws.onopen = () => { state.online = true; renderStatus(); if (state.livePlaying) sendScreen('start'); };
  ws.onmessage = e => {
    let m; try { m = JSON.parse(e.data); } catch (_) { return; }
    if (m.type === 'state') { tv = m; renderPushes(); }
    else if (m.type === 'screen_frame') onScreenFrame(m.data);
    else if (m.type === 'screen_config') onScreenConfig(m.data);
  };
  ws.onclose = () => { state.online = false; renderStatus(); setTimeout(connectWS, 1500); };
  ws.onerror = () => { try { ws.close(); } catch (_) {} };
}
if (ws === null) connectWS(); // connectWS 内部 onclose 会重连

function sendScreen(op) { try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'screen', op, fps: state.liveFps })); } catch (_) {} }
function sendTouch(obj) { try { ws && ws.readyState === 1 && ws.send(JSON.stringify(Object.assign({ type: 'touch' }, obj))); } catch (_) {} }

// ---------- 视频解码（WebCodecs H.264 + JPEG 兼容回退） ----------
const liveCanvas = $('#liveCanvas');
const liveImg = $('#liveImg');
const liveCtx = liveCanvas.getContext('2d');
const placeholder = $('#livePlaceholder');
const hasWebCodecs = ('VideoDecoder' in window);
let vdec = null, vConfigured = false, vTs = 0, lastKFReq = 0;

function initDecoder() {
  if (vdec || !hasWebCodecs) return;
  vdec = new VideoDecoder({
    output: (frame) => {
      try {
        if (liveCanvas.width !== frame.displayWidth || liveCanvas.height !== frame.displayHeight) {
          liveCanvas.width = frame.displayWidth; liveCanvas.height = frame.displayHeight;
        }
        liveCtx.drawImage(frame, 0, 0);
        showSurface();
      } finally { frame.close(); }
    },
    error: () => { vConfigured = false; reqKeyframe(); try { vdec.reset(); } catch (_) {} },
  });
}
function reqKeyframe() {
  const now = performance.now();
  if (now - lastKFReq < 500) return;
  lastKFReq = now; sendScreenRaw('keyframe');
}
function sendScreenRaw(op) { try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'screen', op })); } catch (_) {} }
function showSurface() {
  liveCanvas.hidden = false; liveImg.hidden = true; placeholder.hidden = true;
}
function onScreenConfig(cfg) {
  if (!cfg || !cfg.codec || !hasWebCodecs) return;
  initDecoder();
  try { vdec.configure({ codec: cfg.codec, optimizeForLatency: true }); vConfigured = true; }
  catch (_) { vConfigured = false; }
}
function onScreenFrame(data) {
  if (!state.livePlaying || !data) return;
  state.liveFrames++;
  if (data.h264) {
    if (!hasWebCodecs || !vConfigured || !vdec) return;
    const bin = atob(data.h264);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    try { vdec.decode(new EncodedVideoChunk({ type: data.key ? 'key' : 'delta', timestamp: (vTs += 1000), data: bytes })); }
    catch (_) { reqKeyframe(); }
    if (state.liveFrames % 20 === 0) $('#liveInfo').textContent = t('live_frames', state.liveFrames);
    return;
  }
  if (data.jpegBase64) {
    liveImg.src = 'data:image/jpeg;base64,' + data.jpegBase64;
    liveImg.hidden = false; liveCanvas.hidden = true; placeholder.hidden = true;
    if (state.liveFrames % 10 === 0) $('#liveInfo').textContent = t('live_frames', state.liveFrames);
  }
}

// ---------- 实时控制按钮 / 帧率 ----------
function updateLiveToggle(on) {
  const b = $('#liveToggle');
  b.textContent = on ? t('live_stop') : t('live_start');
  b.classList.toggle('btn-danger', on);
  b.classList.toggle('btn-primary', !on);
}
function startLive() {
  if (!currentDeviceId) { alert(t('need_device')); return; }
  state.livePlaying = true; state.liveFrames = 0; vConfigured = false;
  try { vdec && vdec.reset(); } catch (_) {}
  placeholder.hidden = false; placeholder.textContent = t('live_loading');
  liveCanvas.hidden = true; liveImg.hidden = true;
  $('#liveInfo').textContent = '';
  sendScreen('start');
  clearTimeout(window.__nh);
  window.__nh = setTimeout(() => { if (state.livePlaying && state.liveFrames === 0) $('#liveInfo').textContent = t('live_noframes'); }, 8000);
  updateLiveToggle(true);
}
function stopLive() {
  state.livePlaying = false;
  sendScreen('stop');
  clearTimeout(window.__nh);
  liveCanvas.hidden = true; liveImg.hidden = true;
  placeholder.hidden = false; placeholder.textContent = t('live_placeholder');
  updateLiveToggle(false);
  $('#liveInfo').textContent = '';
}
$('#liveToggle').onclick = () => { state.livePlaying ? stopLive() : startLive(); };
$('#fpsGroup').querySelectorAll('button').forEach(b => {
  b.onclick = () => {
    state.liveFps = parseInt(b.dataset.fps, 10);
    $('#fpsGroup').querySelectorAll('button').forEach(x => x.classList.toggle('active', x === b));
    if (state.livePlaying) { stopLive(); setTimeout(startLive, 200); }
  };
});

// ---------- 画布坐标穿透：点按 / 滑动 / 长按 / 滚轮 ----------
function norm(clientX, clientY) {
  const rect = liveCanvas.getBoundingClientRect();
  const cw = liveCanvas.width || 1, ch = liveCanvas.height || 1;
  const scale = Math.min(rect.width / cw, rect.height / ch);
  const dispW = cw * scale, dispH = ch * scale;
  const offX = rect.left + (rect.width - dispW) / 2;
  const offY = rect.top + (rect.height - dispH) / 2;
  return {
    x: Math.min(1, Math.max(0, (clientX - offX) / dispW)),
    y: Math.min(1, Math.max(0, (clientY - offY) / dispH)),
  };
}
function ripple(clientX, clientY) {
  const stage = $('#liveStage'); const rect = stage.getBoundingClientRect();
  const el = document.createElement('div');
  el.className = 'ripple';
  el.style.left = (clientX - rect.left) + 'px';
  el.style.top = (clientY - rect.top) + 'px';
  stage.appendChild(el);
  setTimeout(() => el.remove(), 430);
}
(function setupTouch() {
  let ptr = null, longTimer = null;
  const cancelLong = () => { if (longTimer) { clearTimeout(longTimer); longTimer = null; } };
  liveCanvas.addEventListener('pointerdown', e => {
    if (!state.livePlaying) return;
    e.preventDefault(); ripple(e.clientX, e.clientY);
    const p = norm(e.clientX, e.clientY);
    ptr = { x0: p.x, y0: p.y, t0: performance.now(), moved: false, longFired: false };
    cancelLong();
    longTimer = setTimeout(() => { if (ptr && !ptr.moved) { ptr.longFired = true; sendTouch({ a: 'long', x: ptr.x0, y: ptr.y0 }); } }, 650);
    try { liveCanvas.setPointerCapture(e.pointerId); } catch (_) {}
  });
  liveCanvas.addEventListener('pointermove', e => {
    if (!ptr) return;
    const p = norm(e.clientX, e.clientY);
    if (Math.abs(p.x - ptr.x0) > 0.02 || Math.abs(p.y - ptr.y0) > 0.02) { ptr.moved = true; cancelLong(); }
  });
  const end = e => {
    if (!ptr) return;
    cancelLong();
    const p = norm(e.clientX, e.clientY);
    const dt = performance.now() - ptr.t0;
    if (!ptr.longFired) {
      if (!ptr.moved && dt < 350) sendTouch({ a: 'tap', x: ptr.x0, y: ptr.y0 });
      else if (ptr.moved) sendTouch({ a: 'swipe', x: ptr.x0, y: ptr.y0, x2: p.x, y2: p.y, ms: Math.min(600, Math.max(80, dt)) });
    }
    ptr = null;
  };
  liveCanvas.addEventListener('pointerup', end);
  liveCanvas.addEventListener('pointercancel', () => { cancelLong(); ptr = null; });
  liveCanvas.addEventListener('wheel', e => {
    if (!state.livePlaying) return;
    e.preventDefault();
    const p = norm(e.clientX, e.clientY);
    sendTouch({ a: 'scroll', x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });
})();

// ---------- 文件上传 ----------
const fileInput = $('#fileInput');
const queue = [];      // { id, file }
const progress = {};   // id -> percent
let current = null;    // { id, xhr }
const drop = $('#drop');

$('#chooseBtn').onclick = e => { e.stopPropagation(); fileInput.click(); };
drop.onclick = () => fileInput.click();
fileInput.onchange = () => { addFiles([...fileInput.files]); fileInput.value = ''; };

['dragenter', 'dragover'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.add('dragover'); }));
['dragleave', 'drop'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.remove('dragover'); }));
drop.addEventListener('drop', e => { if (e.dataTransfer?.files?.length) { showTab('upload'); addFiles([...e.dataTransfer.files]); } });

async function addFiles(files) {
  $('#upHint').textContent = '';
  if (!currentDeviceId) { $('#upHint').textContent = t('need_device'); return; }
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
async function retryPush(id) { const r = await api('/api/push/' + id + '/retry', { method: 'POST' }); if (r.ok) $('#upHint').textContent = t('re_push_ok'); }
function deletePush(id) { api('/api/push/' + id + '/delete', { method: 'POST' }).then(() => fetchDevices()); }
$('#clearPushes').onclick = () => { api('/api/pushes/clear', { method: 'POST' }); };

const STATUS_KEY = {
  PENDING: 'st_pending', CONFIRMING: 'st_pending', QUEUED: 'st_queued', UPLOADED: 'st_uploaded',
  UPLOADING: 'st_uploading', DOWNLOADING: 'st_downloading', DOWNLOADED: 'st_downloaded',
  INSTALLING: 'st_installing', INSTALLED: 'st_installed', FAILED: 'st_failed', CANCELED: 'st_canceled',
};

function renderPushes() {
  const list = $('#pushList');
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
async function pushAction(id, action) { await api('/api/push/' + id + '/' + action, { method: 'POST' }); }

// ---------- 工具 ----------
function esc(s) { return String(s == null ? '' : s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])); }
function fmtTime(ts) {
  if (!ts) return '-';
  const d = new Date(ts), now = new Date();
  const pad = n => String(n).padStart(2, '0');
  const days = Math.floor((new Date(now.toDateString()) - new Date(d.toDateString())) / 86400000);
  if (days === 0) return pad(d.getHours()) + ':' + pad(d.getMinutes());
  if (days === 1) return t('yesterday');
  return pad(d.getMonth() + 1) + '-' + pad(d.getDate());
}

// ---------- 启动 ----------
applyI18n();
renderStatus();
fetchDevices();
setInterval(fetchDevices, 5000);
loadServerInfo();
