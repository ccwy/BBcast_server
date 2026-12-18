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
    try { video.pause(); } catch (_) {}
    try { video.removeAttribute('src'); video.load(); } catch (_) {}
  }

  function reload(delayMs) {
    stop();
    retryAt = Date.now() + (delayMs || 1000);
  }

  function start(deviceId) {
    // viewerId 把播放列表请求绑到本页 JS 观看租约：服务端据此判
    // presence，JS 冻结后 AVPlayer 僵尸轮询不再抢 WS 路由/喂帧。
    const viewer = opts.getViewerId ? opts.getViewerId() : '';
    const src = '/api/live/hls/playlist.m3u8?device=' + encodeURIComponent(deviceId) +
      (viewer ? '&viewerId=' + encodeURIComponent(viewer) : '');
    if (src !== currentSrc) {
      currentSrc = src;
      firstFired = false;
      lastTime = -1;
      lastDecoded = decodedFrames() || 0;
      lastProgressAt = Date.now();
      video.muted = true;
      video.playsInline = true;
      try { video.disableRemotePlayback = true; } catch (_) {}
      video.src = src;
    }
    if (video.paused) {
      const p = video.play();
      if (p && p.catch) p.catch(() => {});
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
      reload(1000);
      return;
    }
    const decoded = decodedFrames();
    if (decoded !== null && decoded > lastDecoded) {
      const delta = decoded - lastDecoded;
      lastDecoded = decoded;
      if (opts.onFrames) opts.onFrames(delta);
    }
  }

  if (video) {
    video.addEventListener('playing', () => {
      if (!currentSrc || firstFired) return;
      firstFired = true;
      if (opts.onFirstFrame) opts.onFirstFrame(video.videoWidth, video.videoHeight);
    });
    video.addEventListener('error', () => {
      if (!currentSrc) return;
      if (opts.onError) opts.onError();
      reload(2000);
    });
  }
  const timer = setInterval(tick, 500);
  tick();
  return {
    stop,
    // 重开/接管/模式切换：停掉旧播放并清重试等待，下一轮 tick 以
    // 新会话重新拉播放列表，首帧回调重新触发显示 video 表面。
    reset() { stop(); retryAt = 0; },
    get active() { return !!currentSrc; },
    destroy() { clearInterval(timer); stop(); },
  };
}
