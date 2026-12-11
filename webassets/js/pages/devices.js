// 设备管理页：设备表格、重命名/删除/切换控制、添加设备信息
import { $, esc, fmtDateTime } from '../core/dom.js';
import { api } from '../core/auth.js';
import { t, initI18n, onLangChange } from '../core/i18n.js';
import { getDevices, devState, fetchDevices, selectDevice, onDevicesChange } from '../core/devices.js';
import { mountNav } from '../components/nav.js';

mountNav('devices');

function renderTable() {
  const tb = $('#devTbody');
  if (!tb) return;
  const devices = getDevices();
  tb.replaceChildren();
  if (!devices.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="7" class="text-secondary">' + t('no_devices') + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const d of devices) {
    const tr = document.createElement('tr');
    const status = d.online
      ? '<span class="badge text-bg-success">' + t('status_online') + '</span>'
      : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>';
    const cur = d.id === devState.currentId
      ? ('<button class="btn btn-sm btn-primary disabled">' + t('act_current') + '</button>')
      : ('<button class="btn btn-sm btn-outline-primary" data-act="use" data-id="' + d.id + '">' + t('act_control') + '</button>');
    // 诊断日志开关：默认开启，关闭后设备端不再记录运行日志（服务端为准，离线也会记住，上线自动同步）
    const diagOn = d.diag !== false;
    const diag = '<div class="form-check form-switch m-0">' +
      '<input class="form-check-input" type="checkbox" role="switch" data-act="diag" data-id="' + d.id + '"' +
      (diagOn ? ' checked' : '') + ' title="' + esc(t('diag_hint')) + '"></div>';
    // 开机自启来自数据库（设备上报后落库），离线也能看到上次配置
    const auto = d.autoStart === true ? t('dev_autostart_on') : (d.autoStart === false ? t('dev_autostart_off') : '');
    const nameCell = '<td>' + esc(d.name || d.id.slice(0, 8)) +
      (auto ? '<div class="small text-secondary">' + esc(auto) + '</div>' : '') + '</td>';
    tr.innerHTML =
      nameCell +
      '<td>' + esc(d.model || '-') + '</td>' +
      '<td class="small text-secondary">' + esc(d.appVer || '-') + '</td>' +
      '<td>' + status + '</td>' +
      '<td class="small text-secondary text-nowrap">' + fmtDateTime(d.lastSeen) + '</td>' +
      '<td>' + diag + '</td>' +
      '<td class="text-nowrap">' + cur +
        ' <button class="btn btn-sm btn-outline-primary" data-act="upgrade" data-id="' + d.id + '">' + t('act_upgrade') + '</button>' +
        ' <button class="btn btn-sm btn-outline-secondary" data-act="rename" data-id="' + d.id + '">' + t('act_rename') + '</button>' +
        ' <button class="btn btn-sm btn-outline-danger" data-act="delete" data-id="' + d.id + '">' + t('act_delete') + '</button>' +
      '</td>';
    tb.appendChild(tr);
  }
  tb.querySelectorAll('[data-act]').forEach(b => {
    b.onclick = () => {
      const id = b.dataset.id;
      if (b.dataset.act === 'use') selectDevice(id);
      else if (b.dataset.act === 'upgrade') pushClientUpdate(id);
      else if (b.dataset.act === 'rename') renameDevice(id);
      else if (b.dataset.act === 'delete') deleteDevice(id);
      else if (b.dataset.act === 'diag') setDiag(b);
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
    if (j.sent === false) console.info('设备离线，诊断开关已保存，上线后自动同步');
  } catch (e) {
    input.checked = !want; // 失败回滚
    alert(e.message || 'failed');
  } finally {
    input.disabled = false;
  }
}

// 推送客户端升级：服务端从 data/client-apk 取最新 APK，走和普通推送一致的下载安装链路
async function pushClientUpdate(id) {
  const d = getDevices().find(x => x.id === id);
  const deviceName = d ? (d.name || d.id.slice(0, 8)) : id;
  let apkName = '';
  try {
    const meta = await api('/api/client-update');
    const mj = await meta.json().catch(() => ({}));
    if (meta.ok && mj.name) apkName = mj.name;
  } catch (_) { /* 没有升级包时 POST 会给出具体错误，这里不阻断确认框 */ }
  if (!confirm(t('upgrade_confirm', deviceName, apkName || t('upgrade_unknown_apk')))) return;
  try {
    const r = await api('/api/client-update', {
      method: 'POST',
      body: JSON.stringify({ id, silent: true }),
      headers: { 'Content-Type': 'application/json' },
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    alert(j.online === false ? t('upgrade_offline') : t('upgrade_pushed', j.name));
  } catch (e) {
    alert(e.message || 'failed');
  }
}

async function renameDevice(id) {
  const d = getDevices().find(x => x.id === id);
  const name = prompt(t('rename_prompt'), d ? d.name : '');
  if (name == null) return;
  const nm = name.trim();
  if (!nm) return;
  const r = await api('/api/device/rename', { method: 'POST', body: JSON.stringify({ id, name: nm }), headers: { 'Content-Type': 'application/json' } });
  if (r.ok) fetchDevices();
  else alert((await r.json()).reason || 'failed');
}

async function deleteDevice(id) {
  const d = getDevices().find(x => x.id === id);
  if (!confirm(t('confirm_delete', d ? (d.name || d.id.slice(0, 8)) : id))) return;
  const r = await api('/api/device/delete', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
  if (r.ok) {
    if (id === devState.currentId) devState.currentId = '';
    fetchDevices();
  } else alert((await r.json()).reason || 'failed');
}


// 客户端升级卡片：预置 CLIENT_APK_URL，下载 GitHub Release latest / 直链 / 镜像直链到 data/client-apk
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

const CLIENT_APK_JOB_KEY = 'bbcast.clientApkJob';
let clientApkPoll = null;

function readApkJobId() { try { return localStorage.getItem(CLIENT_APK_JOB_KEY) || ''; } catch (_) { return ''; } }
function saveApkJobId(id) { try { if (id) localStorage.setItem(CLIENT_APK_JOB_KEY, id); else localStorage.removeItem(CLIENT_APK_JOB_KEY); } catch (_) {} }

// 轮询服务端后台下载任务，把进度渲染到“客户端升级”卡片。
// 下载在服务端后台 goroutine 里跑，页面只负责显示；jobId 存 localStorage，
// 所以下载中即使离开/刷新页面，回来也能凭 jobId 继续显示真实进度。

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
  if (name) { name.textContent = ''; name.title = ''; }
  if (size) size.textContent = '';
  if (speed) speed.textContent = '';
  if (pct) pct.textContent = '';
}

// 进度条下方的信息行：文件名 → 已下载/总大小 → 速度 → 百分比
function renderClientApkMeta(jj, read, total, pct) {
  const meta = $('#clientApkMeta');
  if (!meta) return;
  const name = $('#clientApkName');
  const size = $('#clientApkSize');
  const speed = $('#clientApkSpeed');
  const pctEl = $('#clientApkPct');
  if (name) {
    if (jj.name) { name.textContent = jj.name; name.title = jj.name; }
    name.hidden = !name.textContent;
  }
  if (size) size.textContent = total > 0
    ? apkMB(read) + ' / ' + apkMB(total) + ' MB'
    : (read > 0 ? apkMB(read) + ' MB' : '');
  if (speed) {
    const sp = Number(jj.speed || 0);
    speed.textContent = jj.status === 'done' ? '' : (sp > 0 ? apkMB(sp, 2) + ' MB/s' : '—');
    speed.hidden = !speed.textContent;
  }
  if (pctEl) pctEl.textContent = total > 0 ? pct + '%' : '—';
  meta.classList.remove('d-none');
}

function watchClientApkJob(id, btn) {
  const msg = $('#clientApkMsg');
  const bar = $('#clientApkBar');
  const wrap = $('#clientApkProgressWrap');
  if (clientApkPoll) { clearTimeout(clientApkPoll); clientApkPoll = null; }
  if (wrap) wrap.classList.remove('d-none');
  if (bar) { bar.className = 'progress-bar progress-bar-striped progress-bar-animated'; bar.style.width = '0%'; }
  resetClientApkMeta();
  if (msg) msg.textContent = t('upgrade_downloading_hint');
  return new Promise((resolve, reject) => {
    const tick = async () => {
      try {
        const rr = await api('/api/client-update/download/status?id=' + encodeURIComponent(id));
        const jj = await rr.json().catch(() => ({}));
        if (rr.status === 404) { // 任务已过期或服务重启，无法再跟踪
          saveApkJobId('');
          if (wrap) wrap.classList.add('d-none');
          if (bar) { bar.style.width = '0%'; bar.className = 'progress-bar'; }
          resetClientApkMeta();
          if (msg) msg.textContent = '';
          resolve(null);
          return;
        }
        if (!rr.ok || !jj.ok) throw new Error(jj.reason || ('HTTP ' + rr.status));
        const read = Number(jj.read || 0);
        const total = Number(jj.total || 0);
        const pct = total > 0 ? Math.min(100, Math.round(read * 100 / total)) : 0;
        if (bar) bar.style.width = pct + '%';
        renderClientApkMeta(jj, read, total, pct);
        if (msg) msg.textContent = t('upgrade_downloading_hint');
        if (jj.status === 'done') {
          if (bar) { bar.style.width = '100%'; bar.className = 'progress-bar bg-success'; }
          renderClientApkMeta(jj, total || read, total || read, 100);
          if (msg) msg.textContent = t('upgrade_download_ok', jj.name, Math.round((jj.size || 0) / 1048576));
          saveApkJobId('');
          resolve(jj);
          return;
        }
        if (jj.status === 'error') throw new Error(jj.error || t('upgrade_download_fail', ''));
        clientApkPoll = setTimeout(tick, 500);
      } catch (e) {
        saveApkJobId('');
        if (bar) bar.className = 'progress-bar bg-danger';
        const speed = $('#clientApkSpeed');
        if (speed) speed.textContent = '';
        if (msg) msg.textContent = t('upgrade_download_fail', e.message || 'failed');
        reject(e);
      }
    };
    tick();
  });
}

async function downloadClientAPK() {
  const input = $('#clientApkUrl');
  const btn = $('#clientApkDownload');
  if (!input || !btn) return;
  const url = input.value.trim();
  btn.disabled = true;
  resetClientApkMeta();
  const old = btn.textContent;
  btn.textContent = t('upgrade_downloading');
  try {
    // 服务端后台下载；拿到任务 id 存起来，页面轮询进度，离开页面回来仍可续显示。
    const sr = await api('/api/client-update/download/start', {
      method: 'POST',
      body: JSON.stringify({ url }),
      headers: { 'Content-Type': 'application/json' },
    });
    const sj = await sr.json().catch(() => ({}));
    if (!sr.ok || !sj.ok || !sj.id) throw new Error(sj.reason || ('HTTP ' + sr.status));
    saveApkJobId(sj.id);
    await watchClientApkJob(sj.id, btn);
  } catch (e) {
    const msg = $('#clientApkMsg');
    const bar = $('#clientApkBar');
    if (bar) bar.className = 'progress-bar bg-danger';
    if (msg) msg.textContent = t('upgrade_download_fail', e.message || 'failed');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
}

// 页面加载时若本地记录了未完成的下载任务，重新挂上进度显示（下载本身在服务端一直在跑）。
async function resumeClientDownloadIfAny() {
  const id = readApkJobId();
  if (!id) return;
  const btn = $('#clientApkDownload');
  if (btn) btn.disabled = true;
  try { await watchClientApkJob(id, btn); } catch (_) {}
  finally { if (btn) btn.disabled = false; }
}

$('#clientApkDownload')?.addEventListener('click', downloadClientAPK);

onDevicesChange(renderTable);
onLangChange(renderTable);
renderTable();

await initI18n();
await loadClientUpdateMeta();
await resumeClientDownloadIfAny();
