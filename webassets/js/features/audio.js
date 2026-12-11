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
  if (reason === 'no_projection') return src === 'internal' ? '内置声音需先开启“实时画面/屏幕共享”' : '未拿到屏幕共享投影';
  if (reason === 'no_record_audio') return '请先在设备上授予「麦克风/录音」权限后重试';
  if (reason === 'sdk_too_low') return '系统版本过低（内置声音需 Android 10+）';
  if (reason === 'record_init_failed') return '采集初始化失败（检查麦克风权限/设备是否支持）';
  if (reason === 'record_not_initialized') return '采集器初始化未就绪';
  if (reason === 'record_start_failed') return '采集启动失败（可能无麦克风权限）';
  if (reason === 'device offline') return '设备离线';
  return reason ? ('开启失败：' + reason) : '开启失败';
}

async function audioStart() {
  if (!ctx.state.livePlaying) { audioOn = false; setAudioUI(); setAudioHint('请先开启“实时画面”再开启声音'); return; }
  const source = ($('#audioSource') && $('#audioSource').value) || 'internal';
  setAudioHint('');
  try {
    const r = await api('/api/audio/start', { method: 'POST', body: JSON.stringify({ source }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { audioOn = false; setAudioUI(); setAudioHint(j.reason || ('HTTP ' + r.status)); return; }
    if (j.started) { audioOn = true; setAudioHint(''); }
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

export function onAudioFrame(data) {
  if (!audioOn || !data || !data.pcm) return;
  const c = ensureAudio();
  if (!c) return;
  let bytes;
  try {
    const bin = atob(data.pcm);
    bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  } catch (_) { return; }
  const pcm = new Int16Array(bytes.buffer, 0, Math.floor(bytes.length / 2));
  playPcm(pcm, data.sr || 44100);
}
