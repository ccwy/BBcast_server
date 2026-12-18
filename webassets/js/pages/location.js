// 定位管理页：地图 + 定位表格 + WS location 消息
import { initI18n, i18nReady } from '../core/i18n.js';
import { onDeviceChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initLocationFeature, onLocationFrame, onLocationShare, resetLocationForDevice } from '../features/map.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;

mountNav('location');

const sock = createSocket({
  page: 'location',
  onMessage(m) {
    if (!m) return;
    if (m.type === 'location') onLocationFrame(m.data);
    // 多浏览器共享：另一端开/关定位、开/停轨迹的权威状态广播，按钮跟随。
    else if (m.type === 'location_share') onLocationShare(m);
  },
});

// 切换设备后重连，让 WS 绑定到新设备，并刷新地图/轨迹
onDeviceChange(() => { sock.close(); resetLocationForDevice(); });

initLocationFeature({ send: obj => sock.send(JSON.stringify(obj)) });

  await initI18n();
})();
