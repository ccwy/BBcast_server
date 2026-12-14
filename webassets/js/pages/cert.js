// 证书页：生成自签（pending 不生效）→ 手动更换热加载并 WSS 下发 → 设备确认状态。
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, postFormData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('cert');

let status = null;
let busy = false;
const MAX_UPLOAD_BYTES = 1024 * 1024;

function certHtml(c) {
  if (!c) return '<span class="text-secondary">' + esc(t('cert_none')) + '</span>';
  return '<div class="text-break">' + esc(t('cert_subject')) + '：' + esc(c.subject || '-') + '</div>' +
    '<div class="text-break">' + esc(t('cert_validity')) + '：' + esc(fmtDateTime(c.notBefore)) + ' ~ ' + esc(fmtDateTime(c.notAfter)) + '</div>' +
    '<div class="text-break">' + esc(t('cert_fingerprint')) + '：' + esc(c.fingerprint || '-') + '</div>';
}

// 操作进行中禁用生成/上传/更换/补发，防重复提交；更换/补发另受 pending/previous 存在与否约束。
function syncButtons() {
  $('#certGenerate').disabled = busy;
  $('#certUpload').disabled = busy;
  $('#certRotate').disabled = busy || !status?.pending;
  $('#certPush').disabled = busy || !status?.previous;
  $('#certDownloadCurrent').disabled = busy || !status?.current;
  $('#certDownloadPending').disabled = busy || !status?.pending;
}

function render() {
  if (!status) { syncButtons(); return; }
  $('#certCurrent').innerHTML = certHtml(status.current);
  $('#certPending').innerHTML = certHtml(status.pending);
  syncButtons();
  renderRecords();
  const tb = $('#certDevices');
  tb.replaceChildren();
  const devices = status.devices || [];
  if (!devices.length) {
    tb.innerHTML = '<tr><td colspan="4" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  devices.forEach(d => {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="text-break">' + esc(d.name || d.id) + '</td>' +
      '<td>' + esc(d.online ? t('cert_yes') : t('cert_no')) + '</td>' +
      '<td>' + esc(d.rotated ? t('cert_yes') : t('cert_no')) + '</td>';
    // 证书选择框显隐：按客户端实际状态渲染（导入后临时隐藏为隐藏态），点击切换并下发 cfg
    const td = document.createElement('td');
    const shown = d.certPickActual ?? d.certPickShow;
    const b = document.createElement('button');
    b.className = 'btn btn-sm ' + (shown ? 'btn-success' : 'btn-outline-secondary');
    b.textContent = t(shown ? 'cert_pick_shown' : 'cert_pick_hidden');
    b.disabled = busy;
    b.onclick = () => act('/api/cert/pick', 'cert_pick_ok', { id: d.id, certPick: !shown });
    td.appendChild(b);
    tr.appendChild(td);
    tb.appendChild(tr);
  });
}

function renderRecords() {
  const tb = $('#certRecords');
  tb.replaceChildren();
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
      '<td class="text-break">' + esc(rec.fingerprint || '-') + '</td>' +
      '<td class="text-break">' + esc(fmtDateTime(rec.notBefore)) + ' ~ ' + esc(fmtDateTime(rec.notAfter)) + '</td>' +
      '<td>' + esc(fmtDateTime(rec.createdAt)) + '</td>' +
      '<td>' + esc(t(statusKey)) + '</td>';
    const td = document.createElement('td');
    const dl = document.createElement('button');
    dl.className = 'btn btn-sm btn-outline-secondary me-1';
    dl.textContent = t('cert_download_record');
    dl.disabled = busy;
    dl.onclick = () => {
      location.href = '/api/cert/download?which=record&fingerprint=' + encodeURIComponent(rec.fingerprint);
    };
    td.append(dl);
    // 使用中的证书不显示更换/删除，只保留下载。
    if (rec.status !== 'in_use') {
      const sw = document.createElement('button');
      sw.className = 'btn btn-sm btn-warning me-1';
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

async function load() {
  try {
    status = await getData('/api/cert');
    render();
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  }
}

async function run(task, okKey, after) {
  if (busy) return;
  busy = true;
  syncButtons();
  $('#certMsg').textContent = '';
  try {
    status = await task();
    render();
    if (after) after();
    $('#certMsg').textContent = t(okKey) +
      (status.pushed !== undefined ? '（' + status.pushed + '）' : '');
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  } finally {
    busy = false;
    render();
  }
}

function act(url, okKey, body = {}) {
  return run(() => postData(url, body), okKey);
}

// 已有 pending 时生成/上传会覆盖它，先确认（带将被覆盖的指纹）。
function confirmOverwritePending() {
  if (!status?.pending) return true;
  return confirm(t('cert_pending_overwrite_confirm', status.pending.fingerprint || '-'));
}

$('#certGenerate').onclick = () => {
  const years = Number($('#certYears').value);
  if (!Number.isInteger(years) || years < 1 || years > 50) {
    $('#certMsg').textContent = t('cert_years_invalid');
    return;
  }
  if (!confirmOverwritePending()) return;
  act('/api/cert/generate', 'cert_generated', { years });
};
$('#certRotate').onclick = () => {
  const cur = status?.current?.fingerprint || '-';
  const pending = status?.pending?.fingerprint || '-';
  if (confirm(t('cert_rotate_confirm', cur, pending))) act('/api/cert/rotate', 'cert_rotated_ok');
};
$('#certPush').onclick = () => act('/api/cert/push', 'cert_pushed_ok');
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
  });
};
$('#certDownloadCurrent').onclick = () => { location.href = '/api/cert/download?which=current'; };
$('#certDownloadPending').onclick = () => { location.href = '/api/cert/download?which=pending'; };
$('#certRefresh').onclick = load;

await initI18n();
onLangChange(render);
load();
setInterval(load, 5000);
