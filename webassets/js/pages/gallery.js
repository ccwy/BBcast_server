// 相册页：展示设备相册里的图片与视频；图片用缩略图查看，视频按需抓取到服务端后用通用播放器播放。
import { $ } from '../core/dom.js';
import { getData, postData, imageUrl } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { openMedia } from '../components/media.js';

mountNav('gallery');

let items = [];
let seq = 0;

function fmtDur(ms) {
  if (!ms) return '';
  const s = Math.round(ms / 1000);
  return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
}

function setThumb(it) {
  const box = it._box;
  if (!box || !it.thumb) return;
  box.textContent = '';
  const img = document.createElement('img');
  img.className = 'w-100 h-100';
  img.style.objectFit = 'cover';
  img.src = imageUrl(it.thumb, 'image/jpeg');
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
  $('#galEmpty').classList.toggle('d-none', items.length > 0);
  for (const it of items) {
    const col = document.createElement('div');
    col.className = 'col-6 col-md-4 col-lg-3 col-xl-2';
    const card = document.createElement('div');
    card.className = 'cam-media-tile';
    card.title = it.name || '';
    const box = document.createElement('div');
    box.className = 'd-flex align-items-center justify-content-center small text-secondary p-2 text-truncate w-100 h-100';
    box.textContent = it.name || '';
    card.appendChild(box);
    card.onclick = () => preview(it);
    col.appendChild(card);
    it._box = box;
    if (it.thumb) setThumb(it);
    grid.appendChild(col);
  }
  loadThumbs(items.filter(x => !x.thumb));
}

async function loadThumbs(list) {
  let i = 0;
  const worker = async () => {
    while (i < list.length) {
      const it = list[i++];
      try {
        const d = await getData('/api/gallery/thumb', { id: it.id, video: it.type === 'video' ? 1 : '' });
        if (d.image) {
          it.thumb = d.image;
          setThumb(it);
        }
      } catch (_) { /* 单张失败不影响其它媒体 */ }
    }
  };
  await Promise.all([worker(), worker(), worker()]);
}

async function preview(it) {
  $('#galMsg').textContent = '';
  try {
    if (it.type === 'video') {
      $('#galMsg').textContent = t('gallery_fetching');
      const d = await postData('/api/gallery/fetch', { id: it.id, video: true });
      $('#galMsg').textContent = '';
      if (!d || !d.id) throw new Error(t('need_perm'));
      openMedia('/api/media/file/' + encodeURIComponent(d.id), 'video', it.name);
      return;
    }
    let b64 = it.thumb;
    if (!b64) {
      const d = await getData('/api/gallery/thumb', { id: it.id, max: 1024 });
      b64 = d.image;
      it.thumb = b64;
      setThumb(it);
    }
    if (!b64) throw new Error(t('need_perm'));
    openMedia(imageUrl(b64, 'image/jpeg'), 'image', it.name);
  } catch (e) {
    $('#galMsg').textContent = t('action_fail', e.message);
  }
}

async function load() {
  const my = ++seq;
  $('#galMsg').textContent = '';
  try {
    const d = await getData('/api/gallery', { limit: $('#galLimit').value });
    if (my !== seq) return;
    items = d.items || [];
    render();
    const photos = items.filter(x => x.type !== 'video').length;
    $('#galCount').textContent = t('gallery_count', items.length) + (items.length ? ' · ' + photos + ' / ' + (items.length - photos) : '');
  } catch (e) {
    if (my !== seq) return;
    items = [];
    render();
    $('#galCount').textContent = '';
    $('#galMsg').textContent = t('load_fail', e.message);
  }
}

$('#galRefresh').onclick = load;
$('#galLimit').onchange = load;
onLangChange(() => render());

await initI18n();
await load();
