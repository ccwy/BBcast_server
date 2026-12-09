// 相机页：远程触发设备拍照，展示并允许下载当前照片
import { $ } from '../core/dom.js';
import { postData, imageUrl } from '../core/remote.js';
import { initI18n, t } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('camera');

const msg = s => { const el = $('#camMsg'); if (el) el.textContent = s; };

async function shoot() {
  const btn = $('#camShot');
  btn.disabled = true;
  msg(t('camera_capturing'));
  try {
    const d = await postData('/api/camera/photo', {});
    if (!d.image) throw new Error(t('need_perm'));
    const img = $('#camImg');
    img.src = imageUrl(d.image);
    img.classList.remove('d-none');
    $('#camEmpty').classList.add('d-none');
    const a = $('#camSave');
    a.href = img.src;
    a.download = 'camera-' + Date.now() + '.jpg';
    a.classList.remove('d-none');
    msg(t('camera_ok'));
  } catch (e) {
    msg(t('action_fail', e.message));
  } finally {
    btn.disabled = false;
  }
}

$('#camShot').onclick = shoot;

await initI18n();
