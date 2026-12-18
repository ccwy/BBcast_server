// 首次使用页：创建管理员（403/409 跳 /login，成功跳 /login）
import { initI18n, t, toggleLang, authErrorText } from '../core/i18n.js';
import { mountTheme } from '../core/theme.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 登录/初始化先绑定按钮，语言包异步加载，不让点击等语言包。
(async () => {
mountTheme();
// 标记模块已接管：setup.html 内联兜底据此放行按钮，
// 模块解析失败（过旧浏览器）时点击明确提示需 JS，不静默无响应。
window.__bbcastAuthReady = true;

// 初始化页只会在服务端无账号时出现；会话使用 HttpOnly Cookie，不再涉及 localStorage token。

const $ = s => document.querySelector(s);
const msg = $('#msg');
const btn = $('#go');

const langBtn = document.getElementById('langBtn');
if (langBtn) langBtn.onclick = () => toggleLang();

// 静态文案服务端已按语言渲染；语言包异步加载，提交时再等它补动态文案。
void initI18n('auth');

function setMsg(text, cls) {
  msg.className = 'msg ' + (cls || '');
  msg.textContent = text || '';
}

async function submit() {
  if (btn.disabled) return;
  btn.disabled = true;
  // initI18n 等待上限 2 秒（见 i18n.js），语言包挂住不拖住提交校验。
  try { await initI18n('auth'); } catch (_) {}
  const username = $('#u').value.trim();
  const p = $('#p').value, p2 = $('#p2').value;
  setMsg('');
  if (username.length < 3) { setMsg(t('setup_err_user'), 'err'); btn.disabled = false; return; }
  if (p.length < 8) { setMsg(t('setup_err_pass'), 'err'); btn.disabled = false; return; }
  if (p !== p2) { setMsg(t('setup_err_match'), 'err'); btn.disabled = false; return; }

  setMsg(t('setup_creating'), 'info');
  try {
    const r = await fetch('/api/setup', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username, password: p }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) {
      // 服务端已存在账号（403 已初始化 / 409 用户名已存在）说明向导已完成，直接跳登录页
      if (r.status === 403 || r.status === 409) {
        setMsg(t('setup_initialized'), 'info');
        setTimeout(() => { location.replace('/login'); }, 700);
        return;
      }
      setMsg(j.reason ? authErrorText(j.reason) : t('setup_fail', r.status), 'err');
      btn.disabled = false;
      return;
    }
    setMsg(t('setup_ok'), 'ok');
    // 创建成功后直接用同一账号登录，避免用户再次手输导致“初始化了却登录不上”
    try {
      const lr = await fetch('/api/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        credentials: 'same-origin',
        body: JSON.stringify({ username, password: p }),
      });
      const lj = await lr.json().catch(() => ({}));
      if (lr.ok) {
        // 登录响应已下发 HttpOnly Cookie，直接进首页即可。
        location.replace('/');
        return;
      }
    } catch (_) {}
    setTimeout(() => { location.replace('/login'); }, 700);
  } catch (e) {
    setMsg(t('setup_network', e), 'err');
    btn.disabled = false;
  }
}

btn.onclick = submit;
document.addEventListener('keydown', e => { if (e.key === 'Enter') submit(); });
$('#u').focus();
})();
