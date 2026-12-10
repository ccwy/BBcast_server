// 登录页：语言切换 + 登录提交（成功后跳 /）
import { initI18n, t, toggleLang } from '../core/i18n.js';

const KEY = 'bbcast-token';
// 旧部署/实例重启后本地 token 往往已失效：先校验，失效就清掉并留在登录页，
// 避免“有 token 就跳首页 → 首页 401 又跳回登录”的来回闪现。
const saved = localStorage.getItem(KEY);
if (saved) {
  try {
    const r = await fetch('/api/me', { headers: { 'X-BB-Token': saved } });
    if (r.ok) location.replace('/');
    else localStorage.removeItem(KEY);
  } catch (_) { localStorage.removeItem(KEY); }
}

const langBtn = document.getElementById('langBtn');
if (langBtn) langBtn.onclick = () => toggleLang();

await initI18n('auth');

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
