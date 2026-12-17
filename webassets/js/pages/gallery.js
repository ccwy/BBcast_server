// 相册页：展示设备相册里的图片与视频；图片用缩略图查看，视频按需抓取到服务端后用通用播放器播放。
import { $, esc, fmtSize, fmtSpeed, createSpeedTracker } from '../core/dom.js';
import { streamDownload, downloadProgressText } from '../core/download.js';
import { getData, postData, friendlyError, permGrantedAny } from '../core/remote.js';
import { deviceOnline, onDevicesChange, currentDeviceId } from '../core/devices.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';


mountNav('gallery');

let items = [];
let galQuery = '';
const galSelected = new Set();
const galKey = x => x.type + ':' + x.id;
const galRows = () => galQuery ? items.filter(x => (x.name||'').toLowerCase().includes(galQuery)) : items;
let permState = null;
const usable = () => deviceOnline() && permState === true;
function syncGalBatch() { const rows = galRows(); syncSelectAll($('#galSelectAll'), rows.length, rows.filter(x=>galSelected.has(galKey(x))).length); syncBatchBtn($('#galBatchDel'), galSelected.size); if (!usable()) { $('#galSelectAll').disabled = true; $('#galBatchDel').disabled = true; } }
let permBusy = false;
async function refreshPerm() {
  if (permBusy) return; permBusy = true;
  try {
    const g = await permGrantedAny(['photos', 'storage']);
    if (g !== null && g !== permState) { const was = permState; permState = g; render(); if (was === false && g) load(); }
  } finally { permBusy = false; }
}
let lastDeviceId = currentDeviceId(), lastOnline = null;
onDevicesChange(() => {
  const id = currentDeviceId(), online = deviceOnline();
  const idChanged = id !== lastDeviceId, cameOnline = lastOnline === false && online, onlineChanged = lastOnline !== null && online !== lastOnline;
  lastDeviceId = id; lastOnline = online;
  if (idChanged) { permState = null; render(); load(); }
  else if (cameOnline) load();
  else if (onlineChanged) render();
  else syncGalBatch();
  refreshPerm();
});
let seq = 0;

// 相册预览文件在服务端是临时文件（media/tmp/）：预览完成主动删，服务端另有定时清理兜底
function deleteTemp(id) {
  if (!id) return;
  fetch('/api/media/delete', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ id }), keepalive: true,
  }).catch(() => {});
}
function cleanupThumbs() {
  for (const it of items) {
    if (it.thumbId) { deleteTemp(it.thumbId); it.thumbId = ''; it.thumbUrl = ''; }
  }
}
window.addEventListener('pagehide', cleanupThumbs);

function fmtDur(ms) {
  if (!ms) return '';
  const s = Math.round(ms / 1000);
  return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
}

function setThumb(it) {
  const box = it._box;
  if (!box || !it.thumbUrl) return;
  box.textContent = '';
  const img = document.createElement('img');
  img.className = 'w-100 h-100';
  img.style.objectFit = 'cover';
  img.src = it.thumbUrl;
  box.appendChild(img);
  if (it.type === 'video') {
    const badge = document.createElement('span');
    badge.className = 'badge text-bg-dark cam-badge';
    badge.textContent = '▶ ' + (fmtDur(it.duration) || t('gallery_video'));
    box.appendChild(badge);
  }
}

function render() {
  const grid = $('#galGrid');
  if (!grid) return;
  grid.replaceChildren();
  const rows = galRows();
  $('#galEmpty').classList.toggle('d-none', rows.length > 0);
  rows.forEach((it, idx) => {
    const col = document.createElement('div');
    col.className = 'col-6 col-md-4 col-lg-3 col-xl-2';
    const card = document.createElement('div');
    card.className = 'cam-media-tile';
    card.title = it.name || '';
    const box = document.createElement('div');
    box.className = 'd-flex align-items-center justify-content-center small text-secondary p-2 text-truncate w-100 h-100';
    box.textContent = it.name || '';
    card.appendChild(box);
    const acts = document.createElement('div');
    acts.className = 'cam-acts';
    const dl = document.createElement('button');
    dl.className = 'btn btn-sm btn-dark';
    dl.textContent = t('download');
    dl.disabled = !usable();
    dl.onclick = e => { e.stopPropagation(); downloadItem(it); };
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-danger';
    del.textContent = t('act_delete');
    del.disabled = !usable();
    del.onclick = e => { e.stopPropagation(); deleteItem(it); };
    acts.append(dl, del);
    card.appendChild(acts);
    const chk = makeCheck(galSelected.has(galKey(it)), on => { on ? galSelected.add(galKey(it)) : galSelected.delete(galKey(it)); syncGalBatch(); }, !usable());
    chk.classList.add('bb-check');
    card.appendChild(chk);
    const no = document.createElement('span');
    no.className = 'badge text-bg-dark bb-no';
    no.textContent = String(idx + 1);
    card.appendChild(no);
    card.style.cursor = usable() ? 'pointer' : 'default';
    card.onclick = () => { if (usable()) preview(it); };
    col.appendChild(card);
    it._box = box;
    if (it.thumbUrl) setThumb(it);
    grid.appendChild(col);
  });
  syncGalBatch();
  loadThumbs(rows.filter(x => !x.thumbUrl));
}

async function loadThumbs(list) {
  let i = 0;
  const worker = async () => {
    while (i < list.length) {
      const it = list[i++];
      try {
        const d = await getData('/api/gallery/thumb', { id: it.id, video: it.type === 'video' ? 1 : '', volume: it.volume || '' });
        if (d.id) {
          it.thumbId = d.id;
          it.thumbUrl = '/api/media/file/' + encodeURIComponent(d.id);
          setThumb(it);
        }
      } catch (_) { /* 单张失败不影响其它媒体 */ }
    }
  };
  await Promise.all([worker(), worker(), worker()]);
}

// 预览器用开源 GLightbox（MIT，本地 vendoring 不走 CDN）：图片+视频一体。
// 图片预览抓原文件（PNG 截图等浏览器原生解码），不再依赖设备端缩略图码，
// 设备端解码失败曾误报“文件不存在”；网格缩略图仍走 thumb。
function openLightbox(src, kind, name, onClose, onNoPicture) {
  const lb = window.GLightbox({
    elements: [{ href: src, type: kind, title: esc(name || '') }], // GLightbox 以 innerHTML 渲染 title，设备文件名必须转义
    autoplayVideos: true,
    loop: false,
    // 默认 videosWidth 960px 大屏上窗口偏小；按视口宽放大，高度超限时库的
    // resize 会按比例收窄。图片高度与底部文件名区在 app.css 里控制。
    videosWidth: '92vw',
    // GLightbox 视频默认从 cdn.plyr.io 加载 Plyr，会被 CSP 'self' 拦截；
    // Plyr 本地 vendoring（webassets/lib/plyr.*），图标与 blank 视频也指本地，不放宽 CSP。
    plyr: {
      css: '/web/lib/plyr.css',
      js: '/web/lib/plyr.js',
      // ratio 必须显式 null：GLightbox 默认配置 ratio:'16:9' 会深合并保留，
      // 竖屏视频被塞进 92vw 的横框里、画面只占中间一小条（移动端尤甚）。
      // null 时 Plyr 按视频原始宽高比，库 resize 也改按播放器实际尺寸算比例，
      // 竖屏按视口宽放大、超高再按比例收窄。
      config: { ratio: null, iconUrl: '/web/lib/plyr.svg', blankVideo: '/web/lib/plyr-blank.mp4' },
    },
  });
  lb.on('close', () => { if (onClose) onClose(); lb.destroy(); });
  lb.open();
  if (kind === 'video' && onNoPicture) {
    // 有声音没画面 = 浏览器解不了视频轨编码（如 HEVC）：明确提示，不静默黑屏
    setTimeout(() => {
      const v = document.querySelector('.gslide video');
      if (!v) return;
      // 元数据到后原始宽高比才定：重跑库 resize，超高竖屏按高度预算收窄，
      // 否则打开时按默认尺寸算的宽度会让长竖屏溢出视口上下。
      const check = () => { lb.resize(); if (v.videoWidth === 0) onNoPicture(); };
      if (v.readyState >= 1) check();
      else v.addEventListener('loadedmetadata', check, { once: true });
      v.addEventListener('error', onNoPicture, { once: true, capture: true });
    }, 300);
  }
}

async function preview(it) {
  $('#galMsg').textContent = '';
  try {
    $('#galMsg').textContent = t('gallery_fetching');
    const d = await postData('/api/gallery/fetch', { id: it.id, video: it.type === 'video', volume: it.volume || '' });
    $('#galMsg').textContent = '';
    if (!d || !d.id) throw new Error(t('need_perm'));
    openLightbox('/api/media/file/' + encodeURIComponent(d.id), it.type === 'video' ? 'video' : 'image', it.name,
      () => deleteTemp(d.id),
      () => { $('#galMsg').textContent = t('gallery_play_fail', d.codec || it.mime || ''); });
  } catch (e) {
    $('#galMsg').textContent = friendlyError(e);
  }
}

// 下载串行化：设备→服务端段进度按当前设备最新租约任务读，并行会串进度。
let galDlQueue = Promise.resolve();
function downloadItem(it) {
  const run = galDlQueue.then(() => downloadItemNow(it), () => downloadItemNow(it));
  galDlQueue = run.catch(() => {});
  return run;
}

async function downloadItemNow(it) {
  const name = it.name || 'media';
  const total = it.size || 0;
  const setMsg = text => { $('#galMsg').textContent = text; };
  setMsg(t('gallery_downloading'));
  let tempId = '';
  try {
    // 第一段 设备→服务端：异步抓取 + 轮询已接收字节，实时显示速度，
    // 大视频不再阻塞请求被反代超时断回 504。
    const fetchId = Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
    await postData('/api/gallery/fetch', { id: it.id, video: it.type === 'video', volume: it.volume || '', fetchId });
    const tracker = createSpeedTracker();
    let d = null;
    for (;;) {
      await new Promise(r => setTimeout(r, 500));
      let prog;
      try {
        prog = await getData('/api/files/transfer/progress', { kind: 'fetch', op: 'gallery_fetch', id: fetchId });
      } catch (_) { continue; }
      if (prog.active) {
        const received = Math.min(prog.received || 0, total || prog.received || 0);
        setMsg(downloadProgressText(name, received, total, tracker.sample(received), 'device-server'));
      }
      if (prog.state === 'done') { d = prog.result; break; }
      if (prog.state === 'error') throw new Error(prog.reason || 'device error');
    }
    if (!d || !d.id) throw new Error(t('need_perm'));
    tempId = d.id;
    // 第二段 服务端→浏览器：流式读计数，实时显示速度，读完即删临时文件。
    const { size, avg } = await streamDownload(
      '/api/media/file/' + encodeURIComponent(d.id) + '?download=1', it.name || d.name || 'media',
      (loaded, legTotal, speed) => setMsg(downloadProgressText(name, loaded, legTotal, speed, 'server-browser')),
      total);
    setMsg(t('download') + ': ' + name + ' · ' + fmtSize(size) + ' · ' + fmtSpeed(avg));
  } catch (e) {
    setMsg(friendlyError(e));
  } finally {
    if (tempId) deleteTemp(tempId);
  }
}

async function deleteItem(it) {
  if (!confirm(t('gallery_delete_confirm'))) return;
  $('#galMsg').textContent = t('loading');
  try {
    await postData('/api/gallery/delete', { id: it.id, video: it.type === 'video', volume: it.volume || '' });
    items = items.filter(x => x !== it);
    render();
    const photos = items.filter(x => x.type !== 'video').length;
    $('#galCount').textContent = t('gallery_count', items.length) + (items.length ? ' · ' + photos + ' / ' + (items.length - photos) : '');
    $('#galMsg').textContent = t('gallery_deleted');
  } catch (e) {
    $('#galMsg').textContent = friendlyError(e);
  }
}

async function load() {
  cleanupThumbs();
  const my = ++seq;
  $('#galMsg').textContent = '';
  try {
    const d = await getData('/api/gallery', { limit: $('#galLimit').value });
    if (my !== seq) return;
    items = d.items || [];
    galSelected.clear();
    render();
    const photos = items.filter(x => x.type !== 'video').length;
    $('#galCount').textContent = t('gallery_count', items.length) + (items.length ? ' · ' + photos + ' / ' + (items.length - photos) : '');
  } catch (e) {
    if (my !== seq) return;
    items = [];
    render();
    $('#galCount').textContent = '';
    const f = friendlyError(e); if (f === t('gallery_perm_tip')) { permState = false; render(); }
    $('#galMsg').textContent = f;
  }
}

$('#galRefresh').onclick = load;
bindEnterSearch($('#galSearch'), v => { galQuery = v.toLowerCase(); render(); });
$('#galSelectAll').onchange = e => { galRows().forEach(x => e.target.checked ? galSelected.add(galKey(x)) : galSelected.delete(galKey(x))); render(); };
$('#galBatchDel').onclick = async () => {
  const sel = items.filter(x => galSelected.has(galKey(x)));
  const r = await batchDelete(sel, it => postData('/api/gallery/delete', { id: it.id, video: it.type === 'video', volume: it.volume || '' }));
  if (!r) return;
  galSelected.clear();
  await load();
  $('#galMsg').textContent = batchResultText(r);
};
['input','change'].forEach(ev => $('#galLimit').addEventListener(ev, load));
onLangChange(() => render());

await initI18n();
refreshPerm();
await load();
