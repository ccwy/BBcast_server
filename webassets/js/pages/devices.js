// 设备管理页：设备表格、重命名/删除/切换控制、添加设备信息
import { $, esc, fmtDateTime, fmtSpeed, modalCloseButton, modalHead, copyText } from '../core/dom.js';
import { api } from '../core/auth.js';
import { t, initI18n, onLangChange, i18nReady } from '../core/i18n.js';
import { getDevices, devState, fetchDevices, selectDevice, onDevicesChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';
import { friendlyError } from '../core/remote.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;


mountNav('devices');
let devQuery = '';
const devSelected = new Set();
// 全局开关乐观更新：点击立即反映到各行，失败回滚，30 秒未追上以实际上报为准。
let devGlobalBusy = false, diagOpt = null, autoOpt = null, calcOpt = null;
// 单台开机自启乐观更新：id -> {on, at}，实际状态追上或 30 秒后清除。
const autoOptById = new Map(), autoBusyById = new Set();
const calcOptById = new Map(), calcBusyById = new Set();
const calcPwdBusyById = new Set();
const renameBusyById = new Set();
const devRows = () => {
  let rows = getDevices();
  if (devQuery) rows = rows.filter(d => [d.name, d.brand, d.model, d.system, d.arch, d.id].some(v => (v||'').toLowerCase().includes(devQuery)));
  return rows.slice(0, parseInt(($('#devLimit')||{}).value || '50', 10));
};
function syncDevBatch() { const rows = devRows(); syncSelectAll($('#devSelectAll'), rows.length, rows.filter(d=>devSelected.has(d.id)).length); syncBatchBtn($('#devBatchDel'), devSelected.size); }
// 行显示状态（含乐观更新），全局按钮禁用判定与行开关共用同一口径。
const diagOnOf = d => diagOpt ? diagOpt.on : d.diag !== false;
// 计算器启动开关默认开启：服务端期望/上报为空时回显开启（d.calcStart 已按此计算）。
const calcOnOf = d => {
  const singleOpt = calcOptById.get(d.id);
  if (singleOpt && Date.now() - singleOpt.at > 30000) calcOptById.delete(d.id);
  const opt = calcOptById.get(d.id);
  return opt ? opt.on : (calcOpt ? calcOpt.on : d.calcStart !== false);
};
const autoOnOf = d => {
  const singleOpt = autoOptById.get(d.id);
  if (singleOpt && Date.now() - singleOpt.at > 30000) autoOptById.delete(d.id);
  const opt = autoOptById.get(d.id);
  return opt ? opt.on : (autoOpt ? autoOpt.on : d.autoStart === true);
};
// 全局全部按钮：全部设备同状态时禁用同向按钮（全开禁用全部开启、全关禁用全部关闭），
// 状态不一致时两边都可用；按全部设备判定，不受搜索/数量筛选影响。
function syncGlobalPair(onId, offId, states) {
  const on = $('#' + onId), off = $('#' + offId);
  if (on) on.disabled = devGlobalBusy || !states.length || states.every(Boolean);
  if (off) off.disabled = devGlobalBusy || !states.length || states.every(s => !s);
}

// 消息通知统一带指令来源：全局带操作名+台数，单台带设备名+操作名，
// 离线排队/失败同样带来源，不再只有「已下达」看不出是哪条指令。
const devNameOf = id => { const d = getDevices().find(x => x.id === id); return d ? (d.name || d.id.slice(0, 8)) : id; };
const setDevMsg = text => { $('#devMsg').textContent = text; };
const globalMsg = (source, j) => (j.offline > 0)
  ? t('dev_msg_global_offline', source, j.total, j.sent, j.offline)
  : t('dev_msg_global_sent', source, j.total);
const singleMsg = (source, offline) => offline
  ? t('dev_msg_single_pending', source)
  : t('dev_msg_single_sent', source);
const failMsg = (source, e) => t('dev_msg_failed', source, friendlyError(e));
// 全局开关来源名：全部开机自启开启/全部诊断入口关闭/全部计算器开启…
const globalSwitchSource = (kind, on) => t('dev_src_all_' + kind + (on ? '_on' : '_off'));
// 单台开关来源名：「设备名」开机自启开启…
const singleSwitchSource = (kind, id, on) => t('dev_src_single_' + kind + (on ? '_on' : '_off'), devNameOf(id));

function renderTable() {
  const tb = $('#devTbody');
  if (!tb) return;
  if (diagOpt && Date.now() - diagOpt.at > 30000) diagOpt = null;
  if (autoOpt && Date.now() - autoOpt.at > 30000) autoOpt = null;
  if (calcOpt && Date.now() - calcOpt.at > 30000) calcOpt = null;
  for (const id of ['devGlobalUpgrade', 'devGlobalWatchdogs', 'devGlobalCalcPassword']) {
    const el = $('#' + id); if (el) el.disabled = devGlobalBusy || !getDevices().length;
  }
  syncGlobalPair('devAutoOn', 'devAutoOff', getDevices().map(autoOnOf));
  syncGlobalPair('devDiagOn', 'devDiagOff', getDevices().map(diagOnOf));
  syncGlobalPair('devCalcOn', 'devCalcOff', getDevices().map(calcOnOf));
  const devices = devRows();
  tb.textContent = '';
  if (!devices.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="11" class="text-secondary">' + t('no_devices') + '</td>';
    tb.appendChild(tr);
    syncDevBatch();
    return;
  }
  devices.forEach((d, idx) => {
    const tr = document.createElement('tr');
    const status = d.online
      ? '<span class="badge text-bg-success">' + t('status_online') + '</span>'
      : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>';
    const cur = d.id === devState.currentId
      ? ('<button class="btn btn-sm btn-outline-primary" disabled>' + t('act_current') + '</button>')
      : ('<button class="btn btn-sm btn-outline-primary" data-act="use" data-id="' + esc(d.id) + '">' + t('act_control') + '</button>');
    // 诊断日志开关：默认开启，关闭后设备端不再记录运行日志（服务端为准，离线也会记住，上线自动同步）
    const diagOn = diagOnOf(d);
    const diag = '<div class="form-check form-switch m-0">' +
      '<input class="form-check-input" type="checkbox" role="switch" data-act="diag" data-id="' + esc(d.id) + '"' +
      (diagOn ? ' checked' : '') + ' title="' + esc(t('diag_hint')) + '"></div>';
    // 开机自启开关（与诊断入口同款）：服务端回显期望值优先，单台/全局乐观更新立即反映。
    const autoOn = autoOnOf(d);
    const autoTitle = t('autostart_hint') + (d.autoStartPending && !d.online ? '；' + t('autostart_pending') : '');
    const auto = '<div class="form-check form-switch m-0">' +
      '<input class="form-check-input" type="checkbox" role="switch" data-act="autostart" data-id="' + esc(d.id) + '"' +
      (autoOn ? ' checked' : '') + (devGlobalBusy || autoBusyById.has(d.id) ? ' disabled' : '') +
      ' title="' + esc(autoTitle) + '"></div>';
    // 计算器启动开关（与开机自启同款）：默认开启，离线改期望值、下次连接生效。
    const calcOn = calcOnOf(d);
    const calcTitle = t('calc_hint') + (d.calcStartPending && !d.online ? '；' + t('calc_pending') : '');
    const calc = '<div class="form-check form-switch m-0">' +
      '<input class="form-check-input" type="checkbox" role="switch" data-act="calc" data-id="' + esc(d.id) + '"' +
      (calcOn ? ' checked' : '') + (devGlobalBusy || calcBusyById.has(d.id) ? ' disabled' : '') +
      ' title="' + esc(calcTitle) + '"></div>';
    // 计算器密码不在表格单列：操作列看门狗后按钮点开弹窗显示/修改。
    const calcPwdTitle = t('calc_password_hint') + (d.calcPasswordPending && !d.online ? '；' + t('calc_password_pending') : '');
    // 名称列双层：名称 / 品牌+型号（型号已含品牌时不重复拼）
    const brandModel = [d.brand, d.model].filter(Boolean).join(' ').trim();
    const bm = (d.brand && d.model && d.model.toLowerCase().startsWith(d.brand.toLowerCase())) ? d.model : brandModel;
    const nameCell = '<td><div><button type="button" class="bb-device-name-btn" data-act="device-id" data-id="' + esc(d.id) + '" title="' + esc(t('device_id_view_hint')) + '" aria-label="' + esc(t('device_id_view_hint') + '：' + (d.name || d.id.slice(0, 8))) + '">' + esc(d.name || d.id.slice(0, 8)) + '</button></div>' +
      (bm ? '<div class="small text-secondary">' + esc(bm) + '</div>' : '') +
      (d.namePending ? '<div class="small text-warning">' + esc(t('rename_pending_short')) + '</div>' : '') + '</td>';
    // 系统列双层：系统版本 / 系统架构（旧设备未回填时用 SDK 兜底）
    const sys = d.system || (d.sdk ? 'Android · SDK ' + d.sdk : '-');
    const systemCell = '<td><div>' + esc(sys) + '</div>' +
      (d.arch ? '<div class="small text-secondary">' + esc(d.arch) + '</div>' : '') + '</td>';
    const chkTd = document.createElement('td');
    chkTd.appendChild(makeCheck(devSelected.has(d.id), on => { on ? devSelected.add(d.id) : devSelected.delete(d.id); syncDevBatch(); }));
    tr.appendChild(chkTd);
    const noTd = document.createElement('td');
    noTd.className = 'small text-secondary';
    noTd.textContent = String(idx + 1);
    tr.appendChild(noTd);
    const cells = document.createElement('template');
    cells.innerHTML =
      nameCell +
      systemCell +
      '<td class="small text-secondary">' + esc(d.appVer || '-') + '</td>' +
      '<td>' + status + '</td>' +
      '<td class="small text-secondary text-nowrap">' + fmtDateTime(d.lastSeen) + '</td>' +
      '<td>' + auto + '</td>' +
      '<td>' + diag + '</td>' +
      '<td>' + calc + '</td>' +
      '<td class="text-nowrap">' + cur +
        ' <button class="btn btn-sm btn-outline-primary" data-act="upgrade" data-id="' + esc(d.id) + '"' + (d.online ? '' : ' title="' + esc(t('upgrade_global_offline')) + '"') + '>' + t('act_upgrade') + '</button>' +
        ' <button class="btn btn-sm btn-outline-secondary" data-act="rename" data-id="' + esc(d.id) + '"' + (!d.online ? ' disabled title="' + esc(t('err_device_offline')) + '"' : renameBusyById.has(d.id) ? ' disabled' : '') + '>' + t('act_rename') + '</button>' +
        ' <button class="btn btn-sm btn-outline-primary" data-act="watchdogs" data-id="' + esc(d.id) + '">' + t('act_watchdogs') + '</button>' +
        ' <button class="btn btn-sm btn-outline-primary" data-act="calc-password" data-id="' + esc(d.id) + '"' + (devGlobalBusy || calcPwdBusyById.has(d.id) ? ' disabled' : '') + ' title="' + esc(calcPwdTitle) + '">' + t('col_calc_password') + '</button>' +
        ' <button class="btn btn-sm btn-outline-danger" data-act="delete" data-id="' + esc(d.id) + '">' + t('act_delete') + '</button>' +
      '</td>';
    tr.append(...cells.content.childNodes);
    tb.appendChild(tr);
  });
  syncDevBatch();
  tb.querySelectorAll('[data-act]').forEach(b => {
    b.onclick = () => {
      const id = b.dataset.id;
      if (b.dataset.act === 'use') selectDevice(id);
      else if (b.dataset.act === 'upgrade') pushClientUpdate(id);
      else if (b.dataset.act === 'rename') renameDevice(id);
      else if (b.dataset.act === 'delete') deleteDevice(id);
      else if (b.dataset.act === 'diag') setDiag(b);
      else if (b.dataset.act === 'autostart') setAutoStart(b);
      else if (b.dataset.act === 'calc') setCalcStart(b);
      else if (b.dataset.act === 'calc-password') openDeviceCalcPassword(id);
      else if (b.dataset.act === 'watchdogs') openWatchdogDialog(id);
      else if (b.dataset.act === 'device-id') openDeviceIdDialog(id, b);
    };
  });
}

// 开关设备端诊断日志：改动立刻下发；设备离线时服务端记住，下次上线握手后自动同步
async function setDiag(input) {
  const id = input.dataset.id;
  const want = input.checked;
  input.disabled = true;
  try {
    const r = await api('/api/device/diag', { method: 'POST', body: JSON.stringify({ id, on: want }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    input.checked = j.diag !== false;
    setDevMsg(singleMsg(singleSwitchSource('diag', id, want), j.sent === false));
    fetchDevices(); // 刷新后全局全部按钮按最新状态同步禁用
  } catch (e) {
    input.checked = !want; // 失败回滚
    setDevMsg(failMsg(singleSwitchSource('diag', id, want), e));
  } finally {
    input.disabled = false;
  }
}

// 单台开机自启：在线立即下发 cfg，离线服务端保存期望值、下次连接握手生效。
async function setAutoStart(input) {
  const id = input.dataset.id;
  const want = input.checked;
  autoOptById.set(id, { on: want, at: Date.now() });
  autoBusyById.add(id);
  renderTable();
  try {
    const r = await api('/api/device/global', { method: 'POST', body: JSON.stringify({ kind: 'autostart', on: want, id }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(singleMsg(singleSwitchSource('autostart', id, want), j.offline));
    fetchDevices();
  } catch (e) {
    autoOptById.delete(id); // 失败回滚到实际上报/期望值
    setDevMsg(failMsg(singleSwitchSource('autostart', id, want), e));
  } finally {
    autoBusyById.delete(id);
    renderTable();
  }
}

// 单台计算器启动：在线立即下发 cfg，离线服务端保存期望值、下次连接握手生效。
async function setCalcStart(input) {
  const id = input.dataset.id;
  const want = input.checked;
  calcOptById.set(id, { on: want, at: Date.now() });
  calcBusyById.add(id);
  renderTable();
  try {
    const r = await api('/api/device/global', { method: 'POST', body: JSON.stringify({ kind: 'calc', on: want, id }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(singleMsg(singleSwitchSource('calc', id, want), j.offline));
    fetchDevices();
  } catch (e) {
    calcOptById.delete(id); // 失败回滚到实际上报/期望值
    setDevMsg(failMsg(singleSwitchSource('calc', id, want), e));
  } finally {
    calcBusyById.delete(id);
    renderTable();
  }
}

// 计算器密码校验与服务端一致：最多 15 位、只能 0-9、不能 0 开头（首位 1-9）
// （计算器输入前导零会被替换掉，设了永远输不对）。
const validCalcPassword = v => /^[1-9][0-9]{0,14}$/.test(v);

// 单台计算器密码弹窗：操作列按钮打开，显示当前密码（待下发期望优先、
// 为空显示默认 123456789，服务端已按此回显），保存走原 API；
// 弹窗不在表格内，定时刷新重渲染表格不会覆盖编辑中的输入。
async function openDeviceCalcPassword(id) {
  const d = getDevices().find(x => x.id === id);
  if (!d || devGlobalBusy || calcPwdBusyById.has(id)) return;
  const password = await openCalcPasswordDialog(d);
  if (!password) return;
  calcPwdBusyById.add(id);
  renderTable();
  try {
    const r = await api('/api/device/global', { method: 'POST', body: JSON.stringify({ kind: 'calcPassword', password, id }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(singleMsg(t('dev_src_single_calc_password', devNameOf(id)), j.offline));
    fetchDevices();
  } catch (e) {
    setDevMsg(failMsg(t('dev_src_single_calc_password', devNameOf(id)), e));
    fetchDevices(); // 失败以服务端真值回显
  } finally {
    calcPwdBusyById.delete(id);
    renderTable();
  }
}

// 计算器密码弹窗：device 为空是全局修改（输入新密码逐台下发全部设备），
// 非空是单台（预填当前密码）。保存/取消/关闭 ×，校验与服务端一致。
function openCalcPasswordDialog(device) {
  return new Promise(resolve => {
    const overlay = document.createElement('div');
    overlay.style.cssText = 'position:fixed;top:0;right:0;bottom:0;left:0;inset:0;background:rgba(0,0,0,.55);z-index:2000;display:flex;align-items:center;justify-content:center';
    const box = document.createElement('div');
    box.style.cssText = 'background:var(--bb-surface);border:1px solid var(--bb-border);border-radius:12px;max-width:460px;width:92%;padding:18px 20px;color:var(--bb-text);box-shadow:0 12px 40px var(--bb-shadow)';
    const title = device
      ? t('col_calc_password') + ' · ' + (device.name || device.id.slice(0, 8))
      : t('calc_password_global_title');
    const hint = device
      ? t('calc_password_hint') + (device.calcPasswordPending && !device.online ? '；' + t('calc_password_pending') : '')
      : t('calc_password_global_hint');
    box.innerHTML =
      '<div style="display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:4px"><span style="font-size:15px;font-weight:600">' + esc(title) + '</span><span data-modal-close></span></div>' +
      '<div style="font-size:12px;color:var(--bb-muted);margin-bottom:8px">' + esc(hint) + '</div>' +
      '<label class="form-label small mb-1" for="calcPasswordInput">' + esc(device ? t('col_calc_password') : t('calc_password_new')) + '</label>' +
      '<input id="calcPasswordInput" class="form-control" type="text" inputmode="numeric" autocomplete="off" maxlength="15" value="' + esc(device ? (device.calcPassword || '123456789') : '') + '">' +
      '<div id="calcPasswordErr" class="small text-danger" style="min-height:18px;margin-top:4px"></div>' +
      '<div class="bb-inline-actions" style="margin-top:8px">' +
        '<button id="calcPasswordCancelBtn" class="btn btn-sm btn-outline-secondary" type="button">' + esc(t('cancel')) + '</button>' +
        '<button id="calcPasswordOkBtn" class="btn btn-sm btn-outline-primary" type="button">' + esc(device ? t('calc_password_save') : t('confirm')) + '</button>' +
      '</div>';
    overlay.appendChild(box);
    document.body.appendChild(overlay);
    const input = box.querySelector('#calcPasswordInput');
    const close = v => { overlay.remove(); resolve(v); };
    box.querySelector('[data-modal-close]').appendChild(modalCloseButton(() => close(null), 'cancel'));
    box.querySelector('#calcPasswordCancelBtn').onclick = () => close(null);
    box.querySelector('#calcPasswordOkBtn').onclick = () => {
      const v = input.value.trim();
      if (!validCalcPassword(v)) { box.querySelector('#calcPasswordErr').textContent = t('calc_password_invalid'); input.focus(); return; }
      close(v);
    };
    input.addEventListener('keydown', e => { if (e.key === 'Enter') box.querySelector('#calcPasswordOkBtn').click(); });
    overlay.addEventListener('click', e => { if (e.target === overlay) close(null); });
    input.focus();
    input.select();
  });
}

async function globalCalcPassword() {
  if (devGlobalBusy || !getDevices().length) return;
  const password = await openCalcPasswordDialog();
  if (!password) return;
  devGlobalBusy = true;
  renderTable();
  try {
    const r = await api('/api/device/global', { method: 'POST', body: JSON.stringify({ kind: 'calcPassword', password }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(globalMsg(t('calc_password_global'), j));
    fetchDevices();
  } catch (e) {
    setDevMsg(failMsg(t('calc_password_global'), e));
    fetchDevices();
  } finally {
    devGlobalBusy = false;
    renderTable();
  }
}

// 自定义“选择客户端版本并推送”弹窗（替代浏览器 confirm），默认选最新包
function openUpgradeDialog(deviceName, apks, cur, appVer) {
  return new Promise(resolve => {
    const overlay = document.createElement('div');
    overlay.style.cssText = 'position:fixed;top:0;right:0;bottom:0;left:0;inset:0;background:rgba(0,0,0,.55);z-index:2000;display:flex;align-items:center;justify-content:center';
    const box = document.createElement('div');
    box.style.cssText = 'background:var(--bb-surface);border:1px solid var(--bb-border);border-radius:12px;max-width:460px;width:92%;padding:18px 20px;color:var(--bb-text);box-shadow:0 12px 40px var(--bb-shadow)';
    let opts = '';
    // 旧版本在上、最新版本在最下方
    [...apks].sort((x, y) => String(x.name).localeCompare(String(y.name))).forEach(a => {
      const sel = (a.name === cur || (!cur && a.latest)) ? ' selected' : '';
      const tag = a.latest ? (' [' + t('upgrade_latest') + ']') : '';
      const sizeTxt = a.size > 0 ? (' — ' + (a.size / 1048576).toFixed(1) + ' MB') : '';
      opts += '<option value="' + esc(a.name) + '"' + sel + '>' + esc(a.name + sizeTxt + tag) + '</option>';
    });
    box.innerHTML =
      '<div style="display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:4px"><span style="font-size:15px;font-weight:600">' + esc(t('upgrade_dialog_title')) + '</span><span data-modal-close></span></div>' +
      '<div style="font-size:12px;color:var(--bb-muted);margin-bottom:4px">' + esc(deviceName) + ' · ' + esc(t('upgrade_client_version', appVer || '-')) + '</div>' +
      '<div style="font-size:12px;color:var(--bb-muted);margin-bottom:8px">' + esc(t('upgrade_dialog_choose')) + '</div>' +
      '<select id="upgradeApkSelect" style="width:100%;padding:8px;border-radius:8px;border:1px solid var(--bb-border-strong);background:var(--bb-input-bg);color:var(--bb-text)">' + opts + '</select>' +
      '<div class="bb-inline-actions" style="margin-top:16px">' +
        '<button id="upgradeCancelBtn" class="btn btn-sm btn-outline-secondary" type="button">' + esc(t('upgrade_cancel')) + '</button>' +
        '<button id="upgradeOkBtn" class="btn btn-sm btn-outline-primary" type="button">' + esc(t('upgrade_push_btn')) + '</button>' +
      '</div>';
    overlay.appendChild(box);
    document.body.appendChild(overlay);
    const close = v => { overlay.remove(); resolve(v); };
    box.querySelector('[data-modal-close]').appendChild(modalCloseButton(() => close(null), 'cancel'));
    box.querySelector('#upgradeCancelBtn').onclick = () => close(null);
    box.querySelector('#upgradeOkBtn').onclick = () => close(box.querySelector('#upgradeApkSelect').value);
    overlay.addEventListener('click', e => { if (e.target === overlay) close(null); });
  });
}

// 推送客户端升级：弹窗里选具体哪个 APK（data/client-apk 里可能有 full/wsonly 两个），默认最新。
async function pushClientUpdate(id) {
  const d = getDevices().find(x => x.id === id);
  const deviceName = d ? (d.name || d.id.slice(0, 8)) : id;
  let apks = [], cur = '';
  try {
    const meta = await api('/api/client-update');
    const mj = await meta.json().catch(() => ({}));
    apks = Array.isArray(mj.apks) ? mj.apks : [];
    cur = mj.name || '';
  } catch (_) { /* 没有升级包时下面会提示 */ }
  if (!apks.length) { setDevMsg(t('dev_msg_source_prefix', t('dev_src_single_upgrade', deviceName), t('upgrade_unknown_apk'))); return; }
  const picked = await openUpgradeDialog(deviceName, apks, cur, d ? d.appVer : '');
  if (!picked) return;
  try {
    const r = await api('/api/client-update', {
      method: 'POST',
      body: JSON.stringify({ id, name: picked, silent: true }),
      headers: { 'Content-Type': 'application/json' },
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(t('dev_msg_source_prefix', t('dev_src_single_upgrade', deviceName), j.online === false ? t('upgrade_offline') : t('upgrade_pushed', j.name)));
  } catch (e) {
    setDevMsg(failMsg(t('dev_src_single_upgrade', deviceName), e));
  }
}

// 全局升级弹窗：选 APK 一次推全部设备，逐台列名称/客户端版本/在线状态，
 // 推送后轮询安装记录逐台显示状态/结果，离线明示已排队上线下发。
const PUSH_STATUS_KEY = {
  PENDING: 'st_pending', CONFIRMING: 'st_pending', QUEUED: 'st_queued', WAITING: 'st_waiting_install',
  UPLOADED: 'st_uploaded', UPLOADING: 'st_uploading', DOWNLOADING: 'st_downloading',
  DOWNLOADED: 'st_downloaded', INSTALLING: 'st_installing', INSTALLED: 'st_installed',
  FAILED: 'st_failed', CANCELED: 'st_canceled',
};
async function globalUpgrade() {
  const devices = getDevices();
  if (!devices.length) return;
  let apks = [], cur = '';
  try {
    const meta = await api('/api/client-update');
    const mj = await meta.json().catch(() => ({}));
    apks = Array.isArray(mj.apks) ? mj.apks : [];
    cur = mj.name || '';
  } catch (_) { /* 没有升级包时下面会提示 */ }
  if (!apks.length) { setDevMsg(t('dev_msg_source_prefix', t('upgrade_global'), t('upgrade_unknown_apk'))); return; }
  const overlay = document.createElement('div');
  overlay.style.cssText = 'position:fixed;top:0;right:0;bottom:0;left:0;inset:0;background:rgba(0,0,0,.55);z-index:2000;display:flex;align-items:center;justify-content:center';
  const box = document.createElement('div');
  box.style.cssText = 'background:var(--bb-surface);border:1px solid var(--bb-border);border-radius:12px;max-width:560px;width:94%;max-height:88vh;overflow:auto;padding:18px 20px;color:var(--bb-text);box-shadow:0 12px 40px var(--bb-shadow)';
  let opts = '';
  [...apks].sort((x, y) => String(x.name).localeCompare(String(y.name))).forEach(a => {
    const sel = (a.name === cur || (!cur && a.latest)) ? ' selected' : '';
    const tag = a.latest ? (' [' + t('upgrade_latest') + ']') : '';
    const sizeTxt = a.size > 0 ? (' — ' + (a.size / 1048576).toFixed(1) + ' MB') : '';
    opts += '<option value="' + esc(a.name) + '"' + sel + '>' + esc(a.name + sizeTxt + tag) + '</option>';
  });
  const rows = devices.map(d =>
    '<tr><td class="text-break">' + esc(d.name || d.id.slice(0, 8)) + '</td>' +
    '<td class="small text-secondary text-nowrap">' + esc(d.appVer || '-') + '</td>' +
    '<td class="small text-nowrap" data-up-status="' + esc(d.id) + '">' +
    esc(d.online ? t('status_online') : t('status_offline')) + '</td></tr>').join('');
  box.innerHTML =
    '<div style="display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:4px"><span style="font-size:15px;font-weight:600">' + esc(t('upgrade_global')) + '</span><span data-modal-close></span></div>' +
    '<div style="font-size:12px;color:var(--bb-muted);margin-bottom:8px">' + esc(t('upgrade_global_choose')) + '</div>' +
    '<select id="globalUpgradeApk" style="width:100%;padding:8px;border-radius:8px;border:1px solid var(--bb-border-strong);background:var(--bb-input-bg);color:var(--bb-text)">' + opts + '</select>' +
    '<div class="table-responsive mt-2"><table class="table table-sm align-middle mb-0"><tbody>' + rows + '</tbody></table></div>' +
    '<div class="bb-inline-actions" style="margin-top:16px">' +
      '<button id="globalUpgradeCancel" class="btn btn-sm btn-outline-secondary" type="button">' + esc(t('upgrade_cancel')) + '</button>' +
      '<button id="globalUpgradeOk" class="btn btn-sm btn-outline-primary" type="button">' + esc(t('upgrade_push_btn')) + '</button>' +
    '</div>';
  overlay.appendChild(box);
  document.body.appendChild(overlay);
  let timer = null, closed = false;
  const close = () => { closed = true; if (timer) clearInterval(timer); overlay.remove(); };
  box.querySelector('[data-modal-close]').appendChild(modalCloseButton(close, 'cancel'));
  box.querySelector('#globalUpgradeCancel').onclick = close;
  overlay.addEventListener('click', e => { if (e.target === overlay) close(); });
  box.querySelector('#globalUpgradeOk').onclick = async () => {
    const okBtn = box.querySelector('#globalUpgradeOk');
    okBtn.disabled = true;
    const setStatus = (id, text) => {
      const el = box.querySelector('[data-up-status="' + CSS.escape(id) + '"]');
      if (el) el.textContent = text;
    };
    try {
      const r = await api('/api/client-update', {
        method: 'POST',
        body: JSON.stringify({ all: true, name: box.querySelector('#globalUpgradeApk').value, silent: true }),
        headers: { 'Content-Type': 'application/json' },
      });
      const j = await r.json().catch(() => ({}));
      if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
      const pushByDevice = {};
      (j.results || []).forEach(x => {
        if (x.error) setStatus(x.deviceId, friendlyError(x.error));
        else {
          // 离线排队的也纳入轮询：弹窗开着时上线补发安装，状态同样跟随。
          if (x.pushId) pushByDevice[x.pushId] = x.deviceId;
          setStatus(x.deviceId, x.online ? t('st_uploaded') : t('upgrade_global_offline'));
        }
      });
      setDevMsg(globalMsg(t('upgrade_global'), j));
      // 轮询安装记录逐台更新状态，全部终态或关弹窗停。
      const poll = async () => {
        if (closed || !Object.keys(pushByDevice).length) { if (timer) clearInterval(timer); return; }
        try {
          const rr = await api('/api/pushes?all=1'); // 全局弹窗逐台跟随，不能只查当前设备
          const jj = await rr.json().catch(() => ({}));
          (jj.items || []).forEach(it => {
            const devId = pushByDevice[it.id];
            if (!devId) return;
            const key = PUSH_STATUS_KEY[it.status];
            let text = (key ? t(key) : it.status);
            // 离线排队记录服务端状态也是 UPLOADED，设备没上线前保留离线提示，
            // 上线补发后状态推进（下载中/已安装等）再跟随显示。
            const dev = getDevices().find(d => d.id === devId);
            if (dev && !dev.online && (it.status === 'UPLOADED' || it.status === 'QUEUED')) {
              text = t('upgrade_global_offline');
            }
            if (it.status === 'DOWNLOADING' && it.size > 0) {
              text += ' ' + Math.min(100, Math.floor((it.loaded || 0) / it.size * 100)) + '%' +
                (it.speed > 0 ? ' · ' + fmtSpeed(it.speed) : '');
            }
            setStatus(devId, text + (it.note ? '：' + friendlyError(it.note) : ''));
            if (['INSTALLED', 'FAILED', 'CANCELED'].includes(it.status)) delete pushByDevice[it.id];
          });
        } catch (_) { /* 下一轮再试 */ }
      };
      timer = setInterval(poll, 2000);
      poll();
    } catch (e) {
      okBtn.disabled = false;
      setDevMsg(failMsg(t('upgrade_global'), e));
    }
  };
}

// 看门狗开关弹窗：单台（操作列按钮）与全局（顶部按钮）共用。
// 全局时各设备不一致的项显示中间态，只下发用户改过的键；
// 保存即乐观更新本地状态，服务端写库+在线推 cfg，离线握手生效，失败回滚。
const WD_KEYS = [
  ['keepAlive', 'wd_keepalive', 'wd_keepalive_hint'],
  ['accessibility', 'wd_accessibility', 'wd_accessibility_hint'],
  ['usbDebug', 'wd_usbdebug', 'wd_usbdebug_hint'],
  ['screenAuto', 'wd_screenauto', 'wd_screenauto_hint'],
  ['silentInstall', 'wd_silentinstall', 'wd_silentinstall_hint'],
  ['adbGrant', 'wd_adbgrant', 'wd_adbgrant_hint'],
];
function openWatchdogDialog(id) {
  const devices = getDevices();
  const single = id ? devices.find(x => x.id === id) : null;
  if (id && !single) return;
  if (!id && !devices.length) return;
  const targets = single ? [single] : devices;
  // 初始值：单台取该台；全局全一致取该值，不一致为 null（中间态）
  const initial = {}, current = {};
  for (const [k] of WD_KEYS) {
    // adbGrant 默认关：缺键按关显示；其余看门狗缺键按开显示
    const vals = targets.map(d => k === 'adbGrant'
      ? !!(d.watchdogs && d.watchdogs[k] === true)
      : (!d.watchdogs || d.watchdogs[k] !== false));
    initial[k] = vals.every(v => v === vals[0]) ? vals[0] : null;
    current[k] = initial[k];
  }
  const overlay = document.createElement('div');
  overlay.style.cssText = 'position:fixed;top:0;right:0;bottom:0;left:0;inset:0;background:rgba(0,0,0,.55);z-index:2000;display:flex;align-items:center;justify-content:center';
  const box = document.createElement('div');
  box.style.cssText = 'background:var(--bb-surface);border:1px solid var(--bb-border);border-radius:12px;max-width:480px;width:92%;max-height:88vh;overflow:auto;padding:18px 20px;color:var(--bb-text);box-shadow:0 12px 40px var(--bb-shadow)';
  const rows = WD_KEYS.map(([k, label, hint]) =>
    '<div class="d-flex align-items-center gap-2 py-2" style="border-bottom:1px solid var(--bb-border)">' +
    '<div class="flex-grow-1"><div style="font-size:14px">' + esc(t(label)) + '</div>' +
    '<div style="font-size:12px;color:var(--bb-muted)">' + esc(t(hint)) + '</div></div>' +
    '<span class="small" data-wd-state="' + k + '"></span>' +
    '<div class="form-check form-switch m-0"><input class="form-check-input" type="checkbox" role="switch" data-wd="' + k + '"></div></div>').join('');
  box.innerHTML =
    '<div style="display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:4px"><span style="font-size:15px;font-weight:600">' + esc(t(single ? 'wd_title' : 'wd_global_title')) + '</span><span data-modal-close></span></div>' +
    (single ? '<div style="font-size:12px;color:var(--bb-muted)">' + esc(single.name || single.id.slice(0, 8)) + '</div>' : '') +
    '<div style="font-size:12px;color:var(--bb-muted);margin-bottom:4px">' + esc(t('wd_hint')) + '</div>' + rows +
    '<div class="bb-inline-actions" style="margin-top:16px">' +
      '<button id="wdCancel" class="btn btn-sm btn-outline-secondary" type="button">' + esc(t('upgrade_cancel')) + '</button>' +
      '<button id="wdSave" class="btn btn-sm btn-outline-primary" type="button">' + esc(t('wd_save')) + '</button>' +
    '</div>';
  overlay.appendChild(box);
  document.body.appendChild(overlay);
  const paint = () => {
    for (const [k] of WD_KEYS) {
      const input = box.querySelector('[data-wd="' + k + '"]');
      const state = box.querySelector('[data-wd-state="' + k + '"]');
      input.checked = current[k] === true;
      input.indeterminate = current[k] === null;
      // 开关本身已表明开/关，只在全局不一致（中间态）时保留提示文字
      state.textContent = current[k] === null ? t('wd_mixed') : '';
      state.className = 'small text-secondary';
      state.style.display = current[k] === null ? '' : 'none';
    }
  };
  paint();
  box.querySelectorAll('[data-wd]').forEach(input => {
    input.onchange = () => { current[input.dataset.wd] = input.checked; paint(); };
  });
  const close = () => overlay.remove();
  box.querySelector('[data-modal-close]').appendChild(modalCloseButton(close, 'cancel'));
  box.querySelector('#wdCancel').onclick = close;
  overlay.addEventListener('click', e => { if (e.target === overlay) close(); });
  box.querySelector('#wdSave').onclick = async () => {
    const patch = {};
    for (const [k] of WD_KEYS) if (current[k] !== null && current[k] !== initial[k]) patch[k] = current[k];
    if (!Object.keys(patch).length) { setDevMsg(t('dev_msg_source_prefix', single ? t('dev_src_single_watchdogs', devNameOf(single.id)) : t('global_watchdogs_btn'), t('wd_no_change'))); close(); return; }
    // 消息通知列明改的是哪几项及开关方向，多项全列，不只写「看门狗」
    const changeText = WD_KEYS.filter(([k]) => k in patch)
      .map(([k, label]) => t(patch[k] ? 'wd_change_on' : 'wd_change_off', t(label)))
      .join(t('wd_list_sep'));
    const wdSource = t('dev_msg_source_prefix',
      single ? t('dev_src_single_watchdogs', devNameOf(single.id)) : t('global_watchdogs_btn'), changeText);
    const saveBtn = box.querySelector('#wdSave');
    saveBtn.disabled = true;
    // 乐观更新：本地先反映新开关，失败回滚到旧值
    const backup = targets.map(d => ({ d, wd: d.watchdogs ? { ...d.watchdogs } : d.watchdogs }));
    targets.forEach(d => { d.watchdogs = { ...(d.watchdogs || {}), ...patch }; });
    try {
      const r = await api('/api/device/watchdogs', {
        method: 'POST',
        body: JSON.stringify(single ? { id: single.id, watchdogs: patch } : { watchdogs: patch }),
        headers: { 'Content-Type': 'application/json' },
      });
      const j = await r.json().catch(() => ({}));
      if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
      setDevMsg(single
        ? singleMsg(wdSource, j.offline)
        : globalMsg(wdSource, j));
      close();
      fetchDevices();
    } catch (e) {
      backup.forEach(({ d, wd }) => { d.watchdogs = wd; });
      saveBtn.disabled = false;
      setDevMsg(failMsg(wdSource, e));
    }
  };
}

// 点击设备名称弹设备 ID：名称 + 完整 ID + 入网时间 + 复制；复用 bb-modal 结构，
// 右上角 ×/底部关闭/Esc/点遮罩同走 close，关后焦点回名称按钮。
// 黑名单名称点击同走本弹窗（item 为黑名单条目，不在设备列表里）：删除设备
// 来源的 createdAt 是真入网时间照常显示；入网拒绝/未知来源从未入网、
// createdAt 不是入网时间，第三行改显示拉黑时间，不拿拒绝时刻冒充入网。
// 黑名单弹窗在该时间后另加最后在线时间（删除设备为真值，入网拒绝从未
// 在线显示 -）；设备列表弹窗不加（列表本身已有最后在线列）。
function openDeviceIdDialog(id, opener, item) {
  const d = item || getDevices().find(x => x.id === id);
  if (!d) return;
  const showEnrolled = !item || item.source === 'device_deleted';
  const timeLabelKey = showEnrolled ? 'dv_enrolled_at' : 'enroll_blacklist_time';
  const timeVal = showEnrolled ? d.createdAt : d.revokedAt;
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask bb-modal-mask-center';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  box.setAttribute('role', 'dialog');
  box.setAttribute('aria-modal', 'true');
  const close = () => {
    document.removeEventListener('keydown', onKey);
    mask.remove();
    // 设备表 5 秒轮询重渲染会换掉名称按钮节点，旧 opener 可能已脱离文档，
    // 按 data-id 找当前同名按钮回焦点。
    let target = opener && opener.isConnected ? opener : null;
    if (!target) {
      document.querySelectorAll('[data-act="device-id"],[data-enroll-blacklist-name]').forEach(b => {
        if (b.dataset.id === id || b.dataset.enrollBlacklistName === id) target = b;
      });
    }
    if (target) target.focus();
  };
  const onKey = e => { if (e.key === 'Escape') close(); };
  const head = modalHead(t('dv_device_id'), close);
  const body = document.createElement('div');
  body.className = 'bb-modal-body';
  const nameRow = document.createElement('div');
  const nameLabel = document.createElement('div');
  nameLabel.className = 'small text-secondary';
  nameLabel.textContent = t('col_name');
  const nameVal = document.createElement('div');
  nameVal.textContent = d.name || d.id.slice(0, 8);
  nameRow.append(nameLabel, nameVal);
  const idRow = document.createElement('div');
  const idLabel = document.createElement('div');
  idLabel.className = 'small text-secondary';
  idLabel.textContent = t('dv_device_id');
  const idVal = document.createElement('div');
  idVal.className = 'bb-device-id-value';
  idVal.textContent = d.id;
  idRow.append(idLabel, idVal);
  // 时间本地时区完整日期时间；老数据零值显示 -，不显示公元 1 年。
  const fmtDialogTime = v => {
    const at = v ? new Date(v) : null;
    return at && !isNaN(at.getTime()) && at.getFullYear() >= 2000 ? fmtDateTime(v) : '-';
  };
  const enrolledRow = document.createElement('div');
  const enrolledLabel = document.createElement('div');
  enrolledLabel.className = 'small text-secondary';
  enrolledLabel.textContent = t(timeLabelKey);
  const enrolledVal = document.createElement('div');
  enrolledVal.textContent = fmtDialogTime(timeVal);
  enrolledRow.append(enrolledLabel, enrolledVal);
  const msg = document.createElement('div');
  msg.className = 'small';
  body.append(nameRow, idRow, enrolledRow);
  if (item) {
    const lastSeenRow = document.createElement('div');
    const lastSeenLabel = document.createElement('div');
    lastSeenLabel.className = 'small text-secondary';
    lastSeenLabel.textContent = t('dv_last_seen_at');
    const lastSeenVal = document.createElement('div');
    lastSeenVal.textContent = fmtDialogTime(d.lastSeen);
    lastSeenRow.append(lastSeenLabel, lastSeenVal);
    body.append(lastSeenRow);
  }
  body.append(msg);
  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const copyBtn = document.createElement('button');
  copyBtn.type = 'button';
  copyBtn.className = 'btn btn-sm btn-outline-secondary';
  copyBtn.textContent = t('copy_text');
  copyBtn.onclick = async () => {
    const ok = await copyText(d.id);
    msg.className = 'small ' + (ok ? 'text-success' : 'text-danger');
    msg.textContent = t(ok ? 'copied_text' : 'copy_failed_text');
  };
  const okBtn = document.createElement('button');
  okBtn.type = 'button';
  okBtn.className = 'btn btn-sm btn-outline-primary';
  okBtn.textContent = t('close');
  okBtn.onclick = close;
  foot.append(copyBtn, okBtn);
  box.append(head, body, foot);
  mask.appendChild(box);
  mask.addEventListener('click', e => { if (e.target === mask) close(); });
  document.addEventListener('keydown', onKey);
  document.body.appendChild(mask);
  copyBtn.focus();
}

async function renameDevice(id) {
  const d = getDevices().find(x => x.id === id);
  if (!d || !d.online || renameBusyById.has(id)) return;
  const oldName = d.name || '';
  const oldPending = !!d.namePending;
  const name = prompt(t('rename_prompt'), oldName);
  if (name == null) return;
  const nm = name.trim();
  if (!nm || nm === oldName) return;
  // 乐观更新：立即显示新名+待同步；失败退回旧名并提示，不让页面假装已改。
  renameBusyById.add(id);
  d.name = nm;
  d.namePending = true;
  renderTable();
  try {
    const r = await api('/api/device/rename', { method: 'POST', body: JSON.stringify({ id, name: nm }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(t('dev_msg_source_prefix', t('dev_src_single_rename', oldName || id, nm), j.pending ? t('rename_pending') : t('rename_synced')));
    await fetchDevices();
  } catch (e) {
    d.name = oldName;
    d.namePending = oldPending;
    const msg = t('dev_msg_source_prefix', t('dev_src_single_rename', oldName || id, nm), t('rename_failed_reverted', friendlyError(e)));
    setDevMsg(msg);
    alert(msg);
    fetchDevices();
  } finally {
    renameBusyById.delete(id);
    renderTable();
  }
}

function deleteUninstallMsg(name, status) {
  if (status === 'dispatched') return t('dev_msg_deleted_uninstall_dispatched', name);
  if (status === 'offline') return t('dev_msg_deleted_uninstall_offline', name);
  return t('dev_msg_deleted_uninstall_failed', name);
}

async function deleteDevice(id) {
  const d = getDevices().find(x => x.id === id);
  const name = d ? (d.name || d.id.slice(0, 8)) : id;
  if (!confirm(t('confirm_delete', name))) return;
  const r = await api('/api/device/delete', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
  const j = await r.json().catch(() => ({}));
  if (r.ok) {
    if (id === devState.currentId) devState.currentId = '';
    setDevMsg(deleteUninstallMsg(name, j.uninstallStatus));
    fetchDevices();
  } else setDevMsg(failMsg(t('dev_src_single_delete', name), j.reason || 'failed'));
}


// 客户端下载卡片：预置 CLIENT_APK_URL，下载 GitHub Release latest / 直链 / 镜像直链到 data/client-apk
async function loadClientUpdateMeta() {
  const input = $('#clientApkUrl');
  if (!input) return;
  try {
    const r = await api('/api/client-update');
    const j = await r.json().catch(() => ({}));
    if (j.downloadUrl && !input.value) input.value = j.downloadUrl;
    const msg = $('#clientApkMsg');
    if (msg && j.name) msg.textContent = t('upgrade_current', j.name);
  } catch (_) { /* 页面其他功能不受影响 */ }
}

let clientApkPoll = null;
let clientApkCancelled = false;
// 当前页面正在跟踪的下载任务 id（取消按钮用）；进页接管时由 /api/share/state 给出，
// 不依赖 localStorage，别的浏览器发起的下载也能接管显示进度。
// 客户端下载是服务端下载：任一浏览器都可取消（与软件下载同语义），
// mine 只表示发起方，不再作为取消门控，取消按钮对接管任务同样显示。
let clientApkJobId = '';

// 轮询服务端后台下载任务，把进度渲染到“客户端下载”卡片。
// 下载在服务端后台 goroutine 里跑，页面只负责显示；进页先查 /api/share/state，
// 有进行中的任务就接管轮询，离开/刷新/换浏览器回来都能继续显示真实进度。

function apkMB(bytes, digits) {
  const n = Number(bytes || 0);
  const d = typeof digits === 'number' ? digits : (n >= 100 * 1048576 ? 0 : 1);
  return (n / 1048576).toFixed(d);
}

function resetClientApkMeta() {
  const meta = $('#clientApkMeta');
  const name = $('#clientApkName');
  const size = $('#clientApkSize');
  const speed = $('#clientApkSpeed');
  const pct = $('#clientApkPct');
  if (meta) meta.classList.add('d-none');
  const files = $('#clientApkFiles');
  if (files) { files.classList.add('d-none'); files.textContent = ''; }
  if (name) { name.textContent = ''; name.title = ''; }
  if (size) size.textContent = '';
  if (speed) speed.textContent = '';
  if (pct) pct.textContent = '';
}

// 每个并行文件一行：文件名 → 已下载/总大小 → 状态 → 百分比。
// done 表示该包已校验并保存（不等其他包），error 表示该包失败。
function renderClientApkFiles(files) {
  const wrap = $('#clientApkFiles');
  if (!wrap) return;
  if (!files.length) { wrap.classList.add('d-none'); wrap.textContent = ''; return; }
  wrap.textContent = '';
  for (const f of files) {
    const row = document.createElement('div');
    row.className = 'client-apk-file';
    const nm = document.createElement('span');
    nm.className = 'client-apk-name';
    nm.textContent = f.name || '';
    nm.title = nm.textContent;
    const sz = document.createElement('span');
    sz.className = 'text-secondary';
    const fr = Number(f.read || 0), ft = Number(f.total || 0);
    sz.textContent = ft > 0 ? apkMB(fr) + ' / ' + apkMB(ft) + ' MB' : (fr > 0 ? apkMB(fr) + ' MB' : '');
    const st = document.createElement('span');
    st.className = f.stage === 'done' ? 'text-success' : f.stage === 'error' ? 'text-danger' : 'text-secondary';
    // canceled 无 upgrade_file_canceled 键，复用 st_canceled，避免键名直出
    st.textContent = f.stage === 'canceled' || f.stage === 'cancelled' ? t('st_canceled') : t('upgrade_file_' + (f.stage || 'downloading'));
    if (f.error) st.title = f.error;
    const pc = document.createElement('span');
    pc.className = 'client-apk-file-pct badge text-bg-secondary';
    pc.textContent = f.stage === 'done' ? '100%' : ft > 0 ? Math.min(99, Math.floor(fr * 100 / ft)) + '%' : '—';
    row.append(nm, sz, st, pc);
    wrap.appendChild(row);
  }
  wrap.classList.remove('d-none');
}

// 进度条下方的信息行：聚合已下载/总大小 → 速度 → 百分比；
// 多个 APK 并行下载、完成即保存，下方每个文件一行独立进度。
function renderClientApkMeta(jj, read, total, pct) {
  const meta = $('#clientApkMeta');
  if (!meta) return;
  const name = $('#clientApkName');
  const size = $('#clientApkSize');
  const speed = $('#clientApkSpeed');
  const pctEl = $('#clientApkPct');
  const files = Array.isArray(jj.files) ? jj.files : [];
  if (name) {
    // 多文件时文件名在各文件行里显示，聚合行不再重复拼长串。
    name.textContent = files.length > 1 ? '' : (jj.name || '');
    name.title = name.textContent;
    name.hidden = !name.textContent;
  }
  renderClientApkFiles(files);
  if (size) size.textContent = total > 0
    ? apkMB(read) + ' / ' + apkMB(total) + ' MB'
    : (read > 0 ? apkMB(read) + ' MB' : '');
  if (speed) {
    const sp = Number(jj.speed || 0);
    speed.textContent = jj.status === 'done' ? '' : (sp > 0 ? fmtSpeed(sp) : '—');
    speed.hidden = !speed.textContent;
  }
  if (pctEl) pctEl.textContent = total > 0 ? pct + '%' : '—';
  meta.classList.remove('d-none');
}

function watchClientApkJob(id, btn, initial) {
  const msg = $('#clientApkMsg');
  const bar = $('#clientApkBar');
  const wrap = $('#clientApkProgressWrap');
  const hideCancel = () => { const cb = $('#clientApkCancel'); if (cb) cb.classList.add('d-none'); };
  clientApkCancelled = false;
  clientApkJobId = id;
  if (clientApkPoll) { clearTimeout(clientApkPoll); clientApkPoll = null; }
  if (wrap) wrap.classList.remove('d-none');
  if (bar) { bar.className = 'progress-bar progress-bar-striped progress-bar-animated'; bar.style.width = '0%'; }
  resetClientApkMeta();
  if (msg) msg.textContent = t('upgrade_downloading_hint');
  // 接管时 share/state 已带 read/total/name/stage，先渲染一帧，不等首轮 status 轮询。
  if (initial) {
    const read0 = Number(initial.read || 0), total0 = Number(initial.total || 0);
    const pct0 = total0 > 0 ? Math.min(99, Math.floor(read0 * 100 / total0)) : 0;
    if (bar) bar.style.width = pct0 + '%';
    renderClientApkMeta(initial, read0, total0, pct0);
    if (msg) msg.textContent = t(initial.stage === 'verifying' ? 'upgrade_verifying_hint' : initial.stage === 'resolving' ? 'upgrade_resolving_hint' : 'upgrade_downloading_hint');
  }
  const cancelBtn = $('#clientApkCancel');
  if (cancelBtn) cancelBtn.classList.remove('d-none'); // 任一端可取消：接管他人任务也显取消
  return new Promise((resolve, reject) => {
    const tick = async () => {
      if (clientApkCancelled) {
        if (wrap) wrap.classList.add('d-none');
        if (bar) { bar.style.width = '0%'; bar.className = 'progress-bar'; }
        resetClientApkMeta();
        if (msg) msg.textContent = t('upgrade_download_canceled');
        hideCancel();
        resolve(null);
        return;
      }
      try {
        const rr = await api('/api/client-update/download/status?id=' + encodeURIComponent(id));
        const jj = await rr.json().catch(() => ({}));
        if (rr.status === 404) { // 任务已过期或服务重启，无法再跟踪
          if (wrap) wrap.classList.add('d-none');
          if (bar) { bar.style.width = '0%'; bar.className = 'progress-bar'; }
          resetClientApkMeta();
          if (msg) msg.textContent = '';
          hideCancel();
          resolve(null);
          return;
        }
        if (!rr.ok || !jj.ok) throw new Error(jj.reason || ('HTTP ' + rr.status));
        if (jj.status === 'canceled' || jj.status === 'cancelled' || jj.stage === 'canceled') {
          // 别的浏览器取消也是终态：停轮询、收进度条，调用方 finally 恢复下载按钮
          if (wrap) wrap.classList.add('d-none');
          if (bar) { bar.style.width = '0%'; bar.className = 'progress-bar'; }
          resetClientApkMeta();
          if (msg) msg.textContent = t('upgrade_download_canceled');
          hideCancel();
          resolve(null);
          return;
        }
        const read = Number(jj.read || 0);
        const total = Number(jj.total || 0);
        // 未完成最多显示 99%：字节下完后还有校验/落盘，100% 只在 done 时出现，避免假 100% 卡住。
        const pct = total > 0 ? Math.min(99, Math.floor(read * 100 / total)) : 0;
        if (bar) bar.style.width = pct + '%';
        renderClientApkMeta(jj, read, total, pct);
        if (msg) msg.textContent = t(jj.stage === 'verifying' ? 'upgrade_verifying_hint' : jj.stage === 'resolving' ? 'upgrade_resolving_hint' : 'upgrade_downloading_hint');
        if (jj.status === 'done') {
          if (bar) { bar.style.width = '100%'; bar.className = 'progress-bar bg-success'; }
          renderClientApkMeta(jj, total || read, total || read, 100);
          if (msg) msg.textContent = t('upgrade_download_ok', jj.name, Math.round((jj.size || 0) / 1048576));
          hideCancel();
          resolve(jj);
          return;
        }
        if (jj.status === 'error') throw new Error(jj.error || t('upgrade_download_fail', ''));
        clientApkPoll = setTimeout(tick, 500);
      } catch (e) {
        if (bar) bar.className = 'progress-bar bg-danger';
        const speed = $('#clientApkSpeed');
        if (speed) speed.textContent = '';
        if (msg) msg.textContent = t('upgrade_download_fail', friendlyError(e));
        hideCancel();
        reject(e);
      }
    };
    tick();
  }).finally(() => { if (clientApkJobId === id) clientApkJobId = ''; });
}

let clientDownloadStarting=false;
async function downloadClientAPK() {
  const input = $('#clientApkUrl');
  const btn = $('#clientApkDownload');
  if (!input || !btn) return;
  const url = input.value.trim();
  clientDownloadStarting=true;
  btn.disabled = true;
  resetClientApkMeta();
  const old = btn.textContent;
  btn.textContent = t('upgrade_downloading');
  try {
    // 服务端后台下载；页面轮询进度，离开页面回来由 share/state 接管续显示。
    const sr = await api('/api/client-update/download/start', {
      method: 'POST',
      body: JSON.stringify({ url }),
      headers: { 'Content-Type': 'application/json' },
    });
    const sj = await sr.json().catch(() => ({}));
    if (!sr.ok || !sj.ok || !sj.id) throw new Error(sj.reason || ('HTTP ' + sr.status));
    await watchClientApkJob(sj.id, btn);
  } catch (e) {
    const msg = $('#clientApkMsg');
    const bar = $('#clientApkBar');
    if (bar) bar.className = 'progress-bar bg-danger';
    if (msg) msg.textContent = t('upgrade_download_fail', friendlyError(e));
  } finally {
    clientDownloadStarting=false;
    btn.disabled = false;
    btn.textContent = old;
  }
}

// 进页查 share/state：有进行中的客户端下载（本浏览器或别的浏览器发起）就接管
// watchClientApkJob 显示进度（任一端可取消），下载按钮禁用到任务结束；
// 不依赖 localStorage。
let clientDownloadResumeBusy = false;
async function resumeClientDownloadIfAny(silent=false) {
  if (clientDownloadResumeBusy) return; // 唤醒与进页接管不并发重复跟踪同一任务
  clientDownloadResumeBusy = true;
  const btn = $('#clientApkDownload');
  const oldText = btn ? btn.textContent : '';
  if (btn && !silent) btn.disabled = true;
  const seen = new Set(); // 本轮已接管过的任务不再重复接管（取消/过期后防死循环）
  try {
    for (;;) {
      let jobs = [];
      try {
        const r = await api('/api/share/state');
        const j = await r.json().catch(() => ({}));
        if (r.ok && j.ok && j.data && Array.isArray(j.data.clientDownloads)) jobs = j.data.clientDownloads;
      } catch (_) { break; /* 查询失败不影响页面其他功能 */ }
      const job = jobs.find(x => x && x.id && !seen.has(x.id) &&
        !['done', 'error', 'canceled', 'cancelled'].includes(x.status));
      if (!job) break;
      seen.add(job.id);
      if (btn) btn.disabled = true;
      if (btn) btn.textContent = t('upgrade_downloading');
      try { await watchClientApkJob(job.id, btn, job); } catch (_) {}
      if (clientApkCancelled) break;
      // 该任务已终态：再查一次，若还有其他进行中任务继续接管。
    }
  } finally {
    clientDownloadResumeBusy = false;
    if (btn) { btn.disabled = false; btn.textContent = oldText; }
  }
}

async function cancelClientDownload() {
  // 服务端下载任一端可取消：别的浏览器发起的任务本页接管后也能取消，
  // 发起端轮询到 canceled 终态同步收尾。
  // 置本地标志，让正在轮询的 tick 立即收尾；同时通知服务端停止后台下载
  clientApkCancelled = true;
  const id = clientApkJobId;
  if (id) { try { await api('/api/client-update/download/cancel?id=' + encodeURIComponent(id), { method: 'POST' }); } catch (_) {} }
}

$('#clientApkDownload')?.addEventListener('click', downloadClientAPK);
$('#clientApkCancel')?.addEventListener('click', cancelClientDownload);

async function globalSwitch(kind, on) {
  if (devGlobalBusy) return;
  devGlobalBusy = true;
  if (kind === 'diag') diagOpt = { on, at: Date.now() };
  else if (kind === 'calc') calcOpt = { on, at: Date.now() };
  else autoOpt = { on, at: Date.now() };
  renderTable();
  try {
    const r = await api('/api/device/global', { method: 'POST', body: JSON.stringify({ kind, on }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(globalMsg(globalSwitchSource(kind, on), j));
    fetchDevices();
  } catch (e) {
    if (kind === 'diag') diagOpt = null;
    else if (kind === 'calc') calcOpt = null;
    else autoOpt = null;
    setDevMsg(failMsg(globalSwitchSource(kind, on), e));
  } finally {
    devGlobalBusy = false;
    renderTable();
  }
}
$('#devAutoOn').onclick = () => globalSwitch('autostart', true);
$('#devAutoOff').onclick = () => globalSwitch('autostart', false);
$('#devDiagOn').onclick = () => globalSwitch('diag', true);
$('#devDiagOff').onclick = () => globalSwitch('diag', false);
$('#devCalcOn').onclick = () => globalSwitch('calc', true);
$('#devCalcOff').onclick = () => globalSwitch('calc', false);
$('#devGlobalUpgrade').onclick = globalUpgrade;
$('#devGlobalCalcPassword').onclick = globalCalcPassword;
$('#devGlobalWatchdogs').onclick = () => openWatchdogDialog(null);

// 入网审核：开关在全局设置卡，待审区有申请时显示、黑名单区有拉黑时
// 显示；5 秒轮询刷新。批准后设备下一次入网重试即上线；拒绝永久拉黑，
// 黑名单区解除后客户端重试重新申请。
let enrollPendingItems = [], enrollBlacklistItems = [], enrollCanApprove = false, enrollApprovalBusy = false;
const enrollDecideBusy = new Set(), enrollUnblockBusy = new Set(), enrollBlacklistSelected = new Set(), enrollPendingSelected = new Set();
let enrollBlacklistBatchBusy = false, enrollPendingBatchBusy = false;
function renderEnrollPending() {
  const card = $('#enrollPendingCard'), tb = $('#enrollPendingTbody');
  if (!card || !tb) return;
  // 轮询刷新后清掉已不存在的勾选，保留仍在列表的勾选。
  const ids = new Set(enrollPendingItems.map(p => p.id));
  enrollPendingSelected.forEach(id => { if (!ids.has(id)) enrollPendingSelected.delete(id); });
  card.classList.toggle('d-none', !enrollPendingItems.length);
  $('#enrollPendingCount').textContent = String(enrollPendingItems.length);
  syncSelectAll($('#enrollPendingSelectAll'), enrollPendingItems.length,
    enrollPendingItems.filter(p => enrollPendingSelected.has(p.id)).length);
  const selectAll = $('#enrollPendingSelectAll');
  if (selectAll && (!enrollCanApprove || enrollPendingBatchBusy)) selectAll.disabled = true;
  [['#enrollPendingBatchApprove', 'enroll_approve_batch'], ['#enrollPendingBatchReject', 'enroll_reject_batch']].forEach(([sel, key]) => {
    const btn = $(sel);
    if (!btn) return;
    btn.disabled = !enrollCanApprove || enrollPendingBatchBusy || !enrollPendingSelected.size;
    btn.textContent = enrollPendingSelected.size ? t(key + '_n', enrollPendingSelected.size) : t(key);
  });
  tb.textContent = '';
  enrollPendingItems.forEach(p => {
    const tr = document.createElement('tr');
    const bm = [p.brand, p.model].filter(Boolean).join(' ').trim();
    const sys = p.system || (p.sdk ? 'Android · SDK ' + p.sdk : '-');
    const busy = enrollDecideBusy.has(p.id) || enrollPendingBatchBusy || !enrollCanApprove;
    tr.innerHTML =
      '<td><input type="checkbox" class="form-check-input" data-enroll-pending-check="' + esc(p.id) + '"' +
      (enrollPendingSelected.has(p.id) ? ' checked' : '') + (busy ? ' disabled' : '') + '></td>' +
      '<td><div>' + esc(p.name || '-') + '</div>' + (bm ? '<div class="small text-secondary">' + esc(bm) + '</div>' : '') + '</td>' +
      '<td><div>' + esc(sys) + '</div>' + (p.arch ? '<div class="small text-secondary">' + esc(p.arch) + '</div>' : '') + '</td>' +
      '<td>' + esc(p.appVer || '-') + '</td>' +
      '<td>' + esc(p.ip || '-') + '</td>' +
      '<td>' + esc(fmtDateTime(p.firstAt)) + '</td>' +
      '<td><span class="d-inline-flex gap-1">' +
      '<button class="btn btn-sm btn-outline-success" data-enroll-act="approve" data-id="' + esc(p.id) + '"' + (busy ? ' disabled' : '') + '>' + t('enroll_approve') + '</button>' +
      '<button class="btn btn-sm btn-outline-danger" data-enroll-act="reject" data-id="' + esc(p.id) + '"' + (busy ? ' disabled' : '') + '>' + t('enroll_reject') + '</button>' +
      '</span></td>';
    tb.appendChild(tr);
  });
}
function enrollBlacklistSourceText(source) {
  if (source === 'enroll_rejected') return t('enroll_blacklist_source_rejected');
  if (source === 'device_deleted') return t('enroll_blacklist_source_deleted');
  return t('enroll_blacklist_source_unknown');
}
function renderEnrollBlacklist() {
  const card = $('#enrollBlacklistCard'), tb = $('#enrollBlacklistTbody');
  if (!card || !tb) return;
  // 轮询刷新后清掉已不存在的勾选，保留仍在列表的勾选。
  const ids = new Set(enrollBlacklistItems.map(p => p.id));
  enrollBlacklistSelected.forEach(id => { if (!ids.has(id)) enrollBlacklistSelected.delete(id); });
  card.classList.toggle('d-none', !enrollBlacklistItems.length);
  $('#enrollBlacklistCount').textContent = String(enrollBlacklistItems.length);
  syncSelectAll($('#enrollBlacklistSelectAll'), enrollBlacklistItems.length,
    enrollBlacklistItems.filter(p => enrollBlacklistSelected.has(p.id)).length);
  const selectAll = $('#enrollBlacklistSelectAll');
  if (selectAll && (!enrollCanApprove || enrollBlacklistBatchBusy)) selectAll.disabled = true;
  const batchBtn = $('#enrollBlacklistBatchUnblock');
  if (batchBtn) {
    batchBtn.disabled = !enrollCanApprove || enrollBlacklistBatchBusy || !enrollBlacklistSelected.size;
    batchBtn.textContent = enrollBlacklistSelected.size
      ? t('enroll_unblock_batch_n', enrollBlacklistSelected.size) : t('enroll_unblock_batch');
  }
  const batchDelBtn = $('#enrollBlacklistBatchDelete');
  if (batchDelBtn) {
    batchDelBtn.disabled = !enrollCanApprove || enrollBlacklistBatchBusy || !enrollBlacklistSelected.size;
    batchDelBtn.textContent = enrollBlacklistSelected.size
      ? t('enroll_blacklist_delete_batch_n', enrollBlacklistSelected.size) : t('enroll_blacklist_delete_batch');
  }
  tb.textContent = '';
  enrollBlacklistItems.forEach(p => {
    const tr = document.createElement('tr');
    const bm = [p.brand, p.model].filter(Boolean).join(' ').trim();
    const sys = p.system || (p.sdk ? 'Android · SDK ' + p.sdk : '-');
    const busy = enrollUnblockBusy.has(p.id) || enrollBlacklistBatchBusy || !enrollCanApprove;
    tr.innerHTML =
      '<td><input type="checkbox" class="form-check-input" data-enroll-blacklist-check="' + esc(p.id) + '"' +
      (enrollBlacklistSelected.has(p.id) ? ' checked' : '') + (busy ? ' disabled' : '') + '></td>' +
      '<td><div><button type="button" class="bb-device-name-btn" data-enroll-blacklist-name="' + esc(p.id) + '" title="' + esc(t('device_id_view_hint')) + '" aria-label="' + esc(t('device_id_view_hint') + '：' + (p.name || p.id.slice(0, 8))) + '">' + esc(p.name || p.id.slice(0, 8)) + '</button></div>' +
      (bm ? '<div class="small text-secondary">' + esc(bm) + '</div>' : '') + '</td>' +
      '<td>' + esc(enrollBlacklistSourceText(p.source)) + '</td>' +
      '<td><div>' + esc(sys) + '</div>' + (p.arch ? '<div class="small text-secondary">' + esc(p.arch) + '</div>' : '') + '</td>' +
      '<td>' + esc(p.appVer || '-') + '</td>' +
      '<td>' + esc(p.revokedAt ? fmtDateTime(p.revokedAt) : '-') + '</td>' +
      '<td><span class="d-inline-flex gap-1">' +
      '<button class="btn btn-sm btn-outline-success" data-enroll-unblock="' + esc(p.id) + '"' + (busy ? ' disabled' : '') + '>' + t('enroll_unblock') + '</button>' +
      '<button class="btn btn-sm btn-outline-danger" data-enroll-blacklist-delete="' + esc(p.id) + '"' + (busy ? ' disabled' : '') + '>' + t('enroll_blacklist_delete') + '</button>' +
      '</span></td>';
    tb.appendChild(tr);
  });
}
async function loadEnrollPending() {
  try {
    const r = await api('/api/enroll-pending');
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) return;
    enrollPendingItems = Array.isArray(j.pending) ? j.pending : [];
    enrollBlacklistItems = Array.isArray(j.blacklist) ? j.blacklist : [];
    enrollCanApprove = !!j.canApprove;
    const sw = $('#devEnrollApproval');
    if (sw && !enrollApprovalBusy) { sw.checked = !!j.approval; sw.disabled = !enrollCanApprove; }
    renderEnrollPending();
    renderEnrollBlacklist();
  } catch (_) { /* 查询失败不影响设备表 */ }
}
$('#devEnrollApproval')?.addEventListener('change', async e => {
  const on = e.target.checked;
  enrollApprovalBusy = true;
  e.target.disabled = true;
  try {
    const r = await api('/api/enroll-approval', { method: 'POST', body: JSON.stringify({ on }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(t(on ? 'enroll_approval_on_msg' : 'enroll_approval_off_msg'));
  } catch (err) {
    e.target.checked = !on;
    setDevMsg(failMsg(t('enroll_approval'), err));
  } finally {
    enrollApprovalBusy = false;
    e.target.disabled = !enrollCanApprove;
    loadEnrollPending();
  }
});
$('#enrollPendingTbody')?.addEventListener('click', async e => {
  const btn = e.target.closest('[data-enroll-act]');
  if (!btn || btn.disabled) return;
  const id = btn.dataset.id, act = btn.dataset.enrollAct;
  const item = enrollPendingItems.find(p => p.id === id);
  enrollDecideBusy.add(id);
  renderEnrollPending();
  try {
    const r = await api('/api/enroll-pending/' + act, { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(t(act === 'approve' ? 'enroll_approved_msg' : 'enroll_rejected_msg', item ? (item.name || id) : id));
    if (act === 'approve') fetchDevices();
  } catch (err) {
    setDevMsg(failMsg(t(act === 'approve' ? 'enroll_approve' : 'enroll_reject'), err));
  } finally {
    enrollDecideBusy.delete(id);
    loadEnrollPending();
  }
});
$('#enrollPendingTbody')?.addEventListener('change', e => {
  const box = e.target.closest('[data-enroll-pending-check]');
  if (!box) return;
  if (box.checked) enrollPendingSelected.add(box.dataset.enrollPendingCheck);
  else enrollPendingSelected.delete(box.dataset.enrollPendingCheck);
  renderEnrollPending();
});
$('#enrollPendingSelectAll')?.addEventListener('change', e => {
  enrollPendingItems.forEach(p => e.target.checked
    ? enrollPendingSelected.add(p.id) : enrollPendingSelected.delete(p.id));
  renderEnrollPending();
});
async function enrollPendingBatch(act) {
  const ids = enrollPendingItems.filter(p => enrollPendingSelected.has(p.id)).map(p => p.id);
  if (!ids.length || enrollPendingBatchBusy) return;
  enrollPendingBatchBusy = true;
  renderEnrollPending();
  try {
    const r = await api('/api/enroll-pending/' + act, { method: 'POST', body: JSON.stringify({ ids }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    const failed = Array.isArray(j.failed) ? j.failed.length : 0;
    setDevMsg(failed
      ? t(act === 'approve' ? 'enroll_approved_batch_partial' : 'enroll_rejected_batch_partial', j.decided || 0, failed)
      : t(act === 'approve' ? 'enroll_approved_batch_msg' : 'enroll_rejected_batch_msg', j.decided || ids.length));
    enrollPendingSelected.clear();
    if (act === 'approve') fetchDevices();
  } catch (err) {
    setDevMsg(failMsg(t(act === 'approve' ? 'enroll_approve_batch' : 'enroll_reject_batch'), err));
  } finally {
    enrollPendingBatchBusy = false;
    loadEnrollPending();
  }
}
$('#enrollPendingBatchApprove')?.addEventListener('click', () => enrollPendingBatch('approve'));
$('#enrollPendingBatchReject')?.addEventListener('click', () => enrollPendingBatch('reject'));
$('#enrollBlacklistTbody')?.addEventListener('click', async e => {
  // 名称点击同设备列表弹设备信息（名称/完整 ID/时间/复制），member 也可看。
  const nameBtn = e.target.closest('[data-enroll-blacklist-name]');
  if (nameBtn) {
    const id = nameBtn.dataset.enrollBlacklistName;
    openDeviceIdDialog(id, nameBtn, enrollBlacklistItems.find(p => p.id === id));
    return;
  }
  const btn = e.target.closest('[data-enroll-unblock],[data-enroll-blacklist-delete]');
  if (!btn || btn.disabled) return;
  const isDelete = btn.hasAttribute('data-enroll-blacklist-delete');
  const id = isDelete ? btn.dataset.enrollBlacklistDelete : btn.dataset.enrollUnblock;
  const item = enrollBlacklistItems.find(p => p.id === id);
  if (isDelete && !confirm(t('enroll_blacklist_delete_confirm', item ? (item.name || id) : id))) return;
  enrollUnblockBusy.add(id);
  renderEnrollBlacklist();
  try {
    const r = await api('/api/enroll-blacklist/unblock', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    setDevMsg(t(isDelete ? 'enroll_blacklist_deleted_msg' : 'enroll_unblocked_msg', item ? (item.name || id) : id));
  } catch (err) {
    setDevMsg(failMsg(t(isDelete ? 'enroll_blacklist_delete' : 'enroll_unblock'), err));
  } finally {
    enrollUnblockBusy.delete(id);
    loadEnrollPending();
  }
});
$('#enrollBlacklistTbody')?.addEventListener('change', e => {
  const box = e.target.closest('[data-enroll-blacklist-check]');
  if (!box) return;
  if (box.checked) enrollBlacklistSelected.add(box.dataset.enrollBlacklistCheck);
  else enrollBlacklistSelected.delete(box.dataset.enrollBlacklistCheck);
  renderEnrollBlacklist();
});
$('#enrollBlacklistSelectAll')?.addEventListener('change', e => {
  enrollBlacklistItems.forEach(p => e.target.checked
    ? enrollBlacklistSelected.add(p.id) : enrollBlacklistSelected.delete(p.id));
  renderEnrollBlacklist();
});
async function enrollBlacklistBatch(act) {
  const ids = enrollBlacklistItems.filter(p => enrollBlacklistSelected.has(p.id)).map(p => p.id);
  if (!ids.length || enrollBlacklistBatchBusy) return;
  const isDelete = act === 'delete';
  if (!confirm(t(isDelete ? 'enroll_blacklist_delete_batch_confirm' : 'enroll_unblock_batch_confirm', ids.length))) return;
  enrollBlacklistBatchBusy = true;
  renderEnrollBlacklist();
  try {
    const r = await api('/api/enroll-blacklist/unblock', { method: 'POST', body: JSON.stringify({ ids }), headers: { 'Content-Type': 'application/json' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    const failed = Array.isArray(j.failed) ? j.failed.length : 0;
    setDevMsg(failed
      ? t(isDelete ? 'enroll_blacklist_deleted_batch_partial' : 'enroll_unblocked_batch_partial', j.unblocked || 0, failed)
      : t(isDelete ? 'enroll_blacklist_deleted_batch_msg' : 'enroll_unblocked_batch_msg', j.unblocked || ids.length));
    enrollBlacklistSelected.clear();
  } catch (err) {
    setDevMsg(failMsg(t(isDelete ? 'enroll_blacklist_delete_batch' : 'enroll_unblock_batch'), err));
  } finally {
    enrollBlacklistBatchBusy = false;
    loadEnrollPending();
  }
}
$('#enrollBlacklistBatchUnblock')?.addEventListener('click', () => enrollBlacklistBatch('unblock'));
$('#enrollBlacklistBatchDelete')?.addEventListener('click', () => enrollBlacklistBatch('delete'));
loadEnrollPending();
setInterval(() => { if (!document.hidden) loadEnrollPending(); }, 5000);

onDevicesChange(renderTable);
bindEnterSearch($('#devSearch'), v => { devQuery = v.toLowerCase(); renderTable(); });
['input','change'].forEach(ev => $('#devLimit').addEventListener(ev, renderTable));
$('#devSelectAll').onchange = e => { devRows().forEach(d => e.target.checked ? devSelected.add(d.id) : devSelected.delete(d.id)); renderTable(); };
$('#devBatchDel').onclick = async () => {
  const sel = getDevices().filter(d => devSelected.has(d.id));
  let dispatched = 0, notDispatched = 0;
  const r = await batchDelete(sel, async d => {
    const rr = await api('/api/device/delete', { method: 'POST', body: JSON.stringify({ id: d.id }), headers: { 'Content-Type': 'application/json' } });
    if (!rr.ok) throw new Error('HTTP ' + rr.status);
    const j = await rr.json().catch(() => ({}));
    if (j.uninstallStatus === 'dispatched') dispatched++; else notDispatched++;
    if (d.id === devState.currentId) devState.currentId = '';
  });
  if (!r) return;
  devSelected.clear();
  fetchDevices();
  setDevMsg(t('dev_msg_source_prefix', t('batch_delete'),
    batchResultText(r) + t('dev_msg_batch_delete_uninstall', dispatched, notDispatched)));
};
onLangChange(() => { renderTable(); renderEnrollPending(); });
renderTable();

  await initI18n();
  await loadClientUpdateMeta();
  await resumeClientDownloadIfAny();
// 标签页冻结回前台：未在跟踪时立即查 share/state 接管冻结期间
// 另一浏览器发起的客户端下载；已在跟踪的轮询定时器解冻后自续。
onWake(() => { if (!clientApkJobId) void resumeClientDownloadIfAny(); });
setInterval(() => { if (!document.hidden && !clientApkJobId && !clientDownloadStarting && !clientDownloadResumeBusy) void resumeClientDownloadIfAny(true); }, 2000);
})();
