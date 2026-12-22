// 诊断日志、客户端权限、设备状态面板、设备操作
import { api } from '../core/auth.js';
import { currentDeviceId, deviceNoticeKey, deviceOnline, onDevicesChange } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';
import { friendlyError } from '../core/remote.js';

let tv = null;
const localLines = [];
// 权限名按客户端上报的 id/nameCode 用网页语言包显示，不再用设备上报的中文 name
// （英文界面曾整列显示中文）；未知 id 回退设备上报名称。
const permName = p => {
  const key = 'perm_name_' + (p.nameCode || p.id);
  const v = t(key);
  return v === key ? (p.name || p.id) : v;
};
// detail 同理按 detailCode 显示；旧客户端只上报中文 detail 时按已知文案映射
const PERM_DETAIL_CN = {
  '仅读取已授权': 'perm_detail_sms_read_only', '仅发送已授权': 'perm_detail_sms_send_only',
  '已授权': 'perm_detail_adb_authorized', '未授权': 'perm_detail_adb_unauthorized',
  'ADB 调试未开启': 'perm_detail_adb_disabled', 'USB 调试未开启': 'perm_detail_adb_disabled', '5555 端口未监听': 'perm_detail_adb_port_closed',
};
const permDetail = p => {
  if (p.detailCode) {
    const key = 'perm_detail_' + p.detailCode;
    const v = t(key);
    if (v !== key) return v;
  }
  if (p.detail && PERM_DETAIL_CN[p.detail]) return t(PERM_DETAIL_CN[p.detail]);
  return p.detail || '';
};

export const getTv = () => tv;
export function resetDiag() {
  tv = null;
  resetGrantAllState();
  // 切设备清旧权限列表，不等新设备首帧 state 才替换，避免误看旧设备权限。
  const list = document.getElementById('livePermList');
  if (list) list.textContent = '';
  syncGrantAllBtn();
}

/**
 * 设备权限闸门：读设备 state 里上报的 perms（id 见客户端 Perms.list）。
 * 返回 true/false；设备尚未上报该权限（旧版客户端）时返回 null，按“未知”放行。
 */
export function permOk(id) {
  const arr = (tv && tv.perms) || null;
  if (!arr) return null;
  const p = arr.find(x => x.id === id);
  return p ? !!p.granted : null;
}

/**
 * 无障碍是否已绑定可实际执行：权限项 accessibility 含进程启动宽限/自恢复中
 * 的“按已开启算”，那时服务实例可能还没绑上，三键/触控点了必失败。
 * 状态帧带 accessibilityReady 时以它为准；未带（旧帧）回退权限项。
 */
export function accessibilityReady() {
  if (tv && typeof tv.accessibilityReady === 'boolean') return tv.accessibilityReady;
  return permOk('accessibility');
}

export function applyState(m) {
  tv = m;
  syncGrantAllState(m);
  renderPerms(m);
  renderDevStatus(m);
  renderDiag(m);
}

function dvNet(code) {
  if (code === 'wifi') return t('net_wifi');
  if (code === 'cell') return t('net_cell');
  if (code === 'eth') return t('net_eth');
  return t('net_none');
}

// 开机自启开关：请求进行中用本地值覆盖，避免状态帧刷新把它闪回旧值
let autoStartPending = null;

function autoStartRow(dev) {
  const row = document.createElement('div');
  row.className = 'dev-line dev-switch';
  const k = document.createElement('span');
  k.className = 'dev-k';
  k.textContent = t('dv_autostart');
  const label = document.createElement('label');
  label.className = 'form-check form-switch dev-switch-ctl';
  const input = document.createElement('input');
  input.type = 'checkbox';
  input.className = 'form-check-input';
  input.setAttribute('role', 'switch');
  const known = typeof dev.autoStart === 'boolean'; // 旧版本客户端不上报该字段：开关置灰
  input.checked = autoStartPending !== null ? autoStartPending : (known ? dev.autoStart : false);
  input.disabled = !known || autoStartPending !== null || !currentDeviceId();
  input.dataset.known = known ? '1' : '0';
  input.title = known ? '' : t('dev_wait');
  input.onchange = () => setAutoStart(input);
  label.appendChild(input);
  row.appendChild(k);
  row.appendChild(label);
  return row;
}

async function setAutoStart(input) {
  const notice = deviceNoticeKey();
  if (notice) { input.checked = !input.checked; const info = document.getElementById('liveInfo'); if (info) info.textContent = t(notice); return; }
  const want = input.checked;
  autoStartPending = want;
  input.disabled = true;
  try {
    const r = await api('/api/device/op', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ op: 'boot_autostart', args: { on: want } }) });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status));
    const got = j.data && typeof j.data.autoStart === 'boolean' ? j.data.autoStart : want;
    autoStartPending = null;
    input.checked = got;
  } catch (e) {
    autoStartPending = null;
    input.checked = !want; // 失败回滚
  } finally {
    input.disabled = input.dataset.known !== '1';
  }
}

// 诊断日志开关：默认开启，由服务端控制关闭；设备离线时服务端记住，上线握手后自动同步
let diagPending = null;

// 开关状态来自设备 state 的顶层 diag（dev 里没有这个字段，之前取 dev.diag 永远 undefined → 开关一直置灰）
function diagRow(state) {
  const row = document.createElement('div');
  row.className = 'dev-line dev-switch';
  const k = document.createElement('span');
  k.className = 'dev-k';
  k.textContent = t('dv_diag');
  const label = document.createElement('label');
  label.className = 'form-check form-switch dev-switch-ctl';
  const input = document.createElement('input');
  input.type = 'checkbox';
  input.className = 'form-check-input';
  input.setAttribute('role', 'switch');
  const known = typeof state.diag === 'boolean'; // 旧版客户端不上报该字段：开关置灰
  input.checked = diagPending !== null ? diagPending : (known ? state.diag : true);
  input.disabled = !known || diagPending !== null || !currentDeviceId();
  input.title = known ? t('diag_hint') : t('dev_wait');
  input.onchange = () => setDiag(input);
  label.appendChild(input);
  row.appendChild(k);
  row.appendChild(label);
  return row;
}

async function setDiag(input) {
  const id = currentDeviceId();
  if (!id) return;
  const want = input.checked;
  diagPending = want;
  input.disabled = true;
  try {
    const r = await api('/api/device/diag', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id, on: want }) });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    diagPending = null;
    input.checked = j.diag !== false;
  } catch (e) {
    diagPending = null;
    input.checked = !want; // 失败回滚
  } finally {
    input.disabled = false;
  }
}

function fmtUptime(sec) {
  const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60);
  if (d > 0) return t('dv_uptime_dhm', d, h, m);
  if (h > 0) return t('dv_uptime_hm', h, m);
  return t('dv_uptime_m', m);
}

function renderDevStatus(m) {
  const box = document.getElementById('liveDevStatus');
  if (!box) return;
  const d = (m && m.dev) || null;
  box.textContent = '';
  if (!d) {
    const e = document.createElement('div');
    e.className = 'text-secondary small';
    e.textContent = t('dev_wait');
    box.appendChild(e);
    return;
  }
  box.appendChild(autoStartRow(d));
  box.appendChild(diagRow(m));
  const rows = [];
  const add = (label, val, level) => { if (val === undefined || val === null || val === '') return; rows.push({ label, val: String(val), level }); };
  const pct = v => (typeof v === 'number' && v >= 0 && v <= 100) ? v : null;
  add(t('dv_name'), d.name);
  add(t('dv_device_id'), d.deviceId);
  // 型号显示品牌+型号（型号已含品牌时不重复拼），不是入网型号
  const brandModel = [d.brand, d.model].filter(Boolean).join(' ').trim();
  add(t('dv_model'), (d.brand && d.model && String(d.model).toLowerCase().startsWith(String(d.brand).toLowerCase())) ? d.model : brandModel);
  add(t('dv_os'), d.os);
  add(t('dv_abi'), (d.abi || '') + (d.cores ? (' · ' + d.cores + t('dv_cores')) : ''));
  add(t('dv_screen'), d.screen);
  add(t('dv_net'), dvNet(d.netType));
  add(t('dv_conn_ip'), d.connIp);
  add(t('dv_carrier'), d.carrier);
  // WiFi：有名称显示名称；拿不到按原因码明示（需定位权限/定位未开启/未连接），不留空白。
  // 旧客户端只上报名称或 '—'，无原因码时原样显示。
  if (d.wifiReason && d.wifiReason !== 'ok') {
    const rk = 'dv_wifi_' + d.wifiReason;
    add(t('dv_wifi'), t(rk) === rk ? t('dv_wifi_unknown') : t(rk));
  } else {
    add(t('dv_wifi'), d.wifi || '—');
  }
  const restricted = (v, st) => st === 'restricted' || v === '受限' ? t('dv_restricted') : (v || '—');
  add(t('dv_phone'), restricted(d.phone, d.phoneState));
  add(t('dv_imei'), restricted(d.imei, d.imeiState));
  if (d.rx || d.tx) add(t('dv_traffic'), '↑' + (d.tx || '-') + '  ↓' + (d.rx || '-'));
  add(t('dv_cpu'), (d.cpu != null ? d.cpu : 0) + '%', pct(d.cpu));
  add(t('dv_mem'), (d.memUsed || '-') + ' / ' + (d.memTotal || '-') + ' (' + (d.memPct || 0) + '%)', pct(d.memPct));
  add(t('dv_storage'), (d.stoUsed || '-') + ' / ' + (d.stoTotal || '-') + ' (' + (d.stoPct || 0) + '%)', pct(d.stoPct));
  add(t('dv_appcpu'), (d.appCpu != null ? d.appCpu : 0) + '%', pct(d.appCpu));
  add(t('dv_appmem'), d.appMem);
  add(t('dv_appver'), d.appVer);
  add(t('dv_batt'), (d.battPct != null ? (d.battPct + '%') : '—') + (d.charging ? (' · ' + t('dv_charging')) : ''));
  add(t('dv_uptime'), typeof d.uptimeSec === 'number' ? fmtUptime(d.uptimeSec) : d.uptime);
  for (const r of rows) {
    const line = document.createElement('div');
    line.className = 'dev-line';
    const k = document.createElement('span');
    k.className = 'dev-k';
    k.textContent = r.label;
    const v = document.createElement('span');
    v.className = 'dev-v';
    v.textContent = r.val;
    if (r.level != null) v.style.color = (r.level >= 85 ? 'var(--bb-bad)' : (r.level >= 60 ? 'var(--bb-warn)' : 'var(--bb-ok)'));
    line.appendChild(k);
    line.appendChild(v);
    box.appendChild(line);
  }
}

async function askPairCode() {
  // 浏览器不能打开设备的系统设置，也不能替系统弹出配对码。把顺序写清楚，避免用户只看到一个“要 6 位码”的输入框。
  const fallback = () => (window.prompt(t('adb_pair_prompt')) || '').trim();
  if (typeof HTMLDialogElement === 'undefined' || !document.body) return fallback();
  return new Promise(resolve => {
    const dlg = document.createElement('dialog');
    dlg.className = 'bb-pair-dialog';
    dlg.innerHTML = `
      <div class="bb-pair-head">
        <strong>${t('adb_pair_title')}</strong>
        <button type="button" class="btn btn-sm btn-outline-secondary py-0 bb-btn-icon-only bb-modal-close" data-close title="${t('adb_pair_cancel')}" aria-label="${t('adb_pair_cancel')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" aria-hidden="true" focusable="false"><path d="M6 6l12 12M18 6L6 18"/></svg></button>
      </div>
      <div class="bb-pair-body">
        <p>${t('adb_pair_help')}</p>
        <ol>
          <li>${t('adb_pair_step_wifi')}</li>
          <li>${t('adb_pair_step_open')}</li>
          <li>${t('adb_pair_step_show')}</li>
          <li>${t('adb_pair_step_keep')}</li>
        </ol>
        <label class="bb-pair-label">${t('adb_pair_code_label')}</label>
        <input class="bb-pair-input" inputmode="numeric" autocomplete="one-time-code" maxlength="6" placeholder="000000">
        <p class="bb-pair-error" hidden>${t('adb_pair_code_invalid')}</p>
      </div>
      <div class="bb-pair-actions">
        <button type="button" class="btn btn-sm btn-outline-secondary" data-close>${t('adb_pair_cancel')}</button>
        <button type="button" class="btn btn-sm btn-outline-primary" data-ok>${t('adb_pair_start')}</button>
      </div>`;
    document.body.appendChild(dlg);
    const input = dlg.querySelector('.bb-pair-input');
    const err = dlg.querySelector('.bb-pair-error');
    let done = false;
    const finish = value => {
      if (done) return;
      done = true;
      try { dlg.close(); } catch (_) {}
      dlg.remove();
      resolve(value);
    };
    dlg.querySelectorAll('[data-close]').forEach(b => b.addEventListener('click', () => finish(null)));
    dlg.addEventListener('cancel', e => { e.preventDefault(); finish(null); });
    dlg.querySelector('[data-ok]').addEventListener('click', () => {
      const code = (input.value || '').trim();
      if (!/^\d{6}$/.test(code)) {
        err.hidden = false;
        input.focus();
        return;
      }
      finish(code);
    });
    input.addEventListener('keydown', e => {
      if (e.key === 'Enter') { e.preventDefault(); dlg.querySelector('[data-ok]').click(); }
    });
    try { dlg.showModal(); } catch (_) { dlg.remove(); resolve(fallback()); return; }
    input.focus();
  });
}

async function pairAdb(row) {
  const info = document.getElementById('liveInfo');
  if (!tv || Number(tv.sdk) < 30) {
    if (info) info.textContent = t('adb_pair_unsupported');
    return;
  }
  const notice = deviceNoticeKey();
  if (notice) { if (info) info.textContent = t(notice); return; }
  if (row.dataset.busy === '1') return;
  row.dataset.busy = '1';
  row.style.opacity = '0.55';
  // 由服务端发起：先让设备打开系统无线调试页，并保持在那里；
  // 用户在手机/电脑的本页输入配对码，避免设备切回 App 导致配对码失效。
  try {
    await api('/api/device/op', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ op: 'adb_pair_prepare' }),
    });
  } catch (_) {}
  let code;
  try {
    code = await askPairCode();
  } finally {
    if (code == null) { delete row.dataset.busy; row.style.opacity = ''; }
  }
  if (code == null) return;
  if (!/^\d{6}$/.test(code)) {
    if (info) info.textContent = t('adb_pair_code_invalid');
    delete row.dataset.busy;
    row.style.opacity = '';
    return;
  }
  if (info) info.textContent = t('adb_pairing');
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ op: 'adb_pair', args: { code } }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error(j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status));
    if (info) info.textContent = t('adb_pair_ok');
  } catch (e) {
    if (info) info.textContent = t('adb_pair_fail') + ': ' + friendlyError(e);
  } finally {
    delete row.dataset.busy;
    row.style.opacity = '';
  }
}

async function requestPermission(p, row) {
  const info = document.getElementById('liveInfo');
  const notice = deviceNoticeKey();
  if (notice) {
    if (info) info.textContent = t(notice);
    return;
  }
  if (row.dataset.busy === '1') return;
  row.dataset.busy = '1';
  row.style.opacity = '0.55';
  if (info) info.textContent = t('perm_request_wait');
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ op: 'perm_request', args: { id: p.id } }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) {
      throw new Error(j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status));
    }
    if (info) info.textContent = t('perm_request_sent', permName(p));
  } catch (e) {
    if (info) info.textContent = t('perm_request_fail', friendlyError(e));
  } finally {
    delete row.dataset.busy;
    row.style.opacity = '';
  }
}


// 一键授权按钮：手动触发，不受看门狗 adbGrant 开关控制；
// root 已授权时 root 静默优先，其后 ADB->无障碍->弹窗。
// 点击后保持禁用，直到客户端任务结束上报 state（成功/失败都报）
// 经服务端转发到本页才解锁；自动一键授权运行中同样禁用防连点。
// 断线帧、状态停更 20 秒、无状态回执 60 秒、任务超 45 分钟均解锁兜底。
let grantAllSending = false;
let grantAllPending = false;
let grantAllRemoteRunning = false;
let grantAllSeenSeq = 0;
let grantAllPendingBaseSeq = 0;
let grantAllPendingSeq = 0;
let grantAllCompletedSeq = 0;
let grantAllSeenRunning = false;
let grantAllPendingTimer = null;
let grantAllStaleTimer = null;
let grantAllMaxTimer = null;
let grantAllCancelSending = false;
let grantAllCancelling = false;
let grantAllCancelTimer = null;

function clearGrantAllTimers() {
  if (grantAllPendingTimer) clearTimeout(grantAllPendingTimer);
  if (grantAllStaleTimer) clearTimeout(grantAllStaleTimer);
  if (grantAllMaxTimer) clearTimeout(grantAllMaxTimer);
  if (grantAllCancelTimer) clearTimeout(grantAllCancelTimer);
  grantAllPendingTimer = grantAllStaleTimer = grantAllMaxTimer = grantAllCancelTimer = null;
}
function unlockGrantAll() {
  grantAllSending = false;
  grantAllPending = false;
  grantAllRemoteRunning = false;
  grantAllSeenRunning = false;
  grantAllPendingSeq = 0;
  grantAllCancelSending = false;
  grantAllCancelling = false;
  clearGrantAllTimers();
  syncGrantAllBtn();
}
function resetGrantAllState() {
  grantAllSeenSeq = 0;
  grantAllPendingBaseSeq = 0;
  grantAllCompletedSeq = 0;
  unlockGrantAll();
}
function armGrantAllMaxTimer() {
  if (grantAllMaxTimer) return;
  grantAllMaxTimer = setTimeout(unlockGrantAll, 45 * 60 * 1000);
}
function armGrantAllStaleTimer() {
  if (grantAllStaleTimer) clearTimeout(grantAllStaleTimer);
  grantAllStaleTimer = setTimeout(unlockGrantAll, 20 * 1000);
}
function syncGrantAllState(m) {
  if (!m || typeof m !== 'object') return;
  if (m.offline) { unlockGrantAll(); return; }
  const seq = typeof m.permGrantAllSeq === 'number' ? m.permGrantAllSeq : 0;
  if (seq > 0 && seq < grantAllSeenSeq) {
    // 客户端进程重启后 seq 从头计数：按新纪元处理，不拿旧 seq 卡解锁。
    grantAllSeenSeq = seq;
    grantAllCompletedSeq = 0;
    if (grantAllPending) grantAllPendingBaseSeq = 0;
  } else if (seq > grantAllSeenSeq) grantAllSeenSeq = seq;
  if (m.permGrantAllRunning === true) {
    grantAllRemoteRunning = true;
    if (grantAllPending) grantAllSeenRunning = true;
    if (grantAllPendingTimer) { clearTimeout(grantAllPendingTimer); grantAllPendingTimer = null; }
    armGrantAllStaleTimer();
    armGrantAllMaxTimer();
    syncGrantAllBtn();
    return;
  }
  if (m.permGrantAllRunning !== false) return;
  const wasRunning = grantAllRemoteRunning;
  grantAllRemoteRunning = false;
  if (grantAllStaleTimer) { clearTimeout(grantAllStaleTimer); grantAllStaleTimer = null; }
  const finished = seq > 0 && (seq > grantAllPendingBaseSeq ||
    (grantAllPendingSeq > 0 && seq >= grantAllPendingSeq));
  if ((grantAllPending && (finished || grantAllSeenRunning)) || grantAllCancelling) {
    grantAllCompletedSeq = Math.max(grantAllCompletedSeq, seq);
    const info = document.getElementById('liveInfo');
    if (info) {
      info.textContent = m.permGrantAllCancelled === true
        ? t('perm_grant_all_cancelled', m.permGrantAllRemaining || 0)
        : m.permGrantAllOk === true
          ? t('perm_grant_all_done')
          : t('perm_grant_all_done_remaining', m.permGrantAllRemaining || 0);
    }
    unlockGrantAll();
    return;
  }
  if (wasRunning && !grantAllPending) unlockGrantAll();
  else syncGrantAllBtn();
}
async function grantAllPerms() {
  const info = document.getElementById('liveInfo');
  const notice = deviceNoticeKey();
  if (notice) { if (info) info.textContent = t(notice); return; }
  if (grantAllSending || grantAllPending || grantAllRemoteRunning) return;
  grantAllSending = true;
  grantAllPending = true;
  grantAllCancelling = false;
  grantAllSeenRunning = false;
  grantAllPendingBaseSeq = grantAllSeenSeq;
  grantAllPendingSeq = 0;
  syncGrantAllBtn();
  armGrantAllMaxTimer();
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ op: 'perm_grant_all' }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error(j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status));
    grantAllSending = false;
    const seq = j.data && typeof j.data.seq === 'number' ? j.data.seq : 0;
    if (seq > 0) grantAllPendingSeq = seq;
    // 任务极快结束时结束帧可能先于下发响应到达，已解锁则不重新锁。
    if (seq > 0 && grantAllCompletedSeq >= seq) {
      unlockGrantAll();
      return;
    }
    if (info) info.textContent = t('perm_grant_all_sent');
    if (!grantAllRemoteRunning) {
      if (grantAllPendingTimer) clearTimeout(grantAllPendingTimer);
      grantAllPendingTimer = setTimeout(() => {
        if (!grantAllRemoteRunning) unlockGrantAll();
      }, 60 * 1000);
    }
    syncGrantAllBtn();
  } catch (e) {
    unlockGrantAll();
    if (info) info.textContent = t('perm_grant_all_fail') + ': ' + friendlyError(e);
  }
}
async function cancelGrantAllPerms() {
  const info = document.getElementById('liveInfo');
  if (grantAllSending || grantAllCancelSending || grantAllCancelling) return;
  if (!(grantAllPending || grantAllRemoteRunning)) return;
  grantAllCancelSending = true;
  grantAllCancelling = true;
  syncGrantAllBtn();
  if (info) info.textContent = t('perm_grant_all_cancelling');
  try {
    const r = await api('/api/device/op', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ op: 'perm_grant_all_cancel' }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error(j.reason || (j.data && j.data.reason) || ('HTTP ' + r.status));
    grantAllCancelSending = false;
    if (j.data && j.data.cancelled === false && j.data.running === false) {
      unlockGrantAll();
      return;
    }
    // 等客户端停止任务后上报结束帧再解锁；30 秒无结束帧兜底解锁。
    if (grantAllCancelTimer) clearTimeout(grantAllCancelTimer);
    grantAllCancelTimer = setTimeout(unlockGrantAll, 30 * 1000);
    syncGrantAllBtn();
  } catch (e) {
    grantAllCancelSending = false;
    grantAllCancelling = false;
    syncGrantAllBtn();
    if (info) info.textContent = t('perm_grant_all_cancel_fail') + ': ' + friendlyError(e);
  }
}
function syncGrantAllBtn() {
  const btn = document.getElementById('permGrantAll');
  const cancelBtn = document.getElementById('permGrantAllCancel');
  const row = document.getElementById('permGrantAllRow');
  // 离线/无设备（含列表未加载）整行隐藏，不占卡内顶部位置。
  if (row) row.classList.toggle('d-none', !deviceOnline());
  if (!btn) return;
  if (!btn.dataset.bound) { btn.dataset.bound = '1'; btn.addEventListener('click', grantAllPerms); }
  if (cancelBtn && !cancelBtn.dataset.bound) {
    cancelBtn.dataset.bound = '1';
    cancelBtn.addEventListener('click', cancelGrantAllPerms);
  }
  const busy = grantAllSending || grantAllPending || grantAllRemoteRunning;
  btn.disabled = busy || !!deviceNoticeKey();
  btn.title = busy ? t('perm_grant_all_running') : t('perm_grant_all_hint');
  if (cancelBtn) {
    cancelBtn.disabled = !(grantAllPending || grantAllRemoteRunning) || grantAllSending ||
      grantAllCancelSending || grantAllCancelling || !!deviceNoticeKey();
    cancelBtn.title = t('perm_grant_all_cancel_hint');
  }
}

function renderPerms(m) {
  syncGrantAllBtn();
  const box = document.getElementById('livePermList');
  if (!box) return;
  const perms = (m && m.perms) || [];
  box.textContent = '';
  if (!perms.length) {
    const d = document.createElement('div');
    d.className = 'text-secondary small';
    d.textContent = t('no_perm_data');
    box.appendChild(d);
    return;
  }
  for (const p of perms) {
    const row = document.createElement('div');
    row.className = 'perm-line';
    row.style.color = p.granted ? 'var(--bb-ok)' : 'var(--bb-bad)';
    const name = permName(p);
    const detail = permDetail(p);
    const state = detail ? detail : (p.granted ? t('perm_granted') : t('perm_denied'));
    const label = document.createElement('span');
    label.textContent = name + ': ' + state;
    row.appendChild(label);
    // 未授权项整行可点：由客户端当前页拉起系统授权框/对应设置页。
    // ADB/虚拟屏同走 perm_request 在客户端当前页弹窗处理（与客户
    // 端内点击一致）：此前直发 adb_auth 后台握手，开发者模式未开/
    // 端口未监听时设备上无任何弹窗。无线调试走配对流程（设备开
    // 系统配对码页、本页输码），不走 perm_request。
    // 无线调试已配对也保持可点重新配对：系统侧取消配对无接口可感知，
    // 本地标记会一直显示已配对，不给重配入口就永远配不了。
    if (!p.granted || p.id === 'wireless_debug') {
      row.style.cursor = 'pointer';
      row.title = (p.granted && p.id === 'wireless_debug') ? t('perm_repair_hint') : t('perm_click_hint');
      row.addEventListener('click', () => {
        if (p.id === 'wireless_debug') pairAdb(row);
        else requestPermission(p, row);
      });
    }
    box.appendChild(row);
  }
}

let diagSig = '';
// 浏览器侧事件：连接、传输切换、采集方式、RTC 路径。和设备日志放在同一个框里，排查时按时间顺序看。
let lastDiagMsg = '';
export function diagEvent(msg) {
  // 网页侧只保留 RTC 状态日志，其余（传输/会话/采集/连接等）直接黑洞，
  // 左侧诊断窗口与悬浮窗一致：RTC 状态 + 客户端上传日志。
  if (!msg.startsWith('[服务端] RTC') && !msg.startsWith('[WebRTC]')) return;
  if (msg === lastDiagMsg) return;
  lastDiagMsg = msg;
  const t = new Date().toLocaleTimeString('zh-CN', { hour12: false });
  localLines.push(t + ' [网页] ' + msg);
  if (localLines.length > 500) localLines.shift();
  diagSig = '';
  renderDiag(tv || {});
}

// 诊断日志展示浏览器侧事件 + 设备上报的运行日志（设备端 Diag 内存环形，随状态帧上报，日志变化 2 秒内触发）
// 渲染限流：500 行文本反复排序+重排会抢占视频解码的 CPU，合并到最多每 800ms 一次。
let diagRenderAt = 0;
let diagRenderTimer = null;
function renderDiag(m) {
  const now = Date.now();
  if (now - diagRenderAt < 800) {
    if (!diagRenderTimer) {
      diagRenderTimer = setTimeout(() => { diagRenderTimer = null; renderDiag(tv || m || {}); }, 800 - (now - diagRenderAt));
    }
    return;
  }
  diagRenderAt = now;
  const box = document.getElementById('liveDiagLog');
  if (!box || document.hidden) return;
  if (m && m.logs) renderDiag.lastLogs = m.logs;
  const logs = renderDiag.lastLogs || [];
  const maxLines = (m && m.diagLogLines) || 200;
  const sig = localLines.length + '|' + logs.length + '|' + (logs[logs.length - 1] || '') + '|' + maxLines;
  if (sig === diagSig) return;
  diagSig = sig;
  // 默认跟随最新日志；用户向上翻看历史时保持位置，不强行拉回底部
  const nearBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 48;
  const oldHeight = box.scrollHeight;
  const oldTop = box.scrollTop;
  // 两组日志各自按时间有序，线性合并成一条时间线（避免全量 sort）
  const merged = [];
  let i = 0, j = 0;
  while (i < localLines.length && j < logs.length) {
    if (String(localLines[i]).slice(0, 8) <= String(logs[j]).slice(0, 8)) merged.push(localLines[i++]);
    else merged.push(logs[j++]);
  }
  while (i < localLines.length) merged.push(localLines[i++]);
  while (j < logs.length) merged.push(logs[j++]);
  box.textContent = merged.slice(-maxLines).join('\n');
  if (nearBottom) {
    box.scrollTop = box.scrollHeight;
  } else {
    box.scrollTop = Math.max(0, oldTop + (box.scrollHeight - oldHeight));
  }
}

// 设备在线状态变化即同步一键授权行显隐（不等下一帧 state）。
onDevicesChange(() => syncGrantAllBtn());

// 语言切换后重新渲染动态面板（设备状态 / 权限 / 诊断日志）
onLangChange(() => {
  if (!tv) return;
  renderDevStatus(tv);
  renderPerms(tv);
  diagSig = '';
  renderDiag(tv);
});
