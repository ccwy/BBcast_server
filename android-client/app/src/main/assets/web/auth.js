// 设备授权：拿到本设备的令牌后，所有接口和实时连接都带上它。
// 每个请求都带 X-BB-Lang：电视按网页的语言返回文字（i18n.js）
import { LANG } from './i18n.js';

const KEY = 'bbcast-token';
let token = localStorage.getItem(KEY);

function save(t) { token = t; localStorage.setItem(KEY, t); return t; }

// 令牌失效（设备被电视移除、二维码重新生成）：清掉后重新走授权流程
export function forget() { token = null; localStorage.removeItem(KEY); }

async function post(url, body) {
  const r = await fetch(url, { method: 'POST', body: body && JSON.stringify(body), headers: { 'X-BB-Lang': LANG } });
  return { ok: r.ok, body: await r.json() };
}

// 依次尝试：本地已有令牌（先确认没被移除）→ 扫码带来的配对码 → 请电视上的人允许（最多等 60 秒）。
// onWaiting：开始等待电视确认时调用；失败时抛出带原因的错误
export async function authorize(onWaiting) {
  if (token) {
    const r = await fetch('/api/whoami', { headers: { 'X-BB-Token': token } });
    if (r.ok) return token;
    if (r.status !== 401) throw new Error(await r.text());
    forget();
  }
  const key = new URLSearchParams(location.hash.slice(1)).get('k');
  if (key) {
    // 配对码不留在地址栏和浏览历史里
    history.replaceState(null, '', location.pathname);
    const r = await post('/api/pair', { key });
    if (r.ok) return save(r.body.token);
    // 二维码已失效（电视上重新生成过）：改为请电视上的人允许
  }
  onWaiting();
  const r = await post('/api/pair/request');
  if (r.ok) return save(r.body.token);
  // denied：电视上点了拒绝或 60 秒没人操作（其他原因如“请稍后再试”直接显示）
  throw Object.assign(new Error(r.body.reason), { denied: r.body.denied });
}

// 带令牌的 fetch；返回 401 说明令牌已失效，清掉后刷新页面重新授权
export async function api(url, opts = {}) {
  const r = await fetch(url, { ...opts, headers: { ...opts.headers, 'X-BB-Token': token, 'X-BB-Lang': LANG } });
  if (r.status === 401) { forget(); location.reload(); }
  return r;
}

// 无法加请求头的场景（WebSocket、下载链接）用网址参数传令牌
export function tokenQuery() { return `t=${encodeURIComponent(token)}`; }
