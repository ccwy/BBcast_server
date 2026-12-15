// 安卓三键：返回 / 主页 / 最近任务
import { deviceNoticeKey } from '../core/devices.js';
import { t } from '../core/i18n.js';
import { permOk } from './diag.js';

export function setupKeys(ctx) {
  document.querySelectorAll('.bb-nav-key').forEach(b => {
    b.onclick = () => {
      const notice = deviceNoticeKey();
      if (notice) { const info = document.getElementById('liveInfo'); if (info) info.textContent = t(notice); return; }
      // 导航键走无障碍或 ADB；两者都没确认可用（含未上报）时拦截，
      // 与 syncLiveControls 的禁用条件一致（禁用按钮本就点不了，这里兜底）
      if (permOk('accessibility') !== true && permOk('adb') !== true) { const info = document.getElementById('liveInfo'); if (info) info.textContent = t('live_need_a11y'); return; }
      ctx.send(JSON.stringify({ type: 'key', key: b.dataset.key }));
      b.classList.add('active');
      setTimeout(() => b.classList.remove('active'), 150);
    };
  });
}
