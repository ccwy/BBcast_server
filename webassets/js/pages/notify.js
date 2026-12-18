// 通知页：实时显示设备通知栏消息（轮询 relay，不存储），可清理/复制；
// 发送通知到设备（可选弹窗/通知栏），已发送记录在服务端数据库，可远程关闭。
// 允许复制/允许关闭是实时设置：默认值在客户端保存并上报，服务端内存同步；
// 开关切换立即 POST /api/notify/settings 下发客户端保存生效，不随发送提交。
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { onDevicesChange, currentDeviceId, devState, deviceOnline } from '../core/devices.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;

mountNav('notify');

let items = [];
let sent = [];
// 无设备/离线/未开启通知读取：复制全部/清理保持禁用。
// 发送卡片：无设备时内容输入框与所有按钮禁用；设备离线可发送，服务端存待发、上线推送。
// 允许复制/允许关闭是实时下发客户端的设置，离线无法生效，保持禁用。
let listenerState = null;
let sendBusy = false;
// 允许复制/允许关闭开关：切换保存中不被轮询同步覆盖（见 loadSettings/saveSettings）。
let settingsBusy = false;
let settingsSeq = 0;
const notifyUsable = () => deviceOnline() && listenerState === true;
// 发送目标：勾选的设备（可单选多选），不勾选发送全部设备。
const pickedDevices = new Set();
const hasDevice = () => devState.list.length > 0;
const deviceName = id => (devState.list.find(d => d.id === id) || {}).name || id;
const deviceByIdOnline = id => { const d = devState.list.find(x => x.id === id); return !!d && d.online === true; };
// 多选面板：按钮显示全部/已选N，点击展开可滚动列表；不选=全部语义不变。
// 轮询（onDevicesChange）只刷新列表内容，不关面板、不丢选择；签名未变时不重建，保住滚动位置与焦点。
let pickOpen = false;
let pickSig = '';
function setPickOpen(open) {
  pickOpen = open;
  const panel = $('#notifyDevicePickPanel');
  const btn = $('#notifyDevicePickBtn');
  if (panel) panel.hidden = !open;
  if (btn) btn.setAttribute('aria-expanded', open ? 'true' : 'false');
}
function renderDevicePick() {
  const btn = $('#notifyDevicePickBtn');
  const list = $('#notifyDevicePickList');
  if (!btn || !list) return;
  for (const id of [...pickedDevices]) if (!devState.list.some(d => d.id === id)) pickedDevices.delete(id);
  const noDev = !devState.list.length;
  btn.disabled = noDev || sendBusy;
  btn.textContent = noDev ? t('err_no_device')
    : (pickedDevices.size ? t('notify_pick_selected', pickedDevices.size) : t('notify_pick_all')) + ' \u25be';
  if (noDev && pickOpen) setPickOpen(false);
  const allBtn = $('#notifyDevicePickAll');
  const clearBtn = $('#notifyDevicePickClear');
  if (allBtn) allBtn.disabled = sendBusy || noDev || pickedDevices.size === devState.list.length;
  if (clearBtn) clearBtn.disabled = sendBusy || !pickedDevices.size;
  const sig = JSON.stringify([sendBusy, t('notify_device_offline'),
    devState.list.map(d => [d.id, d.name || '', !!d.online])]);
  if (sig === pickSig) return;
  pickSig = sig;
  const scrollTop = list.scrollTop;
  list.textContent = '';
  for (const d of devState.list) {
    const label = document.createElement('label');
    label.className = 'bb-device-pick-item';
    const check = document.createElement('input');
    check.type = 'checkbox'; check.className = 'form-check-input';
    check.checked = pickedDevices.has(d.id);
    check.disabled = sendBusy;
    check.onchange = () => {
      check.checked ? pickedDevices.add(d.id) : pickedDevices.delete(d.id);
      renderDevicePick();
    };
    const name = document.createElement('span');
    name.className = 'bb-device-pick-name';
    name.textContent = d.name || d.id;
    name.title = d.name || d.id;
    label.append(check, name);
    if (!d.online) {
      const off = document.createElement('span');
      off.className = 'bb-device-pick-off';
      off.textContent = '(' + t('notify_device_offline') + ')';
      label.appendChild(off);
    }
    list.appendChild(label);
  }
  list.scrollTop = scrollTop;
}
// 多设备发送结果文案：全部待发/部分待发/部分失败分别明示，不冒充全成功。
function sendResultMsg(d) {
  const sentN = d.sent || 0, queuedN = d.queuedCount || 0, failedN = d.failed || 0;
  if (failedN > 0) return t('notify_sent_partial', sentN + queuedN, failedN);
  if (queuedN > 0 && sentN > 0) return t('notify_sent_queued_mixed', sentN, queuedN);
  if (queuedN > 0) return t('notify_queued');
  return t('notify_sent_ok');
}
function syncButtons() {
  const copyAll = $('#notifyCopyAll'); if (copyAll) copyAll.disabled = !notifyUsable();
  const clear = $('#notifyClear'); if (clear) clear.disabled = !notifyUsable();
  const noDev = !hasDevice();
  for (const id of ['notifyBody', 'notifyPopup', 'notifyBar']) { const el = $('#' + id); if (el) el.disabled = noDev; }
  const send = $('#notifySend'); if (send) send.disabled = sendBusy || noDev;
  for (const id of ['notifyAllowCopy', 'notifyAllowClose']) { const el = $('#' + id); if (el) el.disabled = !deviceOnline() || settingsBusy; }
}
const sentSelected = new Set();

async function copyText(text, btn) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) await navigator.clipboard.writeText(text);
    else {
      const ta = document.createElement('textarea');
      ta.value = text; ta.style.cssText = 'position:fixed;opacity:0';
      document.body.appendChild(ta); ta.select();
      const ok = document.execCommand && document.execCommand('copy');
      ta.remove();
      if (!ok) throw new Error('copy failed');
    }
    if (btn) { const old = btn.textContent; btn.textContent = t('notify_copied'); setTimeout(() => { btn.textContent = old; }, 1200); }
  } catch (_) {
    $('#notifyMsg').textContent = t('notify_copy_fail');
  }
}

function render() {
  const tb = $('#notifyTbody');
  tb.textContent = '';
  if (!items.length) {
    tb.innerHTML = '<tr><td colspan="5" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  items.forEach((it, idx) => {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="small text-secondary">' + (idx + 1) + '</td>' +
      '<td class="small text-secondary text-nowrap">' + esc(fmtDateTime(it.time)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.app || it.pkg || '-') + '</td>' +
      '<td class="text-break"><strong>' + esc(it.title || '') + '</strong>' +
        (it.body ? '<div class="small text-secondary">' + esc(it.body) + '</div>' : '') + '</td>';
    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    const copy = document.createElement('button');
    copy.className = 'btn btn-sm btn-outline-secondary';
    copy.textContent = t('notify_copy');
    copy.disabled = !notifyUsable();
    copy.onclick = () => copyText([it.app, it.title, it.body].filter(Boolean).join('\n'), copy);
    const clr = document.createElement('button');
    clr.className = 'btn btn-sm btn-outline-danger ms-1';
    clr.textContent = t('notify_clear');
    clr.disabled = !notifyUsable();
    clr.onclick = async () => {
      clr.disabled = true;
      try {
        const d = await postData('/api/notify/clear', { key: it.id });
        await loadList();
        showClearResult(d);
      } catch (e) {
        $('#notifyMsg').textContent = friendlyError(e);
        clr.disabled = !notifyUsable();
      }
    };
    actTd.appendChild(copy);
    actTd.appendChild(clr);
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
}

function syncSentSelection() {
  const all = $('#notifySentSelectAll');
  all.checked = sent.length > 0 && sentSelected.size === sent.length;
  all.indeterminate = sentSelected.size > 0 && sentSelected.size < sent.length;
  const btn = $('#notifySentBatchDelete');
  btn.disabled = sentSelected.size === 0;
  btn.textContent = sentSelected.size ? t('batch_delete_n', sentSelected.size) : t('batch_delete');
}

function renderSent() {
  const tb = $('#notifySentTbody');
  tb.textContent = '';
  // 清掉已不存在的选中项
  const ids = new Set(sent.map(it => it.id));
  for (const id of [...sentSelected]) if (!ids.has(id)) sentSelected.delete(id);
  if (!sent.length) {
    tb.innerHTML = '<tr><td colspan="7" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    syncSentSelection();
    return;
  }
  sent.forEach((it, idx) => {
    const tr = document.createElement('tr');
    const mode = [it.popup ? t('notify_popup') : '', it.bar ? t('notify_bar') : ''].filter(Boolean).join(' + ');
    tr.innerHTML =
      '<td class="small text-secondary">' + (idx + 1) + '</td>' +
      '<td class="small text-secondary text-nowrap">' + esc(fmtDateTime(it.time)) + '</td>' +
      '<td class="text-nowrap small">' + esc(deviceName(it.deviceId)) + '</td>' +
      '<td class="text-break"><strong>' + esc(it.title || '') + '</strong>' +
        (it.body ? '<div class="small text-secondary">' + esc(it.body) + '</div>' : '') + '</td>' +
      '<td class="text-nowrap small">' + esc(mode) +
        (it.pending ? ' · ' + esc(t('notify_pending')) : '') +
        (it.closed ? ' · ' + esc(t('notify_closed')) : '') + '</td>';
    const checkTd = document.createElement('td');
    const check = document.createElement('input');
    check.type = 'checkbox'; check.className = 'form-check-input'; check.checked = sentSelected.has(it.id);
    check.onchange = () => { check.checked ? sentSelected.add(it.id) : sentSelected.delete(it.id); syncSentSelection(); };
    checkTd.appendChild(check);
    tr.insertBefore(checkTd, tr.firstChild);
    const actTd = document.createElement('td');
    actTd.className = 'text-end text-nowrap';
    const resend = document.createElement('button');
    resend.className = 'btn btn-sm btn-outline-primary me-1';
    resend.textContent = t('notify_resend');
    resend.disabled = !devState.list.some(d => d.id === it.deviceId);
    resend.onclick = async () => {
      resend.disabled = true;
      try {
        const d = await postData('/api/notify/send', { title: it.title, body: it.body, popup: it.popup, bar: it.bar, deviceIds: [it.deviceId] });
        $('#notifySendMsg').textContent = sendResultMsg(d);
        await loadSent();
      } catch (e) { $('#notifySendMsg').textContent = friendlyError(e); resend.disabled = !devState.list.some(d => d.id === it.deviceId); }
    };
    actTd.appendChild(resend);
    if (!it.closed) {
      const close = document.createElement('button');
      close.className = 'btn btn-sm btn-outline-danger me-1';
      close.textContent = t('notify_close_btn');
      // 待发通知关闭即取消队列，离线也可点；已投递的远程关闭需设备在线。
      close.disabled = !it.pending && !deviceByIdOnline(it.deviceId);
      close.onclick = async () => {
        close.disabled = true;
        try {
          await postData('/api/notify/close', { id: it.id });
          it.closed = true;
          it.pending = false;
          renderSent();
        } catch (e) {
          $('#notifySendMsg').textContent = friendlyError(e);
          close.disabled = !it.pending && !deviceByIdOnline(it.deviceId);
        }
      };
      actTd.appendChild(close);
    }
    const del = document.createElement('button');
    del.className = 'btn btn-sm btn-outline-danger';
    del.textContent = t('act_delete');
    del.onclick = async () => {
      del.disabled = true;
      try {
        await postData('/api/notify/sent/delete', { ids: [it.id] });
        sentSelected.delete(it.id);
        await loadSent();
      } catch (e) { $('#notifySendMsg').textContent = friendlyError(e); del.disabled = false; }
    };
    actTd.appendChild(del);
    tr.appendChild(actTd);
    tb.appendChild(tr);
  });
  syncSentSelection();
}

async function loadList() {
  // 无设备 / 设备离线 / 未开启通知读取：与通讯录页同款，工具栏红色小字一条，不再加徽标模板。
  const dev = devState.list.find(d => d.id === devState.currentId);
  if (!currentDeviceId() || (devState.loaded && !dev)) { listenerState = null; items = []; render(); syncButtons(); $('#notifyMsg').textContent = t('err_no_device'); return; }
  if (dev && !dev.online) { listenerState = null; items = []; render(); syncButtons(); $('#notifyMsg').textContent = t('err_device_offline'); return; }
  try {
    const d = await getData('/api/notify/list', { limit: 100 });
    items = d.items || [];
    listenerState = !!d.listenerOn;
    $('#notifyMsg').textContent = d.listenerOn ? '' : t('notify_listener_off');
    render(); syncButtons();
  } catch (e) {
    items = []; render(); syncButtons();
    $('#notifyMsg').textContent = friendlyError(e);
  }
}

// 清理结果：系统保留的不可清通知/监听未连接必须明说，不能只看列表消失就当清理成功。
function showClearResult(d) {
  if (!d) return;
  if (d.systemKept > 0) $('#notifyMsg').textContent = t('notify_clear_kept', d.systemKept);
  else if (d.listenerConnected === false) $('#notifyMsg').textContent = t('notify_clear_no_listener');
}

async function loadSent() {
  try {
    const d = await getData('/api/notify/sent');
    sent = d.items || [];
    renderSent();
  } catch (_) { /* 已发送记录失败不打扰实时列表 */ }
}

$('#notifySentSelectAll').onchange = e => {
  sentSelected.clear();
  if (e.target.checked) sent.forEach(it => sentSelected.add(it.id));
  renderSent();
};
$('#notifySentBatchDelete').onclick = async () => {
  if (!sentSelected.size || !confirm(t('batch_delete_confirm', sentSelected.size))) return;
  try {
    await postData('/api/notify/sent/delete', { ids: [...sentSelected] });
    sentSelected.clear();
    await loadSent();
  } catch (e) { $('#notifySendMsg').textContent = friendlyError(e); }
};
$('#notifyRefresh').onclick = loadList;
$('#notifyCopyAll').onclick = e => copyText(
  items.map(it => [fmtDateTime(it.time), it.app, it.title, it.body].filter(Boolean).join(' ')).join('\n'), e.target);
$('#notifyClear').onclick = async () => {
  if (!confirm(t('notify_clear_confirm'))) return;
  try {
    const d = await postData('/api/notify/clear', {});
    await loadList();
    showClearResult(d);
  } catch (e) {
    $('#notifyMsg').textContent = friendlyError(e);
  }
};
$('#notifySend').onclick = async () => {
  const title = $('#notifyTitle').value.trim();
  const body = $('#notifyBody').value.trim();
  if (!title && !body) { $('#notifySendMsg').textContent = t('notify_need_text'); return; }
  sendBusy = true; syncButtons(); renderDevicePick();
  $('#notifySendMsg').textContent = t('loading');
  try {
    const d = await postData('/api/notify/send', {
      title, body,
      popup: $('#notifyPopup').checked,
      bar: $('#notifyBar').checked,
      deviceIds: [...pickedDevices], // 空=发送全部设备
    });
    $('#notifySendMsg').textContent = sendResultMsg(d);
    await loadSent();
  } catch (e) {
    $('#notifySendMsg').textContent = friendlyError(e);
  } finally {
    sendBusy = false; syncButtons(); renderDevicePick();
  }
};

async function loadSettings(force) {
  // 同步别的浏览器改的开关；正在切换保存时不覆盖，切换前发出的旧请求回来也丢弃，
  // 设备已切换时旧设备的响应同样丢弃。
  if (!currentDeviceId() || (settingsBusy && !force)) return;
  const seq = settingsSeq;
  const devId = currentDeviceId();
  try {
    const d = await getData('/api/notify/settings');
    if (seq !== settingsSeq || devId !== currentDeviceId()) return;
    $('#notifyAllowCopy').checked = d.allowCopy !== false;
    $('#notifyAllowClose').checked = d.allowClose !== false;
  } catch (_) { /* 设置读取失败保持默认开，切换时会报错提示 */ }
}
async function saveSettings(ev) {
  if (settingsBusy) return;
  settingsBusy = true;
  settingsSeq++; // 让切换前发出的 loadSettings 响应失效
  syncButtons(); // 两个开关一并禁用，保存中不能再改另一个
  try {
    const field = ev && ev.target && ev.target.id === 'notifyAllowClose' ? 'allowClose' : 'allowCopy';
    const d = await postData('/api/notify/settings', { [field]: ev.target.checked });
    $('#notifyAllowCopy').checked = d.allowCopy !== false;
    $('#notifyAllowClose').checked = d.allowClose !== false;
    $('#notifySendMsg').textContent = '';
  } catch (e) {
    $('#notifySendMsg').textContent = friendlyError(e);
    await loadSettings(true); // 失败回滚到服务端/客户端当前值（开关仍禁用中）
  } finally {
    settingsBusy = false;
    syncButtons();
  }
}
$('#notifyAllowCopy').onchange = saveSettings;
$('#notifyAllowClose').onchange = saveSettings;

$('#notifyDevicePickBtn').onclick = () => setPickOpen(!pickOpen);
$('#notifyDevicePickAll').onclick = () => { devState.list.forEach(d => pickedDevices.add(d.id)); pickSig = ''; renderDevicePick(); };
$('#notifyDevicePickClear').onclick = () => { pickedDevices.clear(); pickSig = ''; renderDevicePick(); };
document.addEventListener('click', e => {
  if (pickOpen && !e.target.closest?.('#notifyDevicePick')) setPickOpen(false);
});
document.addEventListener('keydown', e => { if (e.key === 'Escape' && pickOpen) setPickOpen(false); });
onLangChange(() => { render(); renderSent(); renderDevicePick(); loadList(); });
let lastOnline = null;
let lastHasDevice = null;
onDevicesChange(() => {
  const online = deviceOnline();
  const has = hasDevice();
  if ((lastOnline !== null && online !== lastOnline) || (lastHasDevice !== null && has !== lastHasDevice)) renderSent();
  lastOnline = online;
  lastHasDevice = has;
  renderDevicePick();
  syncButtons(); loadList(); loadSettings();
});
  await initI18n();
renderDevicePick();
syncButtons();
loadSettings();
loadList();
loadSent();
// 实时显示：页面可见时每 5 秒轮询设备通知栏，并同步允许复制/允许关闭开关
// （别的浏览器改的也要跟上；正在切换的开关不覆盖，见 loadSettings）。
setInterval(() => { if (!document.hidden) { loadList(); loadSent(); loadSettings(); } }, 5000);
onWake(() => { loadList(); loadSent(); loadSettings(); }); // 唤醒强制刷新状态
})();
