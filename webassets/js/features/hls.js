// 低版本浏览器 HLS 通道：按浏览器版本分流实时画面解码。
//   - Safari/iOS >= 16.4：WebCodecs 原通道（全部功能、低延迟）；
//   - Safari/iOS < 16.4（如 iOS 14）：只能走服务端 HLS 封装
//     （/api/live/hls/playlist.m3u8，fMP4 分片、内存中转不转码），
//     <video> 原生 HLS 解码，延迟约 3~5 秒；
//   - 非 Safari 且无 WebCodecs（Firefox Android、旧桌面浏览器）：
//     MSE fMP4 回退（见 mse.js）。
// iPhone 无经典 MSE、ManagedMediaSource 17.1+ 比 WebCodecs 还高，
// MSE 降不了 iPhone 版本，HLS 是 iOS 14~16.3 唯一原生解码路径。

// Safari/WebKit 版本门槛：16.4 起有 WebCodecs。
export const LIVE_SAFARI_MIN = [16, 4];

// 解析 Apple WebKit 版本：iOS/iPadOS 看 CPU OS 版本（CriOS/FxiOS
// 等 WebKit 套壳同样适用），桌面/iPad 桌面 UA 看 Version/。
// 非 Apple WebKit 返回 null（不按版本分流，只看能力）。
export function appleWebKitVersion(ua) {
  const s = ua || (typeof navigator !== 'undefined' ? navigator.userAgent : '');
  let m = s.match(/(?:iPhone OS|CPU OS) (\d+)[_.](\d+)/);
  if (m) return [parseInt(m[1], 10), parseInt(m[2], 10)];
  if (/Safari\//.test(s) && !/Chrome|Chromium|Edg|OPR|Firefox|CriOS|FxiOS/.test(s)) {
    m = s.match(/Version\/(\d+)\.(\d+)/);
    if (m) return [parseInt(m[1], 10), parseInt(m[2], 10)];
  }
  return null;
}

function versionBelow(v, min) {
  return v[0] < min[0] || (v[0] === min[0] && v[1] < min[1]);
}

// 原生 HLS 能力（Safari/iOS 全系有，桌面 Chrome/Firefox 无）。
export function nativeHlsSupported() {
  try {
    const v = document.createElement('video');
    return !!(v.canPlayType && v.canPlayType('application/vnd.apple.mpegurl'));
  } catch (_) { return false; }
}

// 解码通道判定：版本优先于能力——Safari <16.4 即使有 MSE
// （iPad/macOS）也走 HLS，口径统一；>=16.4 走原通道。
export function detectLiveChannel(hasWebCodecs, mseOk) {
  if (hasWebCodecs) return 'webcodecs';
  const v = appleWebKitVersion();
  if (v && versionBelow(v, LIVE_SAFARI_MIN) && nativeHlsSupported()) return 'hls';
  if (mseOk) return 'mse';
  if (nativeHlsSupported()) return 'hls';
  return 'none';
}

// HLS 播放器：轮询观看状态启停（启停路径多：开启/接管/同步停/
// 切设备/看屏，轮询 isActive 不漏任一转换）。播放列表由服务端
// 按 device 封装，<video> 原生拉取分片；出错/长时间无进度自动
// 重载播放列表恢复，不假装连接中。
export function createHlsPlayer(opts) {
  const video = opts.video;
  let currentSrc = '';
  let retryAt = 0;
  let lastProgressAt = 0;
  let lastTime = -1;
  let lastDecoded = 0;
  let firstFired = false;
  let reloadNonce = 0;
  let playRejects = 0;
  let playRejectNotified = false;
  let errorCount = 0; // 连续 error 计数（退避用，playing 成功清零）
  let endedCount = 0; // 连续 ended 计数（退避用，playing 成功清零）
  let playAttemptAt = 0;
  let playPending = false;

  // 指数退避重载延迟：瞬断快速恢复、持续故障不无限快速重拉。
  function backoffMs(base, count) {
    return Math.min(15000, base * Math.pow(2, Math.max(0, count - 1)));
  }
  function notePlayingSuccess() {
    errorCount = 0;
    endedCount = 0;
    playRejects = 0;
    playRejectNotified = false;
  }

  function decodedFrames() {
    try {
      if (video.getVideoPlaybackQuality) {
        const q = video.getVideoPlaybackQuality();
        if (q && typeof q.totalVideoFrames === 'number') return q.totalVideoFrames;
      }
    } catch (_) {}
    if (typeof video.webkitDecodedFrameCount === 'number') return video.webkitDecodedFrameCount;
    return null;
  }

  function stop() {
    if (!currentSrc) return;
    currentSrc = '';
    firstFired = false;
    lastTime = -1;
    playPending = false;
    try { video.pause(); video.playbackRate = 1; } catch (_) {}
    try { video.removeAttribute('src'); video.load(); } catch (_) {}
  }

  function reload(delayMs) {
    stop();
    reloadNonce++; // 重载换 URL 防缓存/ended 终态同址循环
    retryAt = Date.now() + (delayMs || 1000);
  }

  function start(deviceId) {
    // viewerId 把播放列表请求绑到本页 JS 观看租约：服务端据此判
    // presence，JS 冻结后 AVPlayer 僵尸轮询不再抢 WS 路由/喂帧。
    const viewer = opts.getViewerId ? opts.getViewerId() : '';
    const src = '/api/live/hls/playlist.m3u8?device=' + encodeURIComponent(deviceId) +
      (viewer ? '&viewerId=' + encodeURIComponent(viewer) : '') +
      (reloadNonce ? '&_r=' + reloadNonce : '');
    if (src !== currentSrc) {
      currentSrc = src;
      firstFired = false;
      playRejects = 0; playRejectNotified = false;
      lastTime = -1;
      lastDecoded = decodedFrames() || 0;
      lastProgressAt = Date.now();
      video.muted = true;
      video.playsInline = true;
      try { video.disableRemotePlayback = true; } catch (_) {}
      video.src = src;
    }
    if (video.paused && !playPending && Date.now() - playAttemptAt >= 1500) {
      playAttemptAt = Date.now();
      const srcAtPlay = currentSrc;
      let p = null;
      try { p = video.play(); } catch (_) {}
      if (p && p.then) {
        playPending = true;
        p.then(() => { playPending = false; }, e => {
          playPending = false;
          if (currentSrc !== srcAtPlay) return; // 已重载/停止的迟到拒绝不计数
          if (e && e.name === 'AbortError') return; // load/pause 打断，非 autoplay 拒绝
          // 自动播放被拒不能永远假装连接中：连续拒绝明确上报。
          if (++playRejects >= 6 && !playRejectNotified) {
            playRejectNotified = true;
            if (opts.onPlayRejected) opts.onPlayRejected();
          }
        });
      }
    }
  }

  function tick() {
    const deviceId = opts.getDeviceId ? opts.getDeviceId() : '';
    if (!opts.isActive() || !deviceId) { stop(); return; }
    if (Date.now() < retryAt) return;
    start(deviceId);
    // 同 src 重开/接管时 playing 事件可能不再触发（一直在播、只是
    // 表面被隐藏）：轮询里发现已在播就补发首帧，placeholder 不常驻。
    if (!firstFired && currentSrc && !video.paused && video.readyState >= 2 && video.videoWidth > 0) {
      firstFired = true;
      notePlayingSuccess();
      if (opts.onFirstFrame) opts.onFirstFrame(video.videoWidth, video.videoHeight);
    }
    // 进度监测：播放中 currentTime 长时间不动（分片断粮/播放器
    // 卡死）重载播放列表；首帧等待期给足 15 秒（采集启动+HLS
    // 首段约数秒），不误重载打断正常起播。
    const now = Date.now();
    if (Math.abs(video.currentTime - lastTime) > 0.01) {
      lastTime = video.currentTime;
      lastProgressAt = now;
    } else if (currentSrc && now - lastProgressAt > 15000) {
      if (opts.onError) opts.onError();
      if (opts.isActive()) reload(backoffMs(2000, ++errorCount)); // onError 已降级则不再重载
      return;
    }
    // live-edge 追赶：HLS 固有延迟 3~5 秒，seekable 边缘含未播
    // 分片，正常 lag 本就数秒；此前 lag>8 跳到边缘-1 过激，
    // 易跳过头再缓冲。落后 15 秒以上才跳（留 3 秒缓冲），
    // 8 秒以上小幅倍速追，不让触控对着几十秒前的旧画面。
    try {
      if (video.seekable && video.seekable.length && !video.paused) {
        const edge = video.seekable.end(video.seekable.length - 1);
        const lag = edge - video.currentTime;
        if (lag > 15) video.currentTime = Math.max(0, edge - 3);
        else video.playbackRate = lag > 8 ? 1.1 : 1;
      }
    } catch (_) {}
    const decoded = decodedFrames();
    if (decoded !== null && decoded > lastDecoded) {
      const delta = decoded - lastDecoded;
      lastDecoded = decoded;
      if (opts.onFrames) opts.onFrames(delta);
    }
  }

  if (video) {
    video.addEventListener('playing', () => {
      if (!currentSrc) return;
      notePlayingSuccess(); // 成功播放清 error/ended/play 连续计数
      if (firstFired || !video.videoWidth) return;
      firstFired = true;
      if (opts.onFirstFrame) opts.onFirstFrame(video.videoWidth, video.videoHeight);
    });
    // ended/stalled/error 分开计数退避重载，不无限快速重拉：
    // ended=服务端会话结束，error=拉流/解码错误，stalled=断粮。
    // 停止后（isActive 假）的迟到事件只停不计数、不重载。
    // 连续失败上报 onError 由上层计通道失败（成功首帧清零），
    // 凑满阈值降级/终态，不在本层无限重试冒充连接中。
    video.addEventListener('ended', () => {
      if (!currentSrc) return;
      if (!opts.isActive()) { stop(); return; }
      if (opts.onError) opts.onError();
      if (opts.isActive()) reload(backoffMs(1000, ++endedCount));
    });
    video.addEventListener('stalled', () => {
      if (!currentSrc || Date.now() - lastProgressAt <= 8000) return;
      if (!opts.isActive()) { stop(); return; }
      if (opts.onError) opts.onError();
      if (opts.isActive()) reload(backoffMs(2000, ++errorCount));
    });
    video.addEventListener('error', () => {
      if (!currentSrc) return;
      if (!opts.isActive()) { stop(); return; }
      if (opts.onError) opts.onError();
      if (opts.isActive()) reload(backoffMs(2000, ++errorCount));
    });
  }
  const timer = setInterval(tick, 500);
  tick();
  return {
    stop,
    // 重开/接管/模式切换：停掉旧播放并清重试等待与连续失败计数，
    // 下一轮 tick 以新会话重新拉播放列表，首帧回调重新触发显示。
    reset() {
      stop(); retryAt = 0; reloadNonce++;
      errorCount = 0; endedCount = 0;
      playRejects = 0; playRejectNotified = false; playAttemptAt = 0;
      try { video.playbackRate = 1; } catch (_) {}
    },
    get active() { return !!currentSrc; },
    destroy() { clearInterval(timer); stop(); },
  };
}
