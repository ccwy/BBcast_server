// 短信页：读取设备短信记录，并可发送短信（号码 + 内容）
import { $, esc, fmtTime } from '../core/dom.js';
import { getData, postData } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';

mountNav('sms');

let items = [];

function render() {
  const tb = $('#smsTbody');
  if (!tb) return;
  tb.replaceChildren();
  if (!items.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="3" class="text-secondary">' + esc(t('empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of items) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="small text-secondary text-nowrap">' + esc(fmtTime(it.date)) + '</td>' +
      '<td class="text-nowrap">' + esc(it.address || '-') + '</td>' +
      '<td class="text-break">' + esc(it.body || '') + '</td>';
    tb.appendChild(tr);
  }
}

async function load() {
  $('#smsMsg').textContent = '';
  try {
    const d = await getData('/api/sms', { limit: $('#smsLimit').value });
    items = d.items || [];
    render();
  } catch (e) {
    items = [];
    render();
    $('#smsMsg').textContent = t('load_fail', e.message);
  }
}

function showSendModal() {
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  const head = document.createElement('div');
  head.className = 'bb-modal-head';
  head.textContent = t('sms_send_title');
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const num = document.createElement('input');
  num.type = 'tel';
  num.className = 'form-control';
  num.placeholder = t('sms_number_ph');
  const content = document.createElement('textarea');
  content.className = 'form-control';
  content.rows = 5;
  content.placeholder = t('sms_body_ph');
  body.append(num, content);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  const send = document.createElement('button');
  send.className = 'btn btn-sm btn-primary';
  send.textContent = t('sms_send');
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };

  send.onclick = async () => {
    const number = num.value.trim();
    const text = content.value.trim();
    if (!number || !text) { $('#smsMsg').textContent = t('sms_required'); return; }
    send.disabled = true;
    try {
      await postData('/api/sms/send', { number, body: text });
      close();
      $('#smsMsg').textContent = t('sms_send_ok');
      await load();
    } catch (e) {
      $('#smsMsg').textContent = t('action_fail', e.message);
    } finally {
      send.disabled = false;
    }
  };
  cancel.onclick = close;
  mask.onclick = e => { if (e.target === mask) close(); };
  foot.append(cancel, send);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  num.focus();
}

$('#smsRefresh').onclick = load;
$('#smsLimit').onchange = load;
$('#smsSendBtn').onclick = showSendModal;
onLangChange(() => render());

await initI18n();
await load();
