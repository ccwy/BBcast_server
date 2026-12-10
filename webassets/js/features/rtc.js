// WebRTC（视频走 P2P/UDP；失败自动回退 WS + WebCodecs 链路）
let ctx = null, pc = null, statsTimer = null, fallbackTimer = null;

export function initRtc(c) { ctx = c; }

function startFallbackTimer(ms) {
  clearTimeout(fallbackTimer);
  fallbackTimer = setTimeout(() => {
    if (ctx.state.transport === 'trying') {
      ctx.setTransport('fallback', '设备端没有回 WebRTC 应答（已回退 WS 中继，诊断日志里有具体原因）');
    }
  }, ms || 7000);
}

function pollStats() {
  clearInterval(statsTimer);
  statsTimer = setInterval(async () => {
    if (ctx.state.transport !== 'rtc' || !pc) return;
    try {
      const stats = await pc.getStats();
      let inb = null;
      stats.forEach(r => { if (r.type === 'inbound-rtp' && (r.kind === 'video' || r.mediaType === 'video')) inb = r; });
      if (!inb) return;
      const w = inb.frameWidth || (ctx.els.video && ctx.els.video.videoWidth) || 0;
      const h = inb.frameHeight || (ctx.els.video && ctx.els.video.videoHeight) || 0;
      const fps = inb.framesPerSecond ? Math.round(inb.framesPerSecond) : '';
      const bytes = inb.bytesReceived || 0;
      ctx.setTransport('rtc', `编码 ${w}×${h}${fps ? ' @' + fps + 'fps' : ''} · 已收 ${(bytes / 1048576).toFixed(2)} MB · 直连 P2P`);
    } catch (_) {}
  }, 1500);
}

export function startWebRtc() {
  ctx.setTransport('trying', '正在与设备协商 WebRTC（同时已启用 WS 兜底）…');
  startFallbackTimer(7000);
  if (!window.RTCPeerConnection) { ctx.setTransport('fallback', '浏览器不支持 WebRTC，使用 WS 中继'); return; }
  try {
    if (pc) { try { pc.close(); } catch (_) {} pc = null; }
    pc = new RTCPeerConnection({ iceServers: [{ urls: 'stun:stun.l.google.com:19302' }] });
    pc.onicecandidate = e => {
      if (e.candidate) ctx.send(JSON.stringify({ type: 'rtc', data: { kind: 'ice', candidate: e.candidate } }));
    };
    pc.ontrack = e => {
      const stream = (e.streams && e.streams[0]) ? e.streams[0] : new MediaStream([e.track]);
      if (ctx.els.video) {
        ctx.els.video.srcObject = stream;
        try { ctx.els.video.play().catch(() => {}); } catch (_) {}
      }
    };
    pc.onconnectionstatechange = () => {
      const s = pc ? pc.connectionState : 'closed';
      if (s === 'connected') {
        clearTimeout(fallbackTimer);
        if (ctx.els.video) ctx.els.video.hidden = false;
        if (ctx.els.canvas) ctx.els.canvas.hidden = true;
        if (ctx.els.img) ctx.els.img.hidden = true;
        if (ctx.els.placeholder) ctx.els.placeholder.hidden = true;
        ctx.setTransport('rtc', 'RTC 已连接（等待码率统计…）');
        pollStats();
      } else if (s === 'failed' || s === 'disconnected' || s === 'closed') {
        clearInterval(statsTimer);
        if (ctx.els.video) { ctx.els.video.hidden = true; try { ctx.els.video.srcObject = null; } catch (_) {} }
        if (ctx.state.transport === 'rtc') ctx.setTransport('fallback', 'RTC 已断开，自动回退 WS 中继');
        if (ctx.state.livePlaying) ctx.sendScreen('start');
      }
    };
    // 告知设备：本浏览器支持 WebRTC（设备据此发 offer / 走 RTC）。
    // 补发一次，覆盖 screen_start 与 hello 在设备端的处理竞态（设备只在采集开启时响应 hello）。
    const hello = () => ctx.send(JSON.stringify({ type: 'rtc', data: { kind: 'hello' } }));
    hello();
    setTimeout(() => { if (pc && ctx.state.transport === 'trying') hello(); }, 700);
  } catch (_) { pc = null; ctx.setTransport('fallback', 'WebRTC 初始化失败，使用 WS 中继'); }
}

export function stopWebRtc() {
  clearTimeout(fallbackTimer); clearInterval(statsTimer);
  if (pc) { try { pc.close(); } catch (_) {} pc = null; }
  if (ctx.els.video) { try { ctx.els.video.srcObject = null; } catch (_) {} ctx.els.video.hidden = true; }
  ctx.send(JSON.stringify({ type: 'rtc', data: { kind: 'bye' } }));
}

export async function onRtc(data) {
  if (!data || !data.kind) return;
  if (data.kind === 'unavailable') {
    // 设备端明确说这次起不了 RTC（例如屏幕共享授权已被 WS 中继占用），立即回退并显示真实原因
    clearTimeout(fallbackTimer);
    try { if (pc) { pc.close(); pc = null; } } catch (_) {}
    if (ctx.els.video) { ctx.els.video.hidden = true; try { ctx.els.video.srcObject = null; } catch (_) {} }
    ctx.setTransport('fallback', '设备端未启用 WebRTC：' + (data.reason || '原因未知') + '（已用 WS 中继）');
    return;
  }
  if (data.kind === 'offer') {
    if (!window.RTCPeerConnection) return;
    if (!pc) startWebRtc();
    try {
      await pc.setRemoteDescription({ type: 'offer', sdp: data.sdp });
      const ans = await pc.createAnswer();
      await pc.setLocalDescription(ans);
      ctx.send(JSON.stringify({ type: 'rtc', data: { kind: 'answer', sdp: pc.localDescription.sdp } }));
    } catch (e) { try { console.warn('rtc offer failed', e); } catch (_) {} }
  } else if (data.kind === 'ice') {
    if (pc && data.candidate) { try { await pc.addIceCandidate(data.candidate); } catch (_) {} }
  }
}
