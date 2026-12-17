// 音频：内置 / 麦克风（服务端控制 + WebAudio 播放）
import { $ } from '../core/dom.js';
import { api } from '../core/auth.js';
import { deviceNoticeKey } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';
import { createAacDecoder } from './aac.js';

let ctx = null;
let audioOn = false, audioCtx = null, audioNext = 0, audioOnAt = 0;

export const isAudioOn = () => audioOn;
// 本页音频开启时刻：live 页据此区分 capture_share 旧广播与另一端真停音频。
export const audioOnSince = () => audioOnAt;

function ensureAudio() {
  if (!audioCtx) { const AC = window.AudioContext || window.webkitAudioContext; if (AC) audioCtx = new AC(); }
  if (audioCtx && audioCtx.state === 'suspended') audioCtx.resume();
  return audioCtx;
}

function setAudioUI() {
  const b = $('#audioToggle');
  if (!b) return;
  b.textContent = audioOn ? t('audio_on') : t('audio_off');
  b.classList.toggle('btn-success', audioOn);
  b.classList.toggle('btn-outline-secondary', !audioOn);
  window.__audioOn = audioOn;
}

function setAudioHint(msg) { const h = $('#audioHint'); if (h) h.textContent = msg || ''; }

function audioReasonText(src, reason) {
  if (reason === 'no_projection') return t('audio_err_no_projection');
  if (reason === 'no_shell') return t('audio_err_no_shell');
  if (reason === 'internal_unavailable_sdk' || reason === 'shell_unsupported_sdk') return t('audio_err_sdk');
  if (reason === 'internal_unavailable') return t('audio_err_unavailable');
  if (reason === 'shell_legacy_no_permission') return t('audio_err_legacy_perm');
  if (reason === 'shell_no_permission' || reason === 'shell_policy_register_failed') return t('audio_err_shell_perm');
  if (reason === 'shell_engine_not_started' || reason === 'shell_handshake_failed' || reason === 'shell_exec_failed' || reason === 'shell_start_failed') return t('audio_err_shell_start', reason);
  if (reason && reason.startsWith('shell_')) return t('audio_err_shell_start', reason);
  if (reason === 'no_record_audio') return t('rec_perm_tip');
  if (reason === 'sdk_too_low') return t('audio_err_sdk_low');
  if (reason === 'record_init_failed') return t('audio_err_init');
  if (reason === 'record_not_initialized') return t('audio_err_not_ready');
  if (reason === 'record_start_failed') return t('audio_err_start');
  if (reason === 'device offline') return t('err_device_offline');
  return reason ? t('audio_err_start_fail', reason) : t('audio_err_start_fail_plain');
}

async function audioStart() {
  if (!ctx.state.livePlaying) { audioOn = false; setAudioUI(); setAudioHint(t('audio_need_live')); return; }
  const source = ($('#audioSource') && $('#audioSource').value) || 'auto';
  setAudioHint('');
  try {
    const r = await api('/api/audio/start', { method: 'POST', body: JSON.stringify({ source, aac: source === 'mic', viewerId: window.__bbcastViewerId || '' }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { audioOn = false; setAudioUI(); setAudioHint(audioReasonText(source, j.reason || ('HTTP ' + r.status))); return; }
    if (j.started) {
      audioOn = true; audioOnAt = Date.now();
      // 按实际生效来源提示：屏蔽外放模式下设备本机不出声。
      if (j.actualSource === 'shell-output' || j.actualSource === 'shell-playback-mute') setAudioHint(t('audio_muted_hint'));
      else setAudioHint('');
    }
    else { audioOn = false; setAudioHint(audioReasonText(source, j.reason || '')); }
    setAudioUI();
  } catch (e) { audioOn = false; setAudioUI(); setAudioHint(t('net_error')); }
}

/** 只复位本地音频状态不发指令：切设备/卸载补发时停止指令已带目标 deviceId 发出，
 *  再调 audioStop 会把 /api/audio/stop 发到会话当前（新）设备。 */
export function resetAudioLocal() {
  aacDecoder.reset();
  audioOn = false; audioOnAt = 0;
  setAudioUI();
  setAudioHint('');
}

export async function audioStop() {
  aacDecoder.reset();
  try { await api('/api/audio/stop', { method: 'POST', body: JSON.stringify({ viewerId: window.__bbcastViewerId || '' }), headers: { 'Content-Type': 'application/json' } }); } catch (_) {}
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
    if (!audioOn) { ensureAudio(); audioStart(); } else { audioStop(); }
  };
  if (s) s.onchange = () => { if (audioOn) { audioStop(); setTimeout(audioStart, 300); } };
  setAudioUI();
  onLangChange(setAudioUI);
}

function playBuffer(buf) {
  const c = ensureAudio();
  if (!c) return;
  const src = c.createBufferSource();
  src.buffer = buf;
  src.connect(c.destination);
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
  if (flags & 1) { aacDecoder.push(bytes, sampleRate); return; }
  const pcm = new Int16Array(bytes.buffer, bytes.byteOffset, Math.floor(bytes.byteLength / 2));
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
  if (u8[1] & 1) { aacDecoder.push(payload.slice(), sr); return; }
  if (payload.byteLength % 2) return;
  // subarray 的 byteOffset 可能不是 2 的倍数，复制一份再按 Int16 解析，避免对齐异常。
  const pcm = new Int16Array(payload.slice().buffer, 0, payload.byteLength / 2);
  playPcm(pcm, sr);
}
