// 录音页：实时对话、监听客户端麦克风、设备端录音、服务端录音，以及设备/服务端录音文件管理。
import { $ } from '../core/dom.js';
import { api } from '../core/auth.js';
import { currentDeviceId, onDevicesChange } from '../core/devices.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { friendlyError } from '../core/remote.js';

mountNav('recordings');

const state = {
  talkOn: false, listenOn: false, deviceRecOn: false, serverRecOn: false,
  ws: null, wsReady: false, audioCtx: null, micStream: null, micNode: null,
  items: [], localItems: [],
};

function setMsg(text, kind = 'secondary') {
  const el = $('#recMsg');
  if (!el) return;
  el.className = 'alert alert-' + kind + ' py-2';
  el.textContent = text || '';
  el.classList.toggle('d-none', !text);
}

function setStatus(key) {
  const el = $('#recStatus');
  if (el) el.textContent = t(key);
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
  if (currentDeviceId()) return true;
  setMsg(t('rec_need_device'), 'warning');
  return false;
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

// ---------- 录音列表（设备本地 + 服务端） ----------
function badge(text, cls) {
  const s = document.createElement('span');
  s.className = 'badge ' + cls;
  s.textContent = text;
  return s;
}

function renderList() {
  const tb = $('#recTbody');
  if (!tb) return;
  tb.replaceChildren();
  const rows = [
    ...state.localItems.map(x => ({ ...x, local: true })),
    ...state.items.map(x => ({ ...x, local: false })),
  ].sort((a, b) => new Date(b.createdAt || 0) - new Date(a.createdAt || 0));
  $('#recEmpty').classList.toggle('d-none', rows.length > 0);
  for (const it of rows) {
    const tr = document.createElement('tr');
    const nameTd = document.createElement('td');
    const name = document.createElement('div');
    name.className = 'fw-semibold';
    name.textContent = it.name || it.id;
    nameTd.appendChild(name);
    if (it.local) {
      const hint = document.createElement('div');
      hint.className = 'small text-secondary';
      hint.textContent = t('rec_local_hint');
      nameTd.appendChild(hint);
    } else if (it.url) {
      // 媒体文件接口需要鉴权头，原生 <audio src> 无法带 token，先 fetch 成 blob 再播放。
      const audio = document.createElement('audio');
      audio.controls = true;
      audio.preload = 'none';
      audio.className = 'mt-1 d-none';
      audio.style.maxWidth = '320px';
      audio.style.height = '30px';
      const playBtn = document.createElement('button');
      playBtn.className = 'btn btn-sm btn-outline-info mt-1';
      playBtn.textContent = t('rec_play');
      playBtn.onclick = () => togglePlay(it, audio, playBtn);
      audio.onended = () => { playBtn.textContent = t('rec_play'); };
      nameTd.append(playBtn, audio);
    }
    tr.appendChild(nameTd);

    const storageTd = document.createElement('td');
    storageTd.appendChild(it.storage === 'client'
      ? badge(t('rec_storage_client'), 'text-bg-info')
      : badge(t('rec_storage_server'), 'text-bg-success'));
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
    if (it.local) {
      const up = document.createElement('button');
      up.className = 'btn btn-sm btn-outline-primary me-1';
      up.textContent = t('rec_upload');
      up.onclick = () => uploadLocal(it, up);
      const rn = document.createElement('button');
      rn.className = 'btn btn-sm btn-outline-light me-1';
      rn.textContent = t('rec_rename');
      rn.onclick = () => renameLocal(it);
      const del = document.createElement('button');
      del.className = 'btn btn-sm btn-outline-danger';
      del.textContent = t('rec_delete');
      del.onclick = () => deleteLocal(it);
      actTd.append(up, rn, del);
    } else {
      const dl = document.createElement('button');
      dl.className = 'btn btn-sm btn-outline-secondary me-1';
      dl.textContent = t('rec_download');
      dl.onclick = () => downloadItem(it);
      const rn = document.createElement('button');
      rn.className = 'btn btn-sm btn-outline-light me-1';
      rn.textContent = t('rec_rename');
      rn.onclick = () => renameItem(it);
      const del = document.createElement('button');
      del.className = 'btn btn-sm btn-outline-danger';
      del.textContent = t('rec_delete');
      del.onclick = () => deleteItem(it);
      actTd.append(dl, rn, del);
    }
    tr.appendChild(actTd);
    tb.appendChild(tr);
  }
}

async function loadList() {
  try {
    const r = await api('/api/recordings');
    const j = await readJSON(r);
    state.items = j.items || [];
  } catch (e) {
    setMsg(t('rec_load_fail', friendlyError(e)), 'danger');
    return;
  }
  try {
    const r = await api('/api/recordings/local');
    const j = await readJSON(r);
    state.localItems = j.items || [];
  } catch (_) {
    // 旧版客户端没有 rec_list 命令，服务端列表仍然可用。
    state.localItems = [];
  }
  renderList();
}

async function uploadLocal(it, btn) {
  if (btn) btn.disabled = true;
  setMsg(t('rec_uploading'), 'secondary');
  try {
    await post('/api/recordings/local/upload', { id: it.id });
    setMsg(t('rec_upload_ok'), 'success');
    await loadList();
  } catch (e) {
    setMsg(friendlyError(e), 'danger');
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function renameLocal(it) {
  const name = prompt(t('rec_rename_prompt'), it.name || '');
  if (name === null) return;
  const v = name.trim();
  if (!v) return;
  try {
    await post('/api/recordings/local/rename', { id: it.id, name: v });
    await loadList();
  } catch (e) { setMsg(friendlyError(e), 'danger'); }
}

async function deleteLocal(it) {
  if (!confirm(t('rec_delete_confirm', it.name || it.id))) return;
  try {
    await post('/api/recordings/local/delete', { id: it.id });
    state.localItems = state.localItems.filter(x => x.id !== it.id);
    renderList();
  } catch (e) { setMsg(friendlyError(e), 'danger'); }
}

async function renameItem(it) {
  const name = prompt(t('rec_rename_prompt'), it.name || '');
  if (name === null) return;
  const v = name.trim();
  if (!v) return;
  try {
    await post('/api/recordings/rename', { id: it.id, name: v });
    await loadList();
  } catch (e) { setMsg(friendlyError(e), 'danger'); }
}

async function deleteItem(it) {
  if (!confirm(t('rec_delete_confirm', it.name || it.id))) return;
  try {
    await post('/api/recordings/delete', { id: it.id });
    state.items = state.items.filter(x => x.id !== it.id);
    renderList();
  } catch (e) { setMsg(friendlyError(e), 'danger'); }
}

// 服务端录音：带鉴权头取回文件，播放和下载都走 blob，避免 <audio>/<a> 丢 token。
const blobCache = new Map();

async function fetchBlob(it) {
  if (blobCache.has(it.id)) return blobCache.get(it.id);
  const r = await api(it.url);
  if (!r.ok) throw new Error('HTTP ' + r.status);
  const b = await r.blob();
  blobCache.set(it.id, b);
  return b;
}

async function togglePlay(it, audio, btn) {
  try {
    if (audio.paused) {
      if (!audio.src) {
        const b = await fetchBlob(it);
        audio.src = URL.createObjectURL(b);
      }
      audio.classList.remove('d-none');
      await audio.play();
      btn.textContent = t('rec_pause');
      setMsg('', 'secondary');
    } else {
      audio.pause();
      btn.textContent = t('rec_play');
    }
  } catch (e) {
    setMsg(t('rec_play_fail', friendlyError(e)), 'danger');
  }
}

async function downloadItem(it) {
  try {
    const b = await fetchBlob(it);
    const a = document.createElement('a');
    const url = URL.createObjectURL(b);
    a.href = url;
    const base = String(it.name || it.id).replace(/\.(wav|mp3|webm|ogg|m4a)$/i, '');
    a.download = base + '.' + (it.ext || 'bin');
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 30000);
  } catch (e) {
    setMsg(t('rec_download_fail', friendlyError(e)), 'danger');
  }
}

// ---------- 音频播放 ----------
function ensureAudio() {
  if (!state.audioCtx) {
    const AC = window.AudioContext || window.webkitAudioContext;
    if (AC) state.audioCtx = new AC();
  }
  if (state.audioCtx && state.audioCtx.state === 'suspended') state.audioCtx.resume();
  return state.audioCtx;
}

let playNext = 0;
function playPcm(pcm, sr) {
  const c = ensureAudio();
  if (!c) return;
  const buf = c.createBuffer(1, pcm.length, sr || 44100);
  const ch = buf.getChannelData(0);
  for (let i = 0; i < pcm.length; i++) ch[i] = pcm[i] / 32768;
  const src = c.createBufferSource();
  src.buffer = buf;
  src.connect(c.destination);
  const now = c.currentTime;
  if (playNext < now + 0.05 || playNext > now + 0.35) playNext = now + 0.05;
  try { src.start(playNext); } catch (_) {}
  playNext += buf.duration;
}

function onAudioFrame(data) {
  if (!data || !data.pcm || (!state.talkOn && !state.listenOn)) return;
  try {
    const bin = atob(data.pcm);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    playPcm(new Int16Array(bytes.buffer, 0, Math.floor(bytes.length / 2)), data.sr || 44100);
  } catch (_) {}
}

// ---------- 实时对话 ----------
function pcm16Base64(float32, inRate, outRate = 44100) {
  const ratio = inRate / outRate;
  const n = Math.floor(float32.length / ratio);
  const out = new Int16Array(n);
  for (let i = 0; i < n; i++) {
    let s = float32[Math.floor(i * ratio)] || 0;
    s = Math.max(-1, Math.min(1, s));
    out[i] = s < 0 ? s * 0x8000 : s * 0x7fff;
  }
  const bytes = new Uint8Array(out.buffer);
  let bin = '';
  for (let i = 0; i < bytes.length; i += 0x8000) {
    bin += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
  }
  return btoa(bin);
}

async function startTalk() {
  if (!needDevice()) return;
  if (!state.wsReady) { setMsg(t('rec_ws_not_ready'), 'warning'); return; }
  if (state.deviceRecOn || state.serverRecOn || state.listenOn) { setMsg(t('rec_busy'), 'warning'); return; }
  if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
    setMsg(t('rec_mic_unsupported'), 'warning');
    return;
  }
  setMsg(t('rec_talk_starting'), 'secondary');
  try {
    const j = await post('/api/audio/start', { source: 'mic', forceWs: true });
    if (!j.started) throw new Error(j.reason || t('rec_mic_start_fail'));
    ensureAudio();
    const stream = await navigator.mediaDevices.getUserMedia({
      audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
    state.micStream = stream;
    const c = ensureAudio();
    const src = c.createMediaStreamSource(stream);
    const node = c.createScriptProcessor(4096, 1, 1);
    const mute = c.createGain();
    mute.gain.value = 0;
    node.onaudioprocess = e => {
      if (!state.talkOn || !state.wsReady || !state.ws) return;
      const pcm = pcm16Base64(e.inputBuffer.getChannelData(0), c.sampleRate, 44100);
      state.ws.send(JSON.stringify({ type: 'talk', pcm, sr: 44100 }));
    };
    src.connect(node); node.connect(mute); mute.connect(c.destination);
    state.micNode = { src, node, mute };
    state.talkOn = true;
    setButton($('#recTalk'), true, t('rec_talk_stop'));
    setStatus('rec_status_talk');
    setMsg(t('rec_talk_hint'), 'success');
  } catch (e) {
    await stopTalk(true);
    setMsg(friendlyError(e), 'danger');
  }
}

async function stopTalk(silent = false) {
  state.talkOn = false;
  if (state.micNode) {
    try { state.micNode.node.disconnect(); state.micNode.src.disconnect(); state.micNode.mute.disconnect(); } catch (_) {}
    state.micNode = null;
  }
  if (state.micStream) {
    try { state.micStream.getTracks().forEach(x => x.stop()); } catch (_) {}
    state.micStream = null;
  }
  if (state.ws && state.wsReady) state.ws.send(JSON.stringify({ type: 'talk_stop' }));
  try { await api('/api/audio/stop', { method: 'POST' }); } catch (_) {}
  setButton($('#recTalk'), false, t('rec_talk'));
  if (!state.listenOn) setStatus('rec_idle');
  if (!silent) setMsg('', 'secondary');
}

// ---------- 监听客户端麦克风（不录浏览器） ----------
async function startListen() {
  if (!needDevice()) return;
  if (!state.wsReady) { setMsg(t('rec_ws_not_ready'), 'warning'); return; }
  if (state.talkOn || state.deviceRecOn || state.serverRecOn) { setMsg(t('rec_busy'), 'warning'); return; }
  setMsg(t('rec_listen_starting'), 'secondary');
  try {
    const j = await post('/api/audio/start', { source: 'mic', forceWs: true });
    if (!j.started) throw new Error(j.reason || t('rec_mic_start_fail'));
    ensureAudio();
    state.listenOn = true;
    playNext = 0;
    setButton($('#recListen'), true, t('rec_listen_stop'));
    setStatus('rec_status_listen');
    setMsg(t('rec_listen_hint'), 'success');
  } catch (e) {
    setMsg(friendlyError(e), 'danger');
  }
}

async function stopListen() {
  state.listenOn = false;
  try { await api('/api/audio/stop', { method: 'POST' }); } catch (_) {}
  setButton($('#recListen'), false, t('rec_listen'));
  if (!state.talkOn) setStatus('rec_idle');
  setMsg('', 'secondary');
}

// ---------- 设备端 / 服务端录音 ----------
async function startDeviceRec() {
  if (!needDevice()) return;
  if (state.talkOn || state.listenOn || state.serverRecOn) { setMsg(t('rec_busy'), 'warning'); return; }
  const name = '设备录音-' + new Date().toISOString().slice(0, 19).replace(/[-:T]/g, '');
  setMsg(t('rec_device_starting'), 'secondary');
  try {
    await post('/api/recordings/start', { mode: 'device', name });
    state.deviceRecOn = true;
    setButton($('#recDevice'), true, t('rec_device_stop'));
    setStatus('rec_status_device');
    setMsg(t('rec_device_hint'), 'info');
  } catch (e) { setMsg(friendlyError(e), 'danger'); }
}

async function stopDeviceRec() {
  const btn = $('#recDevice');
  if (btn) btn.disabled = true;
  setMsg(t('rec_device_saving'), 'secondary');
  try {
    await post('/api/recordings/stop', { mode: 'device' });
    state.deviceRecOn = false;
    setButton(btn, false, t('rec_device'));
    setStatus('rec_idle');
    setMsg(t('rec_device_saved'), 'success');
    await loadList();
  } catch (e) {
    state.deviceRecOn = false;
    setButton(btn, false, t('rec_device'));
    setStatus('rec_idle');
    setMsg(friendlyError(e), 'danger');
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function startServerRec() {
  if (!needDevice()) return;
  if (state.talkOn || state.listenOn || state.deviceRecOn) { setMsg(t('rec_busy'), 'warning'); return; }
  const name = '服务端录音-' + new Date().toISOString().slice(0, 19).replace(/[-:T]/g, '');
  setMsg(t('rec_server_starting'), 'secondary');
  try {
    await post('/api/recordings/start', { mode: 'server', name });
    state.serverRecOn = true;
    setButton($('#recServer'), true, t('rec_server_stop'));
    setStatus('rec_status_server');
    setMsg(t('rec_server_hint'), 'info');
  } catch (e) { setMsg(friendlyError(e), 'danger'); }
}

async function stopServerRec() {
  const btn = $('#recServer');
  if (btn) btn.disabled = true;
  setMsg(t('rec_server_stopping'), 'secondary');
  try {
    await post('/api/recordings/stop', { mode: 'server' });
    state.serverRecOn = false;
    setButton(btn, false, t('rec_server'));
    setStatus('rec_idle');
    setMsg(t('rec_saved'), 'success');
    await loadList();
  } catch (e) {
    state.serverRecOn = false;
    setButton(btn, false, t('rec_server'));
    setStatus('rec_idle');
    setMsg(friendlyError(e), 'danger');
  } finally {
    if (btn) btn.disabled = false;
  }
}

// ---------- 按钮状态 ----------
function setButton(el, on, label) {
  if (!el) return;
  el.textContent = label;
  el.dataset.on = on ? '1' : '';
  if (el.id === 'recTalk') {
    el.classList.toggle('btn-danger', on);
    el.classList.toggle('btn-outline-danger', !on);
  }
  if (el.id === 'recListen') {
    el.classList.toggle('btn-info', on);
    el.classList.toggle('btn-outline-info', !on);
  }
}

function bind() {
  $('#recTalk').onclick = () => state.talkOn ? stopTalk() : startTalk();
  $('#recListen').onclick = () => state.listenOn ? stopListen() : startListen();
  $('#recDevice').onclick = () => state.deviceRecOn ? stopDeviceRec() : startDeviceRec();
  $('#recServer').onclick = () => state.serverRecOn ? stopServerRec() : startServerRec();
  $('#recRefresh').onclick = loadList;
  // 只在设备选择发生变化时刷新，避免设备轮询每次都重建列表、打断播放。
  let lastDevice = currentDeviceId();
  onDevicesChange(() => {
    const id = currentDeviceId();
    if (id !== lastDevice) { lastDevice = id; loadList(); }
  });
  onLangChange(() => {
    renderList();
    setStatus(state.talkOn ? 'rec_status_talk' : state.listenOn ? 'rec_status_listen' :
      state.deviceRecOn ? 'rec_status_device' : state.serverRecOn ? 'rec_status_server' : 'rec_idle');
  });
}

async function main() {
  bind();
  await initI18n();
  await loadList();
  state.ws = createSocket({
    onOpen: () => { state.wsReady = true; },
    onClose: () => {
      state.wsReady = false;
      if (state.talkOn) stopTalk(true);
      if (state.listenOn) { state.listenOn = false; setButton($('#recListen'), false, t('rec_listen')); }
    },
    onMessage: m => {
      if (m && m.type === 'audio') onAudioFrame(m.data);
    },
  });
  window.addEventListener('beforeunload', () => {
    if (state.talkOn && state.ws && state.wsReady) {
      try { state.ws.send(JSON.stringify({ type: 'talk_stop' })); } catch (_) {}
    }
    if (state.listenOn) {
      try { fetch('/api/audio/stop', { method: 'POST', keepalive: true }); } catch (_) {}
    }
  });
}

main();
