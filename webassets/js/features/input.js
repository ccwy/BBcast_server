// 远程填字：先点按画面里的输入框，再在这里输入并发送到设备当前焦点输入框
import { $ } from '../core/dom.js';
import { api } from '../core/auth.js';
import { deviceNoticeKey } from '../core/devices.js';
import { t } from '../core/i18n.js';
import { friendlyError } from '../core/remote.js';

export function setupInput() {
  const panel = $('#inputPanel');
  const text = $('#remoteText');
  const hint = $('#remoteTextHint');

  $('#remoteInputToggle').onclick = () => {
    panel.hidden = !panel.hidden;
    if (!panel.hidden) text.focus();
  };
  $('#remoteTextClose').onclick = () => { panel.hidden = true; };

  async function send() {
    const value = text.value;
    if (!value) { hint.textContent = t('remote_empty'); return; }
    const notice = deviceNoticeKey();
    if (notice) { hint.textContent = t(notice); return; }
    try {
      const r = await api('/api/text', { method: 'POST', body: value });
      const j = await r.json().catch(() => ({}));
      if (!r.ok || !j.ok) {
        hint.textContent = t('remote_fail', friendlyError(j.reason || j.result || ('HTTP ' + r.status)));
        return;
      }
      text.value = '';
      const via = j.via === 'adb-clip' ? t('remote_via_clipboard') : j.via === 'adb' ? ' · ADB' : j.via === 'a11y' ? t('remote_via_a11y') : '';
      hint.textContent = t('remote_sent') + via;
      setTimeout(() => { if (hint.textContent.startsWith(t('remote_sent'))) hint.textContent = ''; }, 2500);
    } catch (e) {
      hint.textContent = t('remote_fail', friendlyError(e));
    }
  }

  $('#remoteTextSend').onclick = send;
  text.addEventListener('keydown', e => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); send(); }
  });
}
