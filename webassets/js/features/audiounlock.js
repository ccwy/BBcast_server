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
