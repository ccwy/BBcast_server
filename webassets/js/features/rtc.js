// 浏览器侧 WebRTC 传输：offer 方，信令复用现有 TLS WebSocket，媒体走 DataChannel。
//
// 这是 WS 中继之外的第二条路径：能打洞时视频走 UDP/DTLS/SCTP，打不通或 ICE 断开时
// 页面继续用 WS 中继，不会出现“没有 Tailscale 就完全不可用”。
// 分片格式与设备端 RtcLink/VideoChunker 严格一致。

const ICE_SERVERS = [
  { urls: 'stun:stun.chat.bilibili.com:3478' },
  { urls: 'stun:stun.cloudflare.com:3478' },
  { urls: 'stun:stun.l.google.com:19302' },
];

const VIDEO_TYPE = 0x03;
const MAX_FRAME_PARTS = 64;

function randomToken() {
  const b = new Uint8Array(16);
  crypto.getRandomValues(b);
  return Array.from(b, x => x.toString(16).padStart(2, '0')).join('');
}

export function createRtc({ sendSignal, onControl, onVideo, onState }) {
  let pc = null;
  let ctl = null;
  let video = null;
  let id = 0;
  let token = '';
  let authed = false;
  let offerSent = false;
  let remoteSet = false;
  let ready = false;
  let closed = true;
  let pendingIce = [];
  let disconnectTimer = 0;
  let lastFrameId = -1;
  let frames = new Map();

  function isReady() { return ready && !closed; }

  function send(obj) {
    if (closed) return;
    try { sendSignal(obj); } catch (_) {}
  }

  function sendControl(obj) {
    if (!ctl || ctl.readyState !== 'open') return false;
    try { ctl.send(JSON.stringify(obj)); return true; } catch (_) { return false; }
  }

  function maybeReady() {
    if (closed || ready || !authed || !pc) return;
    if (!video || video.readyState !== 'open') return;
    if (!['connected', 'completed'].includes(pc.iceConnectionState)) return;
    ready = true;
    sendControl({ type: 'video_route', route: 'rtc' });
    sendControl({ type: 'keyframe' });
    try { onState(true); } catch (_) {}
  }

  function downgrade(reason) {
    if (ready) {
      ready = false;
      sendControl({ type: 'video_route', route: 'ws' });
      try { onState(false, reason || ''); } catch (_) {}
    }
  }

  function fail(reason) {
    downgrade(reason);
    close();
  }

  function start() {
    close();
    if (typeof RTCPeerConnection !== 'function') {
      try { onState(false, '浏览器不支持 WebRTC'); } catch (_) {}
      return false;
    }
    closed = false;
    id = (id + 1) | 0;
    token = randomToken();
    authed = false;
    offerSent = false;
    remoteSet = false;
    ready = false;
    pendingIce = [];
    lastFrameId = -1;
    frames = new Map();
    pc = new RTCPeerConnection({ iceServers: ICE_SERVERS });
    ctl = pc.createDataChannel('ctl');
    video = pc.createDataChannel('video', { ordered: false, maxPacketLifeTime: 220 });
    const audio = pc.createDataChannel('audio', { ordered: false, maxPacketLifeTime: 80 });
    audio.binaryType = 'arraybuffer';

    video.binaryType = 'arraybuffer';
    video.onopen = maybeReady;
    video.onclose = video.onerror = () => fail('视频通道关闭');
    video.onmessage = e => {
      if (closed || !(e.data instanceof ArrayBuffer)) return;
      maybeReady();
      receiveFrame(e.data);
    };

    ctl.onopen = () => {
      if (!closed) ctl.send(JSON.stringify({ type: 'auth', token }));
    };
    ctl.onclose = ctl.onerror = () => fail('控制通道关闭');
    ctl.onmessage = e => {
      if (closed || typeof e.data !== 'string') return;
      let m;
      try { m = JSON.parse(e.data); } catch (_) { return; }
      if (m.type === 'auth_ok') {
        authed = true;
        maybeReady();
        return;
      }
      if (m.type === 'pong') return;
      if (!authed) return;
      try { onControl(m); } catch (_) {}
    };

    pc.onicecandidate = e => {
      if (closed || !e.candidate || !e.candidate.candidate) return;
      const ice = { candidate: e.candidate.candidate, sdpMid: e.candidate.sdpMid, sdpMLineIndex: e.candidate.sdpMLineIndex };
      if (offerSent) send({ type: 'rtc_ice', rtcId: id, ...ice });
      else pendingIce.push(ice);
    };
    pc.oniceconnectionstatechange = () => {
      if (!pc || closed) return;
      const st = pc.iceConnectionState;
      if (st === 'connected' || st === 'completed') {
        clearTimeout(disconnectTimer);
        disconnectTimer = 0;
        maybeReady();
      } else if (st === 'failed' || st === 'closed') {
        fail('ICE ' + st);
      } else if (st === 'disconnected') {
        downgrade('ICE disconnected');
        if (!disconnectTimer) {
          disconnectTimer = setTimeout(() => { disconnectTimer = 0; if (!closed) fail('ICE disconnected'); }, 2500);
        }
      }
    };
    pc.onconnectionstatechange = () => {
      if (pc && ['failed', 'closed'].includes(pc.connectionState)) fail('peer connection ' + pc.connectionState);
    };

    pc.createOffer()
      .then(offer => pc.setLocalDescription(offer))
      .then(() => {
        if (closed) return;
        offerSent = true;
        send({ type: 'rtc_offer', rtcId: id, rtcToken: token, sdp: pc.localDescription.sdp });
        for (const ice of pendingIce) send({ type: 'rtc_ice', rtcId: id, ...ice });
        pendingIce = [];
      })
      .catch(() => fail('offer failed'));
    return true;
  }

  function receiveFrame(buffer) {
    if (buffer.byteLength <= 22) return;
    const view = new DataView(buffer);
    if (view.getUint8(0) !== VIDEO_TYPE) return;
    const key = (view.getUint8(1) & 1) !== 0;
    const frameId = view.getUint32(2);
    const index = view.getUint16(6);
    const count = view.getUint16(8);
    const streamId = view.getUint32(10);
    if (!count || count > MAX_FRAME_PARTS || index >= count || frameId <= lastFrameId) return;
    if (streamId !== 1) return;
    let f = frames.get(frameId);
    if (!f) { f = { parts: new Array(count), got: 0 }; frames.set(frameId, f); }
    if (f.parts.length !== count) return;
    if (!f.parts[index]) { f.parts[index] = new Uint8Array(buffer, 22); f.got++; }
    if (f.got < count) {
      for (const k of frames.keys()) if (k < frameId - 8) frames.delete(k);
      return;
    }
    for (const k of frames.keys()) if (k <= frameId) frames.delete(k);
    const gap = lastFrameId >= 0 && frameId !== lastFrameId + 1;
    lastFrameId = frameId;
    if (gap && !key) {
      sendControl({ type: 'keyframe' });
      return;
    }
    const data = new Uint8Array(f.parts.reduce((n, p) => n + p.length, 0));
    let at = 0;
    for (const p of f.parts) { data.set(p, at); at += p.length; }
    try { onVideo(data, key); } catch (_) {}
  }

  function handleSignal(m) {
    if (closed || !m || m.rtcId !== id) return false;
    if (m.type === 'rtc_answer') {
      if (!offerSent || remoteSet || !pc) return true;
      pc.setRemoteDescription({ type: 'answer', sdp: m.sdp })
        .then(() => {
          remoteSet = true;
          for (const ice of pendingIce) {
            try { pc.addIceCandidate(ice); } catch (_) {}
          }
          pendingIce = [];
          maybeReady();
        })
        .catch(() => fail('answer rejected'));
      return true;
    }
    if (m.type === 'rtc_ice') {
      const ice = { candidate: m.candidate, sdpMid: m.sdpMid, sdpMLineIndex: m.sdpMLineIndex };
      if (remoteSet && pc) {
        try { pc.addIceCandidate(ice); } catch (_) {}
      } else {
        pendingIce.push(ice);
      }
      return true;
    }
    if (m.type === 'rtc_state') {
      if (!m.ready) downgrade('设备端 RTC 未就绪');
      return true;
    }
    if (m.type === 'rtc_error') {
      fail(m.reason || 'RTC error');
      return true;
    }
    return false;
  }

  function close() {
    if (closed) return;
    // 主动停流/切页时告诉设备释放 PeerConnection；WS 已断时 send 会被静默忽略。
    send({ type: 'rtc_cancel', rtcId: id });
    closed = true;
    ready = false;
    clearTimeout(disconnectTimer);
    disconnectTimer = 0;
    try { ctl && ctl.close(); } catch (_) {}
    try { video && video.close(); } catch (_) {}
    try { pc && pc.close(); } catch (_) {}
    pc = null; ctl = null; video = null;
    frames = new Map();
    pendingIce = [];
    lastFrameId = -1;
  }

  return { start, close, handleSignal, sendControl, isReady, handleIce: handleSignal };
}