// 文件上传页：上传队列/记录 + WS state（pushes）
import { initI18n } from '../core/i18n.js';
import { onDeviceChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initPush, applyPushState, resetPushes } from '../features/push.js';

mountNav('upload');
initPush();

const sock = createSocket({
  onMessage(m) { if (m && m.type === 'state') applyPushState(m); },
});

onDeviceChange(() => { resetPushes(); sock.close(); });

await initI18n();
