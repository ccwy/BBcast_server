// 登录页：语言切换 + 登录提交（成功后跳 /）
import { initI18n, t, toggleLang } from '../core/i18n.js';

const KEY = 'bbcast-token';
const BOUNCE_KEY = 'bbcast-login-bounce';
// 旧部署/实例重启后本地 token 往往已失效：先校验，失效就清掉并留在登录页，
// 避免“有 token 就跳首页 → 首页 401 又跳回登录”的来回闪现。
const saved = localStorage.getItem(KEY);
if (saved) {
  try {
    // /api/me 会用有效 token 重新下发页面 Cookie；移动端彻底退出浏览器后
    // 原会话 Cookie 可能丢失，这一步把 Cookie 补回来，首页才不会再次 302 回登录页。
    const r = await fetch('/api/me', {
      headers: { 'X-BB-Token': saved },
      credentials: 'same-origin',
      cache: 'no-store',
    });
    if (r.ok) {
      const last = Number(sessionStorage.getItem(BOUNCE_KEY) || 0);
      if (last && Date.now() - last < 4000) {
        // 4 秒内又被弹回登录页，说明 Cookie 没建立成功；停止循环，退回手动登录。
        localStorage.removeItem(KEY);
        sessionStorage.removeItem(BOUNCE_KEY);
      } else {
        sessionStorage.setItem(BOUNCE_KEY, String(Date.now()));
        location.replace('/');
      }
    } else {
      localStorage.removeItem(KEY);
    }
  } catch (_) { localStorage.removeItem(KEY); }
}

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
      body: JSON.stringify({
        username: document.getElementById('username').value.trim(),
        password: document.getElementById('password').value,
      }),
    });
    const d = await r.json().catch(() => ({}));
    if (!r.ok || !d.token) throw new Error(d.reason || t('login_fail'));
    localStorage.setItem(KEY, d.token);
    sessionStorage.removeItem(BOUNCE_KEY);
    location.replace('/');
  } catch (ex) {
    err.textContent = ex.message || t('login_fail');
    btn.disabled = false;
  }
});
