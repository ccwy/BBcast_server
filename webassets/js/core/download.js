// 媒体下载共用：服务端→浏览器流式读计数 + OPFS 落盘，实时速度自适应显示。
// 原生 <a> 下载页面拿不到进度/速度，相机、相册、录音、文件管理统一走这里。
import { api } from './auth.js';
import { fmtSize, fmtSpeed, fmtDuration, createSpeedTracker } from './dom.js';
import { t } from './i18n.js';

// phase: device-server / server-browser（与文件管理页同一组阶段文案）。
const PHASE_KEYS = {
  'device-server': 'files_phase_device_server',
  'server-browser': 'files_phase_server_browser',
};

// 下载进度一行：下载: 文件名 · 阶段 · 已下/总量 · 百分比 · 实时速度 · 剩余时间。
export function downloadProgressText(name, loaded, total, speed, phase, labelKey) {
  const parts = [t(labelKey || 'download') + ': ' + (name || '')];
  if (phase && PHASE_KEYS[phase]) parts.push(t(PHASE_KEYS[phase]));
  if (total > 0) {
    parts.push(fmtSize(loaded) + ' / ' + fmtSize(total));
    parts.push(Math.min(100, loaded / total * 100).toFixed(0) + '%');
  } else {
    parts.push(fmtSize(loaded));
  }
  if (speed > 0) {
    parts.push(fmtSpeed(speed));
    if (total > loaded) parts.push(t('files_eta', fmtDuration((total - loaded) / speed)));
  }
  return parts.join(' · ');
}

// 下载落盘 sink：优先 OPFS 流式写，避免大文件整份进内存；不支持时退 Blob 分片。
// 写入按 4MB 批量合并，避免逐分片 OPFS 异步写的固定开销串行限速。
export async function createDownloadSink(id) {
  let opfs = null;
  try {
    if (navigator.storage && navigator.storage.getDirectory) {
      const root = await navigator.storage.getDirectory();
      const handle = await root.getFileHandle('bbcast-dl-' + id, { create: true });
      const writable = await handle.createWritable();
      opfs = { root, handle, writable, name: 'bbcast-dl-' + id };
    }
  } catch (_) { opfs = null; }
  const parts = [];
  let pending = [];
  let pendingBytes = 0;
  let flushing = Promise.resolve();
  let flushError = null;
  const flush = () => {
    if (!pending.length) return flushing;
    const batch = pending;
    pending = [];
    pendingBytes = 0;
    flushing = flushing.then(async () => {
      if (opfs) await opfs.writable.write(new Blob(batch));
      else parts.push(...batch);
    }).catch(e => { flushError = flushError || e; });
    return flushing;
  };
  return {
    // 同步入队；攒够 4MB 触发后台 flush，返回当前 flush 链。
    push(data) {
      pending.push(data);
      pendingBytes += data.byteLength;
      if (pendingBytes >= 4 * 1024 * 1024) flush();
      return flushing;
    },
    async write(data) {
      // await 语义：reader 读一块写一块，天然背压。
      this.push(data);
      if (pendingBytes === 0) await flushing;
      if (flushError) throw flushError;
    },
    get error() { return flushError; },
    async save(name) {
      flush();
      await flushing;
      if (flushError) throw flushError;
      let blob;
      if (opfs) {
        await opfs.writable.close();
        blob = await opfs.handle.getFile();
      } else {
        blob = new Blob(parts);
      }
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = name;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => {
        URL.revokeObjectURL(url);
        if (opfs) opfs.root.removeEntry(opfs.name).catch(() => {});
      }, 120000);
    },
    async abort() {
      pending = [];
      pendingBytes = 0;
      parts.length = 0;
      if (!opfs) return;
      try { await opfs.writable.abort(); } catch (_) {}
      try { await opfs.root.removeEntry(opfs.name); } catch (_) {}
      opfs = null;
    },
  };
}

// iOS 14 无 fetch 流式 body、Blob.arrayBuffer 亦 14.5+：整包 blob +
// FileReader 回退读字节（进度只能完成时报，不假装流式）。
export function blobBytes(blob) {
  return new Promise((resolve, reject) => {
    const fr = new FileReader();
    fr.onload = () => resolve(new Uint8Array(fr.result));
    fr.onerror = () => reject(fr.error || new Error('FileReader failed'));
    fr.readAsArrayBuffer(blob);
  });
}
export const hasStreamBody = r => !!(r.body && r.body.getReader);

// 流式下载并保存：onProgress(loaded, total, speed) 约每 200ms 回调，
// 返回 { size, avg }（平均速度字节/秒）。失败抛错且清理 sink，不留半成品。
export async function streamDownload(url, name, onProgress, totalHint) {
  const started = performance.now();
  const sink = await createDownloadSink(Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10));
  try {
    const r = await api(url);
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const total = Number(r.headers.get('Content-Length')) || totalHint || 0;
    if (!hasStreamBody(r)) {
      if (onProgress) onProgress(0, total, 0);
      const bytes = await blobBytes(await r.blob());
      await sink.write(bytes);
      if (onProgress) onProgress(bytes.byteLength, total || bytes.byteLength, 0);
      await sink.save(name || 'media');
      const avg = bytes.byteLength / Math.max(0.001, (performance.now() - started) / 1000);
      return { size: total || bytes.byteLength, avg };
    }
    const reader = r.body.getReader();
    const tracker = createSpeedTracker();
    let received = 0;
    let lastUi = 0;
    if (onProgress) onProgress(0, total, 0);
    // 停滞时 reader.read() 不返回、没有新分片回调：定时以同一累计值采样，
    // 让滑动窗口速度自然衰减到 0，不冻结在停滞前的数值。
    const stallTimer = onProgress ? setInterval(() => {
      onProgress(received, total, tracker.sample(received));
    }, 500) : null;
    try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      await sink.write(value);
      received += value.byteLength;
      const speed = tracker.sample(received);
      const now = performance.now();
      if (onProgress && (now - lastUi >= 200 || received >= total)) {
        lastUi = now;
        onProgress(received, total, speed);
      }
    }
    } finally { if (stallTimer) clearInterval(stallTimer); }
    await sink.save(name || 'media');
    const size = total || received;
    const avg = size / Math.max(0.001, (performance.now() - started) / 1000);
    return { size, avg };
  } catch (e) {
    await sink.abort();
    throw e;
  }
}
