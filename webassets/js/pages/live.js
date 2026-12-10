// 实时画面页：WebSocket 消息路由 + 画面开关/帧率 + 各功能模块装配
import { $ } from '../core/dom.js';
import { t, initI18n, onLangChange } from '../core/i18n.js';
import { currentDeviceId, onDeviceChange, renderStatus, devState } from '../core/devices.js';
import { api } from '../core/auth.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initScreen, resetScreen, burstKeyframes, stopBurst, onBinary, onFrame, onConfig, onResync } from '../features/screen.js';
import { initRtc, startWebRtc, stopWebRtc, onRtc } from '../features/rtc.js';
import { setupTouch } from '../features/touch.js';
import { setupInput } from '../features/input.js';
import { setupKeys } from '../features/keys.js';
import { setupAudio, audioStop, isAudioOn, onAudioFrame } from '../features/audio.js';
import { initVolumeUI, setVolumeFromState, setVolumeEnabled } from '../features/volume.js';
import { applyState, resetDiag, permOk } from '../features/diag.js';

mountNav('live');

const state = { livePlaying: false, liveFps: 24, liveFrames: 0, liveShown: 0, online: false, transport: 'idle', transportDetail: '', shotMode: false };
const els = {
  stage: $('#liveStage'),
  canvas: $('#liveCanvas'),
  img: $('#liveImg'),
  video: $('#liveVideo'),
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

// ---------- 传输通道状态：优先 RTC，不可用自动回退 WS ----------
function setTransport(kind, detail) {
  state.transport = kind;
  state.transportDetail = detail || '';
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

// ---------- 开关 / 帧率 ----------
function updateLiveToggle(on) {
  const b = $('#liveToggle');
  b.textContent = on ? t('live_stop') : t('live_start');
  b.classList.toggle('btn-danger', on);
  b.classList.toggle('btn-primary', !on);
}

// ---------- 看屏模式（无障碍截屏，Android 11+，免屏幕共享授权）----------
function deviceSdkNow() {
  const cur = devState.list.find(d => d.id === devState.currentId);
  return cur ? (cur.sdk || 0) : 0;
}
function renderShotToggle() {
  const el = $('#liveShotToggle');
  if (!el) return;
  el.classList.toggle('d-none', deviceSdkNow() < 30); // 仅 Android 11+ 显示
  el.textContent = state.shotMode ? t('live_shot_stop') : t('live_shot_start');
  el.classList.toggle('btn-success', state.shotMode);
  el.classList.toggle('btn-outline-secondary', !state.shotMode);
}
async function startShotMode() {
  if (!currentDeviceId()) { alert(t('need_device')); return; }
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
  renderShotToggle();
}
function stopShotMode() {
  state.shotMode = false; state.livePlaying = false;
  try { api('/api/device/op', { method: 'POST', body: JSON.stringify({ op: 'screen_shot_stop' }), headers: { 'Content-Type': 'application/json' } }); } catch (_) {}
  els.img.hidden = true; els.canvas.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  $('#liveInfo').textContent = '';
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
  // 先让设备开挖采集管线，再发起 RTC 协商，避免 hello 早于 screen_start 被设备忽略
  sendScreen('start');
  startWebRtc();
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
  stopWebRtc();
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
  if (m.type === 'state') { applyState(m); setVolumeFromState(m.volume); }
  else if (m.type === 'screen_frame') onFrame(m.data);
  else if (m.type === 'screen_config') onConfig(m.data);
  else if (m.type === 'audio') onAudioFrame(m.data);
  else if (m.type === 'rtc') onRtc(m.data);
  else if (m.type === 'screen_resync') onResync();
}

// ---------- 装配与启动 ----------
initScreen(ctx);
initRtc(ctx);
setupTouch(ctx);
setupInput();
setupKeys(ctx);
setupAudio(ctx);
initVolumeUI();

onDeviceChange(() => { resetDiag(); if (ws) ws.close(); renderShotToggle(); });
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
    // 只有实时画面开启时才发起 RTC 协商；否则会给设备发无意义的 hello，
    // 触发设备重复启动已占用的 MediaProjection（诊断日志刷屏）。
    if (state.livePlaying) {
      c.send(JSON.stringify({ type: 'rtc', data: { kind: 'hello' } }));
      sendScreen('start');
    }
  },
  onClose() { state.online = false; renderStatus(); },
  onMessage,
});
