// 安卓三键：返回 / 主页 / 最近任务
import { deviceNoticeKey } from '../core/devices.js';
import { t } from '../core/i18n.js';
import { permOk } from './diag.js';

export function setupKeys(ctx) {
  document.querySelectorAll('.bb-nav-key').forEach(b => {
    b.onclick = () => {
      const notice = deviceNoticeKey();
      if (notice) { const info = document.getElementById('liveInfo'); if (info) info.textContent = t(notice); return; }
      // 导航键优先走 ADB；只有无障碍和 ADB 都不可用时才拦截
      const a11y = permOk('accessibility');
      const adb = permOk('adb');
      if (a11y === false && adb !== true) { const info = document.getElementById('liveInfo'); if (info) info.textContent = t('live_need_a11y'); return; }
      ctx.send(JSON.stringify({ type: 'key', key: b.dataset.key }));
      b.classList.add('active');
      setTimeout(() => b.classList.remove('active'), 150);
    };
  });
}
