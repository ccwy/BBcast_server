import { forget, tokenQuery } from './auth.js';
import { LANG } from './i18n.js';

// 网页与电视之间的实时连接：收电视推送的状态，断线后自动重连。需要先完成授权（auth.js）。
// onState(state)：收到电视状态（type = "state"）；onStatus(connected)：连接建立或断开。
export function connect(onState, onStatus, onEvent) {
  let ws = null;
  let delay = 1000;
  let timer = null;

  function open() {
    clearTimeout(timer);
    // lang：电视按网页的语言生成推过来的状态文字
    ws = new WebSocket(`${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/ws?${tokenQuery()}&lang=${LANG}`);
    ws.onopen = () => { delay = 1000; onStatus(true); };
    ws.onmessage = e => {
      const msg = JSON.parse(e.data);
      if (msg.type === 'state') onState(msg);
      else onEvent?.(msg);
    };
    ws.onclose = e => {
      // 本设备在电视上被移除：清掉令牌，刷新后重新授权
      if (e.code === 4401) { forget(); location.reload(); return; }
      onStatus(false);
      // 1 s、2 s、4 s……最长 10 s 重试一次，电视重启或换网络后会自动连回来
      timer = setTimeout(open, delay);
      delay = Math.min(delay * 2, 10000);
    };
  }

  // 手机锁屏回来时浏览器可能还没发现连接已断，立即检查一次
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && ws.readyState !== WebSocket.OPEN) {
      delay = 1000;
      open();
    }
  });

  open();
  return { send: msg => ws.readyState === WebSocket.OPEN && ws.send(JSON.stringify(msg)) };
}
