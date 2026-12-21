// 音频：内置 / 麦克风（服务端控制 + WebAudio 播放）
import { $ } from '../core/dom.js';
import { api } from '../core/auth.js';
import { deviceNoticeKey } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';
import { createAacDecoder } from './aac.js';
import { resumeAudioContext, bindAudioUnlock, connectPlaybackSource } from './audiounlock.js';

let ctx = null;
let audioOn = false, audioCtx = null, audioNext = 0, audioOnAt = 0;
// 音频操作代次：切设备 resetAudioLocal / 新一轮启停递增。停止或接管请求
// 在途时切了设备，旧请求收尾不得把新设备已接管的音频状态/UI 覆盖掉。
let audioEpoch = 0;
// 本页主动停音频时刻：停是真停（全部浏览器同步停），但接管竞态下另一端
// 刚发出的 join 可能把音频又拉起来并广播 audio=true；短宽限内本页不自动
// 重接管自己刚停掉的同一路，宽限后另一端再开则正常跟随。
let audioLeftAt = 0;
let currentAudioGen = 0;
let stoppedAudioGen = 0;
let sharedJoinInFlight = false;
let sharedJoinRetryAt = 0;
let audioSharedAdopted = false; // 本页音频是共享接管的：来源跟随另一端（含 AAC 推断 mic）
let audioSourceManual = false; // 用户在本页手动选过来源：默认来源逻辑不再覆盖
export const isAudioSourceManual = () => audioSourceManual;

export const isAudioOn = () => audioOn;
// 本页音频开启时刻：live 页据此区分 capture_share 旧广播与另一端真停音频。
export const audioOnSince = () => audioOnAt;
// 本页是否刚主动停音频（3 秒宽限内）：live 页据此不重接管竞态复活的同一路。
export const audioLeftShare = (gen) => gen ? gen === stoppedAudioGen : (audioLeftAt > 0 && Date.now() - audioLeftAt < 3000);
export const noteSharedAudioGen = (gen) => { if (gen) currentAudioGen = gen; };

// B 接管 A 已开启的音频时本页无用户手势，AudioContext 被自动播放
// 策略挂起、帧被丢弃，表现为 B 无声而 A 正常。挂起时明确提示点击
// 恢复，不假装声音已开；首次手势同步解锁后恢复原提示。
let audioClickHintShown = false;
let hintBeforeClick = '';
function syncAudioPlaybackHint() {
  if (audioOn && audioCtx && audioCtx.state !== 'running') {
    // 被打断（suspended/interrupted）先自动复用同一上下文 resume
    // （节流见 audiounlock.js），恢复不了才提示点击，不静默。
    resumeAudioContext(audioCtx, false);
    if (!audioClickHintShown) {
      const h = $('#audioHint');
      hintBeforeClick = h ? h.textContent : '';
      setAudioHint(t('audio_click_hint'));
      audioClickHintShown = true;
    }
    return;
  }
  if (audioClickHintShown) {
    audioClickHintShown = false;
    if (audioOn) setAudioHint(hintBeforeClick);
    hintBeforeClick = '';
  }
}

function ensureAudio(fromGesture) {
  if (!audioCtx) {
    const AC = window.AudioContext || window.webkitAudioContext;
    if (AC) {
      audioCtx = new AC();
      audioCtx.onstatechange = () => syncAudioPlaybackHint();
    }
  }
  resumeAudioContext(audioCtx, fromGesture);
  return audioCtx;
}

function setAudioUI() {
  const b = $('#audioToggle');
  if (!b) return;
  b.textContent = audioOn ? t('audio_on') : t('audio_off');
  b.classList.toggle('btn-outline-success', audioOn);
  b.classList.toggle('btn-outline-secondary', !audioOn);
  window.__audioOn = audioOn;
}

function setAudioHint(msg) { const h = $('#audioHint'); if (h) h.textContent = msg || ''; }

function audioReasonText(src, reason) {
  if (reason === 'no_projection' || reason === 'projection_fgs_unavailable') return t('audio_err_no_projection');
  if (reason === 'no_shell') return t('audio_err_no_shell');
  if (reason === 'internal_unavailable_sdk' || reason === 'shell_unsupported_sdk') return t('audio_err_sdk');
  if (reason === 'internal_unavailable') return t('audio_err_unavailable');
  if (reason === 'shell_legacy_no_permission') return t('audio_err_legacy_perm');
  if (reason === 'shell_no_permission' || reason === 'shell_policy_register_failed') return t('audio_err_shell_perm');
  if (reason === 'shell_engine_not_started' || reason === 'shell_handshake_failed' || reason === 'shell_exec_failed' || reason === 'shell_start_failed') return t('audio_err_shell_start', reason);
  if (reason && reason.startsWith('shell_')) return t('audio_err_shell_start', reason);
  if (reason === 'no_record_audio') return t('rec_perm_tip');
  if (reason === 'mic_silent') return t('audio_err_mic_silent');
  if (reason === 'sdk_too_low') return t('audio_err_sdk_low');
  if (reason === 'record_init_failed') return t('audio_err_init');
  if (reason === 'record_not_initialized') return t('audio_err_not_ready');
  if (reason === 'record_start_failed') return t('audio_err_start');
  if (reason === 'device offline') return t('err_device_offline');
  return reason ? t('audio_err_start_fail', reason) : t('audio_err_start_fail_plain');
}

// 设备实际来源 -> 下拉值：shell-output 是整机输出内录，对应显式 output；
// shell-playback-mute 是屏蔽外放的 shell 内录，对应 shell-mute；其余
// shell-* 对应 shell。已是下拉值原样返回，认不出返回 ''（不覆盖用户选择）。
export function audioSourceSelectValue(source) {
  const v = String(source || '').trim();
  if (['auto', 'shell', 'shell-mute', 'output', 'internal', 'mic'].includes(v)) return v;
  if (v === 'shell-output') return 'output';
  if (v === 'shell-playback-mute') return 'shell-mute';
  if (v.startsWith('shell')) return 'shell';
  return '';
}

// 跟随另一端音频来源：只改下拉与屏蔽外放提示，不触发 onchange 的重启逻辑。
export function applySharedAudioSource(source) {
  const v = audioSourceSelectValue(source);
  if (v) {
    const sel = $('#audioSource');
    if (sel && sel.value !== v) sel.value = v;
  }
  if (audioOn && source) {
    setAudioHint(source === 'shell-output' || source === 'shell-playback-mute' ? t('audio_muted_hint') : '');
  }
  return v;
}

async function audioStart() {
  if (!ctx.state.livePlaying) { audioOn = false; setAudioUI(); setAudioHint(t('audio_need_live')); return; }
  audioLeftAt = 0; stoppedAudioGen = 0;
  audioSharedAdopted = false;
  const epoch = ++audioEpoch;
  const source = ($('#audioSource') && $('#audioSource').value) || 'auto';
  setAudioHint('');
  try {
    const r = await api('/api/audio/start', { method: 'POST', body: JSON.stringify({ source, aac: source === 'mic', purpose: 'live', viewerId: window.__bbcastViewerId || '' }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (epoch !== audioEpoch) return; // 在途切设备/已停：旧收尾不覆盖新状态
    if (!r.ok) { audioOn = false; setAudioUI(); setAudioHint(audioReasonText(source, j.reason || ('HTTP ' + r.status))); return; }
    if (j.started) {
      currentAudioGen = j.audioGen || currentAudioGen;
      audioOn = true; audioOnAt = Date.now();
      // 按实际生效来源提示：屏蔽外放模式下设备本机不出声。
      // 本页主动开启不改下拉（auto 保持 auto，不被实际来源覆盖偏好）。
      if (j.actualSource === 'shell-output' || j.actualSource === 'shell-playback-mute') setAudioHint(t('audio_muted_hint'));
      else setAudioHint('');
      syncAudioPlaybackHint(); // 仍被挂起则改提示点击恢复，不假装声音已开
    }
    else { audioOn = false; setAudioHint(audioReasonText(source, j.reason || '')); }
    setAudioUI();
  } catch (e) { if (epoch === audioEpoch) { audioOn = false; setAudioUI(); setAudioHint(t('net_error')); } }
}

/**
 * 多浏览器共享自动接管：另一端已开音频，本页打开/播放中跟随开启。
 * 走 /api/audio/start 的 viewer join：音频已在采时服务端只登记观看者、
 * 不重启设备采集；来源以广播携带值/响应 actualSource 为准同步下拉。
 * isCurrent 由 live 页传入（设备代次+仍在播放+共享仍为开），请求在途
 * 切设备或另一端已停时旧收尾作废，不把新设备音频误开/覆盖。
 */
export async function adoptSharedAudio(source, isCurrent, gen = 0) {
  if (audioOn) { applySharedAudioSource(source); return true; }
  if (!ctx || !ctx.state.livePlaying) return false;
  if (gen && gen === stoppedAudioGen) return false;
  if (gen && stoppedAudioGen && gen !== stoppedAudioGen) { stoppedAudioGen = 0; audioLeftAt = 0; sharedJoinRetryAt = 0; }
  if (!gen && Date.now() - audioLeftAt < 3000) return false;
  if (sharedJoinInFlight || Date.now() < sharedJoinRetryAt) return false;
  const epoch = ++audioEpoch;
  const selectValue = applySharedAudioSource(source) ||
    (($('#audioSource') && $('#audioSource').value) || 'auto');
  sharedJoinInFlight = true;
  try {
    ensureAudio(); // 无手势时可能被自动播放策略挂起，帧先丢弃、首次手势恢复
    const r = await api('/api/audio/start', {
      method: 'POST',
      // joinOnly 接管只加入已在采的音频：另一端已停时服务端回
      // started=false，绝不把已停的同一路复活（新点开启才拉起）。
      body: JSON.stringify({ source: selectValue, aac: selectValue === 'mic', purpose: 'live', joinOnly: true, viewerId: window.__bbcastViewerId || '' }),
      headers: { 'Content-Type': 'application/json' },
    });
    const j = await r.json().catch(() => ({}));
    if (epoch !== audioEpoch || (isCurrent && !isCurrent())) return false;
    if (!r.ok || !j.started) { sharedJoinRetryAt = Date.now() + 10000; return false; }
    currentAudioGen = j.audioGen || gen || currentAudioGen;
    audioOn = true; audioOnAt = Date.now();
    audioSharedAdopted = true;
    applySharedAudioSource(j.actualSource || source);
    setAudioUI();
    syncAudioPlaybackHint(); // B 接管无手势被挂起：提示点击恢复，不假装在播
    return true;
  } catch (_) {
    if (epoch === audioEpoch) sharedJoinRetryAt = Date.now() + 10000;
    return false;
  } finally { sharedJoinInFlight = false; }
}

let audioRenewInFlight = false;
/**
 * 音频观看者租约续租（live 页每 15 秒调用，服务端 TTL 45 秒）：
 * joinOnly 只续租已登记的观看者，不拉起采集。另一端已真停（或录音中
 * 停监听清了全部观看者）时服务端回 started=false，本页同步停本地
 * 音频——A 停 B 必停，不靠广播单通道。网络瞬时失败不误停，下轮再续。
 * deviceId 带播放目标设备，防切设备后误续新设备。
 */
export async function renewSharedAudio(deviceId) {
  if (!audioOn || audioRenewInFlight) return audioOn;
  const epoch = audioEpoch;
  const source = ($('#audioSource') && $('#audioSource').value) || 'auto';
  audioRenewInFlight = true;
  try {
    const r = await api('/api/audio/start', {
      method: 'POST',
      body: JSON.stringify({ source, aac: source === 'mic', purpose: 'live', joinOnly: true, viewerId: window.__bbcastViewerId || '', deviceId: deviceId || '' }),
      headers: { 'Content-Type': 'application/json' },
    });
    const j = await r.json().catch(() => ({}));
    if (epoch !== audioEpoch) return audioOn; // 在途切设备/启停：旧收尾作废
    if (j.audioGen) currentAudioGen = j.audioGen;
    if (r.ok && j.started === false) {
      audioSharedAdopted = false;
      aacDecoder.reset();
      audioOn = false; audioOnAt = 0;
      setAudioUI();
      setAudioHint('');
      return false;
    }
    return audioOn;
  } catch (_) {
    return audioOn;
  } finally { audioRenewInFlight = false; }
}

/** 只复位本地音频状态不发指令：切设备/卸载补发时停止指令已带目标 deviceId 发出，
 *  再调 audioStop 会把 /api/audio/stop 发到会话当前（新）设备。 */
export function resetAudioLocal() {
  audioEpoch++; // 作废在途启停/接管收尾（切设备、同步停、停采集时调用）
  audioSharedAdopted = false;
  aacDecoder.reset();
  audioOn = false; audioOnAt = 0;
  syncAudioPlaybackHint(); // 已停清点击恢复提示标记，不残留
  setAudioUI();
  setAudioHint('');
}

export async function audioStop() {
  const epoch = ++audioEpoch;
  audioLeftAt = Date.now(); stoppedAudioGen = currentAudioGen;
  audioSharedAdopted = false;
  aacDecoder.reset();
  audioOn = false; audioOnAt = 0;
  syncAudioPlaybackHint(); // 已停清点击恢复提示标记，不残留
  setAudioUI();
  setAudioHint('');
  try { await api('/api/audio/stop', { method: 'POST', body: JSON.stringify({ viewerId: window.__bbcastViewerId || '' }), headers: { 'Content-Type': 'application/json' } }); } catch (_) {}
  // 在途切设备后新设备可能已接管音频：旧停止收尾不再写本地状态/UI。
  if (epoch !== audioEpoch) return;
  audioOn = false; audioOnAt = 0;
  setAudioUI();
  setAudioHint('');
}

export function setupAudio(c) {
  ctx = c;
  const b = $('#audioToggle'), s = $('#audioSource');
  if (b) b.onclick = () => {
    const notice = deviceNoticeKey();
    if (notice && !audioOn) { setAudioHint(t(notice)); return; }
    if (!audioOn) { ensureAudio(true); audioStart(); } else { audioStop(); }
  };
  if (s) s.onchange = () => { audioSourceManual = true; if (audioOn) { audioStop(); setTimeout(audioStart, 300); } };
  // 自动接管无用户手势时 AudioContext 可能挂起：首次手势恢复播放
  // （含 iOS 认的 touchend/click + 静音缓冲解锁，见 audiounlock.js）。
  bindAudioUnlock(() => audioOn, ensureAudio);
  setAudioUI();
  onLangChange(setAudioUI);
}

function playBuffer(buf) {
  const c = ensureAudio();
  if (!c) return;
  // 自动接管被自动播放策略挂起时丢弃帧等首次手势恢复，避免挂起期间
  // 按冻结的 currentTime 堆积排程、恢复瞬间爆音；同时明确提示点击
  // 恢复，不让 B 以为声音已开却无声。
  if (c.state !== 'running') { syncAudioPlaybackHint(); return; }
  const src = c.createBufferSource();
  src.buffer = buf;
  connectPlaybackSource(c, src); // 移动端增益+限幅，桌面直连（见 audiounlock.js）
  const now = c.currentTime;
  if (audioNext < now + 0.15 || audioNext > now + 0.6) audioNext = now + 0.15;
  try { src.start(audioNext); } catch (_) {}
  audioNext += buf.duration;
}

function playPcm(pcm, sr) {
  const c = ensureAudio();
  if (!c) return;
  const buf = c.createBuffer(1, pcm.length, sr || 44100);
  const ch = buf.getChannelData(0);
  for (let i = 0; i < pcm.length; i++) ch[i] = pcm[i] / 32768;
  playBuffer(buf);
}

const aacDecoder = createAacDecoder(ensureAudio, playBuffer);

/** RTC audio DataChannel 载荷：flags bit0=1 为 AAC 裸帧，否则 PCM16LE。 */
export function onAudioRtc(bytes, sampleRate, flags = 0) {
  if (!audioOn || !bytes || bytes.byteLength < 2) return;
  // AAC 裸帧只有麦克风路径产生（内录恒 PCM）：共享接管且广播未带来源时，
  // 据此把下拉同步到 mic；PCM 不反推（auto/internal/shell 无法区分）。
  if (flags & 1) { if (audioSharedAdopted) applySharedAudioSource('mic'); aacDecoder.push(bytes, sampleRate); return; }
  // RTC 头 9 字节，载荷 byteOffset 为奇数：直接 Int16Array 视图必抛
  // RangeError 被通道 catch 吞掉，内录 PCM 经 RTC 全无声。复制对齐。
  const pcm = new Int16Array(bytes.slice().buffer, 0, Math.floor(bytes.byteLength / 2));
  playPcm(pcm, sampleRate);
}

/** WSS 二进制音频帧：[0]=3 [1]=flags(bit0=AAC) [2..5]=sampleRate uint32 LE [6..]=载荷。 */
export function onAudioBinary(u8) {
  if (!audioOn || !u8 || u8.byteLength < 8 || u8[0] !== 3) return;
  const dv = new DataView(u8.buffer, u8.byteOffset, u8.byteLength);
  const sr = dv.getUint32(2, true);
  if (sr < 8000 || sr > 48000) return;
  const payload = u8.subarray(6);
  if (!payload.byteLength) return;
  if (u8[1] & 1) { if (audioSharedAdopted) applySharedAudioSource('mic'); aacDecoder.push(payload.slice(), sr); return; }
  if (payload.byteLength % 2) return;
  // subarray 的 byteOffset 可能不是 2 的倍数，复制一份再按 Int16 解析，避免对齐异常。
  const pcm = new Int16Array(payload.slice().buffer, 0, payload.byteLength / 2);
  playPcm(pcm, sr);
}
