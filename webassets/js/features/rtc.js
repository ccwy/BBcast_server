// 浏览器侧 WebRTC 传输：offer 方，信令复用现有 TLS WebSocket，媒体走 DataChannel。
//
// 传输策略与 DD-Remote 一致：
// 1. 服务端下发 STUN + TURN（临时凭据），浏览器放进 offer，Android 从 offer 读取；
// 2. 优先 UDP 打洞；对称 NAT / 运营商网络打不通时由 TURN 中继；
// 3. ICE 断开先做 ICE restart，仍失败才整条连接重试；
// 4. 全部失败后回退现有 WS 中继，保证页面始终有画面；
// 5. 用 getStats 识别实际路径（局域网 / 公网 P2P / TURN 中继）并显示。
//
// 分片格式与设备端 RtcLink/VideoChunker 严格一致。

// 仅当 ICE 配置获取是普通失败（网络抖动/TURN 凭据 500/空列表）且 RTC
// 未被服务端明确关闭时才回退硬编码 STUN；服务端明确 disabled
// （/api/rtc/config 503、rtcEnabled=false、caps=ws）时绝不向第三方
// STUN 建 PeerConnection 或重试信令，直接走 WS。
const FALLBACK_ICE = [
  { urls: 'stun:stun.chat.bilibili.com:3478' },
  { urls: 'stun:stun.cloudflare.com:3478' },
  { urls: 'stun:stun.l.google.com:19302' },
];

const VIDEO_TYPE = 0x03;
const MAX_FRAME_PARTS = 64;
const MAX_ATTEMPTS = 3;
// TURN 临时凭据 TTL 1 小时：连接存续到临期前 10 分钟主动
// 刷新配置（setConfiguration 只影响后续 ICE 收集/restart，
// 不打断已选中候选对）；ICE restart 前也现取新凭据再 restart，
// 防旧凭据过期导致 restart 收集不到 relay 候选。
const CRED_REFRESH_MS = 50 * 60 * 1000;
const CRED_REFRESH_RETRY_MS = 5 * 60 * 1000;

function randomToken() {
  const b = new Uint8Array(16);
  crypto.getRandomValues(b);
  return Array.from(b, x => x.toString(16).padStart(2, '0')).join('');
}

function parseIpv4(address) {
  const parts = String(address || '').trim().split('.');
  if (parts.length !== 4) return null;
  const nums = parts.map(p => (/^\d{1,3}$/.test(p) ? Number(p) : NaN));
  return nums.every(n => Number.isInteger(n) && n >= 0 && n <= 255) ? nums : null;
}

function ipv6FirstHextet(address) {
  let a = String(address || '').trim().toLowerCase();
  if (a.startsWith('[') && a.endsWith(']')) a = a.slice(1, -1);
  a = a.split('%')[0];
  if (!a.includes(':')) return null;
  if (a.startsWith('::')) return 0;
  const first = a.split(':')[0];
  return /^[0-9a-f]{1,4}$/.test(first) ? parseInt(first, 16) : null;
}

// 地址范围只用于区分“局域网直连 / 公网直连”，不把 host 候选一律当成局域网：
// 公网 IPv6（以及无 NAT 的公网 IPv4）直接配在网卡上时，ICE 类型同样是 host，
// 三方都在不同公网 IP 下也会出现 host/host，旧逻辑因此误报“局域网”。
export function candidateAddressScope(candidate) {
  const raw = String((candidate && (candidate.address || candidate.ip)) || '').trim().toLowerCase();
  if (!raw) return 'unknown';
  if (raw.endsWith('.local')) return 'lan'; // 浏览器 mDNS 隐藏的本机局域网地址
  const mapped = raw.match(/::ffff:(\d+\.\d+\.\d+\.\d+)$/);
  const v4 = parseIpv4(mapped ? mapped[1] : raw);
  if (v4) {
    const [a, b] = v4;
    if (a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168) ||
        (a === 169 && b === 254) || a === 127) return 'lan';
    const c = v4[2];
    if ((a === 100 && b >= 64 && b <= 127) || a === 0 || a >= 224 ||
        (a === 192 && b === 0 && (c === 0 || c === 2)) ||
        (a === 198 && (b === 18 || b === 19 || (b === 51 && c === 100))) ||
        (a === 203 && b === 0 && c === 113)) return 'special';
    return 'global';
  }
  const first = ipv6FirstHextet(raw);
  if (first === null) return 'unknown';
  if (raw === '::1' || (first >= 0xfc00 && first <= 0xfdff) ||
      (first >= 0xfe80 && first <= 0xfebf)) return 'lan';
  if (first >= 0x2000 && first <= 0x3fff && !/^2001:0?db8(?::|$)/.test(raw)) return 'global';
  return 'special';
}

export function classifyCandidatePath(local, remote) {
  const localType = String((local && local.candidateType) || '');
  const remoteType = String((remote && remote.candidateType) || '');
  if (localType === 'relay' || remoteType === 'relay') return 'relay';
  if (localType === 'host' && remoteType === 'host') {
    const localScope = candidateAddressScope(local);
    const remoteScope = candidateAddressScope(remote);
    if (localScope === 'lan' && remoteScope === 'lan') return 'lan';
    if (localScope === 'global' || remoteScope === 'global') return 'p2p';
    return 'direct'; // 地址缺失/特殊范围时无法证明是局域网，不误报
  }
  if (['host', 'srflx', 'prflx'].includes(localType) &&
      ['host', 'srflx', 'prflx'].includes(remoteType)) return 'p2p';
  return 'direct';
}

// 必须优先 transport.selectedCandidatePairId。旧逻辑按 getStats 迭代顺序取第一个
// nominated/succeeded pair，selected pair 尚未轮到时会被其它已成功 pair 抢占，
// 从而把实际公网/中继路径误报成局域网（或反之）。
export function selectedCandidatePair(stats) {
  const list = Array.from(stats || []);
  const transport = list.find(s => s && s.type === 'transport' && s.selectedCandidatePairId);
  if (transport) return list.find(s => s && s.type === 'candidate-pair' && s.id === transport.selectedCandidatePairId) || null;
  const pairs = list.filter(s => s && s.type === 'candidate-pair');
  return pairs.find(s => s.nominated && s.state === 'succeeded') ||
    pairs.find(s => s.nominated) ||
    pairs.find(s => s.state === 'succeeded') || null;
}

export function createRtc({ sendSignal, onControl, onVideo, onAudio, onState, onPath, onLog, getIceServers, maxRetries = MAX_ATTEMPTS, connectTimeoutMs = 12000 }) {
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
  let active = false;
  let epoch = 0;
  let attempt = 0;
  let pendingIce = [];
  let disconnectTimer = 0;
  let connectTimer = 0;
  let answerTimer = 0;
  let retryTimer = 0;
  let restartTimer = 0;
  let restartInFlight = false;
  let credRefreshTimer = 0;
  let lastFrameId = -1;
  let lastGapKfAt = 0; // gap 催帧节流约 2 秒，与其它催帧同口径
  let frames = new Map();
  let iceSeen = new Set();
  let lastPathKey = '';

  function isReady() {
    // 冻结恢复后 ready 标记可能残留而 PC/通道已死：以 PC 与
    // ctl/video 通道真实状态为准，死了上层关键帧请求回退 WS。
    return ready && !closed && !!pc &&
      ['connected', 'completed'].includes(pc.iceConnectionState) &&
      !!ctl && ctl.readyState === 'open' &&
      !!video && video.readyState === 'open';
  }

  function log(msg) { try { onLog && onLog(msg); } catch (_) {} }

  function send(obj) {
    if (!active) return;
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
    attempt = 0;
    restartInFlight = false;
    clearTimeout(connectTimer);
    connectTimer = 0;
    clearTimeout(restartTimer);
    restartTimer = 0;
    sendControl({ type: 'video_route', route: 'rtc' });
    sendControl({ type: 'keyframe' });
    log('DataChannel 就绪，视频切到 RTC');
    detectPath();
    try { onState(true); } catch (_) {}
  }

  // 只降级，不销毁 PC：网络短断时保留连接做 ICE restart，避免直接掉回 WS。
  function downgrade(reason) {
    if (ready) {
      ready = false;
      sendControl({ type: 'video_route', route: 'ws' });
      try { onState(false, reason || ''); } catch (_) {}
    }
  }

  function scheduleRestart() {
    if (closed || !pc || !remoteSet || restartTimer || restartInFlight) return;
    restartTimer = setTimeout(() => {
      restartTimer = 0;
      iceRestart();
    }, 1200);
  }

  async function iceRestart() {
    if (closed || !pc || !remoteSet || restartInFlight) return;
    restartInFlight = true;
    const myPc = pc;
    const myEpoch = epoch;
    // restart 前现取新 TURN 凭据并 setConfiguration，旧凭据
    // 可能已过期；取配置失败明确日志，按原配置继续 restart
    // （失败再由 restart 超时/失败走整条重试回退 WS）。
    let freshIce = null;
    try {
      freshIce = await loadIceFresh();
      if (closed || pc !== myPc || epoch !== myEpoch) { restartInFlight = false; return; }
      if (freshIce) {
        myPc.setConfiguration({ iceServers: freshIce });
        log('ICE restart 前已刷新 TURN 凭据');
        scheduleCredRefresh(myEpoch);
      } else {
        log('ICE restart 前刷新 TURN 凭据：服务端 RTC 已关闭，按原配置 restart');
      }
    } catch (e) {
      log('ICE restart 前刷新 TURN 凭据失败（' + String((e && e.message) || e) + '），按原配置 restart');
      if (closed || pc !== myPc || epoch !== myEpoch) { restartInFlight = false; return; }
    }
    myPc.createOffer({ iceRestart: true })
      .then(offer => myPc.setLocalDescription(offer))
      .then(() => {
        if (closed || pc !== myPc) return;
        const msg = { type: 'rtc_restart', rtcId: id, sdp: myPc.localDescription.sdp };
        if (freshIce) msg.iceServers = freshIce;
        send(msg);
      })
      .catch(() => {
        restartInFlight = false;
        fail('ICE restart failed');
      });
    setTimeout(() => {
      if (!closed && restartInFlight && pc === myPc) {
        restartInFlight = false;
        fail('ICE restart timeout');
      }
    }, 6000);
  }

  // 临期主动续凭据：刷新配置供后续 restart/重收集使用；
  // 失败明确日志并 5 分钟后重试，不打断现有连接。
  function scheduleCredRefresh(ep, delay = CRED_REFRESH_MS) {
    clearTimeout(credRefreshTimer);
    credRefreshTimer = setTimeout(async () => {
      credRefreshTimer = 0;
      if (closed || !pc || ep !== epoch) return;
      const myPc = pc;
      try {
        const freshIce = await loadIceFresh();
        if (closed || pc !== myPc || ep !== epoch) return;
        if (!freshIce) {
          log('TURN 凭据续期：服务端 RTC 已关闭，不再续期');
          return;
        }
        myPc.setConfiguration({ iceServers: freshIce });
        log('TURN 凭据已续期（临期主动刷新）');
        scheduleCredRefresh(ep);
      } catch (e) {
        if (e && (e.rtcDisabled === true || e.status === 503)) {
          log('TURN 凭据续期：服务端 RTC 已关闭，不再续期');
          return;
        }
        log('TURN 凭据续期失败（' + String((e && e.message) || e) + '），5 分钟后重试');
        if (!closed && pc === myPc && ep === epoch)
          scheduleCredRefresh(ep, CRED_REFRESH_RETRY_MS);
      }
    }, delay);
  }

  // 整条连接失败：销毁后按 1s/2s/3s 退避重建（重新 offer），最多 3 次。
  function fail(reason) {
    // 主动关闭（点关闭看屏/虚拟屏/实时画面、切策略）后设备端关 DataChannel 的迟到
    // onclose/onerror/ICE 回调不是失败：不记失败日志、不重试。
    if (closed || !active) return;
    const wasReady = ready;
    log('失败：' + reason + '，已重试 ' + attempt + '/' + maxRetries);
    downgrade(reason);
    clearTimeout(disconnectTimer);
    clearTimeout(restartTimer);
    disconnectTimer = 0;
    restartTimer = 0;
    restartInFlight = false;
    teardown(false);
    if (!active) return;
    if (attempt >= maxRetries) {
      // 首次连接就一直失败时，downgrade 不会触发 onState；这里补一次最终状态，避免徽标卡在“连接中”。
      if (!wasReady) { try { onState(false, reason); } catch (_) {} }
      return;
    }
    attempt += 1;
    const ep = epoch;
    retryTimer = setTimeout(() => {
      retryTimer = 0;
      if (active && ep === epoch) boot(ep);
    }, attempt * 1000);
  }

  // 现取 ICE 配置：返回服务器列表；null = 服务端明确关闭 RTC
  // （disabled，调用方不得建 PC/重试）；普通失败抛错由调用方处置。
  async function loadIceFresh() {
    const cfg = typeof getIceServers === 'function' ? await getIceServers() : null;
    if (cfg && (cfg.rtcEnabled === false || cfg.disabled === true)) return null;
    const list = cfg && Array.isArray(cfg.iceServers) ? cfg.iceServers : [];
    if (list.length) return list;
    throw new Error('ICE 配置为空');
  }

  // 返回 null = 服务端明确关闭 RTC（disabled），调用方不得建 PC/重试。
  // fresh=false 表示回退硬编码 STUN（无 TURN 凭据，不排续期）。
  async function loadIce() {
    try {
      const list = await loadIceFresh();
      return list ? { servers: list, fresh: true } : null;
    } catch (e) {
      // 503 是服务端 /api/rtc/config 对 RTC 关闭的明确信号（见 rtc_config.go）；
      // getIceServers 也可显式标 rtcDisabled（如 caps=ws 时本地拦截）。
      if (e && (e.rtcDisabled === true || e.status === 503 || /HTTP 503\b/.test(String(e.message || e)))) return null;
    }
    return { servers: FALLBACK_ICE, fresh: false };
  }

  async function boot(ep) {
    teardown(false);
    if (!active || ep !== epoch) return;
    const loaded = await loadIce();
    if (!active || ep !== epoch) return;
    if (!loaded) {
      // RTC 已关闭：不建 PC、不发信令、不重试，直接回 WS。
      active = false;
      log('服务端 RTC 已关闭，走 WS 中继');
      try { onState(false, 'RTC 已关闭'); } catch (_) {}
      return;
    }
    if (typeof RTCPeerConnection !== 'function') {
      try { onState(false, '浏览器不支持 WebRTC'); } catch (_) {}
      active = false;
      return;
    }

    closed = false;
    // 首次连接整体超时：ICE 长时间停在 checking 时也要给用户明确结果并走重试/降级，
    // 不能一直让徽标停留在 WS 中继却没有任何提示。
    clearTimeout(connectTimer);
    connectTimer = setTimeout(() => {
      if (!closed && !ready) fail('WebRTC 连接超时');
    }, connectTimeoutMs);
    id = (id + 1) | 0;
    token = randomToken();
    authed = false;
    offerSent = false;
    remoteSet = false;
    ready = false;
    pendingIce = [];
    lastFrameId = -1;
    frames = new Map();
    iceSeen = new Set();
    lastPathKey = '';
    const iceServers = loaded.servers;
    pc = new RTCPeerConnection({ iceServers });
    log('创建 PeerConnection，ICE 服务器 ' + iceServers.length + ' 个');
    if (loaded.fresh) scheduleCredRefresh(ep);
    ctl = pc.createDataChannel('ctl');
    video = pc.createDataChannel('video', { ordered: false, maxPacketLifeTime: 220 });
    const audio = pc.createDataChannel('audio', { ordered: false, maxPacketLifeTime: 80 });
    audio.binaryType = 'arraybuffer';
    audio.onmessage = e => {
      if (closed || !(e.data instanceof ArrayBuffer) || e.data.byteLength <= 9) return;
      const v = new DataView(e.data);
      const sampleRate = v.getUint32(0, true);
      const flags = v.getUint8(8);
      const payload = new Uint8Array(e.data, 9);
      try { onAudio && onAudio(payload, sampleRate, flags); } catch (_) {}
    };
    video.binaryType = 'arraybuffer';
    video.onopen = maybeReady;
    video.onclose = video.onerror = () => { if (!closed) fail('视频通道关闭'); };
    video.onmessage = e => {
      if (closed || !(e.data instanceof ArrayBuffer)) return;
      maybeReady();
      receiveFrame(e.data);
    };

    ctl.onopen = () => {
      if (!closed) ctl.send(JSON.stringify({ type: 'auth', token }));
    };
    ctl.onclose = ctl.onerror = () => { if (!closed) fail('控制通道关闭'); };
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
      const c = e.candidate;
      const key = (c.type || '?') + '/' + (c.protocol || '?');
      if (!iceSeen.has(key)) {
        iceSeen.add(key);
        log('ICE 本地候选 ' + key);
      }
      const ice = { candidate: c.candidate, sdpMid: c.sdpMid, sdpMLineIndex: c.sdpMLineIndex };
      if (offerSent || restartInFlight) send({ type: 'rtc_ice', rtcId: id, ...ice });
      else pendingIce.push(ice);
    };
    pc.oniceconnectionstatechange = () => {
      if (!pc || closed) return;
      const st = pc.iceConnectionState;
      if (st === 'connected' || st === 'completed') {
        clearTimeout(disconnectTimer);
        disconnectTimer = 0;
        maybeReady();
        if (!ready) detectPath();
      } else if (st === 'failed' || st === 'closed') {
        log('ICE 状态：' + st);
        fail('ICE ' + st);
      } else if (st === 'disconnected') {
        log('ICE 状态：disconnected，准备 ICE restart');
        downgrade('ICE disconnected');
        // 不立刻失败：先给 ICE restart 一次机会，超时后由 restart 内部的 fail 处理。
        scheduleRestart();
      }
    };
    pc.onconnectionstatechange = () => {
      if (pc && ['failed', 'closed'].includes(pc.connectionState)) fail('peer connection ' + pc.connectionState);
    };

    pc.createOffer()
      .then(offer => pc.setLocalDescription(offer))
      .then(() => {
        if (closed || !pc) return;
        offerSent = true;
        log('offer 已发送，等待设备 answer');
        send({ type: 'rtc_offer', rtcId: id, rtcToken: token, sdp: pc.localDescription.sdp, iceServers });
        for (const ice of pendingIce) send({ type: 'rtc_ice', rtcId: id, ...ice });
        pendingIce = [];
        clearTimeout(answerTimer);
        answerTimer = setTimeout(() => {
          if (!closed && !remoteSet && !ready) fail('设备未回 answer（信令可能被服务端或设备丢弃）');
        }, 5000);
      })
      .catch(() => fail('offer failed'));
  }

  function start() {
    active = false;
    epoch += 1;
    clearTimeout(retryTimer);
    retryTimer = 0;
    teardown(true);
    active = true;
    attempt = 0;
    const ep = epoch;
    boot(ep);
    return true;
  }

  function detectPath(retry = 0) {
    if (!pc || typeof onPath !== 'function') return;
    // 切换策略/重试时旧连接可能刚好返回 getStats，必须丢弃旧 epoch 的结果，
    // 否则 P2P 模式会被上一条 TURN 连接的“relay”路径标签污染。
    const myPc = pc;
    const myEpoch = epoch;
    pc.getStats().then(report => {
      if (closed || myPc !== pc || myEpoch !== epoch) return;
      const stats = Array.from(report.values ? report.values() : report);
      const pair = selectedCandidatePair(stats);
      const local = pair && stats.find(s => s.id === pair.localCandidateId);
      const remote = pair && stats.find(s => s.id === pair.remoteCandidateId);
      const path = pair ? classifyCandidatePath(local, remote) : 'direct';
      // 刚 connected 时 selected pair / candidate 地址可能还没进 stats；短重试等齐，
      // 避免拿不完整数据先贴一个错误标签。重试耗尽仍不完整才显示通用“直连”。
      if ((!pair || !local || !remote || path === 'direct') && retry < 5 &&
          ['connected', 'completed'].includes(myPc.iceConnectionState)) {
        setTimeout(() => {
          if (!closed && myPc === pc && myEpoch === epoch) detectPath(retry + 1);
        }, 1000);
        return;
      }
      if (!pair || !local || !remote) return;
      const detail = `${local.candidateType || '?'}/${candidateAddressScope(local)} -> ` +
        `${remote.candidateType || '?'}/${candidateAddressScope(remote)}`;
      const key = path + '|' + detail;
      if (key === lastPathKey) return;
      lastPathKey = key;
      log('ICE 选中候选 ' + detail + '，路径=' + path);
      try { onPath(path); } catch (_) {}
    }).catch(() => {});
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
      if (Date.now() - lastGapKfAt >= 2000) {
        lastGapKfAt = Date.now();
        sendControl({ type: 'keyframe' });
      }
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
      if (!pc || (!offerSent && !restartInFlight)) return true;
      pc.setRemoteDescription({ type: 'answer', sdp: m.sdp })
        .then(() => {
          log('收到设备 answer');
          clearTimeout(answerTimer);
          answerTimer = 0;
          remoteSet = true;
          offerSent = true;
          restartInFlight = false;
          clearTimeout(restartTimer);
          restartTimer = 0;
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
      if (m.ready) maybeReady();
      else {
        downgrade('设备端 RTC 未就绪');
        scheduleRestart();
      }
      return true;
    }
    if (m.type === 'rtc_error') {
      fail(m.reason || 'RTC error');
      return true;
    }
    return false;
  }

  function teardown(cancel) {
    if (cancel && !closed) {
      // 主动停流/切页时告诉设备释放 PeerConnection；WS 已断时 send 会被静默忽略。
      try { sendSignal({ type: 'rtc_cancel', rtcId: id }); } catch (_) {}
    }
    closed = true;
    ready = false;
    clearTimeout(disconnectTimer);
    clearTimeout(connectTimer);
    clearTimeout(answerTimer);
    clearTimeout(restartTimer);
    clearTimeout(credRefreshTimer);
    disconnectTimer = 0;
    connectTimer = 0;
    answerTimer = 0;
    restartTimer = 0;
    credRefreshTimer = 0;
    restartInFlight = false;
    try { ctl && ctl.close(); } catch (_) {}
    try { video && video.close(); } catch (_) {}
    try { pc && pc.close(); } catch (_) {}
    pc = null; ctl = null; video = null;
    frames = new Map();
    pendingIce = [];
    lastFrameId = -1;
  }

  function close() {
    active = false;
    epoch += 1;
    clearTimeout(retryTimer);
    retryTimer = 0;
    teardown(true);
  }

  return { start, close, handleSignal, sendControl, isReady, handleIce: handleSignal };
}