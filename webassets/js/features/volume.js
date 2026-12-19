// 设备音量滑块：首帧立即发送 + 120ms 合并 + 在途请求合并（保序不堆积）
import { $ } from '../core/dom.js';
import { api } from '../core/auth.js';
import { currentDeviceId } from '../core/devices.js';

let volTimer = null, volSendAt = 0, volInFlight = false, volQueued = null, volPendingUntil = 0;

// 自绘滑杆的蓝色填充比例（accent-color 在 iOS 14 无效，靠 CSS 变量画填充段）
function paintVolume(s) {
  const min = parseFloat(s.min) || 0, max = parseFloat(s.max) || 100;
  const pct = max > min ? Math.min(100, Math.max(0, (parseFloat(s.value) - min) / (max - min) * 100)) : 0;
  s.style.setProperty('--bb-vol-pct', pct + '%');
}

export function initVolumeUI() {
  const s = document.getElementById('volumeSlider');
  const lab = document.getElementById('volumeVal');
  if (!s) return;
  paintVolume(s);
  s.addEventListener('input', () => {
    paintVolume(s);
    const v = parseInt(s.value, 10);
    if (lab) lab.textContent = s.value;
    if (Date.now() - volSendAt > 120 && !volInFlight) { sendVolume(v); return; }
    volQueued = v;
    clearTimeout(volTimer);
    volTimer = setTimeout(() => {
      volTimer = null;
      const q = volQueued;
      volQueued = null;
      if (q != null) sendVolume(q);
    }, 120);
  });
}

export function setVolumeEnabled(on) {
  const s = $('#volumeSlider');
  if (s) s.disabled = !on;
}

export function setVolumeFromState(v) {
  const s = document.getElementById('volumeSlider');
  const lab = document.getElementById('volumeVal');
  if (!s || volInFlight || Date.now() < volPendingUntil) return;
  if (typeof v === 'number' && !isNaN(v)) { s.value = v; paintVolume(s); if (lab) lab.textContent = v; }
}

async function sendVolume(percent) {
  if (!currentDeviceId()) return;
  // 已有请求在途时只记录最新值，等它返回再发，避免并发 POST 乱序覆盖
  if (volInFlight) { volQueued = percent; return; }
  volInFlight = true;
  volSendAt = Date.now();
  // 发出后 1.5s 内忽略设备状态帧带回的旧音量（变化签名 2 秒内上报），防止滑块被在途旧值弹回
  volPendingUntil = Date.now() + 1500;
  try {
    await api('/api/device/op', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ op: 'volume_set', args: { percent: percent } }) });
  } catch (_) {
    /* 失败静默，设备端会把失败原因写进自己的诊断日志 */
  } finally {
    volInFlight = false;
    const q = volQueued;
    volQueued = null;
    if (q != null) {
      if (Date.now() - volSendAt > 120) {
        sendVolume(q);
      } else {
        volQueued = q;
        clearTimeout(volTimer);
        volTimer = setTimeout(() => {
          volTimer = null;
          const q2 = volQueued;
          volQueued = null;
          if (q2 != null) sendVolume(q2);
        }, 120);
      }
    }
  }
}
