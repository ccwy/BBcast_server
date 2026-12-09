// 设备能力接口封装：统一处理鉴权、错误提示与 {ok,data,reason} 结构。
import { api } from './auth.js';

async function read(r) {
  let j = null;
  try { j = await r.json(); } catch (_) {}
  if (!r.ok) throw new Error((j && j.reason) || ('HTTP ' + r.status));
  if (!j || j.ok === false) throw new Error((j && j.reason) || 'device error');
  return j.data || {};
}

export async function getData(url, params) {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== null && v !== '') q.set(k, v);
  }
  const s = q.toString();
  return read(await api(url + (s ? '?' + s : '')));
}

export async function postData(url, body) {
  return read(await api(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
  }));
}

// 把设备回传的 Base64 图片转成可直接放进 <img> 的 data URL。
export const imageUrl = (b64, mime = 'image/jpeg') => 'data:' + mime + ';base64,' + b64;
