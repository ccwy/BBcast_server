// 设备能力接口封装：统一处理鉴权、错误提示与 {ok,data,reason} 结构。
import { api } from './auth.js';
import { t } from './i18n.js';

async function read(r) {
  let j = null;
  try { j = await r.json(); } catch (_) {}
  if (!r.ok) throw new Error((j && j.reason) || ('HTTP ' + r.status));
  if (!j || j.ok === false) throw new Error((j && j.reason) || 'device error');
  return j.data || {};
}

// 把设备/服务端返回的原始错误翻译成用户能看懂的提示：
// 未授权、设备离线、无设备、超时、网络异常各给一条明确说明，而不是直接抛 Permission Denial。
export function friendlyError(e) {
  const s = String((e && e.message) || e || '');
  // 设备端已经给出中文的可读原因（如“设备未授予「相册」权限”）时原样展示
  if (/^设备(未授予|没有|不支持)/.test(s)) return s;
  if (/permission denial|requires android\.permission|securityexception|not granted|未授予|没有.*权限|权限/i.test(s)) return t('err_permission');
  if (/device offline|设备离线/i.test(s)) return t('err_device_offline');
  if (/no device|unknown device|device not found|暂无设备/i.test(s)) return t('err_no_device');
  if (/timeout|timed out|超时/i.test(s)) return t('err_device_timeout');
  if (/failed to fetch|networkerror|network error/i.test(s)) return t('err_network');
  return s || t('err_unknown');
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
