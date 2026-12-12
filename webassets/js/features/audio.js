// 音频：内置 / 麦克风（服务端控制 + WebAudio 播放）
import { $ } from '../core/dom.js';
import { api } from '../core/auth.js';
import { currentDeviceId } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';

let ctx = null;
let audioOn = false, audioCtx = null, audioNext = 0;

export const isAudioOn = () => audioOn;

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
  if (reason === 'no_projection') return '该来源需先开启“实时画面/屏幕共享”';
  if (reason === 'no_shell') return '系统内录(Shell)需先授权 ADB 调试';
  if (reason === 'internal_unavailable_sdk' || reason === 'shell_unsupported_sdk') return '该系统版本不支持内录（屏幕共享内录需 Android 10+，Shell 内录需 Android 11+），仅可使用麦克风';
  if (reason === 'internal_unavailable') return '内录不可用（检查 ADB 授权/屏幕共享状态），未自动切换麦克风';
  if (reason === 'shell_legacy_no_permission') return '该机型未给 shell 内录权限（低版本系统无可靠内录，可改用麦克风）';
  if (reason === 'shell_no_permission' || reason === 'shell_policy_register_failed') return 'Shell 内录权限不足（该机型可能未给 shell 录音/路由权限，可改用自动或麦克风）';
  if (reason === 'shell_engine_not_started' || reason === 'shell_handshake_failed' || reason === 'shell_exec_failed' || reason === 'shell_start_failed') return 'Shell 内录引擎启动失败（详情见设备诊断日志，可改用麦克风）';
  if (reason && reason.startsWith('shell_')) return 'Shell 内录启动失败（' + reason + '，可改用自动或麦克风）';
  if (reason === 'no_record_audio') return '请先在设备上授予「麦克风/录音」权限后重试';
  if (reason === 'sdk_too_low') return '系统版本过低（屏幕共享内录需 Android 10+）';
  if (reason === 'record_init_failed') return '采集初始化失败（检查权限/设备是否支持）';
  if (reason === 'record_not_initialized') return '采集器初始化未就绪';
  if (reason === 'record_start_failed') return '采集启动失败（可能无麦克风权限）';
  if (reason === 'device offline') return '设备离线';
  return reason ? ('开启失败：' + reason) : '开启失败';
}

async function audioStart() {
  if (!ctx.state.livePlaying) { audioOn = false; setAudioUI(); setAudioHint('请先开启“实时画面”再开启声音'); return; }
  const source = ($('#audioSource') && $('#audioSource').value) || 'auto';
  setAudioHint('');
  try {
    const r = await api('/api/audio/start', { method: 'POST', body: JSON.stringify({ source }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { audioOn = false; setAudioUI(); setAudioHint(j.reason || ('HTTP ' + r.status)); return; }
    if (j.started) {
      audioOn = true;
      // 按实际生效来源提示：屏蔽外放模式下设备本机不出声。
      if (j.actualSource === 'shell-output' || j.actualSource === 'shell-playback-mute') setAudioHint('内录中，已屏蔽设备外放');
      else setAudioHint('');
    }
    else { audioOn = false; setAudioHint(audioReasonText(source, j.reason || '')); }
    setAudioUI();
  } catch (e) { audioOn = false; setAudioUI(); setAudioHint('网络错误'); }
}

export async function audioStop() {
  try { await api('/api/audio/stop', { method: 'POST' }); } catch (_) {}
  audioOn = false;
  setAudioUI();
  setAudioHint('');
}

export function setupAudio(c) {
  ctx = c;
  const b = $('#audioToggle'), s = $('#audioSource');
  if (b) b.onclick = () => {
    if (!currentDeviceId()) { alert(t('need_device')); return; }
    if (!audioOn) { ensureAudio(); audioStart(); } else { audioStop(); }
  };
  if (s) s.onchange = () => { if (audioOn) { audioStop(); setTimeout(audioStart, 300); } };
  setAudioUI();
  onLangChange(setAudioUI);
}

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
  if (audioNext < now + 0.05 || audioNext > now + 0.35) audioNext = now + 0.05;
  try { src.start(audioNext); } catch (_) {}
  audioNext += buf.duration;
}

/** RTC audio DataChannel：8 字节头（sr/seq）+ PCM16LE，不经过 base64。 */
export function onAudioRtc(bytes, sampleRate) {
  if (!audioOn || !bytes || bytes.byteLength < 2) return;
  const pcm = new Int16Array(bytes.buffer, bytes.byteOffset, Math.floor(bytes.byteLength / 2));
  playPcm(pcm, sampleRate);
}

/** WSS 二进制音频帧：[0]=3 [1]=flags [2..5]=sampleRate uint32 LE [6..]=PCM16LE。 */
export function onAudioBinary(u8) {
  if (!audioOn || !u8 || u8.byteLength < 8 || u8[0] !== 3) return;
  const dv = new DataView(u8.buffer, u8.byteOffset, u8.byteLength);
  const sr = dv.getUint32(2, true);
  if (sr < 8000 || sr > 48000) return;
  const payload = u8.subarray(6);
  if (!payload.byteLength || payload.byteLength % 2) return;
  // subarray 的 byteOffset 可能不是 2 的倍数，复制一份再按 Int16 解析，避免对齐异常。
  const pcm = new Int16Array(payload.slice().buffer, 0, payload.byteLength / 2);
  playPcm(pcm, sr);
}
