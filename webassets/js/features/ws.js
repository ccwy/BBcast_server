// 浏览器 WebSocket：连接、重连、消息分发（文本消息自动 JSON.parse，二进制原样透传）
import { tokenQuery } from '../core/auth.js';

function wsURL() {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  return proto + '//' + location.host + '/ws?' + tokenQuery();
}

export function createSocket({ onOpen, onClose, onMessage }) {
  const conn = {
    sock: null,
    send(d) { if (conn.sock && conn.sock.readyState === 1) { try { conn.sock.send(d); } catch (_) {} } },
    close() { try { conn.sock && conn.sock.close(); } catch (_) {} },
    get readyState() { return conn.sock ? conn.sock.readyState : 3; },
  };
  function connect() {
    const s = new WebSocket(wsURL());
    conn.sock = s;
    s.binaryType = 'arraybuffer'; // 二进制媒体帧(H.264)以 ArrayBuffer 到达
    s.onopen = () => { try { onOpen && onOpen(conn); } catch (_) {} };
    s.onmessage = e => {
      let m = e.data;
      if (typeof m === 'string') { try { m = JSON.parse(m); } catch (_) { return; } }
      try { onMessage && onMessage(m); } catch (_) {}
    };
    s.onclose = () => { try { onClose && onClose(); } catch (_) {} setTimeout(connect, 1500); };
    s.onerror = () => { try { s.close(); } catch (_) {} };
  }
  connect();
  return conn;
}
