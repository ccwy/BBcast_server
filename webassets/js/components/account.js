// 登录账号密码修改弹窗：由导航栏右上角用户名按钮打开，所有控制台页面共用。
import { api } from '../core/auth.js';
import { t } from '../core/i18n.js';
import { friendlyError } from '../core/remote.js';

let mask = null;

// 右上角按钮显示当前登录用户名；去掉 data-i18n，避免切换语言时被“账号/Account”覆盖。
export function setAccountButtonUsername(username) {
  const btn = document.getElementById('accountBtn');
  if (!btn || !username) return;
  btn.removeAttribute('data-i18n');
  btn.textContent = username;
}

export async function loadAccountButtonUsername() {
  try {
    const r = await api('/api/me');
    const j = await r.json().catch(() => ({}));
    if (j.loggedIn && j.username) setAccountButtonUsername(j.username);
  } catch (_) { /* 拉取失败保留“账号”兜底文案 */ }
}

function closeAccountModal() {
  if (!mask) return;
  mask.remove();
  mask = null;
  document.removeEventListener('keydown', onKey);
}

function onKey(e) {
  if (e.key === 'Escape') closeAccountModal();
}

function field(labelKey, inputType, autocomplete) {
  const wrap = document.createElement('div');
  wrap.className = 'bb-account-field';
  const label = document.createElement('label');
  label.className = 'form-label small mb-0';
  label.textContent = t(labelKey);
  const input = document.createElement('input');
  input.className = 'form-control form-control-sm';
  input.type = inputType;
  input.autocomplete = autocomplete;
  wrap.append(label, input);
  return { wrap, input };
}

export async function openAccountModal() {
  if (mask) return;
  mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  mask.id = 'accountModal';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  box.setAttribute('role', 'dialog');
  box.setAttribute('aria-modal', 'true');

  const head = document.createElement('div');
  head.className = 'bb-modal-head d-flex align-items-center justify-content-between';
  const title = document.createElement('span');
  title.textContent = t('account_title');
  const x = document.createElement('button');
  x.type = 'button';
  x.className = 'btn btn-sm btn-outline-secondary py-0';
  x.textContent = '×';
  x.onclick = closeAccountModal;
  head.append(title, x);

  const body = document.createElement('div');
  body.className = 'bb-modal-body';
  const username = field('account_username', 'text', 'username');
  const current = field('account_current_password', 'password', 'current-password');
  const next = field('account_new_password', 'password', 'new-password');
  const confirm = field('account_confirm_password', 'password', 'new-password');
  const msg = document.createElement('div');
  msg.className = 'small text-danger';
  msg.id = 'accountMsg';
  body.append(username.wrap, current.wrap, next.wrap, confirm.wrap, msg);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.type = 'button';
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('account_cancel');
  cancel.onclick = closeAccountModal;
  const save = document.createElement('button');
  save.type = 'button';
  save.className = 'btn btn-sm btn-primary';
  save.textContent = t('account_save');
  foot.append(cancel, save);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  document.addEventListener('keydown', onKey);
  mask.addEventListener('click', e => { if (e.target === mask) closeAccountModal(); });
  username.input.focus();

  try {
    const r = await api('/api/me');
    const j = await r.json().catch(() => ({}));
    if (j.loggedIn && j.username) {
      setAccountButtonUsername(j.username);
      if (!username.input.value) username.input.value = j.username;
    }
  } catch (_) { /* 只影响预填，提交时服务端仍会校验 */ }

  save.onclick = async () => {
    const name = username.input.value.trim();
    const cur = current.input.value;
    const pwd = next.input.value;
    const pwd2 = confirm.input.value;
    const fail = (text) => { msg.className = 'small text-danger'; msg.textContent = text; };
    if (!cur) { fail(t('account_err_required')); current.input.focus(); return; }
    if (name.length < 3) { fail(t('account_err_username')); username.input.focus(); return; }
    if (pwd && pwd.length < 8) { fail(t('account_err_password')); next.input.focus(); return; }
    if (pwd !== pwd2) { fail(t('account_err_mismatch')); confirm.input.focus(); return; }
    save.disabled = true;
    const old = save.textContent;
    save.textContent = t('account_saving');
    try {
      const r = await api('/api/account/credentials', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username: name, currentPassword: cur, newPassword: pwd }),
      });
      const j = await r.json().catch(() => ({}));
      if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
      setAccountButtonUsername(j.username || name);
      msg.className = 'small text-success';
      msg.textContent = t('account_saved');
      window.setTimeout(closeAccountModal, 900);
    } catch (e) {
      fail(t('account_err_generic', friendlyError(e)));
    } finally {
      save.disabled = false;
      save.textContent = old;
    }
  };
}
