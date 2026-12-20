// AudioContext 自动播放解锁：多浏览器共享接管（B 打开录音页/实时画面
// 跟随 A 已开启的监听/对讲/音频）时本页没有用户手势，AudioContext 被
// 浏览器自动播放策略挂起（suspended），帧只能丢弃、B 无声而 A 正常。
// 无手势无法绕过策略：挂起时由调用方明确提示点击恢复，首次手势在此
// 同步 resume 并播一帧静音缓冲解锁 iOS Safari（只 resume 在 iOS 14
// 的 pointerdown 里不一定生效，touchend/click + 静音缓冲才可靠）。

// iOS 音频会话类别：WebAudio 默认 ambient（铃声通道），音量跟铃声
// 走且受静音开关管，与其它软件的媒体通道音量不一致，表现为网页
// 播放明显偏小（增益链再抬也只是在铃声通道内放大）。Safari 16.4+
// 的 navigator.audioSession 可切到 playback 媒体通道。playback 是
// 纯输出类别，持有期间 getUserMedia 会被拒/已采集轨道会被结束，
// 故对讲采集期间必须先切回 auto 交 WebKit 自管，采集结束再切回。
let captureAudioActive = false;
function setAudioSessionType(type) {
  try {
    const s = navigator.audioSession;
    if (s && s.type !== type) s.type = type;
  } catch (_) {}
}
export function claimPlaybackAudioSession() {
  if (!captureAudioActive && isTouchPlayback()) setAudioSessionType('playback');
}
export function setCaptureAudioSession(active) {
  captureAudioActive = !!active;
  if (isTouchPlayback()) setAudioSessionType(active ? 'auto' : 'playback');
  applyTalkPlaybackGain();
}

// 对讲采集期间播放增益：iOS 14 无 navigator.audioSession，
// getUserMedia 一开系统切语音会话（playAndRecord/语音处理），
// 扬声器播放被压低到听筒档，监听正常、对讲听对方明显变小。
// 采集期间把播放增益 3.2 抬到 6.4（限幅封顶不变，大信号不爆），
// 采集结束恢复。只对无 audioSession 的触屏设备（iOS 14 等），
// Safari 16.4+ 切 auto 后系统自管不额外抬。
const talkGainNodes = [];
function applyTalkPlaybackGain() {
  const boost = captureAudioActive && isTouchPlayback() &&
    !(navigator.audioSession);
  for (const g of talkGainNodes) {
    try { g.gain.value = boost ? 6.4 : 3.2; } catch (_) {}
  }
}

// 非手势恢复尝试节流：打断（来电/Siri/其它应用抢扬声器）把上下文
// 打到 suspended/interrupted 后，帧到达与状态变化都会反复触发恢复，
// 每上下文 2 秒最多试一次，通话结束即可自动复用同一上下文 resume，
// 不新建、不静默；手势恢复不节流，立即生效。
const lastResumeAttempt = new WeakMap();
export function resumeAudioContext(ctx, fromGesture) {
  claimPlaybackAudioSession(); // 打断后会话类别可能被重置，恢复时重申（采集期间自动跳过）
  if (!ctx || ctx.state === 'running' || ctx.state === 'closed') return;
  if (!fromGesture) {
    const now = Date.now();
    if (now - (lastResumeAttempt.get(ctx) || 0) < 2000) return;
    lastResumeAttempt.set(ctx, now);
  }
  if (fromGesture) {
    try {
      const src = ctx.createBufferSource();
      src.buffer = ctx.createBuffer(1, 1, ctx.sampleRate || 44100);
      src.connect(ctx.destination);
      src.start(0);
    } catch (_) {}
  }
  try {
    const p = ctx.resume();
    if (p && p.catch) p.catch(() => {});
  } catch (_) {}
}

// 任意手势都尝试解锁：pointerdown 在桌面足够，iOS 认 touchend/click，
// 键盘操作认 keydown。isActive 为假（未在听/对讲）时不创建/不恢复，
// 免得普通点击把已停的音频上下文又拉起来。
export function bindAudioUnlock(isActive, ensure) {
  const unlock = () => { if (isActive()) ensure(true); };
  document.addEventListener('pointerdown', unlock);
  document.addEventListener('pointerup', unlock);
  document.addEventListener('touchend', unlock);
  document.addEventListener('click', unlock);
  document.addEventListener('keydown', unlock);
  // 打断恢复：来电/Siri 结束后回页面（可见/聚焦/bfcache 恢复）时，
  // 仍开启的监听/对讲/实时音频先自动复用同一上下文 resume，恢复
  // 不了才由调用方提示点击，不静默装作正常。
  const recover = () => { if (isActive()) ensure(false); };
  document.addEventListener('visibilitychange', () => { if (!document.hidden) recover(); });
  window.addEventListener('pageshow', recover);
  window.addEventListener('focus', recover);
}

// 移动端播放增益：AAC 兜底攒批修复前，逐帧 decodeAudioData 的
// priming 填充让多份缓冲重叠排程、幅度叠加，听感变音但响度被抬高；
// 攒批去重叠后只剩单路原始电平（设备麦克风无 AGC，语音峰值常在
// -20dBFS 上下），手机扬声器上明显变小。触屏设备经增益+限幅恢复
// 响度，桌面保持直连不变。每上下文一条链。
// 限幅阈值必须贴近满刻度：上一版 gain 2.0（+6dB）配 threshold
// -18dB/ratio 8，语音电平增益后正落在压缩区被吃掉，净增益
// ≤2.5dB、峰值 -12dBFS 反被压到 -16.5dBFS，iOS 14 实测仍小。
// 现 gain 3.2（+10dB）+ threshold -4dB/ratio 16 真限幅：
// -20→-10、-12→约-3.9、-6→约-3.5、0→约-3.1dBFS，
// 小信号全额抬升、大信号只封顶不爆音。
const playbackChains = new WeakMap();
function isTouchPlayback() {
  return (navigator.maxTouchPoints || 0) > 0 || 'ontouchstart' in window;
}
export function connectPlaybackSource(ctx, src) {
  claimPlaybackAudioSession(); // 自动接管后首次出声也切媒体通道（采集期间自动跳过）
  if (!isTouchPlayback() || !ctx.createGain || !ctx.createDynamicsCompressor) {
    src.connect(ctx.destination);
    return;
  }
  let input = playbackChains.get(ctx);
  if (!input) {
    const gain = ctx.createGain();
    gain.gain.value = 3.2;
    talkGainNodes.push(gain);
    if (talkGainNodes.length > 4) talkGainNodes.shift();
    applyTalkPlaybackGain(); // 对讲中途建链也按采集态定增益
    const limiter = ctx.createDynamicsCompressor();
    limiter.threshold.value = -4;
    limiter.knee.value = 6;
    limiter.ratio.value = 16;
    limiter.attack.value = 0.002;
    limiter.release.value = 0.18;
    gain.connect(limiter);
    limiter.connect(ctx.destination);
    input = gain;
    playbackChains.set(ctx, input);
  }
  src.connect(input);
}

// 原生 <audio> 录音播放（iOS 14 无 AudioDecoder 直链路径）同路增益：
// 元素音量上限 1 且 iOS 不许脚本改 volume，不经 WebAudio 无法抬升。
// 必须在点击手势内同步调用（建上下文+resume+路由），否则上下文挂起
// 反而无声；同源直链无 CORS 静音问题。返回清理函数（断开+关上下文，
// 防 iOS 上下文数量上限），不适用/失败返回 null 且元素保持原生播放
// （createMediaElementSource 抛错发生在路由前，元素不受影响）。
export function boostMediaElement(el) {
  if (!isTouchPlayback()) return null;
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) return null;
  let ctx = null;
  try {
    ctx = new AC();
    if (!ctx.createMediaElementSource) { try { ctx.close(); } catch (_) {} return null; }
    resumeAudioContext(ctx, true);
    const src = ctx.createMediaElementSource(el);
    connectPlaybackSource(ctx, src);
    // 暂停/中断后上下文可能再挂起：每次播放尝试恢复（首次已在手势
    // 内解锁，后续 resume 不再需要手势；点原生控件播放本身也是手势）。
    el.addEventListener('play', () => resumeAudioContext(ctx, false));
    // 打断（来电/Siri）把上下文打到 suspended/interrupted 时元素可能
    // 还在“播放”却无声：状态变化与回页面时自动复用同一上下文恢复。
    ctx.onstatechange = () => { if (!el.paused) resumeAudioContext(ctx, false); };
    const recover = () => { if (!document.hidden && !el.paused) resumeAudioContext(ctx, false); };
    document.addEventListener('visibilitychange', recover);
    return () => {
      document.removeEventListener('visibilitychange', recover);
      try { src.disconnect(); } catch (_) {}
      try { const p = ctx.close(); if (p && p.catch) p.catch(() => {}); } catch (_) {}
    };
  } catch (_) {
    if (ctx) { try { ctx.close(); } catch (_) {} }
    return null;
  }
}
