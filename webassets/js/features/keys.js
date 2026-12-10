// 安卓三键：返回 / 主页 / 最近任务
import { currentDeviceId } from '../core/devices.js';
import { t } from '../core/i18n.js';
import { permOk } from './diag.js';

export function setupKeys(ctx) {
  document.querySelectorAll('#navBtns [data-key]').forEach(b => {
    b.onclick = () => {
      if (!currentDeviceId()) { alert(t('need_device')); return; }
      // 导航键在设备端依赖无障碍服务注入
      if (permOk('accessibility') === false) { alert(t('live_need_a11y')); return; }
      ctx.send(JSON.stringify({ type: 'key', key: b.dataset.key }));
      b.classList.add('active');
      setTimeout(() => b.classList.remove('active'), 150);
    };
  });
}
