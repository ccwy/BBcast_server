// 登录页：语言切换 + 登录提交（成功后跳 /）
import { initI18n, t, toggleLang, authErrorText } from '../core/i18n.js';
import { mountTheme } from '../core/theme.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 登录先绑定按钮，语言包与登录态探测异步进行，不让点击等它们。
(async () => {
mountTheme();
// 标记模块已接管表单：login.html 内联兜底据此放行提交，
// 模块解析失败（过旧浏览器）时内联脚本拦截原生 POST 并提示需 JS，
// 不假装能登录（原生 POST /login 现由服务端验密，仅作 fetch Cookie 失效兜底）。
window.__bbcastAuthReady = true;

const BOUNCE_KEY = 'bbcast-login-bounce';
const NATIVE_KEY = 'bbcast-login-native-at';
const form = document.getElementById('form');
const err = document.getElementById('err');
const btn = document.getElementById('submit');
const langBtn = document.getElementById('langBtn');
if (langBtn) langBtn.onclick = () => toggleLang();

// 原生表单登录失败 303 回 /login?err=bad|frequent|fail，映射为本地文案显示。
const errParam = new URLSearchParams(location.search).get('err');
if (errParam) {
  void initI18n('auth').then(() => {
    err.textContent = t(errParam === 'frequent' ? 'auth_err_too_frequent'
      : errParam === 'bad' ? 'auth_err_bad_credentials' : 'auth_err_login_failed');
  });
}

// 移动端可能从 bfcache 恢复登录页（JS 不重新执行），强制走一次服务端鉴权。
window.addEventListener('pageshow', e => { if (e.persisted) location.reload(); });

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
    if (!r.ok) {
      await initI18n('auth');
      throw new Error(d.reason ? authErrorText(d.reason) : t('login_fail'));
    }
    // 登录成功后先验活：个别旧 Safari（iOS 14）fetch 下发的 Cookie 未被
    // 保存/携带，直接跳首页会被服务端弹回登录页循环。验活不过改走原生
    // 表单 POST /login（服务端验密 303），不再假装登录成功。
    let alive = false;
    try {
      const mr = await fetch('/api/me', { credentials: 'same-origin', cache: 'no-store' });
      const md = mr.ok ? await mr.json().catch(() => ({})) : {};
      alive = !!md.loggedIn;
    } catch (_) {}
    if (!alive) {
      try { sessionStorage.setItem(NATIVE_KEY, String(Date.now())); } catch (_) {}
      form.submit(); // 原生提交不触发 submit 事件，服务端处理后 303
      return;
    }
    try { sessionStorage.removeItem(BOUNCE_KEY); } catch (_) {}
    try { sessionStorage.removeItem(NATIVE_KEY); } catch (_) {}
    location.replace('/');
  } catch (ex) {
    err.textContent = ex.message || t('login_fail');
    btn.disabled = false;
  }
});

// 静态文案服务端已按语言渲染；语言包只补动态文案，异步加载即可。
void initI18n('auth');

// 会话只存在 HttpOnly Cookie 里（不再写 localStorage）。打开登录页时用 Cookie 探一次 /api/me：
// 已登录直接进首页，未登录就留在登录页。用 sessionStorage 防止“登录页↔首页”来回闪。
try {
  const r = await fetch('/api/me', { credentials: 'same-origin', cache: 'no-store' });
  const d = r.ok ? await r.json().catch(() => ({})) : {};
  if (!d.loggedIn) {
    // 刚走原生登录又被弹回（10 秒内）：Cookie 仍未建立，明确报错不循环。
    let nativeAt = 0;
    try { nativeAt = Number(sessionStorage.getItem(NATIVE_KEY) || 0); } catch (_) {}
    if (nativeAt && Date.now() - nativeAt < 10000 && !errParam) {
      try { sessionStorage.removeItem(NATIVE_KEY); } catch (_) {}
      void initI18n('auth').then(() => { err.textContent = t('login_cookie_fail'); });
    }
  }
  if (d.loggedIn) {
    try { sessionStorage.removeItem(NATIVE_KEY); } catch (_) {}
    let last = 0;
    try { last = Number(sessionStorage.getItem(BOUNCE_KEY) || 0); } catch (_) {}
    if (last && Date.now() - last < 4000) {
      // 4 秒内又被弹回登录页，说明 Cookie 没建立成功；停止循环，退回手动登录。
      try { sessionStorage.removeItem(BOUNCE_KEY); } catch (_) {}
    } else {
      try { sessionStorage.setItem(BOUNCE_KEY, String(Date.now())); } catch (_) {}
      location.replace('/');
    }
  }
} catch (_) {}
})();
