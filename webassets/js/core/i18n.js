// 语言包加载器：语言包是 /web/i18n/<lang>.json 纯数据文件，按需 fetch 并缓存。
const KEY = 'bbcast-lang';
const browserLang = () => ((navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en');
let lang = localStorage.getItem(KEY) || browserLang();

// 语言同时写入 Cookie：页面导航由服务端读取 Cookie 直接渲染目标语言，
// 不再出现“先中文、等 JS 加载完再变英文”的闪烁。
function syncLangCookie(l) {
  try { document.cookie = 'bbcast-lang=' + l + '; path=/; max-age=31536000; SameSite=Lax'; } catch (_) {}
}
syncLangCookie(lang);
let scope = 'console';
const dict = {};
const listeners = [];

const fileOf = (l, s) => l + (s === 'auth' ? '-auth' : '');

export const currentLang = () => lang;
export const onLangChange = cb => { listeners.push(cb); };

export function t(k, ...a) {
  const cur = dict[fileOf(lang, scope)] || {};
  const fallback = dict[fileOf('zh', scope)] || {};
  const s = cur[k] ?? fallback[k] ?? k;
  // 兼容两种占位符：{0} 与 printf 风格的 %s/%d（历史文案里两种都有）。
  let seq = 0;
  return String(s).replace(/\{(\d)\}|%[sd]/g, (m, i) => {
    if (i !== undefined) return a[i] ?? '';
    return a[seq++] ?? '';
  });
}

async function load(l, s) {
  const key = fileOf(l, s);
  if (dict[key]) return;
  try { dict[key] = await (await fetch('/web/i18n/' + key + '.json')).json(); }
  catch (_) { dict[key] = {}; }
}

export function applyI18n() {
  document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
  document.querySelectorAll('[data-i18n]').forEach(el => { el.textContent = t(el.dataset.i18n); });
  document.querySelectorAll('[data-i18n-title]').forEach(el => { el.title = t(el.dataset.i18nTitle); });
  document.querySelectorAll('[data-i18n-ph]').forEach(el => { el.placeholder = t(el.dataset.i18nPh); });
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

export const toggleLang = () => setLang(lang === 'zh' ? 'en' : 'zh');

// scope='console' 只加载控制台语言包；scope='auth' 只加载登录/初始化页语言包，
// 登录页不会顺带下载控制台的模块文案。
export async function initI18n(s = 'console') {
  scope = s === 'auth' ? 'auth' : 'console';
  await load('zh', scope);
  await load(lang, scope);
  applyI18n();
}
