// 安装软件页：APK 上传队列/安装记录 + WS state（pushes）
import { initI18n, i18nReady } from '../core/i18n.js';
import { onDeviceChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initPush, applyPushState, resetPushes } from '../features/push.js';
import { initSoftware } from '../features/software.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;

mountNav('install');
initPush();
initSoftware();

const sock = createSocket({
  page: 'install',
  onMessage(m) { if (m && m.type === 'state') applyPushState(m); },
});

onDeviceChange(() => { resetPushes(); sock.close(); });

  await initI18n();
})();
