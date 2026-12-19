// 安卓三键：返回 / 主页 / 最近任务
import { deviceNoticeKey } from '../core/devices.js';
import { t } from '../core/i18n.js';
import { permOk, accessibilityReady } from './diag.js';

export function setupKeys(ctx) {
  document.querySelectorAll('.bb-nav-key').forEach(b => {
    b.onclick = () => {
      const notice = deviceNoticeKey();
      if (notice) { const info = document.getElementById('liveInfo'); if (info) info.textContent = t(notice); return; }
      // 导航键走已绑定无障碍或 ADB；两者都没确认可用（含未上报、宽限/
      // 恢复中实例未绑）时拦截，与 syncLiveControls 禁用条件一致（兜底）。
      // 虚拟屏 BACK/RECENTS 只走 ADB，HOME 拉虚拟桌面不需权限。
      const virtual = !!(ctx.state && ctx.state.virtualMode);
      const adb = permOk('adb');
      const allowed = virtual && b.dataset.key !== 'HOME' ? adb === true
        : (accessibilityReady() === true || adb === true);
      if (!allowed) {
        const info = document.getElementById('liveInfo');
        if (info) info.textContent = t(virtual && b.dataset.key !== 'HOME' ? 'live_need_adb' : 'live_need_a11y');
        return;
      }
      ctx.send(JSON.stringify({ type: 'key', key: b.dataset.key }));
      b.classList.add('active');
      setTimeout(() => b.classList.remove('active'), 150);
    };
  });
}
