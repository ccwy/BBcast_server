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
// 设备端权限原因 -> 各页统一的提示文案（通讯录页同款：工具栏红色小字，见各页 *Msg）。
// 设备回中文标签或原因码都映射到多语言键，不再原样透传中文/原因码（如 no_record_audio）。
const PERM_TIP_BY_LABEL = {
  '通讯录': 'contacts_perm_tip', '通讯录写入': 'contacts_perm_tip',
  '短信': 'sms_perm_tip', '短信读取': 'sms_perm_tip', '短信发送': 'sms_perm_tip',
  '通话记录': 'calls_perm_tip', '通话记录写入': 'calls_perm_tip',
  '相册': 'gallery_perm_tip', '所有文件访问权限': 'files_perm_tip',
  '麦克风': 'rec_perm_tip', '录音': 'rec_perm_tip',
  '相机': 'camera_perm_tip', '定位': 'loc_perm_tip', '安装应用': 'install_perm_tip',
};
export function friendlyError(e) {
  const s = String((e && e.message) || e || '');
  if (s === 'no_record_audio' || s === 'no_permission') return t(s === 'no_record_audio' ? 'rec_perm_tip' : 'err_permission');
  const label = (s.match(/设备未授予「([^」]+)」/) || [])[1];
  if (label && PERM_TIP_BY_LABEL[label]) return t(PERM_TIP_BY_LABEL[label]);
  if (/设备未授予相机权限|未允许使用摄像头/.test(s)) return t('camera_perm_tip');
  if (/^设备(没有|不支持)/.test(s)) return s;
  if (/notallowederror|permission denied by browser/i.test(s)) return t('rec_browser_mic_perm');
  if (/permission denied|permission denial|requires android\.permission|securityexception|not granted|未授予|没有.*权限|权限/i.test(s)) return t('err_permission');
  if (/device offline|设备离线/i.test(s)) return t('err_device_offline');
  if (/no device|unknown device|device not found|暂无设备/i.test(s)) return t('err_no_device');
  if (/timeout|timed out|超时/i.test(s)) return t('err_device_timeout');
  if (/failed to fetch|networkerror|network error/i.test(s)) return t('err_network');
  return s || t('err_unknown');
}

/** 当前设备某权限是否已授予（读设备上报 state.perms）：true/false，未上报/离线返回 null 不误报。 */
export async function permGranted(id) {
  try {
    const r = await api('/api/state');
    if (!r.ok) return null;
    const j = await r.json().catch(() => ({}));
    if (j.offline || !Array.isArray(j.perms)) return null;
    const p = j.perms.find(x => x.id === id);
    return p ? !!p.granted : null;
  } catch (_) { return null; }
}

/** 多个权限任一已授予即 true（如相册在低版本安卓合并为 storage）；都未上报返回 null。 */
export async function permGrantedAny(ids) {
  try {
    const r = await api('/api/state');
    if (!r.ok) return null;
    const j = await r.json().catch(() => ({}));
    if (j.offline || !Array.isArray(j.perms)) return null;
    const found = ids.map(id => j.perms.find(x => x.id === id)).filter(Boolean);
    if (!found.length) return null;
    return found.some(p => !!p.granted);
  } catch (_) { return null; }
}

export async function getData(url, params) {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== null && v !== '') q.set(k, v);
  }
  const s = q.toString();
  return read(await api(url + (s ? '?' + s : '')));
}

export async function postData(url, body, signal) {
  return read(await api(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
    signal,
  }));
}

export async function postFormData(url, formData) {
  return read(await api(url, { method: 'POST', body: formData }));
}
