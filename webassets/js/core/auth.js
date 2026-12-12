// 认证守卫 + API 封装（被所有需要登录的页面通过 core/devices、components/nav 间接引入）
//
// 会话安全：登录态只保存在服务端下发的 HttpOnly Cookie（bbcast_sess）里。
// 前端不再把 token 写进 localStorage，也不再用 X-BB-Token 请求头——
// HttpOnly Cookie 对页面 JS 不可见，即使被注入脚本（XSS）也无法窃取会话令牌。
// 浏览器会对同源请求（fetch / XHR / WebSocket / img / video / 下载）自动携带该 Cookie。
export function forget() {
  // 换账号时不要沿用上一个账号的设备选择；devices.js 会用服务端会话重新初始化。
  try { localStorage.removeItem('bbcast-device-id'); } catch (_) {}
}

export async function api(url, opts = {}) {
  // 依赖浏览器自动携带同源 HttpOnly Cookie，不再附加任何 token 头。
  const r = await fetch(url, { credentials: 'same-origin', ...opts });
  if (r.status === 401) { forget(); location.replace('/login'); throw new Error('unauthorized'); }
  return r;
}

export async function logout() {
  try { await api('/api/logout', { method: 'POST' }); } catch (_) {}
  forget();
  location.replace('/login');
}
