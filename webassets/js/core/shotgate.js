// 截屏按钮门控（实时画面页/录屏页共用）：设备端一次性截屏通道顺序为
// 无障碍（Android 11+ takeScreenshot）→ ADB screencap → 已授权投影截帧。
// 仅剩投影通道时，屏幕采集占用同一 VirtualDisplay 输出面（实时采集进行中
// 投影截帧挂载必失败；投影录屏中挂载会抢占录制输出面），截屏必须禁用。
// 权限三态：true 已确认可用 / false 已确认不可用 / null 未上报未知——
// 未知按放行（与 permOk 口径一致），只在确认无无障碍/ADB 通道时禁用。
export function screenshotBlockedByCapture({ captureInUse, screen, adb, sdk, accessibility }) {
  if (!captureInUse || screen !== true || adb !== false) return false;
  // 无障碍截屏通道不可用：已确认未绑定，或系统低于 Android 11 无此 API。
  return accessibility === false || (sdk > 0 && sdk < 30);
}
