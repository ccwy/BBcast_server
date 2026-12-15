// 登录页：语言切换 + 登录提交（成功后跳 /）
import { initI18n, t, toggleLang, authErrorText } from '../core/i18n.js';
import { mountTheme } from '../core/theme.js';
mountTheme();

const BOUNCE_KEY = 'bbcast-login-bounce';
// 会话只存在 HttpOnly Cookie 里（不再写 localStorage）。打开登录页时用 Cookie 探一次 /api/me：
// 已登录直接进首页，未登录就留在登录页。用 sessionStorage 防止“登录页↔首页”来回闪。
try {
  const r = await fetch('/api/me', { credentials: 'same-origin', cache: 'no-store' });
  const d = r.ok ? await r.json().catch(() => ({})) : {};
  if (d.loggedIn) {
    const last = Number(sessionStorage.getItem(BOUNCE_KEY) || 0);
    if (last && Date.now() - last < 4000) {
      // 4 秒内又被弹回登录页，说明 Cookie 没建立成功；停止循环，退回手动登录。
      sessionStorage.removeItem(BOUNCE_KEY);
    } else {
      sessionStorage.setItem(BOUNCE_KEY, String(Date.now()));
      location.replace('/');
    }
  }
} catch (_) {}

// 移动端可能从 bfcache 恢复登录页（JS 不重新执行），强制走一次服务端鉴权。
window.addEventListener('pageshow', e => { if (e.persisted) location.reload(); });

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
      credentials: 'same-origin',
      body: JSON.stringify({
        username: document.getElementById('username').value.trim(),
        password: document.getElementById('password').value,
      }),
    });
    const d = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(d.reason ? authErrorText(d.reason) : t('login_fail'));
    // 登录成功后服务端已下发 HttpOnly Cookie，无需在本地保存 token。
    sessionStorage.removeItem(BOUNCE_KEY);
    location.replace('/');
  } catch (ex) {
    err.textContent = ex.message || t('login_fail');
    btn.disabled = false;
  }
});
