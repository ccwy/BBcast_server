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
    tab_live: '实时画面', tab_upload: '文件上传', tab_devices: '设备管理', tab_location: '定位管理',
    nav_back: '返回', nav_home: '主页', nav_recents: '最近任务',
    live_start: '开启实时画面', live_stop: '停止实时画面',
    live_placeholder: '点击“开启实时画面”开始', live_loading: '加载中…', live_connecting: '连接中…（正在请求关键帧）',
    live_note: '在画面上点按/滑动/长按即可远程操作设备（坐标定位穿透）。实时画面通过设备持续截屏实现，帧率越高越流畅但越耗电。',
    live_noframes: '未收到画面：请先在设备上开启屏幕共享授权',
    live_frames: '已接收 {0} 帧', live_frames_dec: '已接收 {0} 帧 / 解码 {1} / 解码错误 {2}',
    live_unsupported: '当前浏览器不支持 H.264 解码（WebCodecs），请改用最新版 Chrome / Edge', fps: '帧率', need_device: '请先选择一台在线设备',
    live_need_screen: '设备未授权屏幕采集，无法开启实时画面。\n请在设备客户端点击「屏幕采集」完成授权后再试。',
    live_need_a11y: '设备未开启无障碍服务，无法远程操作。\n请在设备客户端开启「无障碍」后再试。',
    live_need_a11y_hint: '设备未开启无障碍：远程触控与导航键不可用',
    xport: '传输通道', xport_idle: '未连接', xport_trying: 'RTC 协商中…', xport_rtc: 'RTC 直连 (P2P)', xport_ws: 'WS 中继', xport_fallback: 'RTC 不可用，已回退 WS', xport_detail: '通道详情',
    cur_fps: '当前帧率', diag_log: '诊断日志', client_perms: '客户端权限', dev_ops: '设备操作', perm_granted: '已授权', perm_denied: '未授权', no_perm_data: '暂无权限数据（等待客户端上报）', op_camera: '拍照', op_sms: '短信', op_calls: '通话记录', op_contacts: '通讯录', op_files: '文件', op_running: '执行中…', op_req_fail: '失败：', op_empty: '无数据',
    remote_input: '输入', remote_input_ph: '先点按画面里的输入框，再在这里输入文字…',
    remote_send: '发送', remote_close: '收起', remote_sent: '已发送',
    remote_empty: '请输入内容', remote_fail: '发送失败：{0}',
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
    tab_live: 'Live', tab_upload: 'Upload', tab_devices: 'Devices', tab_location: 'Location',
    nav_back: 'Back', nav_home: 'Home', nav_recents: 'Recents',
    live_start: 'Start live', live_stop: 'Stop live',
    live_placeholder: 'Click “Start live” to begin', live_loading: 'Loading…', live_connecting: 'Connecting… (requesting keyframe)',
    live_note: 'Tap / swipe / long-press on the video to control the device (coordinate pass-through). Live view is continuous screen capture; higher FPS is smoother but uses more power.',
    live_noframes: 'No frames: please enable screen sharing on the device first',
    live_frames: '{0} frames received', live_frames_dec: '{0} frames / {1} decoded / {2} decode errors',
    live_unsupported: 'This browser cannot decode H.264 (WebCodecs); please use the latest Chrome or Edge', fps: 'FPS', need_device: 'Select an online device first',
    live_need_screen: 'Screen capture is not authorized on the device, live view cannot start.\nTap “Screen capture” in the device app to authorize it, then retry.',
    live_need_a11y: 'Accessibility service is off on the device, remote control is unavailable.\nEnable “Accessibility” in the device app, then retry.',
    live_need_a11y_hint: 'Accessibility off: remote touch and navigation keys are unavailable',
    xport: 'Transport', xport_idle: 'Idle', xport_trying: 'RTC negotiating…', xport_rtc: 'RTC (P2P direct)', xport_ws: 'WS relay', xport_fallback: 'RTC unavailable, fell back to WS', xport_detail: 'Channel detail',
    cur_fps: 'FPS', diag_log: 'Diagnostics', client_perms: 'Client permissions', dev_ops: 'Device ops', perm_granted: 'Granted', perm_denied: 'Denied', no_perm_data: 'No permission data (waiting for client)', op_camera: 'Photo', op_sms: 'SMS', op_calls: 'Call log', op_contacts: 'Contacts', op_files: 'Files', op_running: 'Running…', op_req_fail: 'Failed: ', op_empty: 'No data',
    remote_input: 'Type', remote_input_ph: 'Tap the input field on the screen, then type here…',
    remote_send: 'Send', remote_close: 'Hide', remote_sent: 'Sent',
    remote_empty: 'Type something first', remote_fail: 'Send failed: {0}',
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
  document.querySelectorAll('[data-i18n-ph]').forEach(el => { el.placeholder = t(el.dataset.i18nPh); });
  document.getElementById('langBtn').textContent = lang === 'zh' ? 'EN' : '中文';
}

// ---------- 全局状态 ----------
const $ = s => document.querySelector(s);
let devices = [];
let currentDeviceId = '';
let ws = null;
let tv = null;
const state = { livePlaying: false, liveFps: 24, liveFrames: 0, liveShown: 0, online: false, transport: 'idle', transportDetail: '' };

// ---------- 标签页 ----------
function showTab(name) {
  document.querySelectorAll('[data-tab]').forEach(b => b.classList.toggle('active', b.dataset.tab === name));
  for (const id of ['live', 'upload', 'devices', 'location']) {
    const el = document.getElementById('tab-' + id);
    if (el) el.hidden = (id !== name);
  }
  if (name !== 'live' && state.livePlaying) stopLive();
  if (name !== 'live' && window.__audioOn) { try { audioStop(); } catch (_) {} }
  if (name === 'location') initLocationTab();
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
    if (data.fingerprint) {
      $('#srvAddr').textContent = location.host;
      $('#caFp').textContent = data.fingerprint;
    }
    // 当前设备不存在或已离线、而列表里有在线设备时，自动切到在线设备并同步给服务端（否则 WS 会一直绑在离线设备上）
    const cur = devices.find(d => d.id === currentDeviceId);
    if (!cur || (!cur.online && devices.some(d => d.online))) {
      const next = ((devices.find(d => d.online)) || devices[0] || {}).id || '';
      if (next !== currentDeviceId) {
        currentDeviceId = next;
        if (next) {
          try {
            await api('/api/select-device', { method: 'POST', body: JSON.stringify({ id: next }), headers: { 'Content-Type': 'application/json' } });
            if (ws) { try { ws.close(); } catch (_) {} }
          } catch (_) { /* 下次轮询再同步 */ }
        }
      }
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
  tv = null; // 清掉上一台设备的状态，避免权限闸门沿用旧设备的 perms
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

// ---------- 实时画面 WebSocket ----------
function wsURL() {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  return proto + '//' + location.host + '/ws?' + tokenQuery();
}
function connectWS() {
  ws = new WebSocket(wsURL());
  ws.binaryType = 'arraybuffer'; // 二进制媒体帧(H.264)以 ArrayBuffer 到达，避免 Blob 解包
  ws.onopen = () => { state.online = true; renderStatus(); try { ws.send(JSON.stringify({ type: 'rtc', data: { kind: 'hello' } })); } catch (_) {} if (state.livePlaying) sendScreen('start'); }; /* send hello on open */
  ws.onmessage = e => {
    const d = e.data;
    if (d instanceof ArrayBuffer) { onScreenBinary(new Uint8Array(d)); return; } // 二进制视频帧
    let m; try { m = JSON.parse(d); } catch (_) { return; }
    if (m.type === 'state') { tv = m; renderPushes(); renderPerms(m); renderDevStatus(m); renderDiag(m); setVolumeFromState(m.volume); }
    else if (m.type === 'screen_frame') onScreenFrame(m.data);
    else if (m.type === 'screen_config') onScreenConfig(m.data);
    else if (m.type === 'audio') onAudioFrame(m.data);
    else if (m.type === 'location') onLocationFrame(m.data);
    else if (m.type === 'rtc') onRtc(m.data);
    else if (m.type === 'screen_resync') onScreenResync();
  };
  ws.onclose = () => { state.online = false; renderStatus(); setTimeout(connectWS, 1500); };
  ws.onerror = () => { try { ws.close(); } catch (_) {} };
}
if (ws === null) connectWS(); // connectWS 内部 onclose 会重连

function sendScreen(op) { try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'screen', op, fps: state.liveFps })); } catch (_) {} }
/**
 * 设备权限闸门：读设备 state 里上报的 perms（id 见客户端 Perms.list）。
 * 返回 true/false；设备尚未上报该权限（旧版客户端）时返回 null，按“未知”放行，
 * 由设备端执行失败再回显原因，避免误拦。
 */
function permOk(id) {
  const arr = (tv && tv.perms) || null;
  if (!arr) return null;
  const p = arr.find(x => x.id === id);
  return p ? !!p.granted : null;
}
/** 画布触控/滑动的拒绝提示：非模态，避免拖拽时 alert 连弹 */
function denyTouchHint() {
  const el = $('#liveInfo');
  if (el) el.textContent = t('live_need_a11y_hint');
}
function sendTouch(obj) {
  if (permOk('accessibility') === false) { denyTouchHint(); return; }
  try { ws && ws.readyState === 1 && ws.send(JSON.stringify(Object.assign({ type: 'touch' }, obj))); } catch (_) {}
}

// ---------- 视频解码（WebCodecs H.264 + JPEG 兼容回退） ----------
const liveCanvas = $('#liveCanvas');
const liveImg = $('#liveImg');
const liveCtx = liveCanvas.getContext('2d');
const placeholder = $('#livePlaceholder');
const hasWebCodecs = ('VideoDecoder' in window);
let vdec = null, vConfigured = false, vTs = 0, lastKFReq = 0, vDecoded = 0, vErrors = 0, vCodec = null, vNeedKey = true;

function initDecoder() {
  if (vdec || !hasWebCodecs) return;
  vdec = new VideoDecoder({
    output: (frame) => {
      try {
        if (liveCanvas.width !== frame.displayWidth || liveCanvas.height !== frame.displayHeight) {
          liveCanvas.width = frame.displayWidth; liveCanvas.height = frame.displayHeight;
        }
        liveCtx.drawImage(frame, 0, 0);
        vDecoded++;
        state.liveShown++;
        window.__hadFrame = true;
        if (window.__waitingFirstFrame) { window.__waitingFirstFrame = false; var _li = document.getElementById('liveInfo'); if (_li) _li.textContent = ''; }
        showSurface();
      } finally { frame.close(); }
    },
    error: () => { vErrors++; vConfigured = false; vNeedKey = true; reqKeyframe(); try { vdec.reset(); } catch (_) {} },
  });
}
function reqKeyframe() {
  const now = performance.now();
  if (now - lastKFReq < 500) return;
  lastKFReq = now; sendScreenRaw('keyframe');
}
// 重开时立即连发关键帧请求，覆盖 durationMs（默认 2s≈2 个 GOP），催促设备尽快出 IDR
function burstKeyframes(durationMs) {
  clearInterval(window.__kfBurst);
  var end = Date.now() + (durationMs || 2000);
  try { sendScreenRaw('keyframe'); } catch (_) {}
  window.__kfBurst = setInterval(function () {
    if (!state.livePlaying || Date.now() > end) { clearInterval(window.__kfBurst); window.__kfBurst = null; return; }
    try { sendScreenRaw('keyframe'); } catch (_) {}
  }, 300);
}
function sendScreenRaw(op) { try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'screen', op })); } catch (_) {} }
function showSurface() {
  liveCanvas.hidden = false; liveImg.hidden = true; placeholder.hidden = true;
}
function onScreenConfig(cfg) {
  if (!cfg || !cfg.codec) return;
  if (!hasWebCodecs) { $('#liveInfo').textContent = t('live_unsupported'); return; }
  // 已用同一编码配置过就跳过（设备每个关键帧都会带 config，避免重复 configure 反复重置解码器）
  if (vConfigured && cfg.codec === vCodec) return;
  initDecoder();
  // 同步 configure：避免异步 isConfigSupported 期间到达的首个关键帧被丢弃
  try { vdec.configure({ codec: cfg.codec, optimizeForLatency: true }); vConfigured = true; vCodec = cfg.codec; }
  catch (_) { vConfigured = false; vCodec = null; }
  // 后台再确认是否真的支持，不支持才提示（不阻塞首帧解码）
  if (window.VideoDecoder && VideoDecoder.isConfigSupported) {
    VideoDecoder.isConfigSupported({ codec: cfg.codec, optimizeForLatency: true }).then(function (r) {
      if (!r.supported) $('#liveInfo').textContent = t('live_unsupported');
    }).catch(function () {});
  }
}
function noteFrame() {
  state.liveFrames++;
  if (state.transport !== 'rtc') {
    var k = (state.transport === 'trying') ? 'trying' : 'ws';
    setTransport(k, (state.transport === 'trying' ? 'WS 已就绪，等待 RTC 直连… · ' : 'WS 中继 · ') + '已收 ' + state.liveFrames + ' 帧');
  }
}
// 直接把 H.264 Annex-B 字节送进 WebCodecs 解码（二进制路径省去 base64 解码）
function decodeH264(bytes, key) {
  if (!hasWebCodecs) return;
  if (!vConfigured || !vdec) { reqKeyframe(); return; }
  // 重同步中：上游丢过帧（发送端/服务端缓冲满），delta 引用已断裂 → 跳过，等关键帧再恢复
  if (!key && vNeedKey) { reqKeyframe(); return; }
  if (key) vNeedKey = false;
  try { vdec.decode(new EncodedVideoChunk({ type: key ? 'key' : 'delta', timestamp: (vTs += 1000), data: bytes })); }
  catch (_) { vNeedKey = true; reqKeyframe(); }
  if (state.liveFrames % 20 === 0) $('#liveInfo').textContent = t('live_frames_dec', state.liveFrames, vDecoded, vErrors);
}
// 服务端缓冲满丢弃视频帧（参考链断裂）→ 进入重同步：跳过 delta，请求并等待下一个关键帧
function onScreenResync() {
  vNeedKey = true;
  reqKeyframe();
  $('#liveInfo').textContent = '画面丢帧，等待关键帧重同步…';
}
// 二进制媒体帧：byte0=kind(1=视频帧), byte1=flags(bit0=关键帧), 其余为 H.264 Annex-B 负载
function onScreenBinary(u8) {
  if (!state.livePlaying || !u8 || u8.length < 2) return;
  const kind = u8[0];
  if (kind === 1) {
    noteFrame();
    const key = (u8[1] & 1) !== 0;
    decodeH264(u8.subarray(2), key);
  }
}
function onScreenFrame(data) {
  if (!state.livePlaying || !data) return;
  noteFrame();
  if (data.h264) {
    // 兼容旧文本 base64 路径（未升级的发送端）
    if (!hasWebCodecs) return;
    const bin = atob(data.h264);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    decodeH264(bytes, !!data.key);
    return;
  }
  if (data.jpegBase64) {
    liveImg.src = 'data:image/jpeg;base64,' + data.jpegBase64;
    liveImg.hidden = false; liveCanvas.hidden = true; placeholder.hidden = true;
    state.liveShown++;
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
  // 采集权限闸门：设备未授权屏幕采集时直接阻止，避免开了画面却一直黑屏
  if (permOk('screen') === false) { alert(t('live_need_screen')); return; }
  state.livePlaying = true; state.liveFrames = 0; state.liveShown = 0; vConfigured = false; vDecoded = 0; vErrors = 0; vCodec = null;
  window.__waitingFirstFrame = true;
  setTransport('idle', '');
  startFpsTimer();
  try { vdec && vdec.reset(); } catch (_) {}
  // 体验：重开时若之前有画面，先显示上一帧并标“连接中”；否则显示占位“连接中”，避免长时间黑屏
  liveImg.hidden = true;
  if (window.__hadFrame) { liveCanvas.hidden = false; placeholder.hidden = true; }
  else { placeholder.hidden = false; placeholder.textContent = t('live_connecting'); }
  $('#liveInfo').textContent = hasWebCodecs ? t('live_connecting') : t('live_unsupported');
  startWebRtc();
  sendScreen('start');
  // 立即主动连发关键帧请求，覆盖 ~2 秒（约 2 个 GOP），催促设备尽快出 IDR
  burstKeyframes(2000);
  clearTimeout(window.__nh);
  window.__nh = setTimeout(() => { if (state.livePlaying && state.liveFrames === 0) $('#liveInfo').textContent = t('live_noframes'); }, 8000);
  updateLiveToggle(true);
  var _vse = document.getElementById('volumeSlider'); if (_vse) _vse.disabled = false;
}
function stopLive() {
  state.livePlaying = false;
  // 关闭实时画面时，麦克风/内置声音一并停止（音频仅在实时画面期间采集）
  if (audioOn) { try { audioStop(); } catch (_) {} }
  sendScreen('stop');
  stopWebRtc();
  clearTimeout(window.__nh);
  clearInterval(window.__kfBurst); window.__kfBurst = null;
  liveCanvas.hidden = true; liveImg.hidden = true;
  placeholder.hidden = false; placeholder.textContent = t('live_placeholder');
  updateLiveToggle(false);
  var _vsd = document.getElementById('volumeSlider'); if (_vsd) _vsd.disabled = true;
  _vsd = null;
  $('#liveInfo').textContent = '';
  setTransport('idle', '');
  stopFpsTimer();
}
$('#liveToggle').onclick = () => { state.livePlaying ? stopLive() : startLive(); };
$('#fpsGroup').querySelectorAll('button').forEach(b => {
  b.onclick = () => {
    state.liveFps = parseInt(b.dataset.fps, 10);
    $('#fpsGroup').querySelectorAll('button').forEach(x => x.classList.toggle('active', x === b));
    // 运行时重配帧率，不重启采集（设备端热更新目标 fps）
    if (state.livePlaying) sendScreen('fps');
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

// ---------- 远程填字：按钮展开输入框，发送到设备当前焦点输入框 ----------
// 需先在画面上点一下目标输入框（坐标穿透把焦点给控件），设备端用无障碍直接写文本。
const remotePanel = $('#inputPanel');
const remoteText = $('#remoteText');
const remoteHint = $('#remoteTextHint');
$('#remoteInputToggle').onclick = () => {
  remotePanel.hidden = !remotePanel.hidden;
  if (!remotePanel.hidden) remoteText.focus();
};
$('#remoteTextClose').onclick = () => { remotePanel.hidden = true; };
async function sendRemoteText() {
  const value = remoteText.value;
  if (!value) { remoteHint.textContent = t('remote_empty'); return; }
  if (!currentDeviceId) { remoteHint.textContent = t('need_device'); return; }
  try {
    const r = await api('/api/text', { method: 'POST', body: value });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) {
      remoteHint.textContent = t('remote_fail', j.reason || j.result || ('HTTP ' + r.status));
      return;
    }
    remoteText.value = '';
    remoteHint.textContent = t('remote_sent');
    setTimeout(() => { if (remoteHint.textContent === t('remote_sent')) remoteHint.textContent = ''; }, 2000);
  } catch (e) {
    remoteHint.textContent = t('remote_fail', e.message);
  }
}
$('#remoteTextSend').onclick = sendRemoteText;
remoteText.addEventListener('keydown', e => {
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); sendRemoteText(); }
});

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

// ================= 安卓三键（返回/主页/最近任务） =================
document.querySelectorAll('#navBtns [data-key]').forEach(b => {
  b.onclick = () => {
    if (!currentDeviceId) { alert(t('need_device')); return; }
    // 导航键（返回/主页/最近任务等）在设备端依赖无障碍服务注入
    if (permOk('accessibility') === false) { alert(t('live_need_a11y')); return; }
    if (ws && ws.readyState === 1) {
      try {
        ws.send(JSON.stringify({ type: 'key', key: b.dataset.key }));
        appendDiag('[按键] ' + b.dataset.key + ' 已发送');
      } catch (e) {
        appendDiag('[按键] ' + b.dataset.key + ' 发送失败：' + (e && e.message ? e.message : '未知错误'));
      }
    } else {
      appendDiag('[按键] ' + b.dataset.key + ' 未发送：实时通道未连接');
    }
    b.classList.add('active'); setTimeout(() => b.classList.remove('active'), 150);
  };
});

// ================= 音频：内置 / 麦克风（服务端控制 + WebAudio 播放） =================
let audioOn = false, audioCtx = null, audioNext = 0;
function ensureAudio() {
  if (!audioCtx) { const AC = window.AudioContext || window.webkitAudioContext; if (AC) audioCtx = new AC(); }
  if (audioCtx && audioCtx.state === 'suspended') audioCtx.resume();
  return audioCtx;
}
function setAudioUI() {
  const b = $('#audioToggle'); if (!b) return;
  b.textContent = audioOn ? '声音：开' : '声音：关';
  b.classList.toggle('btn-success', audioOn); b.classList.toggle('btn-outline-secondary', !audioOn);
  window.__audioOn = audioOn;
}
function setAudioHint(msg) { const h = $('#audioHint'); if (h) h.textContent = msg || ''; }
function audioReasonText(src, reason) {
  if (reason === 'no_projection') return src === 'internal' ? '内置声音需先开启“实时画面/屏幕共享”' : '未拿到屏幕共享投影';
  if (reason === 'sdk_too_low') return '系统版本过低（内置声音需 Android 10+）';
  if (reason === 'record_init_failed') return '采集初始化失败（检查麦克风权限/设备是否支持）';
  if (reason === 'record_not_initialized') return '采集器初始化未就绪';
  if (reason === 'record_start_failed') return '采集启动失败（可能无麦克风权限）';
  if (reason === 'device offline') return '设备离线';
  return reason ? ('开启失败：' + reason) : '开启失败';
}
async function audioStart() {
  if (!state.livePlaying) { audioOn = false; setAudioUI(); setAudioHint('请先开启“实时画面”再开启声音'); appendDiag('[音频] 未开启：需要先开启实时画面'); return; }
  const source = ($('#audioSource') && $('#audioSource').value) || 'internal';
  setAudioHint('');
  try {
    const r = await api('/api/audio/start', { method: 'POST', body: JSON.stringify({ source }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(function () { return {}; });
    if (!r.ok) { audioOn = false; setAudioUI(); setAudioHint(j.reason || ('HTTP ' + r.status)); appendDiag('[音频] 开启失败：' + (j.reason || ('HTTP ' + r.status))); return; }
    if (j.started) { audioOn = true; setAudioHint(''); appendDiag('[音频] 已开启（来源：' + source + '）'); }
    else { audioOn = false; setAudioHint(audioReasonText(source, j.reason || '')); appendDiag('[音频] 开启失败：' + (j.reason || '未知原因')); }
    setAudioUI();
  } catch (e) { audioOn = false; setAudioUI(); setAudioHint('网络错误'); appendDiag('[音频] 开启失败：网络错误'); }
}
async function audioStop() {
  try { await api('/api/audio/stop', { method: 'POST' }); appendDiag('[音频] 已关闭'); } catch (e) { appendDiag('[音频] 关闭失败：' + (e && e.message ? e.message : '网络错误')); }
  audioOn = false; setAudioUI(); setAudioHint('');
}
(function initAudioUI() {
  const b = $('#audioToggle'), s = $('#audioSource');
  if (b) b.onclick = function () {
    if (!currentDeviceId) { alert(t('need_device')); return; }
    if (!audioOn) { ensureAudio(); audioStart(); } else { audioStop(); }
  };
  if (s) s.onchange = function () { if (audioOn) { audioStop(); setTimeout(audioStart, 300); } };
})();
function onAudioFrame(data) {
  if (!audioOn || !data || !data.pcm) return;
  const c = ensureAudio(); if (!c) return;
  let bytes;
  try { const bin = atob(data.pcm); bytes = new Uint8Array(bin.length); for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i); } catch (_) { return; }
  const pcm = new Int16Array(bytes.buffer, 0, Math.floor(bytes.length / 2));
  const sr = data.sr || 44100;
  const b = c.createBuffer(1, pcm.length, sr); const ch = b.getChannelData(0);
  for (let i = 0; i < pcm.length; i++) ch[i] = pcm[i] / 32768;
  const src = c.createBufferSource(); src.buffer = b; src.connect(c.destination);
  const now = c.currentTime; if (audioNext < now + 0.05 || audioNext > now + 0.35) audioNext = now + 0.05; // 低延迟：50ms 缓冲，积压>350ms 时重同步
  try { src.start(audioNext); } catch (_) {}
  audioNext += b.duration;
}

// ================= 定位管理（OSM / 高德 / 百度） =================
let mapProvider = localStorage.getItem('bbcast-map-provider') || 'osm';
let mapKey = localStorage.getItem('bbcast-map-key') || '';
let locList = [];
let lmap = null, lmarkers = {}, amap = null, amapMarkers = {}, bmap = null, bmapMarkers = {};
let locInited = false;

function initLocationTab() {
  if (locInited) { loadLocations(); try { lmap && lmap.invalidateSize(); } catch (_) {} return; }
  locInited = true;
  $('#mapProvider').value = mapProvider; $('#mapKey').value = mapKey;
  buildMap(); loadLocations();
}
function buildMap() {
  const el = $('#map');
  try { if (lmap) lmap.remove(); } catch (_) {}
  lmap = null; amap = null; bmap = null; lmarkers = {}; amapMarkers = {}; bmapMarkers = {};
  el.innerHTML = '';
  if (mapProvider === 'osm') {
    if (!window.L) { el.textContent = 'Leaflet 未加载'; return; }
    lmap = L.map(el).setView([34.5, 108.9], 4);
    L.tileLayer('https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png', { maxZoom: 19, attribution: '© OpenStreetMap' }).addTo(lmap);
    setTimeout(() => { try { lmap.invalidateSize(); } catch (_) {} }, 120);
  } else if (mapProvider === 'amap') {
    if (!mapKey) { el.innerHTML = '<div class="p-3 text-secondary small">高德地图：请填写 Web端 AK 后点“应用Key”。</div>'; return; }
    loadScript('https://webapi.amap.com/maps?v=2.0&key=' + encodeURIComponent(mapKey), () => {
      if (!window.AMap) { el.textContent = '高德地图加载失败（AK无效或网络）'; return; }
      amap = new AMap.Map(el, { zoom: 4, center: [108.9, 34.5] }); renderLocMarkers();
    });
  } else if (mapProvider === 'baidu') {
    if (!mapKey) { el.innerHTML = '<div class="p-3 text-secondary small">百度地图：请填写 Web端 AK 后点“应用Key”。</div>'; return; }
    window.__bmapInit = () => {
      if (!window.BMap) { el.textContent = '百度地图加载失败（AK无效或网络）'; return; }
      bmap = new BMap.Map(el); bmap.centerAndZoom(new BMap.Point(108.9, 34.5), 5); bmap.enableScrollWheelZoom(true); renderLocMarkers();
    };
    loadScript('https://api.map.baidu.com/api?v=3.0&type=webgl&ak=' + encodeURIComponent(mapKey) + '&callback=__bmapInit');
  }
}
function loadScript(src, cb) {
  const s = document.createElement('script'); s.src = src;
  s.onload = () => { try { cb && cb(); } catch (_) {} }; s.onerror = () => { try { cb && cb(); } catch (_) {} };
  document.head.appendChild(s);
}
$('#mapApply').onclick = () => {
  mapProvider = $('#mapProvider').value; mapKey = $('#mapKey').value.trim();
  localStorage.setItem('bbcast-map-provider', mapProvider); localStorage.setItem('bbcast-map-key', mapKey);
  buildMap(); renderLocMarkers();
};
$('#mapProvider').onchange = () => { $('#mapApply').click(); };
$('#locRefresh').onclick = loadLocations;
$('#locStart').onclick = () => { if (!currentDeviceId) { alert(t('need_device')); return; } try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'location', op: 'start' })); } catch (_) {} setTimeout(loadLocations, 800); };
$('#locStop').onclick = () => { if (!currentDeviceId) { alert(t('need_device')); return; } try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'location', op: 'stop' })); } catch (_) {} };

async function loadLocations() {
  try { const r = await api('/api/locations'); if (!r.ok) return; const d = await r.json(); locList = d.locations || []; renderLocTable(); renderLocMarkers(); } catch (_) {}
}
function onLocationFrame(data) {
  if (!data || !data.deviceId) return;
  const rec = { deviceId: data.deviceId, name: data.name, online: true, lat: data.lat, lng: data.lng, accuracy: data.accuracy, provider: data.provider, updatedAt: data.ts, hasLoc: true };
  const i = locList.findIndex(x => x.deviceId === data.deviceId);
  if (i >= 0) locList[i] = Object.assign(locList[i], rec); else locList.push(rec);
  renderLocTable(); renderLocMarkers();
}
function renderLocTable() {
  const tb = $('#locTbody'); if (!tb) return; tb.replaceChildren();
  if (!locList.length) { const tr = document.createElement('tr'); tr.innerHTML = '<td colspan="3" class="text-secondary">暂无设备</td>'; tb.appendChild(tr); return; }
  for (const d of locList) {
    const tr = document.createElement('tr');
    const status = d.online ? '<span class="badge text-bg-success">在线</span>' : '<span class="badge text-bg-secondary">离线</span>';
    const loc = (d.hasLoc && d.lat) ? (Number(d.lat).toFixed(5) + ', ' + Number(d.lng).toFixed(5) + (d.accuracy ? ' ±' + Math.round(d.accuracy) + 'm' : '')) : '—';
    tr.innerHTML = '<td>' + esc(d.name || (d.deviceId || '').slice(0, 8)) + '</td><td>' + status + '</td><td class="small">' + loc + '</td>';
    tb.appendChild(tr);
  }
}
function renderLocMarkers() { for (const d of locList) { if (d.hasLoc && d.lat) placeMarker(d); } }
function placeMarker(d) {
  const lat = Number(d.lat), lng = Number(d.lng);
  if (mapProvider === 'osm' && lmap && window.L) {
    if (lmarkers[d.deviceId]) lmarkers[d.deviceId].setLatLng([lat, lng]);
    else lmarkers[d.deviceId] = L.circleMarker([lat, lng], { radius: 8, color: '#2997ff', fillColor: '#2997ff', fillOpacity: .6 }).addTo(lmap).bindPopup(esc(d.name || d.deviceId));
    try { lmap.panTo([lat, lng]); } catch (_) {}
  } else if (mapProvider === 'amap' && amap && window.AMap) {
    if (amapMarkers[d.deviceId]) amapMarkers[d.deviceId].setPosition([lng, lat]);
    else { const mk = new AMap.Marker({ position: [lng, lat] }); amap.add(mk); amapMarkers[d.deviceId] = mk; }
    try { amap.setCenter([lng, lat]); } catch (_) {}
  } else if (mapProvider === 'baidu' && bmap && window.BMap) {
    const pt = new BMap.Point(lng, lat);
    if (bmapMarkers[d.deviceId]) bmapMarkers[d.deviceId].setPosition(pt);
    else { const mk = new BMap.Marker(pt); bmap.addOverlay(mk); bmapMarkers[d.deviceId] = mk; }
    try { bmap.panTo(pt); } catch (_) {}
  }
}

// ================= WebRTC（视频走 P2P/UDP；失败自动回退现有 WebCodecs/WS 链路） =================
let rtcPc = null;
const liveVideo = document.getElementById('liveVideo');

// ---------- 传输通道状态：优先 RTC，不可用自动回退 WS ----------
let __rtcStatsTimer = null, __rtcFallbackTimer = null;
function setTransport(kind, detail) {
  state.transport = kind; state.transportDetail = detail || '';
  const badge = document.getElementById('liveTransport');
  const d = document.getElementById('liveTransportDetail');
  if (badge) {
    const map = {
      idle: ['text-bg-secondary', t('xport_idle')],
      trying: ['text-bg-warning', t('xport_trying')],
      rtc: ['text-bg-success', t('xport_rtc')],
      ws: ['text-bg-primary', t('xport_ws')],
      fallback: ['text-bg-primary', t('xport_fallback')],
    };
    const m = map[kind] || map.idle;
    badge.className = 'badge rounded-pill ' + m[0];
    badge.textContent = m[1];
  }
  if (d) d.textContent = detail || '';
}
function startRtcFallbackTimer(ms) {
  clearTimeout(__rtcFallbackTimer);
  __rtcFallbackTimer = setTimeout(() => {
    if (state.transport === 'trying') {
      setTransport('fallback', 'RTC 协商超时（UDP 可能被网络/隧道阻断），已回退 WS 中继');
    }
  }, ms || 7000);
}
function pollRtcStats() {
  clearInterval(__rtcStatsTimer);
  __rtcStatsTimer = setInterval(async () => {
    if (state.transport !== 'rtc' || !rtcPc) return;
    try {
      const stats = await rtcPc.getStats();
      let inb = null;
      stats.forEach(r => { if (r.type === 'inbound-rtp' && (r.kind === 'video' || r.mediaType === 'video')) inb = r; });
      if (!inb) return;
      const w = inb.frameWidth || (liveVideo && liveVideo.videoWidth) || 0;
      const h = inb.frameHeight || (liveVideo && liveVideo.videoHeight) || 0;
      const fps = inb.framesPerSecond ? Math.round(inb.framesPerSecond) : '';
      const bytes = inb.bytesReceived || 0;
      setTransport('rtc', `编码 ${w}×${h}${fps ? ' @' + fps + 'fps' : ''} · 已收 ${(bytes / 1048576).toFixed(2)} MB · 直连 P2P`);
    } catch (_) {}
  }, 1500);
}

function startWebRtc() {
  setTransport('trying', '正在与设备协商 WebRTC（同时已启用 WS 兜底）…');
  startRtcFallbackTimer(7000);
  if (!window.RTCPeerConnection) { setTransport('fallback', '浏览器不支持 WebRTC，使用 WS 中继'); return; }
  try {
    if (rtcPc) { try { rtcPc.close(); } catch (_) {} rtcPc = null; }
    rtcPc = new RTCPeerConnection({ iceServers: [{ urls: 'stun:stun.l.google.com:19302' }] });
    rtcPc.onicecandidate = function (e) {
      if (e.candidate) { try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'rtc', data: { kind: 'ice', candidate: e.candidate } })); } catch (_) {} }
    };
    rtcPc.ontrack = function (e) {
      const stream = (e.streams && e.streams[0]) ? e.streams[0] : new MediaStream([e.track]);
      if (liveVideo) { liveVideo.srcObject = stream; try { liveVideo.play().catch(function () {}); } catch (_) {} }
    };
    rtcPc.onconnectionstatechange = function () {
      const s = rtcPc ? rtcPc.connectionState : 'closed';
      if (s === 'connected') {
        clearTimeout(__rtcFallbackTimer);
        if (liveVideo) liveVideo.hidden = false;
        if (liveCanvas) liveCanvas.hidden = true;
        if (liveImg) liveImg.hidden = true;
        if (placeholder) placeholder.hidden = true;
        setTransport('rtc', 'RTC 已连接（等待码率统计…）');
        pollRtcStats();
      } else if (s === 'failed' || s === 'disconnected' || s === 'closed') {
        clearInterval(__rtcStatsTimer);
        if (liveVideo) { liveVideo.hidden = true; try { liveVideo.srcObject = null; } catch (_) {} }
        if (state.transport === 'rtc') setTransport('fallback', 'RTC 已断开，自动回退 WS 中继');
        if (state.livePlaying) sendScreen('start');
      }
    };
    // 告知设备：本浏览器支持 WebRTC（设备据此发 offer / 走 RTC）
    try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'rtc', data: { kind: 'hello' } })); } catch (_) {}
  } catch (_) { rtcPc = null; setTransport('fallback', 'WebRTC 初始化失败，使用 WS 中继'); }
}
function stopWebRtc() {
  clearTimeout(__rtcFallbackTimer); clearInterval(__rtcStatsTimer);
  if (rtcPc) { try { rtcPc.close(); } catch (_) {} rtcPc = null; }
  if (liveVideo) { try { liveVideo.srcObject = null; } catch (_) {} liveVideo.hidden = true; }
  try { ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'rtc', data: { kind: 'bye' } })); } catch (_) {}
}
async function onRtc(data) {
  if (!data || !data.kind) return;
  if (data.kind === 'offer') {
    if (!window.RTCPeerConnection) return;
    if (!rtcPc) startWebRtc();
    try {
      await rtcPc.setRemoteDescription({ type: 'offer', sdp: data.sdp });
      const ans = await rtcPc.createAnswer();
      await rtcPc.setLocalDescription(ans);
      ws && ws.readyState === 1 && ws.send(JSON.stringify({ type: 'rtc', data: { kind: 'answer', sdp: rtcPc.localDescription.sdp } }));
    } catch (e) { try { console.warn('rtc offer failed', e); } catch (_) {} }
  } else if (data.kind === 'ice') {
    if (rtcPc && data.candidate) { try { await rtcPc.addIceCandidate(data.candidate); } catch (_) {} }
  }
}

// ================= 客户端权限 / 诊断日志 / 设备操作 =================
const PERM_CN = { camera:'相机', sms:'短信', call_log:'通话记录', contacts:'通讯录', storage:'文件存储', record_audio:'录音', accessibility:'无障碍', screen:'屏幕采集' };
// ---- 设备状态面板 i18n / 渲染 ----
Object.assign(I18N.zh, {
  dev_status: '设备状态', dev_wait: '暂无设备状态（等待客户端上报）', dv_cores: '核',
  dv_model: '型号', dv_os: '系统', dv_abi: '架构', dv_screen: '分辨率',
  dv_net: '网络', dv_carrier: '运营商', dv_wifi: 'WiFi', dv_phone: '手机号', dv_imei: 'IMEI', dv_traffic: '累计流量',
  dv_cpu: 'CPU', dv_mem: '内存', dv_storage: '存储',
  net_wifi: 'WiFi', net_cell: '移动网络', net_eth: '以太网', net_none: '未连接',
  dv_batt: '电量', dv_charging: '充电中', dv_uptime: '运行时长', dv_appver: 'App版本', dv_appcpu: 'App占用CPU', dv_appmem: 'App占用内存',
  dv_autostart: '开机自启',
});
Object.assign(I18N.en, {
  dev_status: 'Device status', dev_wait: 'No device status yet (waiting for client)', dv_cores: ' cores',
  dv_model: 'Model', dv_os: 'OS', dv_abi: 'ABI', dv_screen: 'Screen',
  dv_net: 'Network', dv_carrier: 'Carrier', dv_wifi: 'WiFi', dv_phone: 'Phone', dv_imei: 'IMEI', dv_traffic: 'Traffic',
  dv_cpu: 'CPU', dv_mem: 'Memory', dv_storage: 'Storage',
  net_wifi: 'WiFi', net_cell: 'Cellular', net_eth: 'Ethernet', net_none: 'Offline',
  dv_batt: 'Battery', dv_charging: 'Charging', dv_uptime: 'Uptime', dv_appver: 'App version', dv_appcpu: 'App CPU', dv_appmem: 'App memory',
  dv_autostart: 'Auto start',
});
function dvNet(code) {
  if (code === 'wifi') return t('net_wifi');
  if (code === 'cell') return t('net_cell');
  if (code === 'eth') return t('net_eth');
  return t('net_none');
}
// 开机自启开关：请求进行中用本地值覆盖，避免 2s 一次的状态刷新把它闪回旧值
let autoStartPending = null;
function autoStartRow(dev) {
  const row = document.createElement('div'); row.className = 'dev-line dev-switch';
  const k = document.createElement('span'); k.className = 'dev-k'; k.textContent = t('dv_autostart');
  const label = document.createElement('label'); label.className = 'form-check form-switch dev-switch-ctl';
  const input = document.createElement('input');
  input.type = 'checkbox'; input.className = 'form-check-input'; input.setAttribute('role', 'switch');
  const known = typeof dev.autoStart === 'boolean'; // 旧版本客户端不上报该字段：开关置灰
  input.checked = autoStartPending !== null ? autoStartPending : (known ? dev.autoStart : false);
  input.disabled = !known || autoStartPending !== null || !currentDeviceId;
  input.dataset.known = known ? '1' : '0';
  input.title = known ? '' : t('dev_wait');
  input.onchange = () => setAutoStart(input);
  label.appendChild(input); row.appendChild(k); row.appendChild(label);
  return row;
}
async function setAutoStart(input) {
  if (!currentDeviceId) return;
  const want = input.checked;
  autoStartPending = want;
  input.disabled = true;
  try {
    const r = await api('/api/device/op', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ op:'boot_autostart', args:{ on: want } }) });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status));
    const got = j.data && typeof j.data.autoStart === 'boolean' ? j.data.autoStart : want;
    autoStartPending = null;
    input.checked = got;
    appendDiag('[autostart] ' + (got ? 'on' : 'off'));
  } catch (e) {
    autoStartPending = null;
    input.checked = !want; // 失败回滚
    appendDiag('[autostart] 失败：' + e.message);
  } finally { input.disabled = input.dataset.known !== '1'; }
}
function renderDevStatus(tv) {
  const box = document.getElementById('liveDevStatus');
  if (!box) return;
  const d = (tv && tv.dev) || null;
  box.replaceChildren();
  if (!d) { const e = document.createElement('div'); e.className = 'text-secondary small'; e.textContent = t('dev_wait'); box.appendChild(e); return; }
  box.appendChild(autoStartRow(d));
  const rows = [];
  const add = (label, val, level) => { if (val === undefined || val === null || val === '') return; rows.push({ label, val: String(val), level }); };
  const pct = v => (typeof v === 'number' && v >= 0 && v <= 100) ? v : null;
  add(t('dv_model'), d.model);
  add(t('dv_os'), d.os);
  add(t('dv_abi'), (d.abi || '') + (d.cores ? (' · ' + d.cores + t('dv_cores')) : ''));
  add(t('dv_screen'), d.screen);
  add(t('dv_net'), dvNet(d.netType));
  add(t('dv_carrier'), d.carrier);
  add(t('dv_wifi'), d.wifi);
  add(t('dv_phone'), d.phone);
  add(t('dv_imei'), d.imei);
  if (d.rx || d.tx) add(t('dv_traffic'), '↑' + (d.tx || '-') + '  ↓' + (d.rx || '-'));
  add(t('dv_cpu'), (d.cpu != null ? d.cpu : 0) + '%', pct(d.cpu));
  add(t('dv_mem'), (d.memUsed || '-') + ' / ' + (d.memTotal || '-') + ' (' + (d.memPct || 0) + '%)', pct(d.memPct));
  add(t('dv_storage'), (d.stoUsed || '-') + ' / ' + (d.stoTotal || '-') + ' (' + (d.stoPct || 0) + '%)', pct(d.stoPct));
  add(t('dv_appcpu'), (d.appCpu != null ? d.appCpu : 0) + '%', pct(d.appCpu));
  add(t('dv_appmem'), d.appMem);
  add(t('dv_batt'), (d.battPct != null ? (d.battPct + '%') : '—') + (d.charging ? (' · ' + t('dv_charging')) : ''));
  add(t('dv_uptime'), d.uptime);
  add(t('dv_appver'), d.appVer);
  for (const r of rows) {
    const line = document.createElement('div'); line.className = 'dev-line';
    const k = document.createElement('span'); k.className = 'dev-k'; k.textContent = r.label;
    const v = document.createElement('span'); v.className = 'dev-v'; v.textContent = r.val;
    if (r.level != null) v.style.color = (r.level >= 85 ? '#FF6B6B' : (r.level >= 60 ? '#FF9F0A' : '#32D74B'));
    line.appendChild(k); line.appendChild(v); box.appendChild(line);
  }
}
const OP_DEFS = [
  { op:'camera_photo', key:'op_camera' },
  { op:'sms_list', key:'op_sms' },
  { op:'calls_list', key:'op_calls' },
  { op:'contacts_list', key:'op_contacts' },
  { op:'files_list', key:'op_files' },
];
function renderPerms(tv) {
  const box = document.getElementById('livePermList');
  if (!box) return;
  const perms = (tv && tv.perms) || [];
  box.replaceChildren();
  if (!perms.length) {
    const d = document.createElement('div'); d.className = 'text-secondary small'; d.textContent = t('no_perm_data'); box.appendChild(d); return;
  }
  for (const p of perms) {
    const row = document.createElement('div'); row.className = 'perm-line';
    row.style.color = p.granted ? '#32D74B' : '#FF6B6B';
    const name = p.name || PERM_CN[p.id] || p.id;
    row.textContent = name + '：' + (p.granted ? t('perm_granted') : t('perm_denied'));
    box.appendChild(row);
  }
}
let __diagSig = '';
// 前端本地诊断（音量/按键/音频等操作不产生设备日志，需要自己记），与设备日志合并显示。
// 之前 appendDiag 直接往同一个 DOM 里追加，下一次设备状态刷新会把整块 textContent 覆盖掉，
// 于是本地日志最多存活 2s —— 表现为“点了没日志”。
let __localLogs = [];
function renderDiag(tv) {
  const box = document.getElementById('liveDiagLog');
  if (!box) return;
  const logs = (tv && tv.logs) || [];
  const sig = logs.length + '|' + (logs[logs.length - 1] || '') + '|' + __localLogs.length;
  if (sig === __diagSig) return;
  __diagSig = sig;
  box.textContent = logs.slice(-120).concat(__localLogs).slice(-160).join('\n');
  box.scrollTop = box.scrollHeight;
}
function appendDiag(line) {
  const box = document.getElementById('liveDiagLog');
  if (!box) return;
  const d = new Date();
  const stamp = String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') + ':' + String(d.getSeconds()).padStart(2, '0');
  const text = stamp + ' ' + line;
  __localLogs.push(text);
  if (__localLogs.length > 40) __localLogs.splice(0, __localLogs.length - 40);
  box.textContent += (box.textContent ? '\n' : '') + text;
  box.scrollTop = box.scrollHeight;
}
function renderOps() {
  const box = document.getElementById('liveOps');
  if (!box) return;
  box.replaceChildren();
  for (const d of OP_DEFS) {
    const b = document.createElement('button');
    b.className = 'btn btn-sm btn-outline-light';
    b.textContent = t(d.key);
    b.onclick = () => doOp(d.op);
    box.appendChild(b);
  }
}
async function doOp(op) {
  const out = document.getElementById('liveOpsResult');
  if (!out) return;
  if (!currentDeviceId) { out.textContent = t('need_device'); return; }
  out.textContent = t('op_running');
  try {
    const r = await api('/api/device/op', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ op: op, args: {} }) });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) {
      const reason = j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status);
      out.textContent = t('op_req_fail') + reason;
      appendDiag('[op] ' + op + ' -> ' + reason);
      return;
    }
    renderOpResult(op, j.data || {});
    appendDiag('[op] ' + op + ' ok');
  } catch (e) { out.textContent = t('op_req_fail') + e.message; }
}
function renderOpResult(op, data) {
  const out = document.getElementById('liveOpsResult');
  if (!out) return;
  out.replaceChildren();
  data = data || {};
  if (op === 'camera_photo') {
    if (data.image) {
      const img = document.createElement('img'); img.className = 'ops-photo'; img.src = 'data:image/jpeg;base64,' + data.image; out.appendChild(img);
    } else out.textContent = t('op_empty');
    return;
  }
  const items = data.items || [];
  if (!items.length) { out.textContent = t('op_empty'); return; }
  const ul = document.createElement('ul'); ul.className = 'ops-items';
  for (const it of items.slice(0, 100)) {
    const li = document.createElement('li'); li.textContent = opFmt(op, it); ul.appendChild(li);
  }
  out.appendChild(ul);
}
function opFmt(op, it) {
  if (op === 'sms_list') return (it.address || '?') + '：' + (it.body || '');
  if (op === 'calls_list') return (it.number || '?') + ' 类型' + it.type + ' ' + it.duration + 's';
  if (op === 'contacts_list') return (it.name || '?') + ' ' + (it.number || '');
  if (op === 'files_list') return (it.dir ? '[目录] ' : '[文件] ') + (it.name || '') + (it.dir ? '' : '  ' + fmtSize(it.size));
  return JSON.stringify(it);
}
function fmtSize(n) { n = n || 0; if (n >= 1048576) return (n/1048576).toFixed(1)+'MB'; if (n >= 1024) return (n/1024).toFixed(0)+'KB'; return n+'B'; }
let __fpsLast = 0, __fpsTimer = null;
function startFpsTimer() {
  stopFpsTimer();
  __fpsLast = state.liveShown;
  __fpsTimer = setInterval(function () {
    const el = document.getElementById('liveFpsNow');
    const diff = state.liveShown - __fpsLast;
    __fpsLast = state.liveShown;
    if (el) el.textContent = state.livePlaying ? String(Math.max(0, diff)) : '0';
  }, 1000);
}
function stopFpsTimer() {
  if (__fpsTimer) { clearInterval(__fpsTimer); __fpsTimer = null; }
  const el = document.getElementById('liveFpsNow'); if (el) el.textContent = '0';
}
// 右侧权限区仅展示权限状态（不含设备操作）

// ================= 音量控制（开启实时画面时可用） =================
// 之前是纯 150ms 尾随防抖：连续拖动期间一个请求都不发，必须停手 150ms 才生效，
// 加上每次请求都要等服务端阻塞等设备 ack，体感就是“拖了没反应、松手才动”。
// 现在改为：首帧立即发送 + 120ms 合并 + 在途请求合并（保序不堆积）。
let __volTimer = null, __volSendAt = 0, __volInFlight = false, __volQueued = null, __volPendingUntil = 0, __volLogAt = 0;
function initVolumeUI() {
  const s = document.getElementById('volumeSlider');
  const lab = document.getElementById('volumeVal');
  if (!s) return;
  s.addEventListener('input', function () {
    const v = parseInt(s.value, 10);
    if (lab) lab.textContent = s.value;
    if (Date.now() - __volSendAt > 120 && !__volInFlight) { sendVolume(v); return; }
    __volQueued = v;
    clearTimeout(__volTimer);
    __volTimer = setTimeout(function () {
      __volTimer = null;
      const q = __volQueued; __volQueued = null;
      if (q != null) sendVolume(q);
    }, 120);
  });
}
async function sendVolume(percent) {
  if (!currentDeviceId) return;
  // 已有请求在途时只记录最新值，等它返回再发，避免并发 POST 乱序覆盖
  if (__volInFlight) { __volQueued = percent; return; }
  __volInFlight = true;
  __volSendAt = Date.now();
  // 发出后 1.5s 内忽略设备 2s 周期上报的旧音量，防止滑块被在途旧值弹回
  __volPendingUntil = Date.now() + 1500;
  try {
    const r = await api('/api/device/op', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ op: 'volume_set', args: { percent: percent } }) });
    const j = await r.json().catch(function () { return {}; });
    if (j && j.ok) {
      // 拖动时成功日志节流，避免刷屏；失败始终记录
      if (Date.now() - __volLogAt > 500) {
        __volLogAt = Date.now();
        const got = j.data && typeof j.data.volume === 'number' ? '（设备回报 ' + j.data.volume + '%）' : '';
        appendDiag('[音量] 已设为 ' + percent + '%' + got);
      }
    } else {
      appendDiag('[音量] 设置 ' + percent + '% 失败：' + ((j && j.reason) || ('HTTP ' + r.status)));
    }
  } catch (e) {
    appendDiag('[音量] 设置 ' + percent + '% 失败：' + (e && e.message ? e.message : '网络错误'));
  } finally {
    __volInFlight = false;
    const q = __volQueued; __volQueued = null;
    if (q != null) {
      if (Date.now() - __volSendAt > 120) {
        sendVolume(q);
      } else {
        __volQueued = q;
        clearTimeout(__volTimer);
        __volTimer = setTimeout(function () {
          __volTimer = null;
          const q2 = __volQueued; __volQueued = null;
          if (q2 != null) sendVolume(q2);
        }, 120);
      }
    }
  }
}
function setVolumeFromState(v) {
  const s = document.getElementById('volumeSlider'); const lab = document.getElementById('volumeVal');
  if (!s || __volInFlight || Date.now() < __volPendingUntil) return;
  if (typeof v === 'number' && !isNaN(v)) { s.value = v; if (lab) lab.textContent = v; }
}
if (document.readyState !== 'loading') initVolumeUI(); else document.addEventListener('DOMContentLoaded', initVolumeUI);
