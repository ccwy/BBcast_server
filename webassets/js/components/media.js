// 通用媒体查看器：图片 <img> / 视频 <video controls>，相册、相机、文件管理共用。
// 不依赖 Bootstrap JS，自带遮罩层与键盘关闭。

let overlay = null;
let keyHandler = null;
let closeCallback = null;

// 根据文件名推断媒体类型；返回 'video' | 'image' | ''
export function mediaKind(name) {
  const ext = String(name || '').split('.').pop().toLowerCase();
  if (['mp4', 'webm', 'mkv', 'mov', '3gp', 'm4v', 'ts'].includes(ext)) return 'video';
  if (['jpg', 'jpeg', 'png', 'gif', 'webp', 'bmp', 'heic', 'heif'].includes(ext)) return 'image';
  return '';
}

export function openMedia(src, kind, name, onClose, onNoPicture) {
  closeMedia();
  closeCallback = typeof onClose === 'function' ? onClose : null;
  const mask = document.createElement('div');
  mask.className = 'bb-media-overlay';
  const box = document.createElement('div');
  box.className = 'bb-media-box';
  const head = document.createElement('div');
  head.className = 'bb-media-head';
  const title = document.createElement('span');
  title.className = 'text-truncate';
  title.textContent = name || '';
  const close = document.createElement('button');
  close.type = 'button';
  close.className = 'btn btn-sm btn-outline-secondary';
  close.textContent = '×';
  close.onclick = e => { e.stopPropagation(); closeMedia(); };
  head.append(title, close);

  const body = document.createElement('div');
  body.className = 'bb-media-body';
  if (kind === 'video') {
    const v = document.createElement('video');
    v.src = src;
    v.controls = true;
    v.autoplay = true;
    v.playsInline = true;
    // 有声音没画面 = 浏览器解不了视频轨编码（如 HEVC）：明确提示，不静默黑屏
    v.addEventListener('loadedmetadata', () => {
      if (v.videoWidth === 0 && typeof onNoPicture === 'function') onNoPicture();
    });
    v.addEventListener('error', () => {
      if (typeof onNoPicture === 'function') onNoPicture();
    }, true);
    body.appendChild(v);
  } else {
    const img = document.createElement('img');
    img.src = src;
    img.alt = name || '';
    body.appendChild(img);
  }
  box.append(head, body);
  mask.appendChild(box);
  mask.onclick = e => { if (e.target === mask) closeMedia(); };
  document.body.appendChild(mask);
  overlay = mask;
  keyHandler = e => { if (e.key === 'Escape') closeMedia(); };
  document.addEventListener('keydown', keyHandler);
}

export function closeMedia() {
  const cb = closeCallback;
  closeCallback = null;
  if (cb) { try { cb(); } catch (_) {} }
  if (keyHandler) {
    document.removeEventListener('keydown', keyHandler);
    keyHandler = null;
  }
  if (overlay && overlay.parentNode) overlay.parentNode.removeChild(overlay);
  overlay = null;
}
