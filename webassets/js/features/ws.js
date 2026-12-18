// 浏览器 WebSocket：连接、重连、消息分发（文本消息自动 JSON.parse，二进制原样透传）
function wsURL(page, query) {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  // 令牌不再放进 URL：WebSocket 握手会带上同源的 HttpOnly 会话 Cookie。
  // page 标识实际使用页面：服务端按页面决定状态上报范围与帧分发，
  // 定位/相机/录音页不消费 state 帧，不触发客户端密集上报。
  return proto + '//' + location.host + '/ws' + (page ? '?page=' + page : '') + (query ? (page ? '&' : '?') + query : '');
}

// 标签页冻结回前台唤醒：后台标签页会被浏览器冻结（定时器停、WS 可能
// 成僵尸半开连接，onclose 不触发），只听 pagehide/pageshow persisted
// 覆盖不了普通切标签冻结。回前台在 visibilitychange/resume 立即探活
// 重连并刷新共享状态，不等心跳超时/轮询周期才清残留观看者。
// resume 是 Page Lifecycle 事件（Chrome），visibilitychange 全浏览器
// 都有；pageshow persisted 覆盖 bfcache 恢复，online 覆盖断网恢复。
// 多事件同帧连发（resume+visibilitychange）去重合并为一次唤醒。
const wakeCallbacks = new Set();
let wakeBound = false;
let lastWakeAt = 0;
export function onWake(cb) {
  wakeCallbacks.add(cb);
  if (!wakeBound) {
    wakeBound = true;
    const dispatch = () => {
      const now = Date.now();
      if (now - lastWakeAt < 800) return;
      lastWakeAt = now;
      for (const fn of [...wakeCallbacks]) { try { fn(); } catch (_) {} }
    };
    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState === 'visible') dispatch();
    });
    document.addEventListener('resume', dispatch);
    window.addEventListener('pageshow', e => { if (e.persisted) dispatch(); });
    window.addEventListener('online', dispatch);
  }
  return () => wakeCallbacks.delete(cb);
}

export function createSocket({ onOpen, onClose, onMessage, autoReconnect = true, page = '', query = '' }) {
  let stopped = false;
  let reconnectTimer = null;
  let probeTimer = null;
  let connectingSince = 0;
  const conn = {
    sock: null,
    send(d) { if (conn.sock && conn.sock.readyState === 1) { try { conn.sock.send(d); } catch (_) {} } },
    // 媒体走二进制帧；控制/状态仍然用 send(JSON.stringify(...))
    sendBinary(d) { if (conn.sock && conn.sock.readyState === 1) { try { conn.sock.send(d); } catch (_) {} } },
    // close 保留旧语义：断开后自动重连（切设备靠重连绑定新设备）；shutdown 才是永久关闭。
    close() { try { conn.sock && conn.sock.close(); } catch (_) {} },
    shutdown() {
      stopped = true;
      if (reconnectTimer) { clearTimeout(reconnectTimer); reconnectTimer = null; }
      if (probeTimer) { clearTimeout(probeTimer); probeTimer = null; }
      try { conn.sock && conn.sock.close(); } catch (_) {}
    },
    get readyState() { return conn.sock ? conn.sock.readyState : 3; },
  };
  function scheduleReconnect() {
    if (!autoReconnect || stopped || reconnectTimer) return;
    reconnectTimer = setTimeout(() => { reconnectTimer = null; connect(); }, 1500);
  }
  // 强制重连：旧连接已是僵尸（探活超时/连接卡死），摘掉其回调防迟到
  // onclose 误调度第二次重连或误报断开，先通知本页断开收尾（清本地
  // 残留播放/对讲状态）再立即新建连接，不等 1.5 秒退避。
  function forceReconnect() {
    const old = conn.sock;
    conn.sock = null;
    if (probeTimer) { clearTimeout(probeTimer); probeTimer = null; }
    if (reconnectTimer) { clearTimeout(reconnectTimer); reconnectTimer = null; }
    if (old) {
      old.onopen = old.onmessage = old.onclose = old.onerror = null;
      try { old.close(); } catch (_) {}
      try { onClose && onClose(); } catch (_) {}
    }
    if (!stopped) connect();
  }
  // 回前台探活：协议层 ping 浏览器 JS 看不到，空闲页也无下行帧可判活，
  // 发应用层 ping 等服务端 pong（任一下行帧都算活）。4 秒无回应判定
  // 僵尸连接强制重连；已断开/重连退避中直接立即重连不等退避；
  // 连接中卡住超过 5 秒同样强制重连。
  function probe() {
    if (stopped) return;
    const s = conn.sock;
    if (!s || s.readyState >= 2) {
      if (reconnectTimer) { clearTimeout(reconnectTimer); reconnectTimer = null; }
      connect();
      return;
    }
    if (s.readyState === 0) {
      if (Date.now() - connectingSince > 5000) forceReconnect();
      return;
    }
    try { s.send(JSON.stringify({ type: 'ping' })); } catch (_) { forceReconnect(); return; }
    if (probeTimer) clearTimeout(probeTimer);
    probeTimer = setTimeout(() => {
      probeTimer = null;
      if (conn.sock === s && s.readyState === 1) forceReconnect();
    }, 4000);
  }
  conn.probe = probe;
  onWake(probe);
  function connect() {
    if (stopped) return;
    if (conn.sock && conn.sock.readyState <= 1) return;
    const s = new WebSocket(wsURL(page, typeof query === 'function' ? query() : query));
    conn.sock = s;
    connectingSince = Date.now();
    s.binaryType = 'arraybuffer'; // 二进制媒体帧（视频/音频/相机）以 ArrayBuffer 到达
    s.onopen = () => { if (conn.sock === s) { try { onOpen && onOpen(conn); } catch (_) {} } };
    s.onmessage = e => {
      if (conn.sock !== s) return;
      // 任一下行帧都证明连接活着，取消探活超时。
      if (probeTimer) { clearTimeout(probeTimer); probeTimer = null; }
      let m = e.data;
      if (typeof m === 'string') { try { m = JSON.parse(m); } catch (_) { return; } }
      if (m && m.type === 'pong') return; // 探活回应不转发页面
      try { onMessage && onMessage(m); } catch (_) {}
    };
    s.onclose = () => {
      if (conn.sock !== s) return; // 旧连接迟到关闭不误报/不重复调度
      conn.sock = null;
      if (probeTimer) { clearTimeout(probeTimer); probeTimer = null; }
      try { onClose && onClose(); } catch (_) {}
      scheduleReconnect();
    };
    s.onerror = () => { try { s.close(); } catch (_) {} };
  }
  connect();
  return conn;
}
