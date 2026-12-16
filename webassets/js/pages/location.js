// 定位管理页：地图 + 定位表格 + WS location 消息
import { initI18n } from '../core/i18n.js';
import { onDeviceChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { initLocationFeature, onLocationFrame, resetLocationForDevice } from '../features/map.js';

mountNav('location');

const sock = createSocket({
  page: 'location',
  onMessage(m) { if (m && m.type === 'location') onLocationFrame(m.data); },
});

// 切换设备后重连，让 WS 绑定到新设备，并刷新地图/轨迹
onDeviceChange(() => { sock.close(); resetLocationForDevice(); });

initLocationFeature({ send: obj => sock.send(JSON.stringify(obj)) });

await initI18n();
