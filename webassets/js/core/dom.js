// 纯 DOM / 格式化工具
import { t } from './i18n.js';

export const $ = s => document.querySelector(s);
export const $$ = s => Array.from(document.querySelectorAll(s));

export function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

export function fmtTime(ts) {
  if (!ts) return '-';
  const d = new Date(ts), now = new Date();
  const pad = n => String(n).padStart(2, '0');
  const days = Math.floor((new Date(now.toDateString()) - new Date(d.toDateString())) / 86400000);
  if (days === 0) return pad(d.getHours()) + ':' + pad(d.getMinutes());
  if (days === 1) return t('yesterday');
  return pad(d.getMonth() + 1) + '-' + pad(d.getDate());
}

// 完整日期时间：设备“最后在线”、安装记录等需要明确到哪一天，不能只显示 HH:mm。
// 使用浏览器本地时区，格式固定为 YYYY-MM-DD HH:mm。
export function fmtDateTime(ts) {
  if (!ts) return '-';
  const d = new Date(ts);
  if (isNaN(d.getTime())) return '-';
  const pad = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate()) +
    ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
}

export function fmtSize(n) {
  n = n || 0;
  if (n >= 1073741824) return (n / 1073741824).toFixed(2) + 'GB';
  if (n >= 1048576) return (n / 1048576).toFixed(1) + 'MB';
  if (n >= 1024) return (n / 1024).toFixed(0) + 'KB';
  return Math.round(n) + 'B';
}

// 实际速度（字节/秒）：文件上传下载与实时画面帧率旁共用，KB/s 起步自适应，
// 不用 Mbps 速率。0 显示「0 KB/s」，不足 1KB 显示一位小数。
export function fmtSpeed(bytesPerSec) {
  const n = Math.max(0, bytesPerSec || 0);
  if (n >= 1073741824) return (n / 1073741824).toFixed(2) + ' GB/s';
  if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB/s';
  if (n === 0) return '0 KB/s';
  const kb = n / 1024;
  return (kb < 10 ? kb.toFixed(1) : kb.toFixed(0)) + ' KB/s';
}

// 剩余时间 mm:ss（超过 1 小时 hh:mm:ss）。
export function fmtDuration(sec) {
  if (!isFinite(sec) || sec < 0) return '--:--';
  sec = Math.ceil(sec);
  const pad = n => String(n).padStart(2, '0');
  const h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  return h > 0 ? h + ':' + pad(m) + ':' + pad(s) : pad(m) + ':' + pad(s);
}

// 滑动窗口速度计：喂累计字节数，返回窗口内平均字节/秒。
// 累计值回退（换阶段）自动重置，不算出负速度或假峰值。
export function createSpeedTracker(windowMs = 3000) {
  let samples = [];
  return {
    reset() { samples = []; },
    sample(bytes) {
      const now = performance.now();
      const last = samples[samples.length - 1];
      if (last && bytes < last.bytes) samples = [];
      samples.push({ t: now, bytes });
      while (samples.length > 2 && now - samples[0].t > windowMs) samples.shift();
      return this.speed();
    },
    speed() {
      if (samples.length < 2) return 0;
      const first = samples[0], last = samples[samples.length - 1];
      const dt = (last.t - first.t) / 1000;
      if (dt < 0.2) return 0;
      return Math.max(0, (last.bytes - first.bytes) / dt);
    },
  };
}

