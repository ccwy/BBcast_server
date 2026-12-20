// 录音页：设备端录音（停止后自动上传）、服务端录音、实时对话、客户端麦克风监听，以及录音文件管理。
import WaveSurfer from '../../lib/wavesurfer.esm.js';
import { $, fmtSpeed, createSpeedTracker } from '../core/dom.js';
import { downloadProgressText } from '../core/download.js';
import { api } from '../core/auth.js';
import { currentDeviceId, onDevicesChange, onDeviceChange, devState, fetchDevices, deviceNoticeKey } from '../core/devices.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { createSocket, onWake } from '../features/ws.js';
import { createAacDecoder } from '../features/aac.js';
import { resumeAudioContext, bindAudioUnlock, connectPlaybackSource, boostMediaElement, setCaptureAudioSession } from '../features/audiounlock.js';
import { friendlyError, permGranted } from '../core/remote.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;


mountNav('recordings');

const state = {
  talkOn: false, listenOn: false, deviceRecOn: false, serverRecOn: false, deviceRecStopping: false,
  ws: null, wsReady: false, audioCtx: null, micStream: null, micNode: null,
  items: [], deviceId: '', permDenied: false, permKnown: false, noticeText: '',
};
// 多浏览器共享：本页实例 ID。监听单向：A 开启后 B 打开页面直接同步
// 接收同一路麦克风，任一浏览器点结束=真停、全部同步结束。对讲多方：
// A 开启后 B 打开页面直接加入同一场对讲，A/B/设备互通，任一参与者
// 点结束全场结束。切设备/关页/WS 断只本地退出，不误停别人。
const viewerId = ((typeof crypto !== 'undefined' && crypto.randomUUID) ? crypto.randomUUID() : String(Date.now()) + Math.random()).slice(0, 64);
let recBusyCount = 0; // 本页操作进行中：share/state 轮询不覆盖本页正在操作的状态
let recOpSeq = 0; // 本页操作序号：轮询请求发出后本页又操作，丢弃该轮询结果
let talkJoined = false; // 本页是当前对讲参与者
let talkRemoteActive = false; // 服务端有对讲进行中（本页可能尚未加入）
let talkGen = 0; // 当前对讲代次：续租/结束带 gen，迟到指令不复活/不误停新一场
let talkJoining = false; // 自动加入对讲进行中，轮询不重复加入
let talkJoinFailedGen = 0; // 该代次自动加入失败/本地退出后不自动重加入，手动点对讲可重试
let talkRenewTimer = null;
let listenJoined = false; // 本页已登记为监听观看者（自己开启或接管加入）
let listenJoinPromise = null;
let listenRenewPromise = null; // 续租在途：主动停止前先等它落地，防 stop 后被续租 start 重启
let listenStopping = false; // 本页停监听/对讲进行中：期间不再发续租 start
let listenJoinRetryAt = 0;
let listenEpoch = 0;
let suppressedAudioGen = 0; // 本页主动停/录音保留的音频代次不自动接管，新代次（最新指令）跟随
let currentAudioGen = 0;
let lastRecResultSeq = null;
let knownRecResultSeq = 0; // 已知最高共享序号（广播唤醒帧/已应用快照）：慢响应快照序号更旧整份丢弃，不倒带按钮/消息
let knownRecSeqDevice = '';
let shareDeviceId = '';
let recDeviceGen = 0; // 设备代次：切设备递增，停止/启动在途的旧收尾凭此作废，不覆盖新设备
// 只比代次不比 deviceId：切设备处理本身会以新代次调用 stopTalk/stopListen
// 做本地清理（目标仍是旧设备），那轮收尾必须执行；用户在旧设备发起的
// 停止代次更旧，天然被判 stale。A->B->A 代次也不同，不会误认。
const recStale = gen => gen !== recDeviceGen;
function beginOp() { recBusyCount++; recOpSeq++; }
function endOp() { recBusyCount = Math.max(0, recBusyCount - 1); }
function beaconJSON(url, body) {
  try {
    navigator.sendBeacon(url, new Blob([JSON.stringify(body)], { type: 'application/json' }));
  } catch (_) {}
}

// 每个录音行一个波形播放器；列表重绘时销毁，避免残留 audio 元素和定时器。
let recQuery = '';
const recSelected = new Set();
const recRows = () => {
  let rows = recQuery ? state.items.filter(x => ((x.name||'') + ' ' + (x.deviceName||'')).toLowerCase().includes(recQuery)) : state.items;
  return rows.slice(0, parseInt(($('#recLimit')||{}).value || '50', 10));
};
function syncRecBatch() { const rows = recRows(); syncSelectAll($('#recSelectAll'), rows.length, rows.filter(x=>recSelected.has(x.id)).length); syncBatchBtn($('#recBatchDel'), recSelected.size); }
const players = new Map();
const blobCache = new Map();

// 与通讯录页同款：工具栏红色小字一条，只写 textContent 不变色。
function setMsg(text) {
  const el = $('#recMsg');
  if (el) el.textContent = text || '';
}

function setStatus(key) {
  const el = $('#recStatus');
  if (el) el.textContent = t(key);
}

// 按当前开启项刷新状态行（共享下可能多项并存，如监听中另一端开始服务端录音）
function syncStatus() {
  setStatus(state.talkOn ? 'rec_status_talk' : state.serverRecOn ? 'rec_status_server'
    : state.deviceRecOn ? 'rec_status_device' : state.listenOn ? 'rec_status_listen' : 'rec_idle');
}

function fmtSize(n) {
  if (!n) return '0 B';
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(1) + ' MB';
}

function fmtDuration(sec) {
  sec = Math.max(0, Math.round(sec || 0));
  const m = Math.floor(sec / 60), s = sec % 60;
  return m + ':' + String(s).padStart(2, '0');
}

function fmtTime(v) {
  if (!v) return '';
  try { return new Date(v).toLocaleString(); } catch (_) { return String(v); }
}

function needDevice() {
  const notice = deviceNoticeKey();
  if (!notice) return true;
  setMsg(t(notice));
  return false;
}

// 无设备 / 设备离线 / 无麦克风权限：与通讯录页一致，进页面直接在工具栏红色小字显示，
// 不等用户点了录音按钮才报错。操作中的临时消息不被常驻提示覆盖；
// 条件解除且当前显示的正是常驻提示时自动清除。
const currentDevice = () => devState.list.find(d => d.id === devState.currentId);
function renderNotice() {
  const dev = currentDevice();
  const anyOn = state.talkOn || state.listenOn || state.deviceRecOn || state.serverRecOn;
  let text = '';
  if (devState.loaded && (!devState.list.length || !dev)) text = t('err_no_device');
  else if (dev && !dev.online) text = t('err_device_offline');
  else if (state.permDenied && !anyOn) text = t('rec_perm_tip');
  const el = $('#recMsg');
  if (el && (text || el.textContent === state.noticeText)) setMsg(text);
  state.noticeText = text;
  syncMicButtons();
}

let permCheckBusy = false;
async function refreshPermTip() {
  if (permCheckBusy) return;
  permCheckBusy = true;
  try {
    const g = await permGranted('microphone');
    if (g !== null) { state.permKnown = true; state.permDenied = !g; }
    renderNotice();
  } finally { permCheckBusy = false; }
}

// 权限类错误记下状态，提示常驻到授权为止（与通讯录页一致）。
function showRecError(e) {
  const f = friendlyError(e);
  if (f === t('rec_perm_tip')) { state.permDenied = true; state.permKnown = true; }
  setMsg(f);
  state.noticeText = f === t('rec_perm_tip') ? f : state.noticeText;
}

async function readJSON(r) {
  const j = await r.json().catch(() => ({}));
  if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
  return j;
}

async function post(url, body) {
  return readJSON(await api(url, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}),
  }));
}

// 对讲开启/加入/续租/结束/退出：joinOnly 只加入已在进行的对讲，
// leaveOnly 只退出本人（关页/切设备），on=false 非 leaveOnly 全场结束。
// 409=加入/续租的那场已结束，错误带 status 供调用方同步停本地。
async function postShareTalk(on, deviceId, opts = {}) {
  const r = await api('/api/share/talk', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ viewerId, on, deviceId: deviceId || currentDeviceId(),
      joinOnly: !!opts.joinOnly, leaveOnly: !!opts.leaveOnly, gen: opts.gen || 0 }),
  });
  const j = await r.json().catch(() => ({}));
  if (!r.ok || j.ok === false) {
    const e = new Error(j.reason || ('HTTP ' + r.status));
    e.status = r.status;
    throw e;
  }
  return j;
}

// ---------- 录音列表 ----------
function badge(text, cls) {
  const s = document.createElement('span');
  s.className = 'badge ' + cls;
  s.textContent = text;
  return s;
}

function destroyPlayers() {
  for (const ws of players.values()) {
    try { ws.destroy(); } catch (_) {}
  }
  players.clear();
}

function itemFileName(it) {
  const base = String(it.name || it.id || 'recording').trim();
  const ext = String(it.ext || '').replace(/^\./, '');
  if (!ext) return base;
  return base.toLowerCase().endsWith('.' + ext.toLowerCase()) ? base : base + '.' + ext;
}

function renderList() {
  const tb = $('#recTbody');
  if (!tb) return;
  destroyPlayers();
  tb.textContent = '';
  const rows = recRows();
  $('#recEmpty').classList.toggle('d-none', rows.length > 0);
  rows.forEach((it, idx) => {
    const tr = document.createElement('tr');
    const chkTd = document.createElement('td');
    chkTd.appendChild(makeCheck(recSelected.has(it.id), on => { on ? recSelected.add(it.id) : recSelected.delete(it.id); syncRecBatch(); }));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const nameTd = document.createElement('td');
    const name = document.createElement('div');
    name.className = 'fw-semibold';
    name.textContent = it.name || it.id;
    nameTd.appendChild(name);

    // wavesurfer 容器：点击“播放”后按需拉取带鉴权的 blob，再交给播放器解码。
    const wave = document.createElement('div');
    wave.className = 'rec-wave';
    wave.style.width = '320px';
    wave.style.maxWidth = '100%';
    wave.style.height = '38px';
    nameTd.appendChild(wave);
    tr.appendChild(nameTd);

    const deviceTd = document.createElement('td');
    deviceTd.textContent = it.deviceName || (it.deviceId && it.deviceId !== 'unknown' ? it.deviceId.slice(0, 8) : t('media_device_unknown'));
    tr.appendChild(deviceTd);

    const storageTd = document.createElement('td');
    storageTd.appendChild(badge(t('rec_storage_server'), 'text-bg-success'));
    tr.appendChild(storageTd);

    const originTd = document.createElement('td');
    originTd.textContent = t('rec_origin_' + it.origin);
    tr.appendChild(originTd);

    const durTd = document.createElement('td');
    durTd.textContent = it.duration ? fmtDuration(it.duration) : '—';
    tr.appendChild(durTd);

    const sizeTd = document.createElement('td');
    sizeTd.textContent = fmtSize(it.size);
    tr.appendChild(sizeTd);

    const timeTd = document.createElement('td');
    timeTd.className = 'small text-secondary';
    timeTd.textContent = fmtTime(it.createdAt);
    tr.appendChild(timeTd);

    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    const play = document.createElement('button');
    play.className = 'btn btn-sm btn-outline-info me-1';
    play.textContent = t('rec_play');
    play.dataset.on = '';
    play.onclick = () => togglePlay(it, wave, play);
    const dl = document.createElement('button');
    dl.className = 'btn btn-sm btn-outline-secondary me-1';
    dl.textContent = t('rec_download');
    dl.onclick = () => downloadItem(it);
    const rn = document.createElement('button');
    rn.className = 'btn btn-sm btn-outline-secondary me-1';
    rn.textContent = t('rec_rename');
    rn.onclick = () => renameItem(it);
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('rec_delete');
    del.onclick = () => deleteItem(it);
    actTd.append(play, dl, rn, del);
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
  syncRecBatch();
}

async function loadList() {
  try {
    const r = await api('/api/recordings');
    const j = await readJSON(r);
    state.items = j.items || [];
    renderList();
  } catch (e) {
    setMsg(t('rec_load_fail', friendlyError(e)));
  }
}

// 流式拉取录音并计量：onProgress(loaded, total, speed) 供下载显示实时速度；
// 播放拉取不传回调、静默加载。结果仍进 blobCache 供播放/下载复用。
async function getBlob(it, onProgress) {
  if (blobCache.has(it.id)) return blobCache.get(it.id);
  const r = await api(it.url);
  if (!r.ok) throw new Error('HTTP ' + r.status);
  const total = Number(r.headers.get('Content-Length')) || it.size || 0;
  // iOS 14 无 fetch 流式 body（r.body/getReader 不可用）：整包 blob 回退，
  // 进度只能完成时报一次，不假装流式速度。
  if (!r.body || !r.body.getReader) {
    if (onProgress) onProgress(0, total, 0);
    const blob = await r.blob();
    if (!blob.size) throw new Error('empty recording');
    if (onProgress) onProgress(blob.size, total || blob.size, 0);
    blobCache.set(it.id, blob);
    return blob;
  }
  const reader = r.body.getReader();
  const tracker = createSpeedTracker();
  const parts = [];
  let received = 0;
  let lastUi = 0;
  if (onProgress) onProgress(0, total, 0);
  // 停滞衰减：同 streamDownload，定时以同一累计值采样让速度落到 0。
  const stallTimer = onProgress ? setInterval(() => {
    onProgress(received, total, tracker.sample(received));
  }, 500) : null;
  try {
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    parts.push(value);
    received += value.byteLength;
    const speed = tracker.sample(received);
    const now = performance.now();
    if (onProgress && (now - lastUi >= 200 || received >= total)) {
      lastUi = now;
      onProgress(received, total, speed);
    }
  }
  } finally { if (stallTimer) clearInterval(stallTimer); }
  const blob = new Blob(parts, { type: r.headers.get('Content-Type') || '' });
  if (!blob.size) throw new Error('empty recording');
  blobCache.set(it.id, blob);
  return blob;
}

// iOS 14.0-14.4 兼容：WaveSurfer 内部 loadBlob 用 blob.arrayBuffer()、
// 无前缀 AudioContext、Promise 版 decodeAudioData（均 14.5+），不能直接用。
// 先用 FileReader + webkitAudioContext 前缀 + 回调版 decodeAudioData 自己
// 解出波形 peaks，再 loadBlob(blob, peaks, duration) 让 WaveSurfer 跳过
// 内部解码；自解码/WaveSurfer 任一失败走原生 <audio> 播放，不依赖波形。
function blobArrayBuffer(blob) {
  return new Promise((resolve, reject) => {
    const fr = new FileReader();
    fr.onload = () => resolve(fr.result);
    fr.onerror = () => reject(fr.error || new Error('FileReader failed'));
    fr.readAsArrayBuffer(blob);
  });
}

async function decodePeaks(blob) {
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) throw new Error('AudioContext unsupported');
  const buf = await blobArrayBuffer(blob);
  const ctx = new AC();
  try {
    const audio = await new Promise((resolve, reject) => {
      // 回调版 decodeAudioData 全版本可用；现代浏览器同时返回 Promise，
      // 挂 catch 防回调已处理后 Promise rejection 变未捕获。
      const p = ctx.decodeAudioData(buf, resolve, reject);
      if (p && p.catch) p.catch(() => {});
    });
    const ch0 = audio.getChannelData(0);
    const ch1 = audio.numberOfChannels > 1 ? audio.getChannelData(1) : null;
    const buckets = Math.min(2000, Math.max(100, Math.floor(audio.duration * 50)));
    const peaks = new Float32Array(buckets);
    const per = Math.max(1, Math.floor(ch0.length / buckets));
    for (let i = 0; i < buckets; i++) {
      let max = 0;
      const start = i * per;
      const end = Math.min(ch0.length, start + per);
      for (let j = start; j < end; j += 16) {
        const v = Math.max(Math.abs(ch0[j]), ch1 ? Math.abs(ch1[j]) : 0);
        if (v > max) max = v;
      }
      peaks[i] = max;
    }
    return { peaks: [peaks], duration: audio.duration };
  } finally {
    try { if (ctx.close) { const p = ctx.close(); if (p && p.catch) p.catch(() => {}); } } catch (_) {}
  }
}

// 原生 <audio> 兜底播放器：接口与 WaveSurfer 对齐（isPlaying/pause/play/destroy），
// togglePlay/destroyPlayers 无需分叉。boost=true 时经 WebAudio 增益链
// 抬升响度（移动端录音电平小、元素音量上限 1），仅限点击手势内同步
// 创建的路径；await 后兜底创建无手势，上下文会挂起致无声，保持原生。
function nativePlayer(blobOrUrl, wave, btn, boost) {
  wave.textContent = '';
  const audio = document.createElement('audio');
  audio.controls = true;
  audio.preload = 'auto';
  audio.style.width = '100%';
  audio.style.height = '38px';
  // 字符串=服务端直链（会话 Cookie 鉴权、Range 播放）；Blob=本地缓存。
  const url = typeof blobOrUrl === 'string' ? blobOrUrl : URL.createObjectURL(blobOrUrl);
  audio.src = url;
  const unboost = boost ? boostMediaElement(audio) : null;
  audio.onplay = () => { btn.textContent = t('rec_pause'); };
  audio.onpause = () => { btn.textContent = t('rec_play'); };
  audio.onended = () => { btn.textContent = t('rec_play'); };
  wave.appendChild(audio);
  return {
    isPlaying: () => !audio.paused && !audio.ended,
    pause: () => audio.pause(),
    play: () => audio.play(),
    destroy: () => { try { audio.pause(); } catch (_) {} if (unboost) unboost(); if (typeof blobOrUrl !== 'string') URL.revokeObjectURL(url); audio.remove(); },
  };
}

async function togglePlay(it, wave, btn) {
  let ws = players.get(it.id);
  if (ws && ws.isPlaying()) {
    ws.pause();
    btn.textContent = t('rec_play');
    return;
  }
  // iOS 14 等无 AudioDecoder 的浏览器：WaveSurfer 路径要先 fetch+解码，
  // play() 脱离点击手势被自动播放策略拒绝（录音点播放无声/失败）。
  // 同步建原生播放器直链服务端文件并在手势内 play，Range 流式播放。
  if (!ws && typeof AudioDecoder === 'undefined') {
    ws = nativePlayer(it.url, wave, btn, true); // 手势内同步建增益链抬升响度
    players.set(it.id, ws);
    try { await ws.play(); } catch (e) { setMsg(t('rec_play_fail', friendlyError(e))); }
    return;
  }
  btn.disabled = true;
  try {
    if (!ws) {
      const blob = await getBlob(it);
      try {
        const decoded = await decodePeaks(blob);
        ws = WaveSurfer.create({
          container: wave,
          height: 38,
          waveColor: document.documentElement.dataset.bsTheme === 'light' ? '#111113' : '#f5f5f7',
          progressColor: document.documentElement.dataset.bsTheme === 'light' ? '#164e63' : '#64d2ff',
          cursorColor: document.documentElement.dataset.bsTheme === 'light' ? '#164e63' : '#64d2ff',
          cursorWidth: 1,
          barWidth: 2,
          barGap: 2,
          barRadius: 2,
          normalize: true,
          sampleRate: 44100,
        });
        ws.on('play', () => { btn.textContent = t('rec_pause'); });
        ws.on('pause', () => { btn.textContent = t('rec_play'); });
        ws.on('finish', () => { btn.textContent = t('rec_play'); });
        ws.on('error', err => setMsg(friendlyError(err)));
        players.set(it.id, ws);
        await ws.loadBlob(blob, decoded.peaks, decoded.duration);
      } catch (_) {
        // 波形解码/渲染失败不挡播放：销毁半成品，原生 audio 兜底。
        try { if (ws) ws.destroy(); } catch (_) {}
        ws = nativePlayer(blob, wave, btn);
        players.set(it.id, ws);
      }
    }
    await ws.play();
  } catch (e) {
    try { if (ws) ws.destroy(); } catch (_) {}
    players.delete(it.id);
    setMsg(t('rec_play_fail', friendlyError(e)));
  } finally {
    btn.disabled = false;
  }
}

async function downloadItem(it) {
  const name = itemFileName(it);
  const started = performance.now();
  try {
    const blob = await getBlob(it, (loaded, total, speed) =>
      setMsg(downloadProgressText(name, loaded, total, speed, 'server-browser')));
    const avg = blob.size / Math.max(0.001, (performance.now() - started) / 1000);
    setMsg(t('download') + ': ' + name + ' · ' + fmtSize(blob.size) + ' · ' + fmtSpeed(avg));
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = itemFileName(it);
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 2000);
  } catch (e) {
    setMsg(t('rec_download_fail', friendlyError(e)));
  }
}

async function renameItem(it) {
  const name = prompt(t('rec_rename_prompt'), it.name || '');
  if (name === null) return;
  const v = name.trim();
  if (!v) return;
  try {
    await post('/api/recordings/rename', { id: it.id, name: v });
    await loadList();
  } catch (e) { showRecError(e); }
}

async function deleteItem(it) {
  if (!confirm(t('rec_delete_confirm', it.name || it.id))) return;
  try {
    await post('/api/recordings/delete', { id: it.id });
    blobCache.delete(it.id);
    if (state.items.some(x => x.id === it.id)) state.items = state.items.filter(x => x.id !== it.id);
    renderList();
  } catch (e) { showRecError(e); }
}

// ---------- 音频播放（实时对话） ----------
// B 接管 A 已开启的监听/对讲时本页无用户手势，AudioContext 被自动
// 播放策略挂起、帧被丢弃，表现为 B 无声而 A 正常（A 是点击开启的）。
// 挂起时明确提示点击恢复，不假装正在监听；首次手势同步解锁后
// onstatechange 恢复监听/对讲提示。
let audioClickHintShown = false;
function syncAudioPlaybackHint() {
  const active = state.listenOn || state.talkOn;
  const ctx = state.audioCtx;
  if (active && ctx && ctx.state !== 'running') {
    // 被打断（suspended/interrupted）先自动复用同一上下文 resume
    // （节流见 audiounlock.js），恢复不了才提示点击，不静默。
    resumeAudioContext(ctx, false);
    const hint = t('audio_click_hint');
    const el = $('#recMsg');
    if (!audioClickHintShown || !el || el.textContent !== hint) setMsg(hint);
    audioClickHintShown = true;
    return;
  }
  if (audioClickHintShown) {
    audioClickHintShown = false;
    const el = $('#recMsg');
    if (active && el && el.textContent === t('audio_click_hint')) {
      setMsg(t(state.talkOn ? 'rec_talk_hint' : 'rec_listen_hint'));
    }
  }
}

function ensureAudio(fromGesture) {
  if (!state.audioCtx) {
    const AC = window.AudioContext || window.webkitAudioContext;
    if (AC) {
      state.audioCtx = new AC();
      state.audioCtx.onstatechange = () => syncAudioPlaybackHint();
    }
  }
  resumeAudioContext(state.audioCtx, fromGesture);
  return state.audioCtx;
}

// 多方对讲混音：每路（设备麦克风 + 每位参与者上行）独立排程时钟，
// WebAudio 同一时刻多路 BufferSource 自然混音；单路时与原来一致。
const playNextByLane = new Map();
function playBuffer(buf, lane = 0) {
  const c = ensureAudio();
  if (!c) return;
  // 接管自动播放可能被浏览器自动播放策略挂起（无用户手势）：丢弃帧等
  // 用户首次手势恢复，避免挂起期间帧堆积、恢复时爆音；同时明确提示
  // 点击恢复，不让 B 以为监听已在播放却无声。
  if (c.state !== 'running') { syncAudioPlaybackHint(); return; }
  const src = c.createBufferSource();
  src.buffer = buf;
  connectPlaybackSource(c, src); // 移动端增益+限幅，桌面直连（见 audiounlock.js）
  const now = c.currentTime;
  let playNext = playNextByLane.get(lane) || 0;
  if (playNext < now + 0.15 || playNext > now + 0.6) playNext = now + 0.15;
  try { src.start(playNext); } catch (_) {}
  playNextByLane.set(lane, playNext + buf.duration);
}
function playPcm(pcm, sr, lane = 0) {
  const c = ensureAudio();
  if (!c) return;
  const buf = c.createBuffer(1, pcm.length, sr || 44100);
  const ch = buf.getChannelData(0);
  for (let i = 0; i < pcm.length; i++) ch[i] = pcm[i] / 32768;
  playBuffer(buf, lane);
}
// 每路一个 AAC 解码器：设备麦克风 lane=0，参与者上行 lane=8+slot
// （帧 flags bit4=浏览器上行、bits1-3=slot），多路交错不串音。
const aacDecoders = new Map();
const aacDecoder = {
  push(frame, sr, lane = 0) {
    let dec = aacDecoders.get(lane);
    if (!dec) {
      dec = createAacDecoder(ensureAudio, buf => playBuffer(buf, lane));
      aacDecoders.set(lane, dec);
    }
    dec.push(frame, sr);
  },
  reset() {
    for (const dec of aacDecoders.values()) dec.reset();
    aacDecoders.clear();
    playNextByLane.clear();
  },
};

// 实时传输速度计数：对讲/监听数浏览器收发帧字节，服务端录音轮询服务端已接收字节。
const streamBytes = { rx: 0, tx: 0 };
const streamTrackers = { rx: createSpeedTracker(), tx: createSpeedTracker(), server: createSpeedTracker() };
function resetStreamSpeed() {
  streamBytes.rx = 0; streamBytes.tx = 0;
  streamTrackers.rx.reset(); streamTrackers.tx.reset(); streamTrackers.server.reset();
}
async function refreshStreamSpeed() {
  const el = $('#recStatus');
  if (!el) return;
  if (state.serverRecOn) {
    try {
      // 带目标 deviceId 读该设备录音进度；轮询在途切设备后旧结果不串显新设备。
      const devId = shareDeviceId || currentDeviceId();
      const r = await api('/api/recordings/progress?deviceId=' + encodeURIComponent(devId));
      if (devId !== currentDeviceId()) return;
      const d = (await r.json().catch(() => ({}))).data || {};
      if (d.active) {
        const received = d.received || 0;
        el.textContent = t('rec_status_server') + ' · ' + fmtSize(received) +
          ' · ' + fmtSpeed(streamTrackers.server.sample(received));
      }
    } catch (_) {}
    return;
  }
  if (state.talkOn || state.listenOn) {
    const rx = streamTrackers.rx.sample(streamBytes.rx);
    let text = t(state.talkOn ? 'rec_status_talk' : 'rec_status_listen') + ' · ↓' + fmtSpeed(rx);
    if (state.talkOn) text += ' ↑' + fmtSpeed(streamTrackers.tx.sample(streamBytes.tx));
    el.textContent = text;
  }
}

function onAudioBinary(u8) {
  if (!u8 || u8.byteLength < 8 || u8[0] !== 3 || (!state.talkOn && !state.listenOn)) return;
  streamBytes.rx += u8.byteLength;
  const dv = new DataView(u8.buffer, u8.byteOffset, u8.byteLength);
  const sr = dv.getUint32(2, true);
  if (sr < 8000 || sr > 48000) return;
  const payload = u8.subarray(6);
  if (!payload.byteLength) return;
  const lane = (u8[1] >> 1) & 15; // bit4 上行标记 + bits1-3 slot；设备麦克风为 0
  if (u8[1] & 1) { aacDecoder.push(payload.slice(), sr, lane); return; }
  if (payload.byteLength % 2) return;
  playPcm(new Int16Array(payload.slice().buffer, 0, payload.byteLength / 2), sr, lane);
}

// ---------- 客户端麦克风监听 ----------
async function startListen() {
  if (!needDevice()) return;
  if (!state.wsReady) { setMsg(t('rec_ws_not_ready')); return; }
  // 服务端录音中可新点监听加入同一路麦克风（manual join，不打断录音）；
  // 对讲/设备录音独占麦克风时才冲突。
  if (state.talkOn || state.deviceRecOn || talkRemoteActive) { setMsg(t('rec_busy')); return; }
  ensureAudio(true); // 点击手势内同步解锁，await 后再建上下文会被自动播放策略挂起
  beginOp();
  const gen = recDeviceGen;
  const devId = currentDeviceId();
  setMsg(t('rec_listen_starting'));
  try {
    const j = await post('/api/audio/start', { source: 'mic', forceWs: true, aac: true, purpose: 'listen', viewerId, deviceId: devId });
    if (!j.started) throw new Error(j.reason || t('rec_mic_start_fail'));
    if (recStale(gen, devId)) return; // 启动在途切设备：不把旧设备监听态装到新设备
    ensureAudio();
    resetStreamSpeed();
    state.listenOn = true;
    listenJoined = true; currentAudioGen = j.audioGen || currentAudioGen; suppressedAudioGen = 0;
    setButton($('#recListen'), true, t('rec_listen_stop'));
    setStatus('rec_status_listen');
    setMsg(t('rec_listen_hint'));
    syncAudioPlaybackHint(); // 仍被挂起则改提示点击恢复，不假装在听
  } catch (e) {
    if (!recStale(gen, devId)) {
      state.listenOn = false;
      listenJoined = false;
      showRecError(e);
    }
  } finally { endOp(); }
}

// localOnly=true 只本地停不发 audio/stop：切设备/WS 断时用，stop 是真停会
// 误停其他浏览器正在听的同一路麦克风，靠租约过期/服务端兜底。
async function stopListen(silent = false, localOnly = false) {
  // 目标设备/代次在入口锁定：停止在途切设备后 shareDeviceId/currentDeviceId
  // 已指向新设备，再现算会把真停误发到新设备、旧收尾覆盖新接管状态。
  const gen = recDeviceGen;
  const targetDeviceId = shareDeviceId || currentDeviceId();
  listenStopping = true; // 先挡住新续租，再等在途加入/续租落地
  // 接管加入/续租在途时先等它落地再停，避免 start 后到把已真停的麦克风重启
  if (!localOnly && listenJoinPromise) { try { await listenJoinPromise; } catch (_) {} }
  if (!localOnly && listenRenewPromise) { try { await listenRenewPromise; } catch (_) {} }
  beginOp();
  try {
    if (!recStale(gen, targetDeviceId)) {
      state.listenOn = false;
      listenJoined = false; listenEpoch++;
      // 用户主动停=真停且不自动重接管同一路；WS 断开的静默停不清位，
      // 重连后轮询可重新接管仍在进行的监听。
      if (!silent) suppressedAudioGen = currentAudioGen || -1;
      aacDecoder.reset();
    }
    // 已切设备也按入口锁定的旧设备发真停（用户已明确点停），不碰新设备。
    if (!localOnly) { try { await post('/api/audio/stop', { viewerId, deviceId: targetDeviceId }); } catch (_) {} }
    if (recStale(gen, targetDeviceId)) return; // 旧收尾不覆盖新设备按钮/状态/提示
    setButton($('#recListen'), false, t('rec_listen'));
    syncStatus();
    if (!silent) { setMsg(''); renderNotice(); }
  } finally {
    if (!recStale(gen, targetDeviceId)) listenStopping = false;
    syncAudioPlaybackHint(); // 已停清点击恢复提示标记，不残留
    endOp();
  }
}

// ---------- 实时对话 ----------
function pcm16Bytes(float32, inRate, outRate = 44100) {
  const ratio = inRate / outRate;
  const n = Math.floor(float32.length / ratio);
  const out = new Int16Array(n);
  // 触屏 PCM 上行增益：iOS 14 无 AudioEncoder 走 PCM，且
  // autoGainControl 约束在 iOS Safari 不生效、语音处理压低电平，
  // 原样上行到设备扬声器明显偏小。2.5 倍 + tanh 软限幅抬升
  // 小信号、峰值封顶不爆；桌面 PCM 路径 AGC 有效，保持原样。
  const touch = (navigator.maxTouchPoints || 0) > 0 || 'ontouchstart' in window;
  for (let i = 0; i < n; i++) {
    let s = float32[Math.floor(i * ratio)] || 0;
    if (touch) s = Math.tanh(s * 2.5);
    s = Math.max(-1, Math.min(1, s));
    out[i] = s < 0 ? s * 0x8000 : s * 0x7fff;
  }
  return new Uint8Array(out.buffer);
}

/** 对讲音频帧：[0]=3 [1]=flags(bit0=AAC) [2..5]=sampleRate uint32 LE [6..]=载荷 */
function audioFrame(data, sr = 44100, flags = 0) {
  const out = new Uint8Array(6 + data.byteLength);
  out[0] = 3;
  out[1] = flags;
  new DataView(out.buffer).setUint32(2, sr, true);
  out.set(data, 6);
  return out;
}

/** 浏览器麦克风 AAC 编码器（WebCodecs）；不支持返回 null，调用方明示回退 PCM。 */
async function createTalkEncoder() {
  if (typeof AudioEncoder === 'undefined') return null;
  const config = { codec: 'mp4a.40.2', sampleRate: 44100, numberOfChannels: 1, bitrate: 64000, aac: { format: 'aac' } };
  try {
    const support = await AudioEncoder.isConfigSupported(config);
    if (!support.supported) return null;
  } catch (_) { return null; }
  let timestamp = 0;
  const encoder = new AudioEncoder({
    output: chunk => {
      if (!state.talkOn || !state.wsReady || !state.ws) return;
      const data = new Uint8Array(chunk.byteLength);
      chunk.copyTo(data);
      streamBytes.tx += data.byteLength + 6;
      state.ws.sendBinary(audioFrame(data, 44100, 1));
    },
    error: () => { state.aacEncoder = null; },
  });
  try { encoder.configure(config); } catch (_) { return null; }
  return {
    encode(float32, inRate) {
      // 重采样到 44100 后按 f32-planar 喂编码器
      const ratio = inRate / 44100;
      const n = Math.floor(float32.length / ratio);
      const data = new Float32Array(n);
      for (let i = 0; i < n; i++) data[i] = float32[Math.floor(i * ratio)] || 0;
      const audioData = new AudioData({
        format: 'f32-planar', sampleRate: 44100, numberOfFrames: n,
        numberOfChannels: 1, timestamp, data,
      });
      timestamp += Math.round(n * 1e6 / 44100);
      try { encoder.encode(audioData); } catch (_) {}
      audioData.close();
    },
    close() { try { encoder.close(); } catch (_) {} },
  };
}

// 对讲占用续租：3 秒一次；409=占用已丢失（被他人接管），停本页对讲。
// 网络瞬时失败不处理，下轮续租再试。
let talkRenewBusy = false;
let talkAudioRenewAt = 0; // 对讲音频观看者租约下次续租时刻（TTL 45 秒，15 秒续一次）
// 任一参与者结束对讲后同步停本页：只本地收尾，不再发 audio/stop
// 误杀随后新开的音频；设备扬声器由结束者 talk_stop 停。
function syncStopTalk() {
  if (!state.talkOn && !talkJoined) return;
  talkRemoteActive = false;
  void stopTalk(true, true);
  // 另一端结束对讲：同步清对讲提示消息（stopTalk silent 不清），
  // 录音仍在进行时回到录音提示，不留已结束对讲的提示。
  if (state.serverRecOn) setMsg(t('rec_server_hint'));
  else if (state.deviceRecOn) setMsg(t('rec_device_hint'));
  else { setMsg(''); renderNotice(); }
}
let talkRenewNow = null; // 当前对讲续租函数，冻结回前台立即调用不等 3 秒周期
function startTalkRenew(devId) {
  stopTalkRenew();
  const targetDeviceId = devId || currentDeviceId();
  talkAudioRenewAt = Date.now() + 15000;
  const renew = async () => {
    // 对讲音频观看者租约续租（joinOnly 不拉起）：另一端结束对讲时
    // 续租回 started=false，同步停本页（任一结束全结束）。
    if (state.talkOn && talkJoined && Date.now() >= talkAudioRenewAt) {
      talkAudioRenewAt = Date.now() + 15000;
      post('/api/audio/start', { source: 'mic', forceWs: true, aac: true, purpose: 'talk', joinOnly: true, viewerId, deviceId: targetDeviceId })
        .then(j => { if (!j || !j.started) syncStopTalk(); })
        .catch(() => {});
    }
    if (!talkJoined || talkRenewBusy) return;
    talkRenewBusy = true;
    const gen = talkGen;
    try {
      // 参与者租约续租带 gen+joinOnly：那场已被任一参与者结束时
      // 回 409，同步停本页，迟到续租不复活对讲。
      await postShareTalk(true, targetDeviceId, { joinOnly: true, gen });
      if (!talkJoined || talkGen !== gen) {
        // 续租在途本页已退出：撤销这次续租的参与者登记（只退本人）。
        postShareTalk(false, targetDeviceId, { leaveOnly: true, gen }).catch(() => {});
      }
    } catch (e) {
      if (e && e.status === 409) syncStopTalk();
    } finally { talkRenewBusy = false; }
  };
  talkRenewNow = renew;
  talkRenewTimer = setInterval(() => { void renew(); }, 3000);
}
function stopTalkRenew() {
  if (talkRenewTimer) { clearInterval(talkRenewTimer); talkRenewTimer = null; }
  talkRenewNow = null;
}

// 浏览器麦克风轨复用：Safari 每次新开 getUserMedia 都重建语音
// 处理器（回声消除等），重建窗口约 4 秒内扬声器声音被消到近乎
// 静音，表现为对讲开头空白/碎片。停对讲只禁用轨并缓存，下次
// 对讲直接复用同一轨不再重开；闲置 5 分钟或关页才真正停轨，
// 免得麦克风指示长期挂着。iOS 切 playback 纯输出类别可能结束
// 缓存轨，ended 时清缓存，下次照常重新申请。
let micIdleTimer = null;
function releaseMicStream(force) {
  if (micIdleTimer) { clearTimeout(micIdleTimer); micIdleTimer = null; }
  if ((!force && state.talkOn) || !state.micStream) return;
  try { state.micStream.getTracks().forEach(x => x.stop()); } catch (_) {}
  state.micStream = null;
}
function parkMicStream() {
  if (!state.micStream) return;
  try { state.micStream.getTracks().forEach(x => { x.enabled = false; }); } catch (_) {}
  if (micIdleTimer) clearTimeout(micIdleTimer);
  micIdleTimer = setTimeout(releaseMicStream, 5 * 60 * 1000);
}
function cachedMicStream() {
  const s = state.micStream;
  if (!s) return null;
  const tracks = s.getAudioTracks ? s.getAudioTracks() : s.getTracks();
  if (tracks.length && tracks.every(x => x.readyState === 'live')) {
    if (micIdleTimer) { clearTimeout(micIdleTimer); micIdleTimer = null; }
    try { tracks.forEach(x => { x.enabled = true; }); } catch (_) {}
    return s;
  }
  state.micStream = null; // 轨已被系统结束，下次重新申请
  return null;
}
function cacheMicStream(stream) {
  state.micStream = stream;
  try {
    stream.getTracks().forEach(x => x.addEventListener('ended', () => {
      if (state.micStream === stream && !state.talkOn) state.micStream = null;
    }));
  } catch (_) {}
}

// 开启或加入对讲：joinGen>0 是轮询发现对讲进行中自动加入（B 打开
// 页面直接加入，joinOnly 不拉起已结束的对讲）；手动点对讲时已有
// 对讲也加入同一场。加入后 A/B/设备互通：听设备麦克风（音频帧
// fanout），浏览器麦克风上行经 WS talk_join 绑定参与者分路播放。
// 加入已有对讲但浏览器麦克风被拒时只听不说，按钮仍可结束全场；
// 自己开启时麦克风被拒则整场不成立，收尾停音频。
async function startTalk(joinGen = 0) {
  if (state.talkOn || talkJoining) return;
  if (!needDevice()) return;
  if (!state.wsReady) { setMsg(t('rec_ws_not_ready')); return; }
  if (state.deviceRecOn || state.serverRecOn) { setMsg(t('rec_busy')); return; }
  // 对讲要采集浏览器麦克风：先声明采集态，iOS 音频会话切回 auto，
  // 否则此前监听切的 playback 纯输出类别会让 getUserMedia 被拒。
  setCaptureAudioSession(true);
  if (!joinGen) ensureAudio(true); // 手动点对讲在手势内同步解锁；自动加入无手势靠提示点击恢复
  talkJoining = true;
  beginOp();
  const gen = recDeviceGen;
  const devId = currentDeviceId();
  let joinedExisting = !!joinGen;
  let startedAudioAlone = false;
  setMsg(t('rec_talk_starting'));
  try {
    const lease = await postShareTalk(true, devId, joinGen ? { joinOnly: true, gen: joinGen } : {});
    if (recStale(gen)) { // 加入在途切设备：只退本人，不装到新设备
      try { await postShareTalk(false, devId, { leaveOnly: true, gen: lease.gen }); } catch (_) {}
      return;
    }
    talkGen = lease.gen || 0;
    talkJoined = true;
    talkRemoteActive = true;
    joinedExisting = joinedExisting || (lease.participants || 1) > 1;
    if (state.ws && state.wsReady) {
      try { state.ws.send(JSON.stringify({ type: 'talk_join', viewerId })); } catch (_) {}
    }
    startTalkRenew(devId); // 授权弹窗期间也续租，避免参与者租约过期
    const j = await post('/api/audio/start', { source: 'mic', forceWs: true, aac: true, purpose: 'talk', joinOnly: joinedExisting, viewerId, deviceId: devId });
    if (!j.started) throw new Error(j.reason || t('rec_mic_start_fail'));
    currentAudioGen = j.audioGen || currentAudioGen;
    startedAudioAlone = !joinedExisting;
    ensureAudio();
    // 监听中转入对讲：同一路麦克风，本地清监听态不发 audio/stop。
    if (state.listenOn) {
      state.listenOn = false;
      listenJoined = false; listenEpoch++;
      setButton($('#recListen'), false, t('rec_listen'));
    }
    let stream = cachedMicStream(); // 复用已打开的轨，不重开（见上）
    let micError = null;
    if (!stream && navigator.mediaDevices && navigator.mediaDevices.getUserMedia) {
      try {
        stream = await navigator.mediaDevices.getUserMedia({
          audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true },
        });
        if (stream) cacheMicStream(stream);
      } catch (e) { micError = e; }
    } else if (!stream) {
      micError = new Error(t('rec_mic_unsupported'));
    }
    if (recStale(gen)) { // 授权在途切设备：麦克风轨禁用缓存待复用，只退本人
      parkMicStream();
      await stopTalk(true, true);
      return;
    }
    if (!talkJoined) throw new Error(t('rec_busy')); // 授权期间对讲已结束，不复活
    if (micError && !joinedExisting) throw micError;
    if (!stream) setCaptureAudioSession(false); // 只听不说：无采集，切回媒体通道保响度
    if (stream) {
      state.micStream = stream;
      const c = ensureAudio();
      const src = c.createMediaStreamSource(stream);
      const node = c.createScriptProcessor(4096, 1, 1);
      const mute = c.createGain();
      mute.gain.value = 0;
      state.aacEncoder = await createTalkEncoder();
      node.onaudioprocess = e => {
        if (!state.talkOn || !state.wsReady || !state.ws) return;
        if (state.aacEncoder) {
          state.aacEncoder.encode(e.inputBuffer.getChannelData(0), c.sampleRate);
        } else {
          const pcm = pcm16Bytes(e.inputBuffer.getChannelData(0), c.sampleRate, 44100);
          streamBytes.tx += pcm.byteLength + 6;
          state.ws.sendBinary(audioFrame(pcm, 44100, 0));
        }
      };
      src.connect(node); node.connect(mute); mute.connect(c.destination);
      state.micNode = { src, node, mute };
    }
    if (recStale(gen)) { await stopTalk(true, true); return; }
    resetStreamSpeed();
    state.talkOn = true;
    setButton($('#recTalk'), true, t('rec_talk_stop'));
    setStatus('rec_status_talk');
    setMsg(micError ? t('rec_perm_tip') : t('rec_talk_hint'));
    if (!micError) syncAudioPlaybackHint(); // B 自动加入被挂起则提示点击恢复声音
  } catch (e) {
    const ended = e && e.status === 409;
    if (startedAudioAlone) { try { await post('/api/audio/stop', { viewerId, deviceId: devId }); } catch (_) {} }
    await stopTalk(true, true); // 只退本人，不误停其他参与者
    const notActive = joinGen && e && e.message === 'not_active';
    if (ended) talkRemoteActive = false;
    else if (joinGen && !notActive) talkJoinFailedGen = joinGen;
    if (notActive && talkJoinFailedGen === joinGen) talkJoinFailedGen = 0; // A 音频未落地，下一轮重试加入
    if (!recStale(gen) && !ended && !notActive) showRecError(e);
  } finally {
    talkJoining = false; endOp();
    if (!state.talkOn && !talkJoined) setCaptureAudioSession(false); // 加入失败/切设备收尾不留采集态
  }
}

async function stopTalk(silent = false, localOnly = false) {
  const gen = recDeviceGen;
  const targetDeviceId = shareDeviceId || currentDeviceId();
  const talkGenAtStop = talkGen;
  const wasJoined = talkJoined;
  listenStopping = true; // 停对讲期间不发监听续租 start，避免与 audio/stop 交叉
  beginOp();
  try {
    state.talkOn = false;
    talkJoined = false;
    talkGen = 0;
    if (localOnly && talkGenAtStop) talkJoinFailedGen = talkGenAtStop;
    stopTalkRenew();
    aacDecoder.reset();
    if (state.aacEncoder) { try { state.aacEncoder.close(); } catch (_) {} state.aacEncoder = null; }
    if (state.micNode) {
      try { state.micNode.node.disconnect(); state.micNode.src.disconnect(); state.micNode.mute.disconnect(); } catch (_) {}
      state.micNode = null;
    }
    parkMicStream(); // 不停轨：禁用缓存，下次对讲复用免 Safari 重建语音处理器
    setCaptureAudioSession(false); // 采集已停，切回 playback 媒体通道（后续监听响度正常）
    if (!localOnly) {
      // 任一参与者点结束=全场结束：停设备扬声器、真停设备麦克风、
      // 清整场参与者租约（带 gen，迟到结束不误停新一场）；其他
      // 浏览器轮询/续租发现已结束同步停。WS talk_stop 只在未切
      // 设备时发，WS 已绑新设备时发出去会误停新设备扬声器。
      talkRemoteActive = false;
      if (!recStale(gen) && state.ws && state.wsReady) state.ws.send(JSON.stringify({ type: 'talk_stop' }));
      try { await post('/api/audio/stop', { viewerId, deviceId: targetDeviceId }); } catch (_) {}
      try { await postShareTalk(false, targetDeviceId, { gen: talkGenAtStop }); } catch (_) {}
    } else if (wasJoined) {
      // localOnly（切设备/关页/WS 断/同步停）只退本人参与者，
      // 不停设备麦克风/扬声器，其他参与者继续对讲。
      try { await postShareTalk(false, targetDeviceId, { leaveOnly: true, gen: talkGenAtStop }); } catch (_) {}
    }
    if (recStale(gen)) return; // 停止在途切设备：旧收尾不覆盖新设备按钮/状态
    setButton($('#recTalk'), false, t('rec_talk'));
    syncStatus();
    if (!silent) { setMsg(''); renderNotice(); }
  } finally {
    if (!recStale(gen)) listenStopping = false;
    syncAudioPlaybackHint(); // 已停清点击恢复提示标记，不残留
    endOp();
  }
}

// ---------- 设备端 / 服务端录音 ----------
async function startDeviceRec() {
  if (!needDevice()) return;
  if (state.talkOn || state.listenOn || state.serverRecOn || talkRemoteActive) { setMsg(t('rec_busy')); return; }
  const name = '设备录音-' + new Date().toISOString().slice(0, 19).replace(/[-:T]/g, '');
  beginOp();
  const gen = recDeviceGen;
  const devId = currentDeviceId();
  setMsg(t('rec_device_starting'));
  try {
    await post('/api/recordings/start', { mode: 'device', name, deviceId: devId });
    if (recStale(gen)) return;
    state.deviceRecOn = true;
    setButton($('#recDevice'), true, t('rec_device_stop'));
    setStatus('rec_status_device');
    setMsg(t('rec_device_hint'));
  } catch (e) { if (!recStale(gen)) showRecError(e); } finally { endOp(); void pollShareState(); }
}

async function stopDeviceRec() {
  if (state.deviceRecStopping) return; // 另一端已在停/上传，不重复发 rec_stop
  state.deviceRecStopping = true;
  beginOp(); // 含上传轮询全程：期间 share 轮询不把 deviceRecOn 同步掉
  const gen = recDeviceGen;
  const devId = shareDeviceId || currentDeviceId();
  const btn = $('#recDevice');
  if (btn) btn.disabled = true;
  setMsg(t('rec_uploading'));
  try {
    // 异步停止+轮询已接收字节：上传中实时显示自适应速度，大录音不被反代 504。
    const fetchId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
    await post('/api/recordings/stop', { mode: 'device', fetchId, deviceId: devId });
    const tracker = createSpeedTracker();
    let j = null;
    for (;;) {
      await new Promise(r => setTimeout(r, 500));
      let prog;
      try {
        const r = await api('/api/files/transfer/progress?kind=fetch&op=rec_stop&id=' + encodeURIComponent(fetchId));
        prog = (await r.json().catch(() => ({}))).data || {};
      } catch (_) { continue; }
      if (prog.active && !recStale(gen)) {
        const received = prog.received || 0;
        setMsg(downloadProgressText('', received, 0, tracker.sample(received), 'device-server', 'rec_upload'));
      }
      if (prog.state === 'done') { j = prog.result; break; }
      if (prog.state === 'canceled' || prog.state === 'cancelled') { const e = new Error('cancelled'); e.cancelled = true; throw e; }
      if (prog.state === 'error') throw new Error(prog.reason || 'device error');
    }
    // 停止/上传在途切设备：列表全局仍刷新，旧收尾不覆盖新设备录音态/提示。
    if (recStale(gen)) { loadList(); return j; }
    state.deviceRecOn = false;
    setButton(btn, false, t('rec_device'));
    syncStatus();
    setMsg(t('rec_saved'));
    await loadList();
    return j;
  } catch (e) {
    if (!recStale(gen)) {
      state.deviceRecOn = !(e && e.cancelled); // 上传失败后端保留可重试停止
      setButton(btn, state.deviceRecOn, t(state.deviceRecOn ? 'rec_device_stop' : 'rec_device'));
      syncStatus();
      if (e && e.cancelled) setMsg(t('st_canceled')); else showRecError(e);
    }
  } finally {
    endOp();
    state.deviceRecStopping = false;
    // 代次已变时按钮归新设备状态所有，只按当前状态重算禁用，不强行启用
    // （新一轮停止在途时 recBusyCount>0，跳过重算免得启用其停止按钮）。
    if (!recStale(gen)) { if (btn) btn.disabled = false; syncMicButtons(); }
    else if (!recBusyCount) syncMicButtons();
    void pollShareState(); // 以后端状态为准收尾同步按钮
  }
}

async function startServerRec() {
  if (!needDevice()) return;
  // 监听中可开服务端录音：服务端把 AAC 切 PCM 后共用同一路麦克风，
  // 监听不中断、录音不空录；对讲/设备录音独占时才冲突。
  if (state.talkOn || state.deviceRecOn || talkRemoteActive) { setMsg(t('rec_busy')); return; }
  const name = '服务端录音-' + new Date().toISOString().slice(0, 19).replace(/[-:T]/g, '');
  beginOp();
  const gen = recDeviceGen;
  const devId = currentDeviceId();
  setMsg(t('rec_server_starting'));
  try {
    await post('/api/recordings/start', { mode: 'server', name, deviceId: devId });
    if (recStale(gen)) return;
    resetStreamSpeed();
    state.serverRecOn = true;
    setButton($('#recServer'), true, t('rec_server_stop'));
    setStatus('rec_status_server');
    setMsg(t('rec_server_hint'));
  } catch (e) { if (!recStale(gen)) showRecError(e); } finally { endOp(); void pollShareState(); }
}

async function stopServerRec() {
  beginOp();
  const gen = recDeviceGen;
  const devId = shareDeviceId || currentDeviceId();
  const btn = $('#recServer');
  if (btn) btn.disabled = true;
  setMsg(t('rec_server_stopping'));
  try {
    await post('/api/recordings/stop', { mode: 'server', deviceId: devId });
    if (recStale(gen)) { loadList(); return; } // 停止在途切设备：旧收尾不覆盖新设备
    state.serverRecOn = false;
    setButton(btn, false, t('rec_server'));
    syncStatus();
    setMsg(t('rec_saved'));
    await loadList();
  } catch (e) {
    if (!recStale(gen)) {
      state.serverRecOn = false;
      setButton(btn, false, t('rec_server'));
      syncStatus();
      showRecError(e);
    }
  } finally {
    endOp();
    if (!recStale(gen)) { if (btn) btn.disabled = false; syncMicButtons(); }
    else if (!recBusyCount) syncMicButtons();
    void pollShareState(); // 以后端状态为准收尾同步按钮
  }
}

// ---------- 多浏览器共享：监听同步接收、对讲多方加入、录音同步 ----------
// 监听单向：音频帧已由服务端 fanout 给全部录音页，A 开启后 B 打开
// 页面直接同步接收（置 listenOn 播放并登记观看者，不重启设备麦克风），
// 任一端点结束=真停，audio.active=false 时全部同步结束。
// 对讲多方：talk.active 时 B 直接加入同一场（startTalk joinOnly），
// A/B/设备互通，任一参与者结束 talk.active=false 全部同步结束。
// 录音是全局单份：接管后可停，另一端停后本页同步关并刷新列表。
// 本页操作中（recBusyCount>0）或轮询在途时本页又操作（recOpSeq 变化）
// 都丢弃本轮结果，下轮再同步，避免覆盖本页正在操作的状态。
function joinListen() {
  if (listenJoined || listenJoinPromise || Date.now() < listenJoinRetryAt || !state.wsReady) return;
  const epoch = listenEpoch;
  // joinOnly 接管只加入已在采音频：另一端已停/录音中非成员时回
  // started=false，绝不复活已停监听（新点开启走 startListen 拉起）。
  listenJoinPromise = post('/api/audio/start', { source: 'mic', forceWs: true, aac: true, purpose: 'listen', joinOnly: true, viewerId, deviceId: shareDeviceId || currentDeviceId() })
    .then(j => {
      if (!j || !j.started) throw new Error((j && j.reason) || t('rec_mic_start_fail'));
      if (epoch === listenEpoch && state.listenOn) { listenJoined = true; currentAudioGen = j.audioGen || currentAudioGen; }
    })
    .catch(() => { listenJoinRetryAt = Date.now() + 10000; })
    .finally(() => { listenJoinPromise = null; });
}

// 观看者租约续租：监听中每 15 秒发 audio start join（服务端 TTL 45 秒），
// 已在采集只续租不重启麦克风、不重置解码/速度、不刷消息；失败静默不打断
// 监听，下轮再续。切设备后 shareDeviceId 与当前设备不符（轮询同步前）不续，
// 免得 start 到新设备；对讲中不续监听租约（对讲占用另有 3 秒续租）。
function renewListen() {
  if (!state.listenOn || !listenJoined || state.talkOn || suppressedAudioGen || listenStopping || listenRenewPromise) return;
  if (!state.wsReady || !shareDeviceId || shareDeviceId !== currentDeviceId()) return;
  listenRenewPromise = post('/api/audio/start', { source: 'mic', forceWs: true, aac: true, purpose: 'listen', joinOnly: true, viewerId, deviceId: shareDeviceId })
    .then(j => {
      if (j && j.started) return;
      // 另一端已真停（或录音中停监听清了观看者）：续租不复活，
      // 本页同步停监听（A 停 B 必停），不只靠 share 轮询。
      if (state.listenOn && !state.talkOn) {
        state.listenOn = false;
        listenJoined = false; listenEpoch++;
        aacDecoder.reset();
        setButton($('#recListen'), false, t('rec_listen'));
        syncStatus(); syncMicButtons();
        if (state.serverRecOn) setMsg(t('rec_server_hint'));
        else if (!state.deviceRecOn) { setMsg(''); renderNotice(); }
      }
    })
    .catch(() => {})
    .finally(() => { listenRenewPromise = null; });
}
setInterval(renewListen, 15000);

function applyShareState(d, deviceChanged = false) {
  const audio = (d && d.audio) || {};
  const talk = (d && d.talk) || {};
  const rec = (d && d.recording) || {};
  // 序号守卫（轮询/重连拉取/广播唤醒共用）：广播已告知更高序号时，
  // 迟到的慢响应快照整份丢弃，按钮/消息不从新状态倒回旧状态；
  // 唤醒已排队补拉（sharePollPending），下一份快照即最新。
  if (rec.resultSeq) {
    if (knownRecSeqDevice === shareDeviceId && rec.resultSeq < knownRecResultSeq) return;
    if (knownRecSeqDevice !== shareDeviceId) { knownRecSeqDevice = shareDeviceId; knownRecResultSeq = 0; }
    if (rec.resultSeq > knownRecResultSeq) knownRecResultSeq = rec.resultSeq;
  }
  // 设备录音收尾中（任一端已发停止、上传中）：按钮保持录音中但禁用，
  // 不重复发 rec_stop；后端 deviceActive 清掉后同步回未开启。
  state.deviceRecStopping = ((d && d.transfers) || []).some(tr =>
    tr && tr.op === 'rec_stop' && tr.state === 'active' &&
    (!tr.deviceId || tr.deviceId === (shareDeviceId || currentDeviceId())));
  currentAudioGen = audio.gen || currentAudioGen;
  if (!audio.active) suppressedAudioGen = 0;
  else if (suppressedAudioGen > 0 && audio.gen && audio.gen !== suppressedAudioGen) suppressedAudioGen = 0;
  if (audio.active || talk.active || rec.serverActive || rec.deviceActive) {
    state.permKnown = true; state.permDenied = false; // 麦克风已在采集即权限已授予
  }
  talkRemoteActive = !!talk.active;
  if (!talk.active) talkJoinFailedGen = 0;
  // 对讲进行中本页未加入：直接加入同一场（监听中转入对讲，同一路
  // 麦克风）；录音进行中不加入（服务端也冲突拦截）。自动加入失败
  // 的代次不每轮重试，手动点对讲按钮可重试加入。
  if (talk.active && audio.active && !state.talkOn && !talkJoined && !talkJoining &&
      talk.gen && talk.gen !== talkJoinFailedGen && state.wsReady &&
      !state.serverRecOn && !state.deviceRecOn) {
    void startTalk(talk.gen);
  }
  // 任一参与者已结束对讲：本页同步结束（不只靠音频停/续租失败）。
  if (!talk.active && (state.talkOn || talkJoined)) syncStopTalk();
  // 服务端录音接管/同步：进度由 refreshStreamSpeed 轮询 progress 显示，
  // 这里再用 share 的 serverReceived 兜底刷新一次状态行。
  if (rec.serverActive && !state.serverRecOn) {
    state.serverRecOn = true;
    streamTrackers.server.reset();
    setButton($('#recServer'), true, t('rec_server_stop'));
    setStatus('rec_status_server');
    setMsg(t('rec_server_hint'));
  } else if (!rec.serverActive && state.serverRecOn) {
    state.serverRecOn = false;
    if (audio.active && !state.listenOn && audio.gen) suppressedAudioGen = audio.gen; // 录音停保留给监听者的同一路不拉入本页
    setButton($('#recServer'), false, t('rec_server'));
    syncStatus();
    if (!deviceChanged) loadList();
  }
  if (state.serverRecOn && typeof rec.serverReceived === 'number') {
    const el = $('#recStatus');
    if (el) {
      el.textContent = t('rec_status_server') + ' · ' + fmtSize(rec.serverReceived) +
        ' · ' + fmtSpeed(streamTrackers.server.sample(rec.serverReceived));
    }
  }
  // 设备端录音接管/同步
  if (rec.deviceActive && !state.deviceRecOn) {
    state.deviceRecOn = true;
    setButton($('#recDevice'), true, t('rec_device_stop'));
    setStatus('rec_status_device');
    if (rec.deviceName) {
      const el = $('#recStatus');
      if (el) el.textContent = t('rec_status_device') + ' · ' + rec.deviceName;
    }
    setMsg(t('rec_device_hint'));
  } else if (!rec.deviceActive && state.deviceRecOn) {
    state.deviceRecOn = false;
    setButton($('#recDevice'), false, t('rec_device'));
    syncStatus();
    // 另一端停止并上传落盘后，本端与停止端同步出现“录音已保存”
    // 消息（与服务端录音另一端停止同口径），不只清掉录音提示。
    if (!deviceChanged) loadList();
  }
  // 另一端已点停止、录音上传中：本端同步出现上传消息（停止端
  // 本页操作中轮询被挡，不会覆盖其带速度的上传进度消息）。
  if (rec.deviceActive && state.deviceRecOn && state.deviceRecStopping) {
    setMsg(t('rec_uploading'));
  }
  // 对讲中音频被另一端真停：同步停对讲（续租 started=false 也会停，
  // 轮询先到先停，不留只有上行没有下行的半截对讲）。
  if (!audio.active && state.talkOn) syncStopTalk();
  // 录音中停监听同步：录音独占音频且观看者归零=另一端停了监听，
  // 本页同步停监听（录音继续）；本页在听时观看者至少含自己不误停。
  if (rec.serverActive && audio.active && (audio.viewers || 0) === 0 &&
      (state.listenOn || listenJoined) && !state.talkOn) {
    state.listenOn = false;
    listenJoined = false; listenEpoch++;
    aacDecoder.reset();
    setButton($('#recListen'), false, t('rec_listen'));
    syncStatus();
    setMsg(t('rec_server_hint')); // 监听已停、录音继续：消息回到录音提示
  }
  // 监听同步接收：对讲/录音进行中的 audio.active 是同一路麦克风，
  // 不叠加自动监听（对讲走上面加入对讲，录音只同步录音态）。
  if (audio.active && !state.listenOn && !state.talkOn && !talkRemoteActive &&
      !state.serverRecOn && !state.deviceRecOn && !(suppressedAudioGen && (!audio.gen || audio.gen === suppressedAudioGen || suppressedAudioGen < 0))) {
    state.listenOn = true;
    ensureAudio();
    resetStreamSpeed();
    setButton($('#recListen'), true, t('rec_listen_stop'));
    setStatus('rec_status_listen');
    setMsg(t('rec_listen_hint'));
    syncAudioPlaybackHint(); // B 接管无手势被挂起：提示点击恢复，不假装在听
    joinListen();
  } else if (!audio.active && (state.listenOn || listenJoined) && !state.talkOn) {
    const wasListen = state.listenOn;
    state.listenOn = false;
    listenJoined = false; listenEpoch++;
    if (wasListen) {
      aacDecoder.reset();
      setButton($('#recListen'), false, t('rec_listen'));
      syncStatus();
      if (!state.serverRecOn && !state.deviceRecOn) setMsg('');
    }
  }
  if (audio.active && state.listenOn && !state.talkOn && !talkRemoteActive) joinListen();
  // 录音页共享消息两端同步：后端序号递增为准，启动中/进行中提示/
  // 停止中/上传中/已保存/失败/停止清消息与发起端显示同一条，不靠
  // 状态消失推断。首次同步只建基线，不误报历史消息；本页操作中
  // 轮询被挡，操作后补拉序号仍能对齐同一条消息。
  if (rec.resultSeq) {
    if (lastRecResultSeq === null) lastRecResultSeq = rec.resultSeq;
    else if (rec.resultSeq > lastRecResultSeq) {
      lastRecResultSeq = rec.resultSeq;
      if (!deviceChanged) {
        const kindMsg = {
          device_starting: 'rec_device_starting', device_hint: 'rec_device_hint',
          server_starting: 'rec_server_starting', server_hint: 'rec_server_hint',
          server_stopping: 'rec_server_stopping', uploading: 'rec_uploading',
          listen_starting: 'rec_listen_starting', listen_hint: 'rec_listen_hint',
          talk_starting: 'rec_talk_starting', talk_hint: 'rec_talk_hint',
        };
        if (rec.resultState === 'done') { setMsg(t('rec_saved')); loadList(); }
        else if (rec.resultState === 'error') { showRecError(new Error(rec.resultReason || 'error')); loadList(); }
        else if (rec.resultState === 'stopped') {
          if (state.serverRecOn) setMsg(t('rec_server_hint'));
          else if (state.deviceRecOn) setMsg(t('rec_device_hint'));
          else { setMsg(''); renderNotice(); }
        } else if (kindMsg[rec.resultState]) setMsg(t(kindMsg[rec.resultState]));
      }
    }
  }
  syncMicButtons();
}

let sharePollBusy = false;
let sharePollPending = false; // 在途/操作中收到的唤醒不丢：本轮结束后立即补拉最新快照
async function pollShareState() {
  if (sharePollBusy || recBusyCount > 0) { sharePollPending = true; return; }
  sharePollPending = false;
  sharePollBusy = true;
  const seq = recOpSeq;
  const devId = currentDeviceId();
  try {
    const j = await readJSON(await api('/api/share/state'));
    if (recBusyCount > 0 || seq !== recOpSeq || devId !== currentDeviceId()) return;
    const deviceChanged = devId !== shareDeviceId;
    if (deviceChanged) {
      shareDeviceId = devId;
      suppressedAudioGen = 0; currentAudioGen = 0; lastRecResultSeq = null;
      if (knownRecSeqDevice !== devId) { knownRecSeqDevice = devId; knownRecResultSeq = 0; }
      listenJoined = false; listenEpoch++;
      talkRemoteActive = false;
      talkGen = 0;
      talkJoinFailedGen = 0;
    }
    applyShareState(j.data || j, deviceChanged); // 兼容 {ok,data:{...}} 与扁平结构
  } catch (_) {
    // 服务端未就绪/离线：静默保留本页状态，下轮再试，不刷错误消息
  } finally {
    sharePollBusy = false;
    if (sharePollPending && !recBusyCount) void pollShareState();
  }
}

// ---------- 按钮状态 ----------
// 四个麦克风按钮互斥：任一开启时其余三个禁用，当前按钮可点停止。
function syncMicButtons() {
  const map = [['#recTalk', state.talkOn], ['#recListen', state.listenOn],
    ['#recDevice', state.deviceRecOn], ['#recServer', state.serverRecOn]];
  const anyOn = map.some(([, on]) => on);
  const dev = currentDevice();
  const usable = !!(dev && dev.online) && state.permKnown && !state.permDenied;
  for (const [sel, on] of map) {
    const el = $(sel);
    if (!el) continue;
    if (on) { el.disabled = el.id === 'recDevice' && state.deviceRecStopping; continue; }
    // 对讲进行中本页未加入（自动加入失败/进行中）：对讲钮可点手动
    // 加入，其余钮禁用（麦克风已在对讲）；监听中可点对讲转入对讲。
    // 监听与服务端录音可共存（同一路麦克风，服务端切 PCM 录音）。
    if (el.id === 'recTalk') {
      el.disabled = !usable || state.deviceRecOn || state.serverRecOn;
      continue;
    }
    const coexist = (el.id === 'recListen' && state.serverRecOn && !state.talkOn && !state.deviceRecOn) ||
      (el.id === 'recServer' && state.listenOn && !state.talkOn && !state.deviceRecOn);
    el.disabled = ((anyOn && !coexist) || !usable || talkRemoteActive);
  }
}

function setButton(el, on, label) {
  if (!el) return;
  el.textContent = label;
  el.dataset.on = on ? '1' : '';
  syncMicButtons();
}

function bind() {
  // 本页操作进行中忽略重复点击（如对讲授权弹窗期间再点开始）
  $('#recTalk').onclick = () => { if (!recBusyCount) { talkJoinFailedGen = 0; state.talkOn ? stopTalk() : startTalk(); } };
  $('#recListen').onclick = () => { if (!recBusyCount) state.listenOn ? stopListen() : startListen(); };
  $('#recDevice').onclick = () => { if (!recBusyCount) state.deviceRecOn ? stopDeviceRec() : startDeviceRec(); };
  $('#recServer').onclick = () => { if (!recBusyCount) state.serverRecOn ? stopServerRec() : startServerRec(); };
  onDevicesChange(() => {
    renderNotice();
    refreshPermTip();
    const id = currentDeviceId();
    if (id === state.deviceId) return;
    state.deviceId = id;
    loadList();
  });
  onDeviceChange(async () => {
    // 代次先递增：旧设备在途停止/启动收尾全部作废，不覆盖新设备接管状态。
    // 下面本地清理以新代次调用 stopTalk/stopListen，收尾正常执行。
    recDeviceGen++;
    listenStopping = false;
    // 切设备只本地停播放/清状态，不发 audio/stop：stop 是真停，会误停旧
    // 设备上其他浏览器正在听的麦克风/对讲；唯一观看者也靠租约过期兜底。
    // 对讲参与者只退本人带旧 deviceId（shareDeviceId 轮询同步前仍是旧设备）。
    // 新设备监听/录音/对讲占用由 share/state 轮询接管同步；操作计数挡住
    // 轮询在本地清理完成前把新状态同步进来又被清掉。
    if (state.talkOn || talkJoined) await stopTalk(true, true);
    if (state.listenOn || listenJoined) await stopListen(true, true);
    state.deviceRecOn = false;
    state.deviceRecStopping = false;
    state.serverRecOn = false;
    state.permKnown = false; state.permDenied = false;
    suppressedAudioGen = 0;
    talkRemoteActive = false;
    talkGen = 0;
    talkJoinFailedGen = 0;
    setButton($('#recDevice'), false, t('rec_device'));
    setButton($('#recServer'), false, t('rec_server'));
    setButton($('#recListen'), false, t('rec_listen'));
    setButton($('#recTalk'), false, t('rec_talk'));
    syncStatus();
    renderNotice();
  });
  onLangChange(() => {
    state.noticeText = '';
    renderNotice();
    renderList();
    setStatus(state.talkOn ? 'rec_status_talk' : state.listenOn ? 'rec_status_listen' : state.deviceRecOn ? 'rec_status_device' : state.serverRecOn ? 'rec_status_server' : 'rec_idle');
  });
}

async function main() {
  bind();
  syncMicButtons();
  bindEnterSearch($('#recSearch'), v => { recQuery = v.toLowerCase(); renderList(); });
  ['input','change'].forEach(ev => $('#recLimit').addEventListener(ev, renderList));
  $('#recSelectAll').onchange = e => { recRows().forEach(x => e.target.checked ? recSelected.add(x.id) : recSelected.delete(x.id)); renderList(); };
  $('#recBatchDel').onclick = async () => {
    const sel = state.items.filter(x => recSelected.has(x.id));
    const r = await batchDelete(sel, it => post('/api/recordings/delete', { id: it.id }));
    if (!r) return;
    sel.forEach(it => blobCache.delete(it.id));
    recSelected.clear();
    await loadList();
    setMsg(batchResultText(r));
  };
  await initI18n();
  await fetchDevices();
  renderNotice();
  refreshPermTip();
  pollShareState();
  setInterval(pollShareState, 2000);
  // 标签页冻结回前台：立即刷新共享状态并续监听/对讲租约（冻结期间
  // 租约可能已过期被清，还在进行则 joinOnly 重新登记，已结束则续租
  // 失败/409 同步停本页，不留残留参与者），恢复被挂起的 AudioContext；
  // WS 探活重连由 createSocket 统一处理。
  onWake(() => {
    void pollShareState();
    renewListen();
    if (talkRenewNow) void talkRenewNow();
    if (state.listenOn || state.talkOn) { ensureAudio(); syncAudioPlaybackHint(); }
  });
  // 接管自动播放被自动播放策略挂起时，首次手势恢复 AudioContext
  // （含 iOS 认的 touchend/click + 静音缓冲解锁，见 audiounlock.js）。
  bindAudioUnlock(() => state.listenOn || state.talkOn, ensureAudio);
  await loadList();
  // 录音文件实时自动刷新：文件夹有变动时列表自动更新（5 秒轮询，签名不变不重绘，避免打断播放）
  setInterval(async () => {
    if (document.hidden) return;
    try {
      const r = await api('/api/recordings');
      if (!r.ok) return;
      const d = await r.json().catch(() => ({}));
      const items = (d && (d.items || d.recordings)) || [];
      const sig = items.map(i => i.id + ':' + (i.size || 0)).join(',');
      if (sig !== state.items.map(i => i.id + ':' + (i.size || 0)).join(',')) {
        state.items = items;
        renderList();
      }
    } catch (_) {}
  }, 5000);
  setInterval(refreshStreamSpeed, 500);
  state.ws = createSocket({
  page: 'recordings',
    onOpen: () => { state.wsReady = true; talkJoinFailedGen = 0; void pollShareState(); },
    onClose: () => { state.wsReady = false; if (state.talkOn) stopTalk(true, true); if (state.listenOn) stopListen(true, true); },
    onMessage: m => {
      if (m instanceof ArrayBuffer) { onAudioBinary(new Uint8Array(m)); return; }
      // 录音状态以服务端后端为准：任一端录音启停落地后广播唤醒，
      // 立即重拉 share/state 同步按钮（A 开 B 同步录音中、任一停
      // 全部同步停），2 秒轮询只作兜底。
      if (m && m.type === 'recording_share') {
        // 先记广播序号再拉取：在途慢响应的旧快照靠此守卫整份丢弃。
        if (m.deviceId && m.deviceId === currentDeviceId() && m.resultSeq) {
          if (knownRecSeqDevice !== m.deviceId) { knownRecSeqDevice = m.deviceId; knownRecResultSeq = 0; }
          if (m.resultSeq > knownRecResultSeq) knownRecResultSeq = m.resultSeq;
        }
        void pollShareState();
      }
    },
  });
  window.addEventListener('beforeunload', () => {
    releaseMicStream(true); // 缓存复用的麦克风轨关页真停，不留指示
    // 关页只退出本人：不发 audio/stop/talk_stop，主动点结束才全结束，
    // 不误停其他浏览器正在听的监听/正在进行的对讲。
    if (talkJoined) beaconJSON('/api/share/talk', { viewerId, on: false, leaveOnly: true, gen: talkGen, deviceId: shareDeviceId || currentDeviceId() });
  });
}

main();
})();
