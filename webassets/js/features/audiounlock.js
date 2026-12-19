// AudioContext 自动播放解锁：多浏览器共享接管（B 打开录音页/实时画面
// 跟随 A 已开启的监听/对讲/音频）时本页没有用户手势，AudioContext 被
// 浏览器自动播放策略挂起（suspended），帧只能丢弃、B 无声而 A 正常。
// 无手势无法绕过策略：挂起时由调用方明确提示点击恢复，首次手势在此
// 同步 resume 并播一帧静音缓冲解锁 iOS Safari（只 resume 在 iOS 14
// 的 pointerdown 里不一定生效，touchend/click + 静音缓冲才可靠）。

export function resumeAudioContext(ctx, fromGesture) {
  if (!ctx || ctx.state === 'running' || ctx.state === 'closed') return;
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
}

// 移动端实时播放增益：AAC 兜底攒批修复前，逐帧 decodeAudioData 的
// priming 填充让多份缓冲重叠排程、幅度叠加，听感变音但响度被抬高；
// 攒批去重叠后只剩单路原始电平，手机扬声器上明显变小。播放链此前
// BufferSource 直连 destination、无增益级。触屏设备经增益+限幅压缩
// 恢复响度（大信号被压住不爆音），桌面保持直连不变。每上下文一条链。
const playbackChains = new WeakMap();
export function connectPlaybackSource(ctx, src) {
  const touch = (navigator.maxTouchPoints || 0) > 0 || 'ontouchstart' in window;
  if (!touch || !ctx.createGain || !ctx.createDynamicsCompressor) {
    src.connect(ctx.destination);
    return;
  }
  let input = playbackChains.get(ctx);
  if (!input) {
    const gain = ctx.createGain();
    gain.gain.value = 2.0;
    const limiter = ctx.createDynamicsCompressor();
    limiter.threshold.value = -18;
    limiter.knee.value = 18;
    limiter.ratio.value = 8;
    limiter.attack.value = 0.003;
    limiter.release.value = 0.25;
    gain.connect(limiter);
    limiter.connect(ctx.destination);
    input = gain;
    playbackChains.set(ctx, input);
  }
  src.connect(input);
}
