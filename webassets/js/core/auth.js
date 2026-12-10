// 认证守卫 + API 封装（被所有需要登录的页面通过 core/devices、components/nav 间接引入）
const TOKEN_KEY = 'bbcast-token';

export const token = () => localStorage.getItem(TOKEN_KEY);
export function forget() {
  localStorage.removeItem(TOKEN_KEY);
  // 换账号时不要沿用上一个账号的设备选择；devices.js 会用服务端会话重新初始化。
  localStorage.removeItem('bbcast-device-id');
}

if (!token()) {
  location.replace('/login');
  throw new Error('no token');
}

export async function api(url, opts = {}) {
  const r = await fetch(url, { ...opts, headers: { ...(opts.headers || {}), 'X-BB-Token': token() } });
  if (r.status === 401) { forget(); location.replace('/login'); throw new Error('unauthorized'); }
  return r;
}

export const tokenQuery = () => 't=' + encodeURIComponent(token() || '');

export async function logout() {
  try { await api('/api/logout', { method: 'POST' }); } catch (_) {}
  forget();
  location.replace('/login');
}
