// 证书页：生成自签（pending 不生效）→ 手动更换热加载并 WSS 下发 → 设备确认状态。
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, postFormData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { api } from '../core/auth.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;

mountNav('cert');

let status = null;
let busy = false;
const MAX_UPLOAD_BYTES = 1024 * 1024;
// 指纹默认折叠隐藏，点展开才显示；展开状态按「位置+指纹」记住（同一证书同时出现在
// 当前/待更换与证书记录时各处独立展开，互不串），5 秒轮询重渲染不收起。
const expandedFps = new Set();
// 证书导入显隐乐观更新：拨动开关立即反映，不等客户端实际上报（最长等一轮状态上报/5 秒轮询才回，显得迟钝）；
// 实际上报追上后清除，请求失败回滚，30 秒未追上放弃乐观值以实际上报为准。
const pickOptimistic = new Map(); // id -> {shown, at}
const pickPending = new Set();

function certName(c) {
  return c?.name || t('cert_name_default');
}

function fpToggleHtml(c, slot) {
  const fp = c.fingerprint || '';
  const key = slot + ':' + fp;
  const expanded = expandedFps.has(key);
  return '<button type="button" class="btn btn-sm btn-outline-secondary ms-2" data-cert-fp="' +
    esc(key) + '">' + esc(t(expanded ? 'cert_fp_collapse' : 'cert_fp_expand')) + '</button>' +
    (expanded
      ? '<div class="text-break mt-1">' + esc(t('cert_fingerprint')) + '：' + esc(fp || '-') + '</div>'
      : '');
}

function certHtml(c, slot) {
  if (!c) return '<span class="text-secondary">' + esc(t('cert_none')) + '</span>';
  return '<div class="text-break">' + esc(t('cert_name')) + '：' + esc(certName(c)) + fpToggleHtml(c, slot) + '</div>' +
    '<div class="text-break">' + esc(t('cert_subject')) + '：' + esc(c.subject || '-') + '</div>' +
    '<div class="text-break">' + esc(t('cert_validity')) + '：' + esc(fmtDateTime(c.notBefore)) + ' ~ ' + esc(fmtDateTime(c.notAfter)) + '</div>';
}

// 展开/收起指纹按钮（当前/待更换/记录共用，事件委托防重渲染丢监听）。
document.addEventListener('click', e => {
  const b = e.target.closest?.('[data-cert-fp]');
  if (!b) return;
  const fp = b.getAttribute('data-cert-fp');
  if (expandedFps.has(fp)) expandedFps.delete(fp); else expandedFps.add(fp);
  render();
});

// 行显示状态（含乐观更新），全局按钮禁用判定与行开关共用同一口径。
function pickShown(d) {
  const opt = pickOptimistic.get(d.id);
  if (opt && ((d.certPickActual ?? d.certPickShow) === opt.shown || Date.now() - opt.at > 30000)) {
    pickOptimistic.delete(d.id);
  }
  return pickOptimistic.get(d.id)?.shown ?? d.certPickActual ?? d.certPickShow;
}

// 操作进行中禁用生成/上传/更换/补发，防重复提交；更换/补发另受 pending/previous 存在与否约束。
function syncButtons() {
  $('#certGenerate').disabled = busy;
  $('#certUpload').disabled = busy;
  $('#certUploadCertBtn').disabled = busy;
  $('#certUploadKeyBtn').disabled = busy;
  $('#certRotate').disabled = busy || !status?.pending;
  // 补发须有过渡链（换过证书）且有在线设备；不可用时禁用并以 title 说明原因，不静默无反应。
  const onlineCount = (status?.devices || []).filter(d => d.online).length;
  const pushBtn = $('#certPush');
  pushBtn.disabled = busy || !status?.previous || onlineCount === 0;
  pushBtn.title = !status?.previous ? t('cert_push_no_chain')
    : onlineCount === 0 ? t('cert_push_no_online') : '';
  $('#certDownloadCurrent').disabled = busy || !status?.current;
  $('#certDownloadPending').disabled = busy || !status?.pending;
  // 全局全部按钮：全部同状态禁用同向（全显示禁用显示全部、全隐藏禁用隐藏全部），不一致都可用。
  const pickStates = (status?.devices || []).map(pickShown);
  $('#certPickGlobalShow').disabled = busy || !pickStates.length || pickStates.every(Boolean);
  $('#certPickGlobalHide').disabled = busy || !pickStates.length || pickStates.every(s => !s);
}

function render() {
  if (!status) { syncButtons(); return; }
  $('#certCurrent').innerHTML = certHtml(status.current, 'current');
  $('#certPending').innerHTML = certHtml(status.pending, 'pending');
  syncButtons();
  renderRecords();
  const tb = $('#certDevices');
  tb.textContent = '';
  const devices = status.devices || [];
  if (!devices.length) {
    tb.innerHTML = '<tr><td colspan="5" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  devices.forEach(d => {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="text-break">' + esc(d.name || d.id) + '</td>' +
      '<td>' + (d.online ? '<span class="badge text-bg-success">' + t('status_online') + '</span>' : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>') + '</td>' +
      '<td>' + esc(d.rotated ? t('cert_yes') : t('cert_no')) + '</td>';
    // 证书导入显隐开关（与设备管理开机自启同款）：checked=显示；乐观值优先（拨动立即生效），
    // 否则按客户端实际状态（导入后临时隐藏为隐藏态）。
    const td = document.createElement('td');
    const shown = pickShown(d);
    const wrap = document.createElement('div');
    wrap.className = 'form-check form-switch m-0';
    const b = document.createElement('input');
    b.className = 'form-check-input';
    b.type = 'checkbox';
    b.setAttribute('role', 'switch');
    b.checked = !!shown;
    b.disabled = busy || !d.online || pickPending.has(d.id);
    b.title = !d.online ? t('err_device_offline') : t('cert_pick');
    b.setAttribute('aria-label', t('cert_pick'));
    b.onchange = () => togglePick(d, shown);
    wrap.appendChild(b);
    td.appendChild(wrap);
    tr.appendChild(td);
    // 单台补发：只下发该设备。无过渡链/已是当前证书/离线时禁用并以 title 说明，不静默无反应。
    const ptd = document.createElement('td');
    const pb = document.createElement('button');
    pb.className = 'btn btn-sm btn-outline-secondary';
    pb.textContent = t('cert_push_one');
    pb.disabled = busy || !status.previous || d.rotated || !d.online;
    pb.title = !status.previous ? t('cert_push_no_chain')
      : d.rotated ? t('cert_push_already')
      : !d.online ? t('err_device_offline') : '';
    pb.onclick = () => pushOne(d);
    ptd.appendChild(pb);
    tr.appendChild(ptd);
    tb.appendChild(tr);
  });
}

function renderRecords() {
  const tb = $('#certRecords');
  tb.textContent = '';
  const records = status.records || [];
  if (!records.length) {
    tb.innerHTML = '<tr><td colspan="5" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  records.forEach(rec => {
    const tr = document.createElement('tr');
    const statusKey = rec.status === 'in_use' ? 'cert_status_in_use'
      : rec.status === 'used' ? 'cert_status_used' : 'cert_status_unused';
    tr.innerHTML =
      '<td class="text-break">' + esc(certName(rec)) + fpToggleHtml(rec, 'record') + '</td>' +
      '<td class="text-break">' + esc(fmtDateTime(rec.notBefore)) + ' ~ ' + esc(fmtDateTime(rec.notAfter)) + '</td>' +
      '<td>' + esc(fmtDateTime(rec.createdAt)) + '</td>' +
      '<td>' + esc(t(statusKey)) + '</td>';
    const td = document.createElement('td');
    const dl = document.createElement('button');
    dl.className = 'btn btn-sm btn-outline-secondary me-1';
    dl.textContent = t('cert_download_record');
    dl.disabled = busy;
    dl.onclick = () => downloadCert('record', rec.fingerprint);
    td.append(dl);
    // 使用中的证书不显示更换/删除，只保留下载。
    if (rec.status !== 'in_use') {
      const sw = document.createElement('button');
      sw.className = 'btn btn-sm btn-outline-warning me-1';
      sw.textContent = t('cert_switch_record');
      sw.disabled = busy;
      sw.onclick = () => {
        const cur = status?.current?.fingerprint || '-';
        if (confirm(t('cert_switch_confirm', cur, rec.fingerprint || '-'))) {
          act('/api/cert/rotate', 'cert_rotated_ok', { fingerprint: rec.fingerprint });
        }
      };
      const del = document.createElement('button');
      del.className = 'btn btn-sm btn-outline-danger';
      del.textContent = t('cert_delete_record');
      del.disabled = busy;
      del.onclick = () => {
        if (confirm(t('cert_delete_confirm', rec.fingerprint || '-'))) {
          act('/api/cert/record/delete', 'cert_deleted', { fingerprint: rec.fingerprint });
        }
      };
      td.append(sw, del);
    }
    tr.appendChild(td);
    tb.appendChild(tr);
  });
}

// 证书+私钥下载走 POST（防跨站 GET 触发下载、指纹不进 URL）：fetch 拿 blob 再触发浏览器下载。
async function downloadCert(which, fingerprint) {
  if (busy) return;
  busy = true;
  syncButtons();
  $('#certMsg').textContent = '';
  try {
    const r = await api('/api/cert/download', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ which, fingerprint: fingerprint || '' }),
    });
    if (!r.ok) {
      let j = null;
      try { j = await r.json(); } catch (_) {}
      throw new Error((j && j.reason) || ('HTTP ' + r.status));
    }
    const blob = await r.blob();
    const cd = r.headers.get('Content-Disposition') || '';
    const m = cd.match(/filename="([^"]+)"/);
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = m ? m[1] : 'bbcast-cert.zip';
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(a.href), 10000);
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  } finally {
    busy = false;
    render();
  }
}

async function load() {
  try {
    status = await getData('/api/cert');
    render();
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  }
}

async function run(task, okKey, after, msgFn) {
  if (busy) return;
  busy = true;
  syncButtons();
  render(); // busy 期间每行补发按钮/显隐开关一并禁用，防重复点击
  $('#certMsg').textContent = '';
  try {
    status = await task();
    render();
    if (after) after();
    $('#certMsg').textContent = msgFn ? msgFn(status) : t(okKey) +
      (status.pushed !== undefined
        ? '（' + (status.pushed > 0 ? t('cert_pushed_count', status.pushed) : t('cert_push_no_online')) + '）'
        : '');
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  } finally {
    busy = false;
    render();
  }
}

async function togglePick(d, shown) {
  if (busy || pickPending.has(d.id)) return;
  pickPending.add(d.id);
  pickOptimistic.set(d.id, { shown: !shown, at: Date.now() });
  render(); // 开关立即拨动
  $('#certMsg').textContent = '';
  try {
    status = await postData('/api/cert/pick', { id: d.id, certPick: !shown });
    $('#certMsg').textContent = t('cert_pick_ok');
  } catch (e) {
    pickOptimistic.delete(d.id); // 失败回滚到实际上报状态
    $('#certMsg').textContent = friendlyError(e);
  } finally {
    pickPending.delete(d.id);
    render();
  }
}

function act(url, okKey, body = {}) {
  return run(() => postData(url, body), okKey);
}

// 单台补发：只下发该设备，结果按后端 pushResult 明示已下发/离线未下发/连接异常未下发。
function pushOne(d) {
  const name = d.name || d.id;
  return run(() => postData('/api/cert/push', { deviceId: d.id }), 'cert_pushed_ok', null, st =>
    st.pushResult === 'sent' ? t('cert_pushed_one', name)
      : st.pushResult === 'offline' ? t('cert_push_one_offline', name)
      : t('cert_push_one_failed', name));
}

// 已有 pending 时生成/上传会覆盖它，先确认（带将被覆盖的指纹）。
function confirmOverwritePending() {
  if (!status?.pending) return true;
  return confirm(t('cert_pending_overwrite_confirm', status.pending.fingerprint || '-'));
}

$('#certGenerate').onclick = () => {
  const name = $('#certName').value.trim();
  if (!name || [...name].length > 64) {
    $('#certMsg').textContent = t('cert_name_invalid');
    return;
  }
  const years = Number($('#certYears').value);
  if (!Number.isInteger(years) || years < 1 || years > 50) {
    $('#certMsg').textContent = t('cert_years_invalid');
    return;
  }
  if (!confirmOverwritePending()) return;
  act('/api/cert/generate', 'cert_generated', { years, name });
};
$('#certRotate').onclick = () => {
  const cur = status?.current?.fingerprint || '-';
  const pending = status?.pending?.fingerprint || '-';
  if (confirm(t('cert_rotate_confirm', cur, pending))) act('/api/cert/rotate', 'cert_rotated_ok');
};
$('#certPush').onclick = () => act('/api/cert/push', 'cert_pushed_ok');
async function globalPick(shown) {
  if (busy) return;
  (status?.devices || []).forEach(d => pickOptimistic.set(d.id, { shown, at: Date.now() }));
  render(); // 开关立即拨动
  await run(async () => { try { return await postData('/api/cert/pick', { all: true, certPick: shown }); } catch (e) { pickOptimistic.clear(); throw e; } }, 'cert_pick_ok', null,
    st => t('global_result', st.total ?? 0, st.sentCount ?? 0, st.offline ?? 0));
}
$('#certPickGlobalShow').onclick = () => globalPick(true);
$('#certPickGlobalHide').onclick = () => globalPick(false);
$('#certUpload').onclick = () => {
  const cert = $('#certUploadCert').files[0];
  const key = $('#certUploadKey').files[0];
  if (!cert || !key) { $('#certMsg').textContent = t('cert_upload_need_files'); return; }
  if (cert.size > MAX_UPLOAD_BYTES || key.size > MAX_UPLOAD_BYTES) {
    $('#certMsg').textContent = t('cert_upload_too_large');
    return;
  }
  if (!confirmOverwritePending()) return;
  const fd = new FormData();
  fd.append('cert', cert);
  fd.append('key', key);
  run(() => postFormData('/api/cert/upload', fd), 'cert_uploaded', () => {
    $('#certUploadCert').value = '';
    $('#certUploadKey').value = '';
    syncFileNames();
  });
};
// 自定义文件选择：原生 file input 的「选择文件/未选择任何文件」是浏览器控件文案，不随页面语言，
// 故隐藏原生 input，按钮与文件名显示走 i18n；已选文件名本身不翻译。
function syncFileName(inputId, nameId) {
  const f = $('#' + inputId).files[0];
  const el = $('#' + nameId);
  el.textContent = f ? f.name : t('file_none');
  el.title = f ? f.name : '';
}
for (const [btnId, inputId, nameId] of [
  ['certUploadCertBtn', 'certUploadCert', 'certUploadCertName'],
  ['certUploadKeyBtn', 'certUploadKey', 'certUploadKeyName'],
]) {
  $('#' + btnId).onclick = () => $('#' + inputId).click();
  $('#' + inputId).onchange = () => syncFileName(inputId, nameId);
}
function syncFileNames() {
  syncFileName('certUploadCert', 'certUploadCertName');
  syncFileName('certUploadKey', 'certUploadKeyName');
}
$('#certDownloadCurrent').onclick = () => downloadCert('current');
$('#certDownloadPending').onclick = () => downloadCert('pending');
$('#certRefresh').onclick = load;

  await initI18n();
syncFileNames();
onLangChange(() => { render(); syncFileNames(); });
load();
setInterval(load, 5000);
onWake(() => { void load(); }); // 唤醒强制刷新状态
})();
