// 实时画面页：WebSocket 消息路由 + 画面开关/帧率 + 各功能模块装配
import { $ } from '../core/dom.js';
import { t, initI18n, onLangChange } from '../core/i18n.js';
import { currentDeviceId, onDeviceChange, renderStatus } from '../core/devices.js';
import { api } from '../core/auth.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initScreen, resetScreen, burstKeyframes, stopBurst, onBinary, onConfig, onResync } from '../features/screen.js';
import { setupTouch } from '../features/touch.js';
import { setupInput } from '../features/input.js';
import { setupKeys } from '../features/keys.js';
import { setupAudio, audioStop, isAudioOn, onAudioFrame } from '../features/audio.js';
import { initVolumeUI, setVolumeFromState, setVolumeEnabled } from '../features/volume.js';
import { applyState, resetDiag, permOk } from '../features/diag.js';

mountNav('live');

const state = {
  livePlaying: false, liveFps: 24, liveFrames: 0, liveShown: 0, online: false,
  transport: 'idle', transportDetail: '', shotMode: false,
  sdk: 0, accessibilityOn: false,
};
const els = {
  stage: $('#liveStage'),
  canvas: $('#liveCanvas'),
  img: $('#liveImg'),
  placeholder: $('#livePlaceholder'),
};
let ws = null;

const ctx = {
  state,
  els,
  canvas: els.canvas,
  stage: els.stage,
  img: els.img,
  placeholder: els.placeholder,
  send: m => { if (ws) ws.send(typeof m === 'string' ? m : JSON.stringify(m)); },
  sendScreen: op => ctx.send(JSON.stringify({ type: 'screen', op, fps: state.liveFps })),
  sendRaw: op => ctx.send(JSON.stringify({ type: 'screen', op })),
  setTransport,
};

// ---------- 传输通道状态：固定 WS 中继 ----------
function setTransport(kind, detail) {
  state.transport = kind;
  state.transportDetail = detail || '';
  const badge = document.getElementById('liveTransport');
  const d = document.getElementById('liveTransportDetail');
  if (badge) {
    const map = {
      idle: ['text-bg-secondary', t('xport_idle')],
      ws: ['text-bg-primary', t('xport_ws')],
    };
    const m = map[kind] || map.idle;
    badge.className = 'badge rounded-pill ' + m[0];
    badge.textContent = m[1];
  }
  if (d) d.textContent = detail || '';
}

// ---------- 开关 / 帧率 ----------
function updateLiveToggle(on) {
  const b = $('#liveToggle');
  b.textContent = on ? t('live_stop') : t('live_start');
  b.classList.toggle('btn-danger', on);
  b.classList.toggle('btn-primary', !on);
}

// ---------- 看屏模式能力判断 ----------
// ADB screencap 命令本身从 Android 4.0（API 14）就有；本项目走的是本机 127.0.0.1:5555，
// 这个固定端口在 Android 6–10 最可靠。Android 11+ 默认使用无线调试的随机端口，
// 只有在 ADB 已经授权/5555 已打开时才保留 ADB 看屏作为无障碍不可用时的兜底。
function shotSupported() {
  if (!state.sdk) return false;
  if (state.sdk >= 30 && state.accessibilityOn) return true;
  if (state.sdk < 30) return true;
  return permOk('adb') === true;
}

function renderShotToggle() {
  const el = $('#liveShotToggle');
  if (!el) return;
  if (!shotSupported()) { el.classList.add('d-none'); return; }
  el.classList.remove('d-none');
  el.textContent = state.shotMode ? t('live_shot_stop') : t('live_shot_start');
  el.classList.toggle('btn-success', state.shotMode);
  el.classList.toggle('btn-outline-secondary', !state.shotMode);
}
async function startShotMode() {
  if (!currentDeviceId()) { alert(t('need_device')); return; }
  if (!shotSupported()) { $('#liveInfo').textContent = t('live_shot_unsupported'); return; }
  if (state.livePlaying && !state.shotMode) { try { stopLive(); } catch (_) {} }
  resetScreen();
  try {
    const r = await api('/api/device/op', { method: 'POST', body: JSON.stringify({ op: 'screen_shot_start' }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) { $('#liveInfo').textContent = (j.reason || ('HTTP ' + r.status)); renderShotToggle(); return; }
  } catch (e) { $('#liveInfo').textContent = t('live_shot_fail'); renderShotToggle(); return; }
  state.shotMode = true; state.livePlaying = true; state.liveFrames = 0; state.liveShown = 0;
  els.canvas.hidden = true; els.img.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_shot_connecting');
  $('#liveInfo').textContent = t('live_shot_hint');
  updateLiveToggle(false);
  // 看屏模式同样走设备音量；此前只有“开启实时画面”才启用滑块，导致 ADB/截屏模式下音量不可调
  setVolumeEnabled(true);
  startFpsTimer();
  renderShotToggle();
}
function stopShotMode() {
  state.shotMode = false; state.livePlaying = false;
  try { api('/api/device/op', { method: 'POST', body: JSON.stringify({ op: 'screen_shot_stop' }), headers: { 'Content-Type': 'application/json' } }); } catch (_) {}
  els.img.hidden = true; els.canvas.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  $('#liveInfo').textContent = '';
  setVolumeEnabled(false);
  stopFpsTimer();
  renderShotToggle();
}

function startLive() {
  if (!currentDeviceId()) { alert(t('need_device')); return; }
  if (state.shotMode) { try { stopShotMode(); } catch (_) {} }
  // 采集权限闸门：设备未授权屏幕采集时直接阻止，避免开了画面却一直黑屏
  if (permOk('screen') === false) { alert(t('live_need_screen')); return; }
  state.livePlaying = true;
  state.liveFrames = 0;
  state.liveShown = 0;
  resetScreen();
  window.__waitingFirstFrame = true;
  setTransport('idle', '');
  startFpsTimer();
  els.img.hidden = true;
  // 体验：重开时若之前有画面，先显示上一帧并标“连接中”；否则显示占位“连接中”
  if (window.__hadFrame) { els.canvas.hidden = false; els.placeholder.hidden = true; }
  else { els.placeholder.hidden = false; els.placeholder.textContent = t('live_connecting'); }
  $('#liveInfo').textContent = ('VideoDecoder' in window) ? t('live_connecting') : t('live_unsupported');
  // 客户端不再有 WebRTC，直接开挖采集管线，画面固定走 WS 中继
  sendScreen('start');
  burstKeyframes(2000);
  clearTimeout(window.__nh);
  window.__nh = setTimeout(() => {
    if (state.livePlaying && state.liveFrames === 0) $('#liveInfo').textContent = t('live_noframes');
  }, 8000);
  updateLiveToggle(true);
  setVolumeEnabled(true);
}

function stopLive() {
  state.livePlaying = false;
  // 关闭实时画面时，麦克风/内置声音一并停止（音频仅在实时画面期间采集）
  if (isAudioOn()) { try { audioStop(); } catch (_) {} }
  sendScreen('stop');
  clearTimeout(window.__nh);
  stopBurst();
  els.canvas.hidden = true;
  els.img.hidden = true;
  els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  updateLiveToggle(false);
  setVolumeEnabled(false);
  $('#liveInfo').textContent = '';
  setTransport('idle', '');
  stopFpsTimer();
}

function sendScreen(op) { ctx.sendScreen(op); }

$('#liveToggle').onclick = () => { state.livePlaying ? stopLive() : startLive(); };
if ($('#liveShotToggle')) $('#liveShotToggle').onclick = () => { state.shotMode ? stopShotMode() : startShotMode(); };
$('#fpsGroup').querySelectorAll('button').forEach(b => {
  b.onclick = () => {
    state.liveFps = parseInt(b.dataset.fps, 10);
    $('#fpsGroup').querySelectorAll('button').forEach(x => x.classList.toggle('active', x === b));
    // 运行时重配帧率，不重启采集（设备端热更新目标 fps）
    if (state.livePlaying) sendScreen('fps');
  };
});

let fpsLast = 0, fpsTimer = null;
function startFpsTimer() {
  stopFpsTimer();
  fpsLast = state.liveShown;
  fpsTimer = setInterval(() => {
    const el = document.getElementById('liveFpsNow');
    const diff = state.liveShown - fpsLast;
    fpsLast = state.liveShown;
    if (el) el.textContent = state.livePlaying ? String(Math.max(0, diff)) : '0';
  }, 1000);
}
function stopFpsTimer() {
  if (fpsTimer) { clearInterval(fpsTimer); fpsTimer = null; }
  const el = document.getElementById('liveFpsNow');
  if (el) el.textContent = '0';
}

// ---------- WebSocket 消息路由 ----------
function onMessage(m) {
  if (m instanceof ArrayBuffer) { onBinary(new Uint8Array(m)); return; }
  if (m.type === 'state') {
    state.sdk = m.sdk || 0;
    state.accessibilityOn = !!m.accessibilityOn;
    applyState(m);
    setVolumeFromState(m.volume);
    renderShotToggle();
  }
  else if (m.type === 'screen_config') onConfig(m.data);
  else if (m.type === 'audio') onAudioFrame(m.data);
  else if (m.type === 'screen_resync') onResync();
}

// ---------- 装配与启动 ----------
initScreen(ctx);
setupTouch(ctx);
setupInput();
setupKeys(ctx);
setupAudio(ctx);
initVolumeUI();

onDeviceChange(() => {
  resetDiag();
  state.sdk = 0; state.accessibilityOn = false;
  if (ws) ws.close();
  renderShotToggle();
});
onLangChange(() => {
  setTransport(state.transport, state.transportDetail);
  updateLiveToggle(state.livePlaying);
  renderShotToggle();
  if (!state.livePlaying) els.placeholder.textContent = t('live_placeholder');
});

await initI18n();
renderShotToggle();

ws = createSocket({
  onOpen(c) {
    state.online = true;
    renderStatus();
    // 实时画面固定走 WS 中继；重连后重新拉起设备采集
    if (state.livePlaying) sendScreen('start');
  },
  onClose() { state.online = false; renderStatus(); },
  onMessage,
});
