// 证书页：生成自签（pending 不生效）→ 手动更换热加载并 WSS 下发 → 设备确认状态。
import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, postFormData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('cert');

let status = null;

function certHtml(c) {
  if (!c) return '<span class="text-secondary">' + esc(t('cert_none')) + '</span>';
  return '<div>' + esc(t('cert_subject')) + '：' + esc(c.subject || '-') + '</div>' +
    '<div>' + esc(t('cert_validity')) + '：' + esc(fmtDateTime(c.notBefore)) + ' ~ ' + esc(fmtDateTime(c.notAfter)) + '</div>' +
    '<div class="text-break">' + esc(t('cert_fingerprint')) + '：' + esc(c.fingerprint || '-') + '</div>';
}

function render() {
  if (!status) return;
  $('#certCurrent').innerHTML = certHtml(status.current);
  $('#certPending').innerHTML = certHtml(status.pending);
  $('#certRotate').disabled = !status.pending;
  $('#certPush').disabled = !status.previous;
  const tb = $('#certDevices');
  tb.replaceChildren();
  const devices = status.devices || [];
  if (!devices.length) {
    tb.innerHTML = '<tr><td colspan="3" class="text-secondary">' + esc(t('empty')) + '</td></tr>';
    return;
  }
  devices.forEach(d => {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td>' + esc(d.name || d.id) + '</td>' +
      '<td>' + esc(d.online ? t('cert_yes') : t('cert_no')) + '</td>' +
      '<td>' + esc(d.rotated ? t('cert_yes') : t('cert_no')) + '</td>';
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

async function act(url, okKey, body = {}) {
  $('#certMsg').textContent = '';
  try {
    status = await postData(url, body);
    render();
    $('#certMsg').textContent = t(okKey) +
      (status.pushed !== undefined ? '（' + status.pushed + '）' : '');
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  }
}

$('#certGenerate').onclick = () => {
  const years = Number($('#certYears').value);
  if (!Number.isInteger(years) || years < 1 || years > 50) {
    $('#certMsg').textContent = t('cert_years_invalid');
    return;
  }
  act('/api/cert/generate', 'cert_generated', { years });
};
$('#certRotate').onclick = () => {
  if (confirm(t('cert_rotate_confirm'))) act('/api/cert/rotate', 'cert_rotated_ok');
};
$('#certPush').onclick = () => act('/api/cert/push', 'cert_pushed_ok');
$('#certUpload').onclick = async () => {
  const cert = $('#certUploadCert').files[0];
  const key = $('#certUploadKey').files[0];
  if (!cert || !key) { $('#certMsg').textContent = t('cert_upload_need_files'); return; }
  const fd = new FormData();
  fd.append('cert', cert);
  fd.append('key', key);
  $('#certMsg').textContent = '';
  try {
    status = await postFormData('/api/cert/upload', fd);
    render();
    $('#certUploadCert').value = '';
    $('#certUploadKey').value = '';
    $('#certMsg').textContent = t('cert_uploaded');
  } catch (e) {
    $('#certMsg').textContent = friendlyError(e);
  }
};
$('#certRefresh').onclick = load;

await initI18n();
onLangChange(render);
load();
setInterval(load, 5000);
