// 浏览器 WebSocket：连接、重连、消息分发（文本消息自动 JSON.parse，二进制原样透传）
function wsURL(page) {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  // 令牌不再放进 URL：WebSocket 握手会带上同源的 HttpOnly 会话 Cookie。
  // page 标识实际使用页面：服务端按页面决定状态上报范围与帧分发，
  // 定位/相机/录音页不消费 state 帧，不触发客户端密集上报。
  return proto + '//' + location.host + '/ws' + (page ? '?page=' + page : '');
}

export function createSocket({ onOpen, onClose, onMessage, autoReconnect = true, page = '' }) {
  let stopped = false;
  const conn = {
    sock: null,
    send(d) { if (conn.sock && conn.sock.readyState === 1) { try { conn.sock.send(d); } catch (_) {} } },
    // 媒体走二进制帧；控制/状态仍然用 send(JSON.stringify(...))
    sendBinary(d) { if (conn.sock && conn.sock.readyState === 1) { try { conn.sock.send(d); } catch (_) {} } },
    // close 保留旧语义：断开后自动重连（切设备靠重连绑定新设备）；shutdown 才是永久关闭。
    close() { try { conn.sock && conn.sock.close(); } catch (_) {} },
    shutdown() { stopped = true; try { conn.sock && conn.sock.close(); } catch (_) {} },
    get readyState() { return conn.sock ? conn.sock.readyState : 3; },
  };
  function connect() {
    const s = new WebSocket(wsURL(page));
    conn.sock = s;
    s.binaryType = 'arraybuffer'; // 二进制媒体帧（视频/音频/相机）以 ArrayBuffer 到达
    s.onopen = () => { try { onOpen && onOpen(conn); } catch (_) {} };
    s.onmessage = e => {
      let m = e.data;
      if (typeof m === 'string') { try { m = JSON.parse(m); } catch (_) { return; } }
      try { onMessage && onMessage(m); } catch (_) {}
    };
    s.onclose = () => { try { onClose && onClose(); } catch (_) {} if (autoReconnect && !stopped) setTimeout(connect, 1500); };
    s.onerror = () => { try { s.close(); } catch (_) {} };
  }
  connect();
  return conn;
}
