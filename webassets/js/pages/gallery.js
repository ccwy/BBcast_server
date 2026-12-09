// 相册页：列出设备图片并按缩略图预览（缩略图在设备端缩放，避免大图回传）
import { $ } from '../core/dom.js';
import { getData, imageUrl } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('gallery');

let items = [];
let seq = 0;

function setThumb(it) {
  const box = it._box;
  if (!box || !it.thumb) return;
  box.className = 'rounded-top bg-body-tertiary overflow-hidden';
  box.style.height = '150px';
  box.textContent = '';
  const img = document.createElement('img');
  img.className = 'w-100 h-100 object-fit-cover';
  img.style.objectFit = 'cover';
  img.src = imageUrl(it.thumb, 'image/jpeg');
  box.appendChild(img);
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
    card.className = 'card h-100';
    card.style.cursor = 'pointer';
    card.title = it.name || '';
    const box = document.createElement('div');
    box.className = 'd-flex align-items-center justify-content-center small text-secondary p-2 text-truncate';
    box.style.height = '150px';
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
        const d = await getData('/api/gallery/thumb', { id: it.id });
        if (d.image) {
          it.thumb = d.image;
          setThumb(it);
        }
      } catch (_) { /* 单张失败不影响其它图片 */ }
    }
  };
  await Promise.all([worker(), worker(), worker()]);
}

async function preview(it) {
  try {
    if (!it.thumb) {
      const d = await getData('/api/gallery/thumb', { id: it.id, max: 1024 });
      it.thumb = d.image;
      setThumb(it);
    }
    if (!it.thumb) return;
    const img = $('#galImg');
    img.src = imageUrl(it.thumb, 'image/jpeg');
    $('#galPreview').classList.remove('d-none');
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
    $('#galCount').textContent = t('gallery_count', items.length);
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
