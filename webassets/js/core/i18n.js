// 语言包加载器：语言包是 /web/i18n/<lang>.json 纯数据文件，按需 fetch 并缓存。
const KEY = 'bbcast-lang';
const browserLang = () => ((navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en');
let lang = localStorage.getItem(KEY) || browserLang();

// 语言同时写入 Cookie：页面导航由服务端读取 Cookie 直接渲染目标语言，
// 不再出现“先中文、等 JS 加载完再变英文”的闪烁。
function syncLangCookie(l) {
  // 会话级 Cookie（无 max-age）：语言偏好本身存 localStorage，每次打开页面重新同步。
  try { document.cookie = 'bbcast-lang=' + l + '; path=/; SameSite=Lax'; } catch (_) {}
}
syncLangCookie(lang);

// 强制所有可见 Cookie 会话级：反代/浏览器插件插入的持久 Cookie 逐个以
// 无过期重写覆盖（同名同值、path=/）。除 host-only 外，按 hostname 逐级
// 剥标签对每个父域（至少两段）各发一份 domain=父域，覆盖父域那份持久版
// （如 _clck 在 .192286.xyz 上，host-only 重写覆盖不了）；IP/localhost 跳过父域。
// 页面加载先扫一遍，之后定时扫，插件中途插入的也能转；
// 重写不触发任何事件、值不变，无循环无刷屏。
// HttpOnly 的 JS 看不到，由服务端中间件回写（见 cookie_session.go）。
function parentDomains() {
  const host = location.hostname.toLowerCase().replace(/\.$/, '');
  if (!host || host === 'localhost' || host.includes(':') || /^\d+\.\d+\.\d+\.\d+$/.test(host)) return [];
  const labels = host.split('.');
  const out = [];
  for (let i = 1; labels.length - i >= 2; i++) out.push(labels.slice(i).join('.'));
  return out;
}
function forceSessionCookies() {
  try {
    const secure = location.protocol === 'https:' ? '; Secure' : '';
    const domains = ['', ...parentDomains()];
    for (const part of document.cookie.split(';')) {
      const i = part.indexOf('=');
      if (i <= 0) continue;
      const name = part.slice(0, i).trim();
      if (!name) continue;
      for (const d of domains) {
        document.cookie = name + '=' + part.slice(i + 1) + '; path=/; SameSite=Lax' + secure + (d ? '; domain=' + d : '');
      }
    }
  } catch (_) {}
}
forceSessionCookies();
setInterval(forceSessionCookies, 5000);
// 登录/初始化页走 auth 小语言包，其余控制台页走 console；按路径判定，
// 模块加载时即可预载对应语言包（见文件末尾顶层等待）。
let scope = (location.pathname === '/login' || location.pathname === '/setup') ? 'auth' : 'console';
const dict = {};
const loadPromises = {};
const listeners = [];

const fileOf = (l, s) => l + (s === 'auth' ? '-auth' : '');

export const currentLang = () => lang;
export const onLangChange = cb => { listeners.push(cb); };

export function t(k, ...a) {
  const cur = dict[fileOf(lang, scope)] || {};
  const fallback = dict[fileOf('zh', scope)] || {};
  const s = cur[k] ?? fallback[k] ?? k;
  let n = 0;
  return String(s).replace(/\{(\d+)\}|%[sd]/g, (_, i) => (i !== undefined ? (a[Number(i)] ?? '') : (a[n++] ?? '')));
}

function load(l, s) {
  const key = fileOf(l, s);
  if (!loadPromises[key]) {
    loadPromises[key] = (async () => {
      try {
        const opt = AbortSignal.timeout ? { signal: AbortSignal.timeout(5000) } : {};
        dict[key] = await (await fetch('/web/i18n/' + key + '.json', opt)).json();
      } catch (_) { dict[key] = {}; }
    })();
  }
  return loadPromises[key];
}

export function applyI18n() {
  document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
  document.querySelectorAll('[data-i18n]').forEach(el => { el.textContent = t(el.dataset.i18n); });
  document.querySelectorAll('[data-i18n-title]').forEach(el => { el.title = t(el.dataset.i18nTitle); });
  document.querySelectorAll('[data-i18n-ph]').forEach(el => { el.placeholder = t(el.dataset.i18nPh); });
  document.querySelectorAll('[data-i18n-aria]').forEach(el => { el.setAttribute('aria-label', t(el.dataset.i18nAria)); });
  document.querySelectorAll('[data-i18n-alt]').forEach(el => { el.alt = t(el.dataset.i18nAlt); });
  const b = document.getElementById('langBtn');
  if (b) b.textContent = lang === 'zh' ? 'EN' : '中文';
  for (const cb of listeners) { try { cb(lang); } catch (_) {} }
}

export async function setLang(l) {
  lang = l === 'en' ? 'en' : 'zh';
  localStorage.setItem(KEY, lang);
  syncLangCookie(lang);
  await initI18n(scope);
}

// 登录/初始化接口回中文 reason，按 auth 语言包翻译，不透传中文
export function authErrorText(reason) {
  const s = String(reason || '');
  if (/尝试过于频繁/.test(s)) return t('auth_err_too_frequent');
  if (/用户名或密码错误/.test(s)) return t('auth_err_bad_credentials');
  if (/登录失败/.test(s)) return t('auth_err_login_failed');
  if (/系统已初始化/.test(s)) return t('auth_err_initialized');
  if (/用户名 3-64 位|用户名或密码过长/.test(s)) return t('auth_err_user_pass_len');
  if (/创建失败|生成密码失败/.test(s)) return t('auth_err_create_failed');
  return s && !/[\u4e00-\u9fff]/.test(s) ? s : t('auth_err_generic');
}

export const toggleLang = () => setLang(lang === 'zh' ? 'en' : 'zh');

// scope='console' 只加载控制台语言包；scope='auth' 只加载登录/初始化页语言包，
// 登录页不会顺带下载控制台的模块文案。
export async function initI18n(s = 'console') {
  scope = s === 'auth' ? 'auth' : 'console';
  await load('zh', scope);
  await load(lang, scope);
  applyI18n();
}

// 顶层等待语言包就绪再让页面模块执行：此前 mountNav 立即拉设备列表，
// 设备接口比语言包先回时 onDevicesChange 回调里的 t('err_no_device') 等
// 动态文案会写成原始键，且定位/安装/录音页没有重绘监听，键名一直残留。
await Promise.all([load('zh', scope), load(lang, scope)]);
