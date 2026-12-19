// 语言包加载器：语言包是 /web/i18n/<lang>.json 纯数据文件，按需 fetch 并缓存。
const KEY = 'bbcast-lang';
const browserLang = () => ((navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en');
let lang = browserLang();
try {
  const saved = localStorage.getItem(KEY);
  if (saved === 'zh' || saved === 'en') lang = saved; // 只接受 zh/en，脏值回退浏览器语言
} catch (_) {}
// flex gap iOS 14.5 才有：探测后给 html 打标记，CSS 用 margin 回退间距。
// 子元素各固定高 10px、gap 1px：支持时总高 21，不支持时 20。
// （空 div 时支持总高恰为 1，旧判定 scrollHeight<=1 恒真、现代浏览器双倍间距。）
try {
  const probe = document.createElement('div');
  probe.style.cssText = 'display:flex;flex-direction:column;gap:1px;position:absolute;visibility:hidden';
  for (let i = 0; i < 2; i++) {
    const child = document.createElement('div');
    child.style.cssText = 'height:10px;flex:none';
    probe.appendChild(child);
  }
  document.documentElement.appendChild(probe);
  if (probe.scrollHeight < 21) document.documentElement.classList.add('no-flex-gap');
  probe.remove();
} catch (_) {}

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
      // 自有 Cookie 只保留 host-only 一份，不克隆到父域：同名多份发送顺序
      // 不定，旧值排前会让服务端误判未登录（iOS 14 登录回跳）。
      if (!name || name === 'bbcast_sess' || name === 'bbcast-lang') continue;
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
      // AbortSignal.timeout 是 Safari 16+；iOS 14 用 AbortController 手动超时，
      // 语言包请求挂住时页面也不能一直等（尤其登录按钮）。
      const ctl = typeof AbortController !== 'undefined' ? new AbortController() : null;
      const timer = ctl ? setTimeout(() => ctl.abort(), 5000) : null;
      try {
        const opt = ctl ? { signal: ctl.signal } : {};
        const r = await fetch('/web/i18n/' + key + '.json', opt);
        if (!r.ok) throw new Error('HTTP ' + r.status);
        const d = await r.json();
        if (!d || typeof d !== 'object' || !Object.keys(d).length) throw new Error('empty dict');
        dict[key] = d;
      } catch (_) {
        // 失败不永久缓存：清 Promise 允许下次重试；不写空字典，
        // applyI18n 据此保留服务端已渲染的静态文案，不刷成原始键。
        delete dict[key];
        delete loadPromises[key];
      }
      finally { if (timer) clearTimeout(timer); }
    })();
  }
  return loadPromises[key];
}

export function applyI18n() {
  document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
  // 当前语言包未加载成功：保留服务端已按当前语言渲染的静态文案，
  // 不用中文兜底字典覆盖英文静态页，也不刷成 login_title 这类原始键。
  // （动态文案 t() 仍可回退中文，好过显示原始键。）
  if (!dict[fileOf(lang, scope)]) {
    const b0 = document.getElementById('langBtn');
    if (b0) b0.textContent = lang === 'zh' ? 'EN' : '中文';
    for (const cb of listeners) { try { cb(lang); } catch (_) {} }
    return;
  }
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
  try { localStorage.setItem(KEY, lang); } catch (_) {}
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
  // zh 与当前语言并行加载（串行时每个 5 秒超时叠成 10 秒）；
  // 等待上限 2 秒：语言包挂住时登录/初始化提交与控制台页末尾的
  // await initI18n() 不拖住按钮与轮询，迟到后由 then 补 applyI18n。
  const all = Promise.all([load('zh', scope), load(lang, scope)]);
  all.then(() => applyI18n());
  await Promise.race([all, new Promise(res => setTimeout(res, 2000))]);
  applyI18n();
}

// 语言包就绪 Promise：页面主体在 async 函数里先 await 它再执行，避免
// mountNav 立即拉设备列表、设备接口比语言包先回时动态文案写成原始键。
// 不能用顶层 await 等待：iOS 14 / Safari 14 不支持，整个模块会解析失败，
// 登录页按钮因此无响应。登录/初始化页不等待它，先绑按钮再异步加载文案。
// 最多等 2 秒：语言包挂住时控制台不整页无响应，迟到后 initI18n 再补文案。
export const i18nReady = Promise.race([
  Promise.all([load('zh', scope), load(lang, scope)]),
  new Promise(res => setTimeout(res, 2000)),
]);
