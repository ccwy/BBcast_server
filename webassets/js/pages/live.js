// 实时画面页：WebSocket 消息路由 + 画面开关/帧率 + 各功能模块装配
import { $, fmtSpeed } from '../core/dom.js';
import { t, initI18n, onLangChange } from '../core/i18n.js';
import { currentDeviceId, onDeviceChange, onDevicesChange, getDevices, renderStatus, deviceNoticeKey } from '../core/devices.js';
import { api, logout } from '../core/auth.js';
import { friendlyError } from '../core/remote.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initScreen, resetScreen, burstKeyframes, stopBurst, onBinary, onConfig, onResync, onRtcVideo } from '../features/screen.js';
import { createRtc } from '../features/rtc.js';
import { setupTouch } from '../features/touch.js';
import { setupInput } from '../features/input.js';
import { setupKeys } from '../features/keys.js';
import { setupAudio, resetAudioLocal, isAudioOn, onAudioBinary, onAudioRtc } from '../features/audio.js';
import { initVolumeUI, setVolumeFromState, setVolumeEnabled } from '../features/volume.js';
import { applyState, resetDiag, permOk, diagEvent } from '../features/diag.js';

const state = {
  livePlaying: false, liveFps: 24, liveFrames: 0, liveShown: 0, liveBytes: 0, online: false,
  transport: 'idle', transportDetail: '', deviceTransport: 'none', shotMode: false, virtualMode: false, virtualStarting: false, virtualStopping: false, capture: 'none',
  sdk: 0, accessibilityOn: false,
};
const els = {
  stage: $('#liveStage'),
  canvas: $('#liveCanvas'),
  img: $('#liveImg'),
  placeholder: $('#livePlaceholder'),
};
let ws = null;
let rtc = null;
// 本页开启采集的目标设备：停止指令必须带它。切设备后服务端会话已指向新设备，
// 不带 deviceId 的停止指令会发到新设备上（错误指令），旧设备采集还停不掉。
let playingDeviceId = '';
let unloadStopSent = false;
// 多浏览器共享：本 live 页实例 ID，启停指令带它做服务端观看者引用计数；
// 一人关闭只是离开，还有观看者时服务端不向设备下发停止。
const viewerId = (crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random()).slice(0, 64);
window.__bbcastViewerId = viewerId;
let sharedLiveBrowsers = 1; // 同设备 live 页数（capture_share 广播），>1 强制 WS 分发
let userLeftShare = false;  // 本页主动停止后不再自动接管同一路采集，直到采集全停
let captureStartingAt = 0;  // 本页启动采集时刻，防 state 帧旧值误判已停
let rtcWasReady = false;
let lastCaptureLogged = '';
let transportMode = 'auto';
// 用户选定的传输策略（持久化）；transportMode 是当前生效值，
// caps 强制仅 WS（wsonly 设备/服务端 RTC 关闭）时只改生效值、不覆盖用户偏好，
// 恢复 full 后回到用户选的策略。
let userTransportMode = 'auto';
try {
  const savedMode = localStorage.getItem('bbcast.transportMode');
  if (['auto', 'rtc', 'p2p', 'ws'].includes(savedMode)) userTransportMode = savedMode;
} catch (_) {}
transportMode = userTransportMode;

const ctx = {
  state,
  els,
  canvas: els.canvas,
  stage: els.stage,
  img: els.img,
  placeholder: els.placeholder,
  send: m => { if (ws) ws.send(typeof m === 'string' ? m : JSON.stringify(m)); },
  sendScreen: op => ctx.send(JSON.stringify({ type: 'screen', op, fps: state.liveFps, viewerId })),
  sendRaw: op => {
    // RTC 已接管时，关键帧请求走 ctl，避免它落到已经停发的 WS 视频通道。
    if (op === 'keyframe' && rtc && rtc.isReady()) { rtc.sendControl({ type: 'keyframe' }); return; }
    ctx.send(JSON.stringify({ type: 'screen', op, viewerId }));
  },
  setTransport,
  setTransportPath: detail => {
    state.transportPath = detail || '';
    if (state.transport === 'rtc') setTransport('rtc', D('xport_path_' + (state.transportPath || 'direct')));
  },
};

// ---------- 服务端 RTC 自检 ----------
// health 同时是前端传输策略的服务端门控来源：此前只打日志不门控，
// 设备离线/未收到 state 帧 caps 时 RTC 已关闭仍能选 auto/rtc/p2p。
async function logServerRtcHealth(log = true) {
  try {
    const r = await api('/api/rtc/health');
    if (!r.ok) { if (log) diagEvent('[服务端] RTC 健康检查 HTTP ' + r.status); return; }
    const h = await r.json();
    if (typeof h.rtcEnabled === 'boolean') applyServerRtcEnabled(h.rtcEnabled);
    else if (h.status === 'disabled') applyServerRtcEnabled(false);
    if (!log) return;
    const turn = h.turn || {};
    if (h.status === 'disabled' || h.rtcEnabled === false) {
      diagEvent('[服务端] RTC 已关闭（环境变量 RTC_ENABLED=false）· 实时画面走 WS 中继');
    } else if (h.status === 'ok') {
      const relays = (turn.checks || []).map(c => c.family + ' ' + c.relay).join('，');
      diagEvent('[服务端] RTC 正常 · 信令=' + h.signaling + ' · TURN ' + (relays || '已就绪'));
    } else if (h.status === 'stun_only') {
      diagEvent('[服务端] RTC 仅 STUN · TURN 未启用' + (turn.publicIp ? '' : '（TURN_PUBLIC_IP 为空）'));
    } else {
      diagEvent('[服务端] RTC ' + h.status + ' · ' + (turn.error || 'TURN 未完成自检'));
    }
  } catch (e) {
    if (log) diagEvent('[服务端] RTC 健康检查失败：' + (e && e.message ? e.message : e));
  }
}

// ---------- 传输通道状态：WS 中继 / WebRTC 打洞 / TURN 中转 ----------
// 传输详情存 i18n 键+参数（不是渲染好的中文串），语言切换时 onLangChange 重绘不残留旧语言
const D = (k, ...a) => ({ k, a });
const detailText = d => {
  if (!d) return '';
  if (typeof d === 'string') return d;
  return t(d.k, ...d.a.map(x => (x && typeof x === 'object' && x.k) ? t(x.k, ...(x.a || [])) : (x && typeof x === 'object' && x.reason) ? friendlyError(x.reason) : x));
};
function setTransport(kind, detail) {
  const beforeKind = state.transport;
  const beforeDetail = state.transportDetail;
  state.transport = kind;
  state.transportDetail = detail || '';
  if (kind !== 'rtc') state.transportPath = '';
  // 传输状态只更新徽标，日志直接黑洞，不给浏览器/设备增加压力
  void beforeKind; void beforeDetail;
  const badge = document.getElementById('liveTransport');
  const d = document.getElementById('liveTransportDetail');
  if (badge) {
    const map = {
      idle: ['text-bg-secondary', t('xport_idle')],
      ws: ['text-bg-primary', t('xport_ws')],
      rtc: ['text-bg-success', t('xport_rtc')],
      failed: ['text-bg-danger', t('xport_failed')],
    };
    const m = map[kind] || map.idle;
    badge.className = 'badge rounded-pill ' + m[0];
    let label = m[1];
    if (kind === 'rtc' && state.transportPath) {
      // 顶部徽标显示实际路径（relay/lan/p2p/direct 代码），按当前语言渲染
      label = t('xport_path_' + state.transportPath);
    }
    badge.textContent = label;
  }
  if (d) d.textContent = detailText(detail);
}

// 设备 RTC 单会话：多浏览器共享时强制 WS 分发，否则视频只进一个浏览器的 DataChannel。
function rtcWanted() { return transportMode !== 'ws' && sharedLiveBrowsers <= 1; }

// 传输策略门控两个来源，任一判仅 WS 即禁用 auto/rtc/p2p：
// 1) 服务端 RTC 全局开关（health/WS rtc_gate/state 的 rtcEnabled，离线也有效）；
// 2) 设备 caps（state 帧 m.caps，wsonly 设备="ws"）。
// 此前只靠 caps：设备离线/无设备/切设备后 state 帧未到时 caps 未知，
// RTC 已关闭下拉仍可选择。两来源都未知时先禁用非 ws 选项，等 health/state
// 任一到达再放行，避免未知窗口选到 RTC。强制 ws 只改生效值、不覆盖用户
// 持久化偏好；恢复后回到用户选的策略。
let deviceCaps = null;
let serverRtcEnabled = null;
function transportWsOnly() { return serverRtcEnabled === false || deviceCaps === 'ws'; }
function transportGateKnown() { return serverRtcEnabled !== null || deviceCaps !== null; }
function renderTransportGate() {
  const sel = $('#transportMode');
  const wsOnly = transportWsOnly();
  const known = transportGateKnown();
  if (sel) {
    for (const opt of sel.options) opt.disabled = opt.value !== 'ws' && (wsOnly || !known);
  }
  const effective = wsOnly ? 'ws' : userTransportMode;
  const changed = effective !== transportMode;
  transportMode = effective;
  if (sel) sel.value = effective;
  if (changed && state.livePlaying) applyTransportMode();
}
function applyTransportCaps(caps) {
  deviceCaps = (caps === 'ws') ? 'ws' : 'full';
  renderTransportGate();
}
function applyServerRtcEnabled(enabled) {
  serverRtcEnabled = !!enabled;
  renderTransportGate();
}

/** 手动切换传输策略：auto=WebRTC 优先失败回退；rtc=只接受 WebRTC；ws=完全关闭 RTC。 */
function applyTransportMode() {
  const sel = $('#transportMode');
  if (sel) sel.value = transportMode;
  if (!state.livePlaying) return;
  // 看屏模式固定走 WS 截屏帧，和实时视频的 RTC 策略无关；这里不要重启 RTC，
  // 否则会在截屏循环运行时重建 PeerConnection，白等一轮协商。
  if (state.shotMode) {
    setTransport('ws', D('xport_detail_shot_ws'));
    return;
  }
  if (transportMode === 'ws' || sharedLiveBrowsers > 1) {
    if (rtc && rtc.isReady()) rtc.sendControl({ type: 'video_route', route: 'ws' });
    try { rtc?.close(); } catch (_) {}
    setTransport('ws', D('xport_detail_manual_ws'));
    try { sendRaw('keyframe'); } catch (_) {}
    return;
  }
  if (!rtc) return;
  rtc.start();
  setTransport('idle', D(transportMode === 'p2p' ? 'xport_detail_p2p_wait_direct'
    : transportMode === 'rtc' ? 'xport_detail_rtc_negotiating' : 'xport_detail_negotiating'));
}

// ---------- 采集方式（状态帧上报） ----------
function renderCapture() {
  const el = document.getElementById('liveCapture');
  if (!el) return;
  const map = {
    none: ['text-bg-secondary', 'capture_none'],
    screen: ['text-bg-primary', 'capture_screen'],
    virtual: ['text-bg-info', 'capture_virtual'],
    adb: ['text-bg-warning', 'capture_adb'],
    wireless_adb: ['text-bg-info', 'capture_wireless_adb'],
    a11y: ['text-bg-success', 'capture_a11y'],
  };
  const m = map[state.capture] || map.none;
  el.className = 'badge rounded-pill ' + m[0];
  el.textContent = t(m[1]);
  if (state.capture !== lastCaptureLogged) {
    lastCaptureLogged = state.capture;
  }
}

// ---------- 开关 / 帧率 ----------
function updateLiveToggle(on) {
  const b = $('#liveToggle');
  b.textContent = on ? t('live_stop') : t('live_start');
  b.classList.toggle('btn-danger', on);
  b.classList.toggle('btn-primary', !on);
  syncLiveControls();
}

/** 按设备上报的权限统一设置实时画面页控件；缺失时直接禁用，而不是点击后才报错。 */
function canInput() {
  // 无障碍与 ADB 都没确认可用（含权限尚未上报）时三键/输入直接禁用，
  // 不放行点击后再报错；授权后状态帧到达 syncLiveControls 自动恢复。
  return permOk('accessibility') === true || permOk('adb') === true;
}

function syncLiveControls() {
  const curDev = getDevices().find(x => x.id === currentDeviceId());
  // hasDevice 只表示当前设备在线可用（控件禁用）；提示文案另走 deviceNoticeKey 区分无设备/离线，
  // 此前离线也并入 hasDevice=false，离线分支永远走不到、误显暂无设备。
  const hasDevice = !!curDev && curDev.online === true;
  const li = $('#liveInfo');
  if (li && !state.livePlaying) {
    const notice = deviceNoticeKey();
    if (notice) li.textContent = t(notice);
    else if (li.textContent === t('err_no_device') || li.textContent === t('err_device_offline')) li.textContent = '';
  }
  const screen = permOk('screen');
  const mic = permOk('microphone');
  const live = $('#liveToggle');
  if (live) {
    live.disabled = (!hasDevice && !state.livePlaying) || state.shotMode || state.virtualMode ||
      (screen === false && !state.livePlaying);
    live.title = state.shotMode || state.virtualMode ? t('live_shot_only_one') :
      ((screen === false && !state.livePlaying) ? t('live_need_screen') : '');
  }
  syncShotToggle();
  syncVirtualToggle();
  for (const id of ['liveReboot','liveShutdown']) {
    const b = $('#' + id);
    if (b) b.disabled = !hasDevice;
  }
  // 截屏按钮：无采集权限（无 a11y 截屏且 ADB 未授权）时隐藏，避免点了必然失败；
  // 正在看屏(state.shotMode)时保持可见。
  const shotCaptureBtn = $('#liveShotCapture');
  if (shotCaptureBtn) {
    shotCaptureBtn.disabled = !hasDevice;
    shotCaptureBtn.classList.toggle('d-none', capturePermMissing() && !state.shotMode);
  }
  // 输入/经典三键/音频选择：三个播放按钮（屏幕/看屏/虚拟屏）任一开启时才可用
  const anyPlaying = state.livePlaying || state.shotMode || state.virtualMode;
  // 全屏按钮：只有画面开启（屏幕/看屏/虚拟屏任一运行）后才可用，未开启时保持禁用
  const fsBtn = $('#liveFullscreen');
  if (fsBtn) fsBtn.disabled = !hasDevice || !anyPlaying;
  const input = $('#remoteInputToggle');
  if (input) {
    input.disabled = !hasDevice || !canInput() || !anyPlaying;
    input.title = !canInput() ? t('live_need_a11y') : (!anyPlaying ? t('live_need_playing') : '');
    if (input.disabled && !$('#inputPanel').hidden) $('#inputPanel').hidden = true;
  }
  // 安卓三键（含全屏浮层同款）：无权限/离线/未播放禁用并明示原因，
  // 授权后恢复且 title 还原为按键名（此前只写不还原，授权后仍挂无权限提示）。
  const navTitle = { BACK: 'nav_back', HOME: 'nav_home', RECENTS: 'nav_recents' };
  document.querySelectorAll('.bb-nav-key').forEach(b => {
    b.disabled = !hasDevice || !canInput() || !anyPlaying;
    b.title = !canInput() ? t('live_need_a11y')
      : (!anyPlaying ? t('live_need_playing') : t(navTitle[b.dataset.key] || 'nav_back'));
  });
  // 声音来源按系统版本禁用不支持的内录：shell 内录需 Android 11+ 且 ADB 授权；
  // 屏幕共享内录需 Android 10+ 且可屏幕采集；auto 只做内录（不退麦克风），
  // Android 9 及以下没有任何内录路径，auto/shell/internal 全部禁用，只剩麦克风。
  // sdk=0 表示设备状态还没上报，先不禁用，等状态帧到达后再收紧。
  const src = $('#audioSource');
  const sdkKnown = state.sdk > 0;
  const internalOk = screen !== false && (!sdkKnown || state.sdk >= 29);
  const micOk = mic !== false;
  const shellOk = ((typeof permOk === 'function') ? permOk('adb') : false) && (!sdkKnown || state.sdk >= 30);
  const autoOk = (!sdkKnown || state.sdk >= 29) && (shellOk || internalOk);
  if (src) {
    const setOpt = (v, on) => { const o = src.querySelector('option[value="' + v + '"]'); if (o) o.disabled = !on; };
    setOpt('shell', shellOk);
    setOpt('shell-mute', shellOk);
    setOpt('internal', internalOk);
    setOpt('mic', micOk);
    setOpt('auto', autoOk);
    const okOf = v => (v === 'shell' || v === 'shell-mute') ? shellOk
      : v === 'internal' ? internalOk : v === 'mic' ? micOk : autoOk;
    if (!okOf(src.value)) src.value = autoOk ? 'auto' : (micOk ? 'mic' : 'auto');
    src.disabled = !hasDevice || (!autoOk && !micOk) || !(state.livePlaying || state.shotMode || state.virtualMode);
    src.title = (sdkKnown && state.sdk < 29) ? t('audio_src_no_internal_title') : t('audio_src_title');
  }
  const audio = $('#audioToggle');
  if (audio) {
    audio.disabled = !hasDevice || (!autoOk && !micOk) || !(state.livePlaying || state.shotMode || state.virtualMode);
    audio.title = (!autoOk && !micOk) ? t('live_need_screen') :
      (!(state.livePlaying || state.shotMode || state.virtualMode) ? t('live_need_playing') : '');
  }
}

function syncShotToggle() {
  const el = $('#liveShotToggle');
  if (!el) return;
  const ok = shotSupported();
  // 无采集权限（既无 Android11+ 无障碍截图，也未授权 ADB）时隐藏“看屏模式”按钮；
  // 正在看屏(state.shotMode)时保持可见，便于停止；sdk=0（状态未上报）时不隐藏，避免误藏。
  el.classList.toggle('d-none', capturePermMissing() && !state.shotMode);
  el.disabled = (!ok && !state.shotMode) || (state.livePlaying && !state.shotMode) || (deviceNoticeKey() !== '' && !state.shotMode);
  el.title = (state.livePlaying && !state.shotMode) ? t('live_shot_only_one') :
    (ok ? t('live_shot_title') : t('live_shot_unsupported'));
}

function virtualSupported() {
  return state.sdk >= 29 && permOk('adb') === true;
}

function syncVirtualToggle() {
  const el = $('#liveVirtualToggle');
  if (!el) return;
  const sdkOk = state.sdk >= 29;
  // 设备系统低于 Android 10 时虚拟屏根本不可用，直接隐藏，而不是只置灰。
  el.classList.toggle('d-none', !currentDeviceId() || !sdkOk);
  el.disabled = !currentDeviceId() || (deviceNoticeKey() !== '' && !state.virtualMode) || state.virtualStarting || state.virtualStopping ||
    (!state.virtualMode && (state.livePlaying || state.shotMode || !virtualSupported()));
  el.title = state.virtualMode ? t('live_virtual_hint') :
    (!sdkOk ? t('live_virtual_need_android10') :
      (!permOk('adb') ? t('live_virtual_need_adb') : t('live_virtual_hint')));
}

function renderVirtualToggle() {
  const el = $('#liveVirtualToggle');
  if (!el) return;
  el.textContent = state.virtualMode ? t('live_virtual_stop') : t('live_virtual_start');
  el.classList.toggle('btn-danger', state.virtualMode);
  el.classList.toggle('btn-outline-info', !state.virtualMode);
  syncVirtualToggle();
}

// ---------- 看屏模式能力判断 ----------
// ADB screencap 命令本身从 Android 4.0（API 14）就有；本项目走的是本机 127.0.0.1:5555，
// 这个固定端口在 Android 6–10 最可靠。Android 11+ 默认使用无线调试的随机端口，
// 只有在 ADB 已经授权/5555 已打开时才保留 ADB 看屏作为无障碍不可用时的兜底。
function shotSupported() {
  if (!state.sdk) return false;
  // Android 11+ 可用无障碍 takeScreenshot；所有版本都可走已授权的 ADB screencap。
  if (state.sdk >= 30 && state.accessibilityOn) return true;
  return permOk('adb') === true;
}

/**
 * 是否已知“无采集权限”：既无 Android 11+ 无障碍截图，也未授权 ADB。
 * sdk=0 表示设备状态帧尚未上报，此时返回 false（不隐藏），避免加载/切换设备瞬间误隐藏。
 * 用于在没有权限时隐藏“看屏模式”和“截屏”按钮。
 */
function capturePermMissing() {
  return state.sdk > 0 && !shotSupported();
}

function renderShotToggle() {
  const el = $('#liveShotToggle');
  if (!el) return;
  syncShotToggle();
  el.textContent = state.shotMode ? t('live_shot_stop') : t('live_shot_start');
  el.classList.toggle('btn-danger', state.shotMode);
  el.classList.toggle('btn-outline-success', !state.shotMode);
}
/** 当前模式对应的停止指令；没在播放返回 ''。 */
function stopOpForState() {
  if (state.virtualMode || state.virtualStarting) return 'screen_virtual_stop';
  if (state.shotMode) return 'screen_shot_stop';
  if (state.livePlaying) return 'screen_stop';
  return '';
}

/**
 * 页面卸载/切页/切设备时补发停止指令：普通 fetch 在卸载时会被浏览器取消，
 * 必须用 sendBeacon（失败退回 fetch keepalive）。指令带 playingDeviceId，
 * 服务端按该设备转发，不受会话当前选中设备变化影响。
 * screen_stop 在设备端连带停音频；看屏/虚拟屏的停止不带音频，另发 audio_stop。
 */
function beaconStop() {
  if (unloadStopSent) return;
  const op = stopOpForState();
  const audio = isAudioOn();
  if (!op && !audio) return;
  unloadStopSent = true;
  const deviceId = playingDeviceId || currentDeviceId();
  const send = payload => {
    const body = JSON.stringify(payload);
    try {
      if (navigator.sendBeacon &&
          navigator.sendBeacon('/api/device/op', new Blob([body], { type: 'application/json' }))) return;
    } catch (_) {}
    try {
      fetch('/api/device/op', {
        method: 'POST', keepalive: true, credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' }, body,
      }).catch(() => {});
    } catch (_) {}
  };
  if (op) send({ op, deviceId, args: { viewerId } });
  if (audio && op !== 'screen_stop') send({ op: 'audio_stop', deviceId, args: { viewerId } });
  try { rtc?.close(); } catch (_) {}
}

/** 手动停止走普通请求并带目标设备；HTTP 失败/非 2xx 时退回 WS 通道（WS 绑定连接时的设备）。 */
async function postStopOp(op) {
  const deviceId = playingDeviceId || currentDeviceId();
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      body: JSON.stringify({ op, deviceId, args: { viewerId } }),
      headers: { 'Content-Type': 'application/json' },
    });
    if (r.ok) return;
    throw new Error('HTTP ' + r.status);
  } catch (_) {
    if (op.startsWith('screen_')) {
      try { sendScreen(op.replace(/^screen_/, '')); } catch (_) {}
    }
  }
}

async function startShotMode() {
  userLeftShare = false; captureStartingAt = Date.now();
  const notice = deviceNoticeKey();
  if (notice) { $('#liveInfo').textContent = t(notice); return; }
  if (!shotSupported()) { $('#liveInfo').textContent = t('live_shot_unsupported'); return; }
  if (state.virtualMode) { try { await stopVirtual(); } catch (_) {} }
  if (state.livePlaying && !state.shotMode) { try { await stopLive(); } catch (_) {} }
  userLeftShare = false; captureStartingAt = Date.now();
  resetScreen();
  let backend = 'a11y';
  try {
    const r = await api('/api/device/op', { method: 'POST', body: JSON.stringify({ op: 'screen_shot_start', args: { viewerId } }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) { $('#liveInfo').textContent = friendlyError(j.reason || ('HTTP ' + r.status)); renderShotToggle(); return; }
    if (j.data && j.data.status) backend = j.data.status;
  } catch (e) { $('#liveInfo').textContent = t('live_shot_fail'); renderShotToggle(); return; }
  state.shotMode = true; state.livePlaying = true; state.liveFrames = 0; state.liveShown = 0;
  playingDeviceId = currentDeviceId(); unloadStopSent = false;
  state.capture = backend;
  renderCapture();
  setTransport('ws', D('xport_detail_shot_ws'));
  els.canvas.hidden = true; els.img.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_shot_connecting');
  $('#liveInfo').textContent = t('live_shot_hint');
  updateLiveToggle(false);
  // 看屏模式同样走设备音量；此前只有“开启实时画面”才启用滑块，导致 ADB/截屏模式下音量不可调
  setVolumeEnabled(true);
  startFpsTimer();
  renderShotToggle();
  syncLiveControls();
}
async function stopShotMode() {
  userLeftShare = true;
  state.shotMode = false; state.livePlaying = false; state.capture = 'none';
  // 先关浏览器 RTC 再发停止指令：顺序反了设备先关 DataChannel，会误报“控制通道关闭”失败。
  // 自动回退截屏时 RTC 可能仍在（看屏固定 WS 但协商已启动），此前这里根本没关 RTC。
  try { rtc?.close(); } catch (_) {}
  if (isAudioOn()) { resetAudioLocal(); await postStopOp('audio_stop'); }
  renderCapture();
  await postStopOp('screen_shot_stop');
  playingDeviceId = '';
  els.img.hidden = true; els.canvas.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  $('#liveInfo').textContent = '';
  setVolumeEnabled(false);
  stopFpsTimer();
  renderShotToggle();
  syncLiveControls();
}

async function startVirtual() {
  userLeftShare = false; captureStartingAt = Date.now();
  if (state.virtualStopping) return;
  const notice = deviceNoticeKey();
  if (notice) { $('#liveInfo').textContent = t(notice); return; }
  if (!virtualSupported()) { $('#liveInfo').textContent = t('live_virtual_need_adb'); return; }
  if (state.shotMode) { try { await stopShotMode(); } catch (_) {} }
  if (state.livePlaying && !state.virtualMode) { try { await stopLive(); } catch (_) {} }
  userLeftShare = false; captureStartingAt = Date.now();
  state.virtualMode = true;
  playingDeviceId = currentDeviceId(); unloadStopSent = false;
  state.virtualStarting = true;
  state.livePlaying = true;
  state.liveFrames = 0;
  state.liveShown = 0;
  state.capture = 'virtual';
  renderCapture();
  resetScreen();
  rtcWasReady = false;
  window.__waitingFirstFrame = true;
  setTransport(transportMode === 'ws' ? 'ws' : 'idle',
    D(transportMode === 'ws' ? 'xport_detail_manual_ws'
      : transportMode === 'p2p' ? 'xport_detail_p2p_wait_answer'
      : transportMode === 'rtc' ? 'xport_detail_rtc_wait_answer' : 'xport_detail_negotiating'));
  els.img.hidden = true;
  els.canvas.hidden = true;
  els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_virtual_connecting');
  $('#liveInfo').textContent = ('VideoDecoder' in window) ? t('live_virtual_connecting') : t('live_unsupported');
  updateLiveToggle(false);
  renderVirtualToggle();
  syncLiveControls();
  // 先让虚拟屏引擎真正启动，再发 RTC offer；避免设备端启动虚拟屏/关闭旧链路与 RTC 初始化并发。
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      body: JSON.stringify({ op: 'screen_virtual_start', args: { fps: state.liveFps, viewerId } }),
      headers: { 'Content-Type': 'application/json' },
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error((j.data && j.data.reason) || j.reason || ('HTTP ' + r.status));
    if (rtcWanted()) { try { rtc?.start(); } catch (_) {} }
    state.virtualStarting = false;
    startFpsTimer();
    setVolumeEnabled(true);
    $('#liveInfo').textContent = t('live_virtual_hint');
    rtcWasReady = false;
    burstKeyframes(2000);
    window.__nh = setTimeout(() => {
      if (state.livePlaying && state.liveFrames === 0) $('#liveInfo').textContent = t('live_noframes');
    }, 8000);
  } catch (e) {
    // HTTP 超时/中断时设备可能已经把引擎拉起来了，best-effort 收尾，避免留下孤儿虚拟屏
    try {
      api('/api/device/op', {
        method: 'POST',
        body: JSON.stringify({ op: 'screen_virtual_stop', deviceId: playingDeviceId || currentDeviceId(), args: { viewerId } }),
        headers: { 'Content-Type': 'application/json' },
      });
    } catch (_) {}
    state.virtualStarting = false;
    state.virtualMode = false;
    state.livePlaying = false;
    if (isAudioOn()) { resetAudioLocal(); void postStopOp('audio_stop'); }
    state.capture = 'none';
    try { rtc?.close(); } catch (_) {}
    setTransport('idle', '');
    renderCapture();
    renderVirtualToggle();
    stopFpsTimer();
    updateLiveToggle(false);
    syncLiveControls();
    $('#liveInfo').textContent = (e && e.message) ? e.message : t('live_virtual_fail');
    els.placeholder.hidden = false;
    els.placeholder.textContent = t('live_placeholder');
  }
}

async function stopVirtual() {
  userLeftShare = true;
  state.virtualMode = false;
  state.livePlaying = false;
  state.capture = 'none';
  if (isAudioOn()) { resetAudioLocal(); await postStopOp('audio_stop'); }
  state.virtualStopping = true;
  try { rtc?.close(); } catch (_) {} // 先关 RTC 再停虚拟屏，避免设备关通道误报失败
  renderCapture();
  renderVirtualToggle();
  try {
    await postStopOp('screen_virtual_stop');
  } finally {
    state.virtualStopping = false;
    playingDeviceId = '';
  }
  clearTimeout(window.__nh);
  stopBurst();
  els.canvas.hidden = true;
  els.img.hidden = true;
  els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  $('#liveInfo').textContent = '';
  setVolumeEnabled(false);
  setTransport('idle', '');
  stopFpsTimer();
  updateLiveToggle(false);
  renderVirtualToggle();
  syncLiveControls();
}

async function startLive() {
  userLeftShare = false; captureStartingAt = Date.now();
  const notice = deviceNoticeKey();
  if (notice) { $('#liveInfo').textContent = t(notice); return; }
  if (state.virtualMode) { try { await stopVirtual(); } catch (_) {} }
  if (state.shotMode) { try { await stopShotMode(); } catch (_) {} }
  userLeftShare = false; captureStartingAt = Date.now();
  // 采集权限闸门：设备未授权屏幕采集时直接阻止，避免开了画面却一直黑屏
  if (permOk('screen') === false) { $('#liveInfo').textContent = t('live_need_screen'); return; }
  state.livePlaying = true;
  playingDeviceId = currentDeviceId(); unloadStopSent = false;
  state.liveFrames = 0;
  state.liveShown = 0;
  state.capture = 'screen';
  renderCapture();
  resetScreen();
  rtcWasReady = false;
  window.__waitingFirstFrame = true;
  setTransport(transportMode === 'ws' ? 'ws' : 'idle',
    D(transportMode === 'ws' ? 'xport_detail_manual_ws'
      : transportMode === 'p2p' ? 'xport_detail_p2p_wait_answer'
      : transportMode === 'rtc' ? 'xport_detail_rtc_wait_answer' : 'xport_detail_negotiating'));
  startFpsTimer();
  els.img.hidden = true;
  // 体验：重开时若之前有画面，先显示上一帧并标“连接中”；否则显示占位“连接中”
  if (window.__hadFrame) { els.canvas.hidden = false; els.placeholder.hidden = true; }
  else { els.placeholder.hidden = false; els.placeholder.textContent = t('live_connecting'); }
  $('#liveInfo').textContent = ('VideoDecoder' in window) ? t('live_connecting') : t('live_unsupported');
  // 先启动采集，拿到设备成功回执后再发 offer；顺序反了会触发设备端 close/start 并发。
  const captureOk = await startScreenCapture();
  if (!captureOk) {
    state.livePlaying = false;
    state.capture = 'none';
    renderCapture();
    setTransport('failed', D('xport_detail_capture_start_fail'));
    els.placeholder.hidden = false;
    els.placeholder.textContent = t('live_placeholder');
    $('#liveInfo').textContent = t('live_need_screen');
    updateLiveToggle(false);
    syncLiveControls();
    return;
  }
  // 采集已在设备端就绪，再开始 RTC 协商；成功后自动把视频切到 DataChannel。
  if (rtcWanted()) { try { rtc?.start(); } catch (_) {} }
  burstKeyframes(2000);
  clearTimeout(window.__nh);
  window.__nh = setTimeout(() => {
    if (state.livePlaying && state.liveFrames === 0) $('#liveInfo').textContent = t('live_noframes');
  }, 8000);
  updateLiveToggle(true);
  setVolumeEnabled(true);
  syncLiveControls();
}

async function stopLive() {
  if (state.virtualMode) { return stopVirtual(); }
  userLeftShare = true;
  state.livePlaying = false; state.capture = 'none';
  try { rtc?.close(); } catch (_) {} // 先关 RTC 再发 screen_stop，避免设备关通道误报失败
  renderCapture();
  // 关闭实时画面时，麦克风/内置声音一并停止（音频仅在实时画面期间采集）
  if (isAudioOn()) resetAudioLocal(); // screen_stop 设备端连带停音频
  await postStopOp('screen_stop');
  playingDeviceId = '';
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
  syncLiveControls();
}

function sendScreen(op) { ctx.sendScreen(op); }

/**
 * 先等设备真正把屏幕采集管线拉起来，再发 RTC offer。
 * 之前 sendScreen('start') 是 fire-and-forget，紧接着就发 offer：
 * 设备端 ScreenStreamer.start 里的 RtcSession.close() 会和 PeerConnection 初始化/应用 offer 并发，
 * 轻则刚建好的链路被关掉（浏览器一直等不到 answer），重则 native WebRTC 直接崩进程。
 */
async function startScreenCapture() {
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ op: 'screen_start', args: { fps: state.liveFps, viewerId } }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) {
      return false;
    }
    return true;
  } catch (e) {
    // HTTP 通道异常时保留原来的 WS 指令兜底；此时不阻塞 RTC，由设备侧自行串行处理。
    try { sendScreen('start'); } catch (_) {}
    return true;
  }
}

$('#liveToggle').onclick = () => { state.livePlaying ? stopLive() : startLive(); };
// 全屏：优先浏览器原生全屏；iOS Safari / 受限 WebView 不支持元素全屏时，
// 自动退回“页面内全屏”（fixed 铺满视口），保证移动端按钮一定有反应。
// 全屏后底部三键是网页浮层，不烧进视频帧：既不遮挡设备真实画面，也不会改变触控坐标。
const fsBtn = document.getElementById('liveFullscreen');
const fsExitBtn = document.getElementById('liveFsExit');
const fsStage = els.stage;

function nativeFsEl() {
  return document.fullscreenElement || document.webkitFullscreenElement ||
    document.msFullscreenElement || null;
}
function fsActive() {
  return !!nativeFsEl() || (fsStage && fsStage.classList.contains('is-pseudo-fs'));
}
function syncFsUi() {
  if (!fsStage) return;
  const active = fsActive();
  const native = !!nativeFsEl();
  if (native) fsStage.classList.remove('is-pseudo-fs');
  fsStage.classList.toggle('is-fs', active);
  document.body.classList.toggle('live-fs-lock', active && !native);
  if (fsBtn) {
    fsBtn.textContent = active ? '✕ ' + t('live_fs_exit') : '⛶ ' + t('live_fullscreen');
    fsBtn.title = active ? t('live_fs_exit') : t('live_fullscreen');
    fsBtn.setAttribute('aria-pressed', active ? 'true' : 'false');
  }
  if (fsExitBtn) {
    fsExitBtn.textContent = '✕ ' + t('live_fs_exit');
  }
  // 进入/退出后可用空间变化，让 stage 重新按新视口计算一次
  setTimeout(() => { try { window.dispatchEvent(new Event('resize')); } catch (_) {} }, 120);
}
function enterPseudoFs() {
  if (!fsStage || fsStage.classList.contains('is-pseudo-fs')) return;
  fsStage.classList.add('is-pseudo-fs');
  syncFsUi();
}
function exitFs() {
  if (nativeFsEl()) {
    const exit = document.exitFullscreen || document.webkitExitFullscreen || document.msExitFullscreen;
    if (exit) {
      try {
        const p = exit.call(document);
        if (p && p.catch) p.catch(() => {});
      } catch (_) {}
    }
    return;
  }
  if (fsStage && fsStage.classList.contains('is-pseudo-fs')) {
    fsStage.classList.remove('is-pseudo-fs');
    syncFsUi();
  }
}
function enterFs() {
  if (fsActive()) { exitFs(); return; }
  if (!fsStage) return;
  const req = fsStage.requestFullscreen || fsStage.webkitRequestFullscreen || fsStage.msRequestFullscreen;
  if (!req) { enterPseudoFs(); return; }
  let ret;
  try { ret = req.call(fsStage); } catch (_) { enterPseudoFs(); return; }
  if (ret && ret.catch) ret.catch(() => { if (!nativeFsEl()) enterPseudoFs(); });
  // 部分 WebView 的 fullscreenchange 事件会延迟/丢失，主动同步一次 UI。
  setTimeout(syncFsUi, 150);
  // 有的 Android WebView 会静默忽略 requestFullscreen：600ms 内没进入原生全屏就兜底。
  setTimeout(() => {
    if (!nativeFsEl() && fsStage && !fsStage.classList.contains('is-pseudo-fs')) enterPseudoFs();
  }, 600);
}
if (fsBtn) fsBtn.onclick = enterFs;
if (fsExitBtn) fsExitBtn.onclick = exitFs;
document.addEventListener('fullscreenchange', syncFsUi);
document.addEventListener('webkitfullscreenchange', syncFsUi);
document.addEventListener('fullscreenerror', () => { if (!nativeFsEl()) enterPseudoFs(); });
document.addEventListener('webkitfullscreenerror', () => { if (!nativeFsEl()) enterPseudoFs(); });
document.addEventListener('keydown', e => {
  if (e.key === 'Escape' && fsStage && fsStage.classList.contains('is-pseudo-fs')) {
    fsStage.classList.remove('is-pseudo-fs');
    syncFsUi();
  }
});
syncFsUi();

// ===== 截屏：由设备端真截屏（无障碍/ADB），服务端保存到媒体库“截屏”文件夹 =====
async function captureLiveShot() {
  const li = document.getElementById('liveInfo');
  if (li) li.textContent = t('live_shot_doing');
  try {
    const r = await api('/api/screenshot', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    if (li) li.textContent = t('live_shot_saved');
  } catch (e) {
    if (li) li.textContent = t('live_shot_fail', e && e.message ? e.message : e);
  }
}
const liveShotBtn = document.getElementById('liveShotCapture');
if (liveShotBtn) liveShotBtn.onclick = captureLiveShot;
if ($('#liveShotToggle')) $('#liveShotToggle').onclick = () => { state.shotMode ? stopShotMode() : startShotMode(); };
if ($('#liveVirtualToggle')) $('#liveVirtualToggle').onclick = () => { state.virtualMode ? stopVirtual() : startVirtual(); };
$('#fpsGroup').querySelectorAll('button').forEach(b => {
  b.onclick = () => {
    state.liveFps = parseInt(b.dataset.fps, 10);
    $('#fpsGroup').querySelectorAll('button').forEach(x => x.classList.toggle('active', x === b));
    // 运行时重配帧率，不重启采集（设备端热更新目标 fps）
    if (state.livePlaying) sendScreen('fps');
  };
});

let fpsLast = 0, fpsTimer = null;
let bytesLast = 0, bytesSamples = [];
function startFpsTimer() {
  stopFpsTimer();
  fpsLast = state.liveShown;
  bytesLast = state.liveBytes;
  bytesSamples = [];
  let lastAt = performance.now();
  fpsTimer = setInterval(() => {
    const el = document.getElementById('liveFpsNow');
    const diff = state.liveShown - fpsLast;
    fpsLast = state.liveShown;
    if (el) el.textContent = state.livePlaying ? String(Math.max(0, diff)) : '0';
    // 实际速度：画面字节增量/实际间隔，近 3 秒滑动平均；RTC 与 WS 两通道都计数（screen.js）。
    const now = performance.now();
    const dt = Math.max(0.001, (now - lastAt) / 1000);
    lastAt = now;
    const rate = state.livePlaying ? Math.max(0, state.liveBytes - bytesLast) / dt : 0;
    bytesLast = state.liveBytes;
    bytesSamples.push(rate);
    if (bytesSamples.length > 3) bytesSamples.shift();
    const avg = bytesSamples.reduce((n, v) => n + v, 0) / bytesSamples.length;
    const br = document.getElementById('liveBitrate');
    if (br) br.textContent = fmtSpeed(state.livePlaying ? avg : 0);
  }, 1000);
}
function stopFpsTimer() {
  if (fpsTimer) { clearInterval(fpsTimer); fpsTimer = null; }
  const el = document.getElementById('liveFpsNow');
  if (el) el.textContent = '0';
  const br = document.getElementById('liveBitrate');
  if (br) br.textContent = fmtSpeed(0);
}


// ---------- 多浏览器共享：接管已有采集 / 同步另一端开停与模式 ----------
// A 已开启采集时 B 打开实时画面：服务端 capture_share/state 帧告知模式，
// B 直接进入播放态接管同一路帧（WS 分发），只登记观看者不重启设备采集；
// 触控/三键/输入走同一设备指令通道，天然可控制。另一端切换模式时本页跟随，
// 采集全停时本页同步回未播放。本页主动停止后 userLeftShare 置位，不再自动
// 接管同一路采集（否则关不掉），采集全停后清位。
function joinShare() {
  api('/api/device/op', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ op: 'capture_join', deviceId: playingDeviceId || currentDeviceId(), args: { viewerId } }),
  }).catch(() => {});
}
function adoptSharedCapture(mode) {
  // mode: screen / shot / virtual
  const same = (mode === 'screen' && state.livePlaying && !state.shotMode && !state.virtualMode) ||
    (mode === 'shot' && state.shotMode) || (mode === 'virtual' && state.virtualMode);
  if (same) return;
  if (userLeftShare || state.virtualStarting || state.virtualStopping) return;
  if (Date.now() - captureStartingAt < 3000 && state.livePlaying) return; // 本页刚启动，等自己结果
  state.shotMode = mode === 'shot';
  state.virtualMode = mode === 'virtual';
  state.livePlaying = true;
  state.liveFrames = 0; state.liveShown = 0;
  playingDeviceId = currentDeviceId(); unloadStopSent = false;
  state.capture = mode === 'shot' ? (state.capture !== 'none' && state.capture !== 'screen' && state.capture !== 'virtual' ? state.capture : 'a11y') : mode;
  resetScreen();
  window.__waitingFirstFrame = true;
  els.img.hidden = true; els.canvas.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t(mode === 'shot' ? 'live_shot_connecting' : mode === 'virtual' ? 'live_virtual_connecting' : 'live_connecting');
  $('#liveInfo').textContent = t(mode === 'shot' ? 'live_shot_hint' : mode === 'virtual' ? 'live_virtual_hint' : 'live_connecting');
  if (mode === 'shot' || sharedLiveBrowsers > 1) {
    try { rtc?.close(); } catch (_) {}
    setTransport('ws', D(mode === 'shot' ? 'xport_detail_shot_ws' : 'xport_detail_manual_ws'));
  } else if (rtcWanted()) {
    try { rtc?.start(); } catch (_) {}
  } else {
    setTransport('ws', D('xport_detail_manual_ws'));
  }
  renderCapture(); renderShotToggle(); renderVirtualToggle();
  updateLiveToggle(mode === 'screen');
  setVolumeEnabled(true);
  startFpsTimer();
  syncLiveControls();
  joinShare();
  burstKeyframes(2000);
  try { sendRaw('keyframe'); } catch (_) {}
}
function syncSharedStopped() {
  userLeftShare = false;
  if (!state.livePlaying && !state.shotMode && !state.virtualMode) return;
  if (state.virtualStarting || Date.now() - captureStartingAt < 3000) return;
  state.livePlaying = false; state.shotMode = false; state.virtualMode = false;
  state.capture = 'none'; playingDeviceId = '';
  try { rtc?.close(); } catch (_) {}
  if (isAudioOn()) resetAudioLocal();
  clearTimeout(window.__nh); stopBurst(); stopFpsTimer();
  els.canvas.hidden = true; els.img.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  $('#liveInfo').textContent = '';
  setVolumeEnabled(false); setTransport('idle', '');
  renderCapture(); renderShotToggle(); renderVirtualToggle();
  updateLiveToggle(false); syncLiveControls();
}
function onCaptureShare(m) {
  const before = sharedLiveBrowsers;
  sharedLiveBrowsers = Math.max(1, m.liveBrowsers || 1);
  if (sharedLiveBrowsers > 1 && before <= 1 && state.livePlaying && !state.shotMode) {
    // 第二个浏览器进来：设备 RTC 单会话，切回 WS 分发两边都有画面。
    try { rtc?.close(); } catch (_) {}
    setTransport('ws', D('xport_detail_manual_ws'));
    try { sendRaw('keyframe'); } catch (_) {}
  } else if (sharedLiveBrowsers <= 1 && before > 1 && state.livePlaying && !state.shotMode && rtcWanted()) {
    try { rtc?.start(); } catch (_) {} // 回到单人恢复 RTC
  }
  if (m.mode) adoptSharedCapture(m.mode);
  else syncSharedStopped();
}

// ---------- WebSocket 消息路由 ----------
function onMessage(m) {
  if (m && typeof m === 'object' && typeof m.type === 'string' && m.type.startsWith('rtc_')) {
    rtc?.handleSignal(m);
    return;
  }
  if (m instanceof ArrayBuffer) {
    const u8 = new Uint8Array(m);
    // 音频和视频共用一条 WSS：按帧头 kind 分派，音频不能交给视频解码器。
    if (u8[0] === 3) { onAudioBinary(u8); return; }
    // 实时视频：强制 RTC / 仅 P2P 时不接受 WS 视频帧，避免“选了 RTC 实际还在走 WS”的假象。
    // 看屏模式是例外：设备端截屏 JPEG 只走 WS，此时即使策略是 RTC 也必须接收，
    // 否则页面会一直停在“正在截屏…”的黑屏占位。
    if (!state.shotMode && (transportMode === 'rtc' || transportMode === 'p2p')) return;
    onBinary(u8);
    return;
  }
  if (m.type === 'rtc_gate') {
    // WS 连接建立时服务端先下发门控（离线/无 state 帧也到）：RTC 关立即禁用选项。
    if (typeof m.rtcEnabled === 'boolean') applyServerRtcEnabled(m.rtcEnabled);
    if (typeof m.caps === 'string' && m.caps) applyTransportCaps(m.caps);
    return;
  }
  if (m.type === 'capture_share') { onCaptureShare(m); return; }
  if (m.type === 'state') {
    state.sdk = m.sdk || 0;
    state.accessibilityOn = !!m.accessibilityOn;
    if (m.transport && m.transport !== state.deviceTransport) {
      state.deviceTransport = m.transport;
    }
    if (typeof m.rtcEnabled === 'boolean') applyServerRtcEnabled(m.rtcEnabled);
    if (typeof m.caps === 'string') applyTransportCaps(m.caps);
    state.capture = m.capture || 'none';
    // 多浏览器共享同步：另一端开启/切换/停止采集，本页跟随接管或回退。
    // shot 后端上报为 adb/wireless_adb/a11y。启动宽限内不拿旧帧误判。
    const shareMode = state.capture === 'virtual' ? 'virtual'
      : state.capture === 'screen' ? 'screen'
      : (state.capture === 'adb' || state.capture === 'wireless_adb' || state.capture === 'a11y') ? 'shot' : '';
    if (shareMode) adoptSharedCapture(shareMode);
    else if (!state.virtualStarting) syncSharedStopped();
    renderCapture();
    applyState(m);
    setVolumeFromState(m.volume);
    renderShotToggle();
    renderVirtualToggle();
    syncLiveControls();
  }
  else if (m.type === 'screen_config') onConfig(m.data);
  else if (m.type === 'screen_resync') onResync();
}

// ---------- 装配与启动 ----------
initScreen(ctx);
setupTouch(ctx);
setupInput();
setupKeys(ctx);
setupAudio(ctx);
initVolumeUI();

onDevicesChange(() => syncLiveControls());
onDeviceChange(() => {
  // 切设备前先给旧设备补发停止指令（带旧 deviceId）：此前只关本地 RTC/WS，
  // 旧设备采集一直跑；且会话已切到新设备，无目标的停止指令会误发新设备。
  beaconStop();
  resetAudioLocal();
  unloadStopSent = false;
  playingDeviceId = '';
  resetDiag();
  sharedLiveBrowsers = 1; userLeftShare = false;
  state.sdk = 0; state.accessibilityOn = false; state.capture = 'none';
  state.virtualMode = false; state.virtualStopping = false; state.shotMode = false; state.livePlaying = false;
  // 切设备重置 caps：旧设备 caps=ws 的强制仅 WS 不带到新设备；但服务端
  // RTC 全局开关不随设备重置——此前这里无条件放开全部选项，RTC 关闭时
  // 切设备后又能选 rtc。统一走 renderTransportGate：服务端关仍禁用，
  // 服务端开则恢复用户偏好，新设备 caps 到达后再按设备能力收紧。
  deviceCaps = null;
  renderTransportGate();
  renderCapture();
  renderVirtualToggle();
  rtc?.close();
  if (ws) ws.close();
  renderShotToggle();
  syncLiveControls();
});
onLangChange(() => {
  setTransport(state.transport, state.transportDetail);
  renderCapture();
  updateLiveToggle(state.livePlaying);
  renderShotToggle();
  renderVirtualToggle();
  syncLiveControls();
  syncFsUi();
  if (!state.livePlaying) els.placeholder.textContent = t('live_placeholder');
});

function setupCollapse() {
  document.querySelectorAll('.live-collapse').forEach(btn => {
    const target = document.getElementById(btn.dataset.collapse);
    if (!target) return;
    btn.addEventListener('click', () => {
      const collapsed = target.classList.toggle('d-none');
      btn.classList.toggle('collapsed', collapsed);
      btn.setAttribute('aria-expanded', String(!collapsed));
    });
  });
}

// PC 大屏（>1200px 三栏）：左右卡片底边对齐画面下方说明文字下沿，而不是只对齐画面/按钮行。
// 中列高度随按钮换行/输入面板/提示变化，用 ResizeObserver 跟随；窄屏单列时清除内联高度。
function syncSideHeights() {
  const grid = document.querySelector('.live-grid');
  const ctrl = document.querySelector('.live-center p.live-ctrl-row') || document.querySelector('.live-center .live-ctrl-row');
  const sides = document.querySelectorAll('.live-side');
  if (!grid || !ctrl || !sides.length) return;
  if (window.innerWidth <= 1200) {
    sides.forEach(el => { el.style.height = ''; });
    return;
  }
  const h = Math.round(ctrl.getBoundingClientRect().bottom - grid.getBoundingClientRect().top);
  if (h > 0) sides.forEach(el => { el.style.height = h + 'px'; });
}
function bindSideHeights() {
  window.addEventListener('resize', syncSideHeights, { passive: true });
  if (window.ResizeObserver) {
    const ro = new ResizeObserver(syncSideHeights);
    const center = document.querySelector('.live-center');
    if (center) ro.observe(center);
  }
  syncSideHeights();
}

await initI18n();
syncFsUi();
mountNav('live');
// 退出登录会先销毁会话，之后的 pagehide 补发只会 401、设备采集停不掉；
// 必须在 logout 前等停止指令发完。
{
  const lb = document.getElementById('logoutBtn');
  if (lb) lb.onclick = async () => {
    const op = stopOpForState();
    const audio = isAudioOn();
    if (op) await postStopOp(op);
    if (audio && op !== 'screen_stop') await postStopOp('audio_stop');
    unloadStopSent = true;
    resetAudioLocal();
    await logout();
  };
}
setupCollapse();
renderCapture();
renderShotToggle();
renderVirtualToggle();
syncLiveControls();
bindSideHeights();

const transportSelect = $('#transportMode');
if (transportSelect) {
  // 门控未确定（health/state 未到）先禁用非 ws，确定后 renderTransportGate 放行/收紧。
  renderTransportGate();
  transportSelect.onchange = () => {
    const next = transportSelect.value;
    if (!['auto', 'rtc', 'p2p', 'ws'].includes(next)) { renderTransportGate(); return; }
    if (next !== 'ws' && (transportWsOnly() || !transportGateKnown())) {
      renderTransportGate(); // RTC 关闭/门控未知不允许切到 RTC 通道，恢复生效值
      return;
    }
    userTransportMode = next;
    transportMode = next;
    try { localStorage.setItem('bbcast.transportMode', next); } catch (_) {}
    applyTransportMode();
  };
}
// 页面打开即拉一次服务端 RTC 开关门控（不等 WS onOpen/state 帧，离线也生效）；
// WS 重连时 onOpen 再查并打日志，服务端改开关重启后自动恢复/禁用。
void logServerRtcHealth(false);

rtc = createRtc({
  sendSignal: m => { if (ws) ws.send(JSON.stringify(m)); },
  onLog: msg => diagEvent('[WebRTC] ' + msg),
  onControl: m => onMessage(m),
  onVideo: (bytes, key) => onRtcVideo(bytes, key),
  onAudio: (data, sr, flags) => onAudioRtc(data, sr, flags),
  getIceServers: async () => {
    // caps=ws 或服务端 RTC 关闭：本地直接判 disabled，
    // 不请求 ICE 配置、更不让 rtc.js 回退第三方 STUN 建 PC。
    if (transportWsOnly()) {
      const e = new Error('RTC 已关闭（服务端开关/caps=ws）');
      e.rtcDisabled = true;
      throw e;
    }
    const r = await api('/api/rtc/config');
    if (!r.ok) {
      const e = new Error('HTTP ' + r.status);
      e.status = r.status;
      if (r.status === 503) e.rtcDisabled = true; // 服务端明确 RTC 关闭
      throw e;
    }
    const cfg = await r.json();
    if (transportMode === 'p2p' && Array.isArray(cfg.iceServers)) {
      // 仅 P2P 诊断：删掉所有 turn:/turns: URL，只保留 STUN，用来验证能否打洞。
      cfg.iceServers = cfg.iceServers.map(s => {
        const urls = Array.isArray(s.urls) ? s.urls : [s.urls];
        return { ...s, urls: urls.filter(u => !/^turns?:/i.test(String(u))) };
      }).filter(s => s.urls.length);
    }
    return cfg;
  },
  onPath: path => {
    const label = path === 'relay' ? 'WebRTC 中继（TURN）'
      : path === 'lan' ? 'WebRTC 局域网直连'
      : path === 'p2p' ? 'WebRTC 公网 P2P'
      : 'WebRTC 直连';
    diagEvent('[WebRTC] 实际路径：' + label);
    // 路径标签必须写回页面状态：RTC 没有 setTransportPath 方法，
    // 之前这里调用会抛异常，导致顶部一直显示默认的“WebRTC 直连”。
    state.transportPath = path;
    if (transportMode === 'p2p' && path === 'relay') {
      // 仅 P2P 诊断模式不允许把 TURN 中继当成成功：一旦选中 relay 直接判失败，
      // 避免页面显示“P2P 成功”但实际仍走服务器中转。
      diagEvent('[WebRTC] 仅 P2P 模式出现 relay 候选，判定失败');
      setTransport('failed', D('xport_detail_p2p_relay_fail'));
      try { rtc?.close(); } catch (_) {}
      return;
    }
    if (state.transport === 'rtc') setTransport('rtc', D('xport_path_' + path));
  },
  onState: (up, reason) => {
    if (up) {
      rtcWasReady = true;
      setTransport('rtc', D('xport_detail_rtc_connecting'));
      diagEvent('[WebRTC] DataChannel 已接管视频');
    } else {
      const was = rtcWasReady;
      rtcWasReady = false;
      state.transportPath = '';
      if (reason) {
        if (transportMode === 'rtc' || transportMode === 'p2p') {
          setTransport('failed', D(transportMode === 'p2p' ? 'xport_detail_p2p_fail' : 'xport_detail_rtc_fail', { reason }));
        } else {
          setTransport('ws', D('xport_detail_rtc_unavailable_ws', { reason }));
        }
      } else {
        setTransport('ws', D(transportMode === 'rtc' || transportMode === 'p2p' ? 'xport_detail_rtc_not_ready' : 'xport_ws'));
      }
      // 从 RTC 退回 WS 时参考链已断，等一个 WS 关键帧再恢复画面。
      if (was && transportMode !== 'rtc' && transportMode !== 'p2p') onResync();
    }
  },
});

// 切到其它控制台页面/关标签/刷新都是整页卸载：补发停止指令，
// 否则前端关了客户端还继续采集。pagehide 为主、beforeunload 兜底，beaconStop 内去重。
// 仅切浏览器标签（visibilitychange hidden）页面没关，不停采集，回来继续看。
window.addEventListener('pagehide', beaconStop);
window.addEventListener('beforeunload', beaconStop);
window.addEventListener('pageshow', e => {
  // bfcache 恢复：卸载时已停掉设备采集，UI 同步回未播放，避免显示在播但设备已停。
  if (!e.persisted || !unloadStopSent) return;
  unloadStopSent = false; userLeftShare = false;
  playingDeviceId = '';
  resetAudioLocal();
  state.livePlaying = false; state.shotMode = false;
  state.virtualMode = false; state.virtualStarting = false; state.capture = 'none';
  try { rtc?.close(); } catch (_) {}
  renderCapture(); renderShotToggle(); renderVirtualToggle();
  updateLiveToggle(false); setVolumeEnabled(false); setTransport('idle', '');
  stopFpsTimer();
  els.canvas.hidden = true; els.img.hidden = true; els.placeholder.hidden = false;
  els.placeholder.textContent = t('live_placeholder');
  syncLiveControls();
});

ws = createSocket({
  page: 'live',
  onOpen(c) {
    state.online = true;
    renderStatus();
    logServerRtcHealth();
    // 重连后重新拉起设备采集；必须等采集就绪后再协商 RTC，避免设备端 close/start 并发。
    // 看屏/虚拟屏时 livePlaying 也为 true，但不能误发 screen_start 把设备切成屏幕采集：
    // 看屏设备端循环未停、帧随新 WS 继续到；虚拟屏只需重协商 RTC。
    if (state.livePlaying && sharedLiveBrowsers > 1) {
      joinShare(); // 共享中重连只登记观看者，不重启采集打断另一端
      try { sendRaw('keyframe'); } catch (_) {}
    } else if (state.livePlaying && !state.shotMode && !state.virtualMode) {
      void startScreenCapture().then(ok => {
        if (state.livePlaying && ok && rtcWanted()) { try { rtc?.start(); } catch (_) {} }
        else if (state.livePlaying && !rtcWanted()) setTransport('ws', D('xport_detail_manual_ws'));
      });
    } else if (state.virtualMode && rtcWanted()) {
      try { rtc?.start(); } catch (_) {}
    }
  },
  onClose() {
    state.online = false;
    renderStatus();
    rtc?.close();
    setTransport('idle', D('xport_detail_ws_disconnected'));
  },
  onMessage,
});

for (const [id, action, key] of [['liveReboot','reboot','live_reboot'],['liveShutdown','shutdown','live_shutdown']]) {
  const b = document.getElementById(id);
  if (b) b.onclick = async () => {
    if (!confirm(t('live_power_confirm', t(key)))) return;
    try { await api('/api/device/power?action=' + action, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }); }
    catch (e) { alert(t('live_power_fail', t(key), friendlyError(e))); }
  };
}
