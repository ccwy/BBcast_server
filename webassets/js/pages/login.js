// 登录页：语言切换 + 登录提交（成功后跳 /）
import { initI18n, t, toggleLang } from '../core/i18n.js';

const KEY = 'bbcast-token';
if (localStorage.getItem(KEY)) location.replace('/');

const langBtn = document.getElementById('langBtn');
if (langBtn) langBtn.onclick = () => toggleLang();

await initI18n();

const form = document.getElementById('form');
const err = document.getElementById('err');
const btn = document.getElementById('submit');

form.addEventListener('submit', async e => {
  e.preventDefault();
  err.textContent = '';
  btn.disabled = true;
  try {
    const r = await fetch('/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        username: document.getElementById('username').value.trim(),
        password: document.getElementById('password').value,
      }),
    });
    const d = await r.json().catch(() => ({}));
    if (!r.ok || !d.token) throw new Error(d.reason || t('login_fail'));
    localStorage.setItem(KEY, d.token);
    location.replace('/');
  } catch (ex) {
    err.textContent = ex.message || t('login_fail');
    btn.disabled = false;
  }
});
