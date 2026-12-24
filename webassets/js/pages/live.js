// 实时画面页：WebSocket 消息路由 + 画面开关/帧率 + 各功能模块装配
import { $, fmtSpeed } from '../core/dom.js';
import { t, initI18n, onLangChange, i18nReady } from '../core/i18n.js';
import { currentDeviceId, onDeviceChange, onDevicesChange, getDevices, renderStatus, deviceNoticeKey } from '../core/devices.js';
import { api, logout } from '../core/auth.js';
import { friendlyError } from '../core/remote.js';
import { mountNav } from '../components/nav.js';
import { createSocket, onWake } from '../features/ws.js';
import { initScreen, resetScreen, recoverAfterWake, burstKeyframes, stopBurst, onBinary, onConfig, onResync, onRtcVideo, liveDecodeSupported, hasLiveDecoder } from '../features/screen.js';
import { createRtc } from '../features/rtc.js';
import { setupTouch } from '../features/touch.js';
import { setupInput } from '../features/input.js';
import { setupKeys } from '../features/keys.js';
import { setupAudio, resetAudioLocal, isAudioOn, isAudioSourceManual, audioOnSince, audioLeftShare, noteSharedAudioGen, adoptSharedAudio, renewSharedAudio, applySharedAudioSource, onAudioBinary, onAudioRtc } from '../features/audio.js';
import { initVolumeUI, setVolumeFromState, setVolumeEnabled } from '../features/volume.js';
import { applyState, resetDiag, permOk, accessibilityReady, diagEvent } from '../features/diag.js';
import { screenshotBlockedByCapture } from '../core/shotgate.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;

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
// 播放区空状态：未播放浅色渐变底+居中图标文案，不留纯黑屏；
let placeholderMode = 'idle'; // idle|screen|shot|virtual|unsupported
function renderStagePlaceholder() {
  const title = $('#livePlaceholderTitle');
  const hint = $('#livePlaceholderHint');
  if (!title || !hint) return;
  const notice = !state.livePlaying ? deviceNoticeKey() : '';
  if (notice === 'err_no_device') {
    title.textContent = t('live_placeholder_no_device_title');
    hint.textContent = t('live_placeholder_no_device_hint');
  } else if (notice === 'err_device_offline') {
    title.textContent = t('live_placeholder_offline_title');
    hint.textContent = t('live_placeholder_offline_hint');
  } else if (placeholderMode === 'shot' || placeholderMode === 'virtual' || placeholderMode === 'screen') {
    title.textContent = t(placeholderMode === 'shot' ? 'live_shot_connecting'
      : placeholderMode === 'virtual' ? 'live_virtual_connecting' : 'live_connecting');
    hint.textContent = t('live_placeholder_connecting_hint');
  } else if (placeholderMode === 'unsupported') {
    title.textContent = t('live_unsupported');
    hint.textContent = t('live_placeholder_hint');
  } else {
    title.textContent = t('live_placeholder_title');
    hint.textContent = t('live_placeholder_hint');
  }
  els.stage.classList.toggle('is-idle', !els.placeholder.hidden);
}
function showStagePlaceholder(mode) {
  placeholderMode = mode || 'idle';
  els.placeholder.hidden = false;
  renderStagePlaceholder();
}
function hideStagePlaceholder() {
  els.placeholder.hidden = true;
  els.stage.classList.remove('is-idle');
}
let ws = null;
let rtc = null;
// 本页开启采集的目标设备：停止指令必须带它。切设备后服务端会话已指向新设备，
// 不带 deviceId 的停止指令会发到新设备上（错误指令），旧设备采集还停不掉。
let playingDeviceId = '';
// 多浏览器共享：本 live 页实例 ID，启停/续租带它登记观看者租约（服务端 TTL 45 秒）；
// 任一浏览器主动点停止=真停、全部浏览器同步停；切设备/关页只是本地停，不发
// stop 误停别人，唯一观看者时靠租约过期/服务端兜底停采集。
const viewerId = ((typeof crypto !== 'undefined' && crypto.randomUUID) ? crypto.randomUUID() : String(Date.now()) + Math.random()).slice(0, 64);
window.__bbcastViewerId = viewerId;
let sharedLiveBrowsers = 1; // 同设备 live 页数（capture_share 广播），>1 强制 WS 分发
let userLeftShare = false;  // 本页主动停止后不再自动接管同一路采集，直到全停广播清位（不挡同步停）
let captureStartingAt = 0;  // 本页启动采集时刻，防 state 帧旧值误判已停
let captureStartInFlight = false; // 本页启动请求在途：此间 mode 空广播可能是启动前的旧快照
let lastShareAudio = false; // 上一帧 capture_share 的 audio，用于确认另一端真停音频
let sharedAudioOn = false;  // 共享音频当前开/关（capture_share），自动接管与停同步以它为准
let sharedAudioSource = ''; // 共享音频来源（广播 audioSource/actualSource，如后端提供）
let sharedServerRecording = false; // 服务端录音进行中（广播 serverRecording）：录音独占音频不自动播放
let sharedAudioViewers = 0; // 音频观看者数（广播 audioViewers）：录音中为 0=只有录音在采、无人监听
let suppressedAudioGen = 0;
let sharedAudioGen = 0;
let captureSeq = 0; // 采集代次：启停/接管/切设备递增，停止在途时旧收尾凭此作废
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
  showStagePlaceholder,
  hideStagePlaceholder,
  send: m => { if (ws) ws.send(typeof m === 'string' ? m : JSON.stringify(m)); },
  sendScreen: op => ctx.send(JSON.stringify({ type: 'screen', op, fps: state.liveFps, viewerId })),
  sendRaw: op => {
    // RTC 已接管时关键帧请求走 ctl；通道已死（冻结恢复后 ready
    // 残留/ctl 已关）sendControl 返回 false，回退 WS 发出，
    // 否则关键帧永远到不了设备、画面卡在丢帧处。
    if (op === 'keyframe' && rtc && rtc.isReady() && rtc.sendControl({ type: 'keyframe' })) return;
    ctx.send(JSON.stringify({ type: 'screen', op, viewerId }));
  },
  setTransport,
  setTransportPath: detail => {
    state.transportPath = detail || '';
    if (state.transport === 'rtc') setTransport('rtc', D('xport_path_' + (state.transportPath || 'direct')));
  },
};

// 关 RTC 并清旧通道状态：rtcWasReady/路径残留会让重开误判
// 已就绪、不重同步。结束/切 WS/重开前统一走这里。
function closeRtc() {
  try { rtc?.close(); } catch (_) {}
  rtcWasReady = false;
  state.transportPath = '';
}

// 首帧超时提示：普通/虚拟/接管统一 8 秒。
// 仍在等首帧且一帧未到才提示，已出帧不覆盖画面信息。
function scheduleNoFramesTimer() {
  clearTimeout(window.__nh);
  window.__nh = setTimeout(() => {
    if (state.livePlaying && window.__waitingFirstFrame && state.liveFrames === 0) $('#liveInfo').textContent = t('live_noframes');
  }, 8000);
}

// 统一表面清理：停/切设备/同步全停立即隐藏三表面并释放解码器，
// 不等停止请求返回，旧设备画面不残留冒充新设备。
function teardownSurface() {
  resetScreen();
  stopBurst();
  stopFpsTimer();
  clearTimeout(window.__nh);
  window.__hadFrame = false;
  window.__waitingFirstFrame = false;
  els.canvas.hidden = true; els.img.hidden = true;
  showStagePlaceholder('idle');
}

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
function sharedWs() { return sharedLiveBrowsers > 1; }

// 立即切 WS 分发：先经 RTC ctl 告诉设备 video_route=ws 再关 PC（顺序反了
// 设备可能继续把帧发进 DataChannel），随后 WS 请求关键帧恢复参考链。
// 强制 RTC/仅 P2P 策略下多人共享同样走这里，WS 帧放行见 onMessage。
function switchToWs(detail) {
  const wasRtc = !!((rtc && rtc.isReady()) || state.transport === 'rtc');
  if (rtc && rtc.isReady()) { try { rtc.sendControl({ type: 'video_route', route: 'ws' }); } catch (_) {} }
  closeRtc();
  setTransport('ws', detail || D('xport_detail_manual_ws'));
  // RTC→WS 参考链断裂：noteResync 跳 delta 等关键帧。
  // 本就 WS 时重复调用不 resync，免无谓重建闪烁。
  if (wasRtc && state.livePlaying && !state.shotMode) onResync();
  // 此前这里误写未定义的 sendRaw（ReferenceError 被 catch 吞掉），
  // 切 WS 后催帧根本没发出去；且单发一次被吞就永久黑屏。改走
  // ctx.sendRaw 并连发+无帧持续催帧（见 screen.js burstKeyframes）。
  if (state.livePlaying && !state.shotMode) burstKeyframes(2000);
}

// 回到单人：恢复用户选定的传输策略（transportMode 已含 wsOnly 门控的
// 生效值，用户偏好在 userTransportMode 不被共享覆盖）。ws 策略保持 WS，
// auto/rtc/p2p 重新协商 RTC，徽标先回协商中而不是停在 WS。
function restoreUserTransport() {
  if (!state.livePlaying || state.shotMode) return;
  if (!rtcWanted()) { switchToWs(); return; }
  try { rtc?.start(); } catch (_) {}
  setTransport('idle', D(transportMode === 'p2p' ? 'xport_detail_p2p_wait_direct'
    : transportMode === 'rtc' ? 'xport_detail_rtc_negotiating' : 'xport_detail_negotiating'));
}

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
  if (transportMode === 'ws' || sharedWs()) {
    switchToWs();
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
    projection: ['text-bg-success', 'capture_projection'],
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
  b.classList.toggle('btn-outline-danger', on);
  b.classList.toggle('btn-outline-primary', !on);
  syncLiveControls();
}

/** 按设备上报的权限统一设置实时画面页控件；缺失时直接禁用，而不是点击后才报错。 */
// 触控/三键/输入权限三态：true=无障碍已绑定或 ADB 已授权；
// false=两者都已确认不可用；null=尚未上报/只知其一不可用（禁用但不误报无权限）。
// 无障碍用 accessibilityReady（实例已绑定），不用含宽限/恢复中的权限项口径。
function inputPermState() {
  const a11y = accessibilityReady();
  const adb = permOk('adb');
  if (a11y === true || adb === true) return true;
  if (a11y === false && adb === false) return false;
  return null;
}
// 虚拟屏三键注入走 ADB -d（HOME 拉虚拟桌面除外）：无障碍可用也不能替代。
function navPermState(key) {
  if (state.virtualMode && key !== 'HOME') {
    const adb = permOk('adb');
    return adb === true ? true : (adb === false ? false : null);
  }
  return inputPermState();
}

function syncLiveControls() {
  renderStagePlaceholder();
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
  const adb = permOk('adb');
  const notice = deviceNoticeKey();
  // 输入/经典三键/音频选择：三个播放按钮（屏幕/看屏/虚拟屏）任一开启时才可用
  const anyPlaying = state.livePlaying || state.shotMode || state.virtualMode;
  const live = $('#liveToggle');
  if (live) {
    // 无 WebCodecs（如 iOS 14）只用看屏：隐藏采集按钮；已在采集
    // 播放时保持可见便于停止（接管路径已挡无解码浏览器）。
    const liveRunning = state.livePlaying && !state.shotMode && !state.virtualMode;
    live.classList.toggle('d-none', !liveDecodeSupported() && !liveRunning);
    // 正在采集时按钮是停止：离线/权限变化都不能挡住停止。
    live.disabled = !liveRunning && (!hasDevice || state.shotMode || state.virtualMode || screen === false);
    live.title = liveRunning ? '' :
      (state.shotMode || state.virtualMode ? t('live_shot_only_one') :
        (notice ? t(notice) : (screen === false ? t('live_need_screen') : '')));
  }
  syncShotToggle();
  syncVirtualToggle();
  // 关机/重启只走 ADB shell：ADB 未确认授权（含未上报）保持禁用，
  // 无障碍可用也不能替代；授权后状态帧到达自动恢复。
  for (const id of ['liveReboot','liveShutdown']) {
    const b = $('#' + id);
    if (!b) continue;
    b.disabled = !hasDevice || adb !== true;
    b.title = notice ? t(notice) : (adb === false ? t('live_need_adb') : (adb !== true ? t('dev_wait') : ''));
  }
  // 截屏按钮：无障碍/ADB/已授权投影任一可用直接截，皆无点击触发
  // 屏幕共享授权后截帧（与客户端 captureOnce 口径一致），不隐藏。
  // 例外：仅剩投影截屏通道且屏幕采集正在使用时禁用——投影截帧与实时
  // 采集共用同一 VirtualDisplay 输出面，采集中挂载必失败（见 shotgate）。
  const shotCaptureBtn = $('#liveShotCapture');
  if (shotCaptureBtn) {
    const shotBlocked = liveShotBlockedByCapture();
    shotCaptureBtn.disabled = !hasDevice || !shotSupported() || shotBlocked;
    shotCaptureBtn.classList.toggle('d-none', capturePermMissing() && !state.shotMode);
    shotCaptureBtn.title = notice ? t(notice) :
      (shotBlocked ? t('screenshot_capture_busy') :
        (capturePermMissing() ? t('live_shot_unsupported') :
          (!shotSupported() ? t('dev_wait') : t('live_screenshot_title'))));
  }
  // 全屏按钮：只有画面开启（屏幕/看屏/虚拟屏任一运行）后才可用，未开启时保持禁用
  const fsBtn = $('#liveFullscreen');
  if (fsBtn) {
    fsBtn.disabled = !hasDevice || !anyPlaying;
    fsBtn.title = notice ? t(notice) : (!anyPlaying ? t('live_need_playing') : t('live_fullscreen'));
  }
  const inputState = inputPermState();
  const input = $('#remoteInputToggle');
  if (input) {
    input.disabled = !hasDevice || inputState !== true || !anyPlaying;
    input.title = notice ? t(notice) :
      (inputState === false ? t('live_need_a11y') :
        (inputState !== true ? t('dev_wait') : (!anyPlaying ? t('live_need_playing') : '')));
    if (input.disabled && !$('#inputPanel').hidden) $('#inputPanel').hidden = true;
  }
  // 安卓三键（普通行 + 全屏浮层两组同 class 一并处理）：无障碍与 ADB
  // 都不可用/未确认、离线、未播放时禁用并明示原因；任一可用且播放中恢复，
  // title 还原为按键名（此前只写不还原，授权后仍挂无权限提示）。
  const navTitle = { BACK: 'nav_back', HOME: 'nav_home', RECENTS: 'nav_recents' };
  document.querySelectorAll('.bb-nav-key').forEach(b => {
    const navState = navPermState(b.dataset.key);
    b.disabled = !hasDevice || navState !== true || !anyPlaying;
    b.title = notice ? t(notice) :
      (navState === false ? (state.virtualMode && b.dataset.key !== 'HOME' ? t('live_need_adb') : t('live_need_a11y')) :
        (navState !== true ? t('dev_wait') :
          (!anyPlaying ? t('live_need_playing') : t(navTitle[b.dataset.key] || 'nav_back'))));
  });
  // 音量无独立权限（AudioManager/ADB 均可）：只按在线+播放中门控，
  // 离线/未播放禁用，状态帧/启停同步时自动恢复。
  const volume = $('#volumeSlider');
  if (volume) {
    volume.disabled = !hasDevice || !anyPlaying;
    volume.title = notice ? t(notice) : (!anyPlaying ? t('live_need_playing') : t('volume_title'));
  }
  // 声音来源按系统版本禁用不支持的内录：整机输出需 Android 11+ 且 ADB 授权；
  // 屏幕共享内录需 Android 10+ 且可屏幕采集；auto 只做内录（不退麦克风），
  // Android 9 及以下没有任何内录路径，auto/整机输出/internal 全部禁用，只剩麦克风。
  // 麦克风未授权不禁用：点开启时客户端会弹窗请求授权并等待（ensureMicAllowed），
  // 前端禁用会让安卓 9 这类只剩麦克风的设备无路可走、还误提示去开已开的
  // 屏幕采集/ADB。sdk=0 表示设备状态还没上报，先不禁用，等状态帧到达后再收紧。
  const src = $('#audioSource');
  const sdkKnown = state.sdk > 0;
  const internalOk = screen !== false && (!sdkKnown || state.sdk >= 29);
  const micOk = true;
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
    // 音频已开启时不因权限变化自动改下拉值：续租/共享来源以当前值为准，
    // 改值会让下一次续租误切来源；用户手动选可用来源才重启切换。
    // 未手动选过时按模式给默认，切换模式随之更新：看屏 auto、
    // 屏幕采集（实时画面）屏幕共享内录、虚拟屏 shell 屏蔽外放内录；
    // 默认来源不可用时回退 auto/麦克风；手动切换后保留不覆盖。
    const liveRunning = state.livePlaying && !state.shotMode && !state.virtualMode;
    if (!isAudioOn() && !(isAudioSourceManual() && okOf(src.value)) && anyPlaying) {
      const want = state.virtualMode ? 'shell-mute' : liveRunning ? 'internal' : 'auto';
      src.value = okOf(want) ? want : (autoOk ? 'auto' : (micOk ? 'mic' : 'auto'));
    } else if (!isAudioOn() && !okOf(src.value)) {
      src.value = autoOk ? 'auto' : (micOk ? 'mic' : 'auto');
    }
    src.disabled = !hasDevice || !anyPlaying;
    src.title = notice ? t(notice) :
      (!anyPlaying ? t('live_need_playing') :
        ((sdkKnown && state.sdk < 29) ? t('audio_src_no_internal_title') :
          (mic === false ? t('live_need_mic_perm') : t('audio_src_title'))));
  }
  const audio = $('#audioToggle');
  if (audio) {
    // 已开启时按钮是停止：离线/权限被撤/未播放都不能挡住停止（含共享接管）。
    audio.disabled = !isAudioOn() && (!hasDevice || !anyPlaying);
    audio.title = isAudioOn() ? '' :
      (notice ? t(notice) :
        (!anyPlaying ? t('live_need_playing') :
          ((sdkKnown && state.sdk < 29) ? t('audio_src_no_internal_title') :
            (mic === false && src && src.value === 'mic' ? t('live_need_mic_perm') : ''))));
  }
}

function syncShotToggle() {
  const el = $('#liveShotToggle');
  if (!el) return;
  const ok = shotSupported();
  const notice = deviceNoticeKey();
  // 无无障碍/ADB/已授权投影时点击触发屏幕共享授权后看屏，不隐藏；
  // 正在看屏(state.shotMode)时保持可见且可停止，权限变化不挡停止。
  el.classList.toggle('d-none', capturePermMissing() && !state.shotMode);
  el.disabled = !state.shotMode && (!ok || state.livePlaying || notice !== '');
  el.title = state.shotMode ? t('live_shot_title') :
    ((state.livePlaying) ? t('live_shot_only_one') :
      (notice ? t(notice) :
        (capturePermMissing() ? t('live_shot_unsupported') :
          (ok ? t('live_shot_title') : t('dev_wait')))));
}

function virtualSupported() {
  // 虚拟屏权限口径与客户端权限卡一致：Android 10+ 且 ADB 真授权，
  // 客户端以 virtual_screen 项上报，granted 即已获取到虚拟屏权限。
  return permOk('virtual_screen') === true;
}

function syncVirtualToggle() {
  const el = $('#liveVirtualToggle');
  if (!el) return;
  const sdkOk = state.sdk >= 29;
  // 未获取到虚拟屏权限（系统低于 Android 10 或 ADB 未授权，virtual_screen
  // 上报未授予）时直接隐藏开启按钮，而不是只置灰；正在虚拟屏时保持可见
  // 便于停止。权限尚未上报（permOk=null）时不隐藏，避免加载/切设备误藏，
  // 状态帧到达后本函数会按上报结果收紧。
  const permMissing = permOk('virtual_screen') === false;
  // 无 WebCodecs（如 iOS 14）只用看屏：隐藏虚拟屏按钮，正在虚拟屏时保持可见便于停止。
  el.classList.toggle('d-none', !currentDeviceId() || !sdkOk || (permMissing && !state.virtualMode) ||
    (!liveDecodeSupported() && !state.virtualMode));
  el.disabled = !currentDeviceId() || (deviceNoticeKey() !== '' && !state.virtualMode) || state.virtualStarting || state.virtualStopping ||
    (!state.virtualMode && (state.livePlaying || state.shotMode || !virtualSupported()));
  const notice = deviceNoticeKey();
  el.title = state.virtualMode ? t('live_virtual_hint') :
    (notice ? t(notice) :
      ((state.sdk > 0 && !sdkOk) ? t('live_virtual_need_android10') :
        (permMissing ? t('live_virtual_need_adb') :
          (virtualSupported() ? t('live_virtual_hint') : t('dev_wait')))));
}

function renderVirtualToggle() {
  const el = $('#liveVirtualToggle');
  if (!el) return;
  el.textContent = state.virtualMode ? t('live_virtual_stop') : t('live_virtual_start');
  el.classList.toggle('btn-outline-danger', state.virtualMode);
  el.classList.toggle('btn-outline-info', !state.virtualMode);
  syncVirtualToggle();
}

// ---------- 看屏模式能力判断 ----------
// ADB screencap 命令本身从 Android 4.0（API 14）就有；本项目走的是本机 127.0.0.1:5555，
// 这个固定端口在 Android 6–10 最可靠。Android 11+ 默认使用无线调试的随机端口，
// 只有在 ADB 已经授权/5555 已打开时才保留 ADB 看屏作为无障碍不可用时的兜底。
// 看屏/截屏通道：无障碍已绑定（Android 11+ takeScreenshot）、ADB 已授权、
// 已授权投影任一可用直接截帧；皆无时客户端触发屏幕共享授权
// （自动/手动确认）后投影截帧，按钮始终可用，不按权限隐藏/禁用。
function shotPermState() {
  return true;
}
function shotSupported() {
  return shotPermState() === true;
}

/**
 * 看屏/截屏无通道时可触发屏幕共享授权，不存在“无采集权限”隐藏档，
 * 恒返回 false（保留调用点语义，按钮不隐藏）。
 */
function capturePermMissing() {
  return shotPermState() === false;
}

/**
 * 仅投影截屏通道且屏幕采集正在使用（实时画面采集中）：截屏禁用。
 * 看屏投影截帧与截屏共用同一挂载、虚拟屏必走 ADB，均不在此列；
 * 无障碍/ADB 任一通道可用时截屏不经投影，照常可用。
 */
function liveShotBlockedByCapture() {
  return screenshotBlockedByCapture({
    captureInUse: state.livePlaying && !state.shotMode && !state.virtualMode && state.capture === 'screen',
    screen: permOk('screen'),
    adb: permOk('adb'),
    sdk: state.sdk,
    accessibility: accessibilityReady(),
  });
}

function renderShotToggle() {
  const el = $('#liveShotToggle');
  if (!el) return;
  syncShotToggle();
  el.textContent = state.shotMode ? t('live_shot_stop') : t('live_shot_start');
  el.classList.toggle('btn-outline-danger', state.shotMode);
  el.classList.toggle('btn-outline-success', !state.shotMode);
}
/** 手动停止走普通请求并带目标设备；HTTP 失败/非 2xx 时退回 WS 通道（WS 绑定连接时的设备）。 */
async function postStopOp(op, targetDeviceId) {
  // 目标设备由停止入口锁定传入：停止在途切设备后 playingDeviceId 已清、
  // currentDeviceId 已是新设备，再现算会把停止误发到新设备。
  const deviceId = targetDeviceId || playingDeviceId || currentDeviceId();
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      body: JSON.stringify({ op, deviceId, args: { viewerId } }),
      headers: { 'Content-Type': 'application/json' },
    });
    if (r.ok) return;
    throw new Error('HTTP ' + r.status);
  } catch (_) {
    // WS 通道绑定会话当前设备：目标不是当前设备时不能退回 WS，免得误停新设备
    if (op.startsWith('screen_') && deviceId === currentDeviceId()) {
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
  const seq = ++captureSeq;
  resetScreen();
  let backend = 'a11y';
  const devId = currentDeviceId();
  captureStartInFlight = true;
  try {
    const r = await api('/api/device/op', { method: 'POST', body: JSON.stringify({ op: 'screen_shot_start', args: { viewerId } }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) { if (seq === captureSeq) { $('#liveInfo').textContent = friendlyError(j.reason || ('HTTP ' + r.status)); renderShotToggle(); } return; }
    if (j.data && j.data.status) backend = j.data.status;
  } catch (e) { if (seq === captureSeq) { $('#liveInfo').textContent = t('live_shot_fail'); renderShotToggle(); } return; }
  finally { captureStartInFlight = false; }
  if (seq !== captureSeq || devId !== currentDeviceId()) return; // 启动在途已切设备/已停：旧采集靠租约过期，本地已清不装到新设备
  state.shotMode = true; state.livePlaying = true; state.liveFrames = 0; state.liveShown = 0;
  playingDeviceId = devId;
  state.capture = backend;
  renderCapture();
  setTransport('ws', D('xport_detail_shot_ws'));
  els.canvas.hidden = true; els.img.hidden = true; showStagePlaceholder('shot');
  $('#liveInfo').textContent = t('live_shot_hint');
  updateLiveToggle(false);
  // 看屏模式同样走设备音量；此前只有“开启实时画面”才启用滑块，导致 ADB/截屏模式下音量不可调
  setVolumeEnabled(true);
  startFpsTimer();
  renderShotToggle();
  syncLiveControls();
  followSharedAudio();
}
async function stopShotMode() {
  const seq = ++captureSeq;
  const targetDeviceId = playingDeviceId || currentDeviceId();
  userLeftShare = true;
  state.shotMode = false; state.livePlaying = false; state.capture = 'none';
  teardownSurface();
  // 先关浏览器 RTC 再发停止指令：顺序反了设备先关 DataChannel，会误报“控制通道关闭”失败。
  // 自动回退截屏时 RTC 可能仍在（看屏固定 WS 但协商已启动），此前这里根本没关 RTC。
  closeRtc();
  if (isAudioOn()) { resetAudioLocal(); await postStopOp('audio_stop', targetDeviceId); }
  if (seq !== captureSeq) { await postStopOp('screen_shot_stop', targetDeviceId); return; } // 在途切设备/重开：只停旧设备，不覆盖新状态
  renderCapture();
  await postStopOp('screen_shot_stop', targetDeviceId);
  if (seq !== captureSeq) return;
  playingDeviceId = '';
  els.img.hidden = true; els.canvas.hidden = true; showStagePlaceholder('idle');
  $('#liveInfo').textContent = '';
  setVolumeEnabled(false);
  stopFpsTimer();
  renderShotToggle();
  syncLiveControls();
}

async function startVirtual() {
  userLeftShare = false; captureStartingAt = Date.now();
  resetScreen(); // 重开清解码连错终态/旧解码器，重新判定
  if (!liveDecodeSupported()) { $('#liveInfo').textContent = t('live_unsupported'); return; }
  if (state.virtualStopping) return;
  const notice = deviceNoticeKey();
  if (notice) { $('#liveInfo').textContent = t(notice); return; }
  if (!virtualSupported()) { $('#liveInfo').textContent = t('live_virtual_need_adb'); return; }
  if (state.shotMode) { try { await stopShotMode(); } catch (_) {} }
  if (state.livePlaying && !state.virtualMode) { try { await stopLive(); } catch (_) {} }
  userLeftShare = false; captureStartingAt = Date.now();
  const seq = ++captureSeq;
  state.virtualMode = true;
  playingDeviceId = currentDeviceId();
  const devId = playingDeviceId;
  state.virtualStarting = true;
  state.livePlaying = true;
  state.liveFrames = 0;
  state.liveShown = 0;
  state.capture = 'virtual';
  renderCapture();
  resetScreen();
  rtcWasReady = false;
  window.__waitingFirstFrame = true;
  setTransport((transportMode === 'ws' || sharedWs()) ? 'ws' : 'idle',
    D((transportMode === 'ws' || sharedWs()) ? 'xport_detail_manual_ws'
      : transportMode === 'p2p' ? 'xport_detail_p2p_wait_answer'
      : transportMode === 'rtc' ? 'xport_detail_rtc_wait_answer' : 'xport_detail_negotiating'));
  els.img.hidden = true;
  els.canvas.hidden = true;
  showStagePlaceholder('virtual');
  $('#liveInfo').textContent = liveDecodeSupported() ? t('live_virtual_connecting') : t('live_unsupported');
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
    if (seq !== captureSeq || devId !== currentDeviceId()) { if (seq === captureSeq) state.virtualStarting = false; return; } // 切设备/已停后旧虚拟屏靠租约过期
    if (rtcWanted()) { try { rtc?.start(); } catch (_) {} }
    else if (sharedWs()) switchToWs();
    else closeRtc(); // WS 策略重开：关旧 RTC，WS 帧不被旧通道状态丢弃
    state.virtualStarting = false;
    startFpsTimer();
    setVolumeEnabled(true);
    followSharedAudio();
    $('#liveInfo').textContent = t('live_virtual_hint');
    rtcWasReady = false;
    burstKeyframes(2000);
    scheduleNoFramesTimer();
  } catch (e) {
    // HTTP 超时/中断时设备可能已经把引擎拉起来了，best-effort 收尾，避免留下孤儿虚拟屏
    try {
      api('/api/device/op', {
        method: 'POST',
        body: JSON.stringify({ op: 'screen_virtual_stop', deviceId: devId, args: { viewerId } }),
        headers: { 'Content-Type': 'application/json' },
      });
    } catch (_) {}
    if (seq !== captureSeq || devId !== currentDeviceId()) return; // 已切设备/已停：本地状态已清，不把失败提示装到新设备
    state.virtualStarting = false;
    state.virtualMode = false;
    state.livePlaying = false;
    teardownSurface();
    if (isAudioOn()) { resetAudioLocal(); void postStopOp('audio_stop', devId); }
    state.capture = 'none';
    closeRtc();
    setTransport('idle', '');
    renderCapture();
    renderVirtualToggle();
    stopFpsTimer();
    updateLiveToggle(false);
    syncLiveControls();
    $('#liveInfo').textContent = (e && e.message) ? e.message : t('live_virtual_fail');
    showStagePlaceholder('idle');
  }
}

async function stopVirtual() {
  const seq = ++captureSeq;
  const targetDeviceId = playingDeviceId || currentDeviceId();
  userLeftShare = true;
  state.virtualStarting = false;
  state.virtualMode = false;
  state.livePlaying = false;
  state.capture = 'none';
  teardownSurface();
  if (isAudioOn()) { resetAudioLocal(); await postStopOp('audio_stop', targetDeviceId); }
  if (seq !== captureSeq) { await postStopOp('screen_virtual_stop', targetDeviceId); return; } // 在途切设备/重开：只停旧设备
  state.virtualStopping = true;
  closeRtc(); // 先关 RTC 再停虚拟屏，避免设备关通道误报失败
  renderCapture();
  renderVirtualToggle();
  try {
    await postStopOp('screen_virtual_stop', targetDeviceId);
  } finally {
    // 代次已变（切设备/新一轮启停）时 virtualStopping/playingDeviceId
    // 已归新状态所有，旧收尾不得清掉。
    if (seq === captureSeq) {
      state.virtualStopping = false;
      playingDeviceId = '';
    }
  }
  if (seq !== captureSeq) return;
  clearTimeout(window.__nh);
  stopBurst();
  els.canvas.hidden = true;
  els.img.hidden = true;
  showStagePlaceholder('idle');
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
  resetScreen(); // 重开清解码连错终态/旧解码器，重新判定
  if (!liveDecodeSupported()) { $('#liveInfo').textContent = t('live_unsupported'); return; }
  const notice = deviceNoticeKey();
  if (notice) { $('#liveInfo').textContent = t(notice); return; }
  if (state.virtualMode) { try { await stopVirtual(); } catch (_) {} }
  if (state.shotMode) { try { await stopShotMode(); } catch (_) {} }
  userLeftShare = false; captureStartingAt = Date.now();
  // 采集权限闸门：设备未授权屏幕采集时直接阻止，避免开了画面却一直黑屏
  if (permOk('screen') === false) { $('#liveInfo').textContent = t('live_need_screen'); return; }
  const seq = ++captureSeq;
  state.livePlaying = true;
  playingDeviceId = currentDeviceId();
  state.liveFrames = 0;
  state.liveShown = 0;
  state.capture = 'screen';
  renderCapture();
  resetScreen();
  rtcWasReady = false;
  window.__waitingFirstFrame = true;
  setTransport((transportMode === 'ws' || sharedWs()) ? 'ws' : 'idle',
    D((transportMode === 'ws' || sharedWs()) ? 'xport_detail_manual_ws'
      : transportMode === 'p2p' ? 'xport_detail_p2p_wait_answer'
      : transportMode === 'rtc' ? 'xport_detail_rtc_wait_answer' : 'xport_detail_negotiating'));
  startFpsTimer();
  els.img.hidden = true;
  // 体验：重开时若之前有画面，先显示上一帧并标“连接中”；否则显示占位“连接中”
  if (window.__hadFrame) { els.canvas.hidden = false; hideStagePlaceholder(); }
  else { els.canvas.hidden = true; showStagePlaceholder('screen'); }
  $('#liveInfo').textContent = liveDecodeSupported() ? t('live_connecting') : t('live_unsupported');
  // 先启动采集，拿到设备成功回执后再发 offer；顺序反了会触发设备端 close/start 并发。
  const devId = playingDeviceId;
  captureStartInFlight = true;
  const captureOk = await startScreenCapture().finally(() => { captureStartInFlight = false; });
  if (seq !== captureSeq || devId !== currentDeviceId()) return; // 启动在途已切设备/已停：旧采集靠租约过期，本地已清
  if (!captureOk) {
    state.livePlaying = false;
    state.capture = 'none';
    teardownSurface();
    renderCapture();
    setTransport('failed', D('xport_detail_capture_start_fail'));
    showStagePlaceholder('idle');
    $('#liveInfo').textContent = t('live_need_screen');
    updateLiveToggle(false);
    syncLiveControls();
    return;
  }
  // 采集已在设备端就绪，再开始 RTC 协商；成功后自动把视频切到 DataChannel。
  // 多人共享不协商 RTC，立即 WS 分发（强制 RTC/P2P 策略也不丢 WS 帧）。
  if (rtcWanted()) { try { rtc?.start(); } catch (_) {} }
  else if (sharedWs()) switchToWs();
  else closeRtc(); // WS 策略重开：关旧 RTC，WS 帧不被旧通道状态丢弃
  burstKeyframes(2000);
  scheduleNoFramesTimer();
  updateLiveToggle(true);
  setVolumeEnabled(true);
  syncLiveControls();
  followSharedAudio();
}

async function stopLive() {
  if (state.virtualMode) { return stopVirtual(); }
  const seq = ++captureSeq;
  const targetDeviceId = playingDeviceId || currentDeviceId();
  userLeftShare = true;
  state.livePlaying = false; state.capture = 'none';
  teardownSurface();
  closeRtc(); // 先关 RTC 再发 screen_stop，避免设备关通道误报失败
  renderCapture();
  // 关闭实时画面时，麦克风/内置声音一并停止（音频仅在实时画面期间采集）
  if (isAudioOn()) resetAudioLocal(); // screen_stop 设备端连带停音频
  await postStopOp('screen_stop', targetDeviceId);
  if (seq !== captureSeq) return; // 停止在途切设备/重开：旧收尾不覆盖新设备播放态
  playingDeviceId = '';
  clearTimeout(window.__nh);
  stopBurst();
  els.canvas.hidden = true;
  els.img.hidden = true;
  showStagePlaceholder('idle');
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
  // 图标是内联 SVG（iOS 14 缺 ⛶/✕ 字形会变横条），只改文字节点，
  // 进入/退出图标由 aria-pressed 切换显隐，i18n 覆盖不到图标结构。
  if (fsBtn) {
    const label = fsBtn.querySelector('span');
    if (label) label.textContent = active ? t('live_fs_exit') : t('live_fullscreen');
    fsBtn.title = active ? t('live_fs_exit') : t('live_fullscreen');
    fsBtn.setAttribute('aria-pressed', active ? 'true' : 'false');
  }
  if (fsExitBtn) {
    const label = fsExitBtn.querySelector('span');
    if (label) label.textContent = t('live_fs_exit');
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
  // 状态在渲染与点击之间变化时同样守卫，不发必失败的截屏指令。
  if (liveShotBlockedByCapture()) { syncLiveControls(); return; }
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
// 触控/三键/输入走同一设备指令通道，天然可控制。另一端切换模式时本页跟随；
// 任一端主动停止=真停，mode 空广播到全部浏览器，本页必须同步停播放/按钮回
// 未开启（userLeftShare 只挡自动接管、不挡同步停）。本页主动停止后
// userLeftShare 置位，不再自动接管同一路采集（否则关不掉），全停广播清位。
function joinShare() {
  api('/api/device/op', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ op: 'capture_join', deviceId: playingDeviceId || currentDeviceId(), args: { viewerId } }),
  }).catch(() => {}); // 续租失败静默不打断播放，下轮再续
}
// 观看者租约续租：播放中每 15 秒 capture_join（服务端 TTL 45 秒），只登记/
// 续租不重启采集、不刷日志。切设备后 playingDeviceId 已清/与当前设备不符，
// 不给旧设备续租、也不误登记新设备；本页已主动停止（userLeftShare）不续。
function renewShareLeases() {
  if (state.livePlaying && !userLeftShare && playingDeviceId && playingDeviceId === currentDeviceId()) {
    joinShare();
    // 音频观看者租约同样 15 秒续租（joinOnly 不拉起）：不续租 45 秒
    // 后观看者过期，录音停时会误判无监听停麦克风；另一端真停时
    // 续租回 started=false，本页同步停本地音频（A 停 B 必停）。
    if (isAudioOn()) void renewSharedAudio(playingDeviceId).then(ok => { if (!ok) syncLiveControls(); });
  }
}
setInterval(renewShareLeases, 15000);
// 标签页冻结回前台：WS 探活重连由 createSocket 统一处理（重连后
// 服务端快照同步开停），这里立即续观看者/音频租约（冻结期间租约
// 可能已过期被清，采集还在跑则重新登记，采集已停则续租失败同步
// 停本地音频、快照同步停画面，不留残留观看者），并要关键帧恢复
// 冻结期间断掉的参考链，跟随冻结期间另一端开的音频。
onWake(() => {
  renewShareLeases();
  if (state.livePlaying && !state.shotMode) {
    // 冻结期间丢帧参考链已断、解码器可能 closed/进终态：
    // 重置解码器+清终态+强制等关键帧，再持续催帧到成功出帧。
    recoverAfterWake();
    burstKeyframes(2000);
  }
  followSharedAudio();
});

// 无出帧看门狗分层判定：先分清「没收到帧」与「收到帧但没解出」。
// 静止画面软编不出 IDR 时帧仍在到（delta 被重同步丢弃），此时拆
// 解码器只会强制等 IDR、再拆 RTC 形成自激重连回路（真机约 17~47
// 秒一轮，WS 中继同样丢帧证明不在传输）——收帧在增长只催关键帧，
// 不拆解码器/RTC。只有收帧也停滞（死 RTC/冻结恢复/设备停产）才
// 一级重置解码器、二级全重建通道。触发时打诊断日志写明原因与
// 收/出帧计数，定层不靠猜。看屏 JPEG 不走解码不触发；页面隐藏
// 不计时（冻结本身不出帧，回前台 onWake 已恢复）。
let noFrameSince = 0, noFrameShown = -1, noFrameStage = 0;
let noFrameRecv = -1, recvGrowingAt = 0;
setInterval(() => {
  if (!state.livePlaying || state.shotMode || document.hidden) { noFrameSince = 0; noFrameStage = 0; return; }
  const now = Date.now();
  if (state.liveFrames !== noFrameRecv) { noFrameRecv = state.liveFrames; recvGrowingAt = now; }
  if (state.liveShown !== noFrameShown) { noFrameShown = state.liveShown; noFrameSince = now; noFrameStage = 0; return; }
  if (!noFrameSince) { noFrameSince = now; return; }
  const idle = now - noFrameSince;
  if (idle < 6000) return;
  // 近 6 秒仍有帧到达：传输活着，是编码器不出 IDR/参考链断裂，
  // 只节流催关键帧等设备逼帧，绝不拆解码器/RTC。
  if (now - recvGrowingAt < 6000) {
    if (noFrameStage === 0) {
      noFrameStage = 1;
      diagEvent('[画面] 收帧增长但无出帧（收=' + state.liveFrames + ' 出=' + state.liveShown + '），只催关键帧不重建');
    }
    burstKeyframes(2000);
    return;
  }
  if (noFrameStage < 2) {
    noFrameStage = 2;
    diagEvent('[画面] 收帧停滞且无出帧（收=' + state.liveFrames + ' 出=' + state.liveShown + '），重置解码器催帧');
    recoverAfterWake();
    burstKeyframes(2000);
    noFrameSince = now;
  } else if (idle >= 12000) {
    noFrameStage = 3;
    noFrameSince = now;
    diagEvent('[画面] 收帧停滞持续无出帧，重建传输通道');
    closeRtc();
    recoverAfterWake();
    renewShareLeases();
    if (rtcWanted()) { try { rtc?.start(); } catch (_) {} }
    else switchToWs();
    burstKeyframes(2000);
  }
}, 1000);

// 音频自动接管：另一端开音频（或 B 打开时 A 已开）本页跟随开并同步来源；
// 另一端停音频在 onCaptureShare 同步关。接管请求在途切设备/共享已停时
// isCurrent 校验作废旧收尾。失败靠后续 capture_share 广播重试（audio.js
// 内有重试节流），本页刚真停的同一路不重接管。
function followSharedAudio() {
  // 服务端录音独占音频（无人监听）不自动播放录音的麦克风；有人
  // 监听（audioViewers>0）才跟随，录音中停监听后观看者归零同步停。
  if (sharedServerRecording && sharedAudioViewers === 0) return;
  if (!sharedAudioOn || !state.livePlaying || userLeftShare || (suppressedAudioGen && sharedAudioGen === suppressedAudioGen)) return;
  if (isAudioOn()) { applySharedAudioSource(sharedAudioSource); return; }
  if (audioLeftShare(sharedAudioGen)) { suppressedAudioGen = sharedAudioGen; return; }
  const seq = captureSeq;
  const devId = currentDeviceId();
  void adoptSharedAudio(sharedAudioSource, () =>
    seq === captureSeq && devId === currentDeviceId() && sharedAudioOn && state.livePlaying && sharedAudioGen !== suppressedAudioGen, sharedAudioGen)
    .then(ok => { if (ok && seq === captureSeq) syncLiveControls(); });
}
function adoptSharedCapture(mode) {
  if (mode !== 'shot' && !hasLiveDecoder()) { $('#liveInfo').textContent = t('live_unsupported'); return; }
  // mode: screen / shot / virtual
  const same = (mode === 'screen' && state.livePlaying && !state.shotMode && !state.virtualMode) ||
    (mode === 'shot' && state.shotMode) || (mode === 'virtual' && state.virtualMode);
  if (same) { if (mode !== 'shot' && !liveDecodeSupported()) { recoverAfterWake(); burstKeyframes(2000); } return; }
  if (userLeftShare || state.virtualStarting || state.virtualStopping) return;
  if (Date.now() - captureStartingAt < 3000 && state.livePlaying) return; // 本页刚启动，等自己结果
  captureSeq++; // 接管新一路采集：此前停止/启动的旧收尾作废
  state.shotMode = mode === 'shot';
  state.virtualMode = mode === 'virtual';
  state.livePlaying = true;
  state.liveFrames = 0; state.liveShown = 0;
  playingDeviceId = currentDeviceId();
  state.capture = mode === 'shot' ? (state.capture !== 'none' && state.capture !== 'screen' && state.capture !== 'virtual' ? state.capture : 'a11y') : mode;
  resetScreen(); // 接管重开清解码终态/旧解码器后重新判定
  window.__waitingFirstFrame = true;
  els.img.hidden = true; els.canvas.hidden = true;
  showStagePlaceholder(mode);
  $('#liveInfo').textContent = t(mode === 'shot' ? 'live_shot_hint' : mode === 'virtual' ? 'live_virtual_hint' : 'live_connecting');
  if (mode === 'shot') {
    switchToWs(D('xport_detail_shot_ws'));
  } else if (sharedWs()) {
    switchToWs(); // 多人共享立即 WS 分发，强制 RTC/P2P 策略也不例外
  } else if (rtcWanted()) {
    try { rtc?.start(); } catch (_) {}
    setTransport('idle', D(transportMode === 'p2p' ? 'xport_detail_p2p_wait_direct'
      : transportMode === 'rtc' ? 'xport_detail_rtc_negotiating' : 'xport_detail_negotiating'));
  } else {
    switchToWs();
  }
  renderCapture(); renderShotToggle(); renderVirtualToggle();
  updateLiveToggle(mode === 'screen');
  setVolumeEnabled(true);
  startFpsTimer();
  syncLiveControls();
  joinShare();
  burstKeyframes(2000);
  scheduleNoFramesTimer();
  try { ctx.sendRaw('keyframe'); } catch (_) {}
  followSharedAudio(); // B 打开接管画面时 A 已开音频：跟随开启并同步来源
}
function syncSharedStopped(force = false) {
  userLeftShare = false; // 全停后清位，下一路采集可重新接管；此标记从不挡同步停
  lastShareAudio = false;
  if (!state.livePlaying && !state.shotMode && !state.virtualMode) {
    sharedAudioOn = false; sharedAudioSource = ''; suppressedAudioGen = 0;
    sharedServerRecording = false; sharedAudioViewers = 0;
    if (isAudioOn()) resetAudioLocal();
    if (!els.canvas.hidden || !els.img.hidden) teardownSurface(); // 未播放也清残留旧画面
    return;
  }
  // 本页启动请求在途时 mode 空可能是启动前旧快照，且启动落地会再广播新模式；
  // 除此之外 capture_share 的 mode 空是真停广播，立即同步，不被启动宽限挡住。
  // state 帧路径（force=false）保留宽限，防设备旧帧误判刚启动的采集已停。
  if (state.virtualStarting || captureStartInFlight) return;
  if (!force && Date.now() - captureStartingAt < 3000) return;
  sharedAudioOn = false; sharedAudioSource = ''; suppressedAudioGen = 0;
  sharedServerRecording = false; sharedAudioViewers = 0;
  captureSeq++; // 同步全停是终态：在途启停的旧收尾不得再覆盖
  state.livePlaying = false; state.shotMode = false; state.virtualMode = false;
  state.capture = 'none'; playingDeviceId = '';
  closeRtc();
  if (isAudioOn()) resetAudioLocal();
  teardownSurface();
  $('#liveInfo').textContent = '';
  setVolumeEnabled(false); setTransport('idle', '');
  renderCapture(); renderShotToggle(); renderVirtualToggle();
  updateLiveToggle(false); syncLiveControls();
}
function onCaptureShare(m) {
  const before = sharedLiveBrowsers;
  sharedLiveBrowsers = Math.max(1, m.liveBrowsers || 1);
  if (m.mode && state.livePlaying && !state.shotMode) {
    if (sharedWs() && (before <= 1 || (rtc && rtc.isReady()) || state.transport === 'rtc')) {
      // 第二个浏览器进来：设备 RTC 单会话，立即切 WS 分发两边都有画面。
      // 强制 RTC/仅 P2P 策略同样切，WS 帧在 onMessage 按共享放行不丢。
      switchToWs();
    } else if (!sharedWs() && before > 1) {
      restoreUserTransport(); // 回单人恢复用户策略（auto/rtc/p2p 重协商，ws 保持）
    }
  }
  // 音频开/来源/停同步。来源字段兼容 audioSource/actualSource/source，
  // 后端未带时接管响应 actualSource 同步（见 audio.js adoptSharedAudio）。
  const audioOnShare = m.audio === true || !!(m.audio && typeof m.audio === 'object' && m.audio.active);
  const audioOffShare = m.audio === false || !!(m.audio && typeof m.audio === 'object' && !m.audio.active);
  const src = m.audioSource || m.actualSource || m.source ||
    (m.audio && typeof m.audio === 'object' ? (m.audio.source || m.audio.actualSource) : '') || '';
  if (m.audioGen) { sharedAudioGen = m.audioGen; noteSharedAudioGen(m.audioGen); if (suppressedAudioGen && sharedAudioGen !== suppressedAudioGen) suppressedAudioGen = 0; }
  sharedServerRecording = m.serverRecording === true;
  if (typeof m.audioViewers === 'number') sharedAudioViewers = m.audioViewers;
  // 录音独占音频（serverRecording 且无人监听）：不自动播放；本页
  // 正在听时观看者归零=另一端录音中停了监听，同步停本地音频，
  // 录音本身继续。有人新点监听加入后观看者>0，再跟随开启。
  const recordingOnly = sharedServerRecording && audioOnShare && sharedAudioViewers === 0;
  if (recordingOnly) {
    lastShareAudio = false;
    sharedAudioOn = false;
    if (src) sharedAudioSource = src;
    if (isAudioOn()) { resetAudioLocal(); syncLiveControls(); }
  } else if (audioOnShare) {
    lastShareAudio = true;
    sharedAudioOn = true;
    if (src) sharedAudioSource = src;
    if (isAudioOn()) applySharedAudioSource(sharedAudioSource);
  } else if (audioOffShare) {
    // 另一端停音频后 audio=false，本页本地音频按钮/播放同步回未开启。
    // 本页刚开音频时在途的旧广播 audio=false 不能误停：上一帧已确认
    // audio=true，或开启已超过宽限，才认这次 false；被忽略的 false
    // 保留待下轮广播确认，共享音频状态也不清。
    if (isAudioOn() && !lastShareAudio && Date.now() - audioOnSince() <= 3000) {
      lastShareAudio = true;
    } else {
      lastShareAudio = false;
      sharedAudioOn = false; sharedAudioSource = ''; suppressedAudioGen = 0;
      if (isAudioOn()) { resetAudioLocal(); syncLiveControls(); }
    }
  }
  if (m.mode) adoptSharedCapture(m.mode);
  else syncSharedStopped(true);
  // 已在播放时另一端开音频，或接管后共享音频已开：跟随开启。
  // adoptSharedCapture 内已调用一次，这里覆盖已播放/同模式的广播。
  if (audioOnShare && !recordingOnly) followSharedAudio();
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
    // 实时视频：单人强制 RTC / 仅 P2P 时不接受 WS 视频帧，避免“选了 RTC
    // 实际还在走 WS”的假象。两个例外必须接收：看屏模式设备端截屏 JPEG
    // 只走 WS；多人共享强制 WS 分发（设备 RTC 单会话），此时丢 WS 帧
    // 画面会直接黑屏，用户策略回单人后由 restoreUserTransport 恢复。
    if (!state.shotMode && !sharedWs() && (transportMode === 'rtc' || transportMode === 'p2p')) return;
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
    // shot 后端上报为 adb/wireless_adb/a11y/projection。启动宽限内不拿旧帧误判。
    const shareMode = state.capture === 'virtual' ? 'virtual'
      : state.capture === 'screen' ? 'screen'
      : (state.capture === 'adb' || state.capture === 'wireless_adb' || state.capture === 'a11y' || state.capture === 'projection') ? 'shot' : '';
    if (shareMode) { adoptSharedCapture(shareMode); followSharedAudio(); }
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
  // 切设备先 beacon 离开旧设备：服务端只清本人观看者，仍有其他观看者
  // 不误停；本页是最后一个观看者则立即停旧设备采集（播放释放）。
  beaconCaptureLeave(playingDeviceId);
  // 切设备只本地停播放/清状态，不发 stop：停止是真停，会误停旧设备上其他
  // 浏览器正在看的采集。
  // 代次递增作废旧设备在途启停/接管收尾，旧收尾不得覆盖新设备状态；
  // 新设备已有采集/音频由 capture_share 快照接管同步（画面+音频）。
  captureSeq++;
  teardownSurface();
  resetAudioLocal();
  lastShareAudio = false;
  sharedAudioOn = false; sharedAudioSource = ''; suppressedAudioGen = 0;
  sharedServerRecording = false; sharedAudioViewers = 0;
  playingDeviceId = '';
  resetDiag();
  sharedLiveBrowsers = 1; userLeftShare = false;
  state.sdk = 0; state.accessibilityOn = false; state.capture = 'none';
  state.virtualMode = false; state.virtualStarting = false; state.virtualStopping = false; state.shotMode = false; state.livePlaying = false;
  // 切设备重置 caps：旧设备 caps=ws 的强制仅 WS 不带到新设备；但服务端
  // RTC 全局开关不随设备重置——此前这里无条件放开全部选项，RTC 关闭时
  // 切设备后又能选 rtc。统一走 renderTransportGate：服务端关仍禁用，
  // 服务端开则恢复用户偏好，新设备 caps 到达后再按设备能力收紧。
  deviceCaps = null;
  renderTransportGate();
  renderCapture();
  renderVirtualToggle();
  closeRtc();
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
  renderStagePlaceholder();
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
// 退出登录不是主动点停止：不发 stop 真停其他浏览器的采集，靠租约过期兜底。
{
  const lb = document.getElementById('logoutBtn');
  if (lb) lb.onclick = async () => {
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
    if (sharedWs()) {
      // 多人共享强制 WS：协商在途时第二个浏览器进来也不再建 PC。
      const e = new Error('多人共享走 WS 分发');
      e.rtcDisabled = true;
      throw e;
    }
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
    if (sharedWs()) return; // 多人已切 WS，旧 RTC 路径回调不改徽标/不判失败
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
      closeRtc();
      return;
    }
    if (state.transport === 'rtc') setTransport('rtc', D('xport_path_' + path));
  },
  onState: (up, reason) => {
    if (sharedWs() && state.livePlaying && !state.shotMode) {
      // 多人共享：RTC 就绪竞态也不接管画面，立即切 WS；RTC 失败也不报
      // 失败徽标，WS 分发照常播放（强制 RTC/P2P 策略同理）。
      if (up) switchToWs();
      else setTransport('ws', D('xport_detail_manual_ws'));
      return;
    }
    if (up) {
      const wasReady = rtcWasReady;
      rtcWasReady = true;
      setTransport('rtc', D('xport_detail_rtc_connecting'));
      diagEvent('[WebRTC] DataChannel 已接管视频');
      // WS→RTC 切换参考链可能有缺口：已有画面时 noteResync 跳
      // delta 等 RTC 关键帧；首开无帧不 resync。催帧走 RTC ctl。
      if (!wasReady && state.livePlaying && !state.shotMode && state.liveFrames > 0) {
        onResync();
        burstKeyframes(2000);
      }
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

// 切页/关标签/刷新 beacon 离开：服务端只清本人观看者，仍有其他观看者
// 采集继续；全部浏览器离开实时画面则立即停采集，切回须手动重新开启，
// 不再还在播放。崩溃/冻结无 beacon 时靠 WS 断开宽限兜底+租约过期。
function beaconCaptureLeave(deviceId) {
  const target = deviceId || playingDeviceId || currentDeviceId();
  if (!state.livePlaying || !target) return;
  try {
    navigator.sendBeacon('/api/device/op', new Blob([JSON.stringify({
      op: 'capture_leave', deviceId: target, args: { viewerId },
    })], { type: 'application/json' }));
  } catch (_) {}
}
window.addEventListener('pagehide', () => beaconCaptureLeave());

ws = createSocket({
  page: 'live',
  onOpen(c) {
    state.online = true;
    renderStatus();
    logServerRtcHealth();
    // 重连后重新拉起设备采集；必须等采集就绪后再协商 RTC，避免设备端 close/start 并发。
    // 看屏/虚拟屏时 livePlaying 也为 true，但不能误发 screen_start 把设备切成屏幕采集：
    // 看屏设备端循环未停、帧随新 WS 继续到；虚拟屏只需重协商 RTC。
    if (state.livePlaying && sharedWs()) {
      joinShare(); // 共享中重连只登记观看者，不重启采集打断另一端
      if (!state.shotMode) switchToWs(); // 重连后仍多人：保持 WS 分发并要关键帧
      else setTransport('ws', D('xport_detail_shot_ws'));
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
    closeRtc();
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
})();
