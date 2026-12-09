// 语言包加载器：语言包是 /web/i18n/<lang>.json 纯数据文件，按需 fetch 并缓存。
const KEY = 'bbcast-lang';
const browserLang = () => ((navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en');
let lang = localStorage.getItem(KEY) || browserLang();
const dict = {};
const listeners = [];

export const currentLang = () => lang;
export const onLangChange = cb => { listeners.push(cb); };

export function t(k, ...a) {
  const s = (dict[lang] && dict[lang][k]) ?? (dict.zh && dict.zh[k]) ?? k;
  return String(s).replace(/\{(\d)\}/g, (_, i) => (a[i] ?? ''));
}

async function load(l) {
  if (dict[l]) return;
  try { dict[l] = await (await fetch('/web/i18n/' + l + '.json')).json(); }
  catch (_) { dict[l] = {}; }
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
  await initI18n();
}

export const toggleLang = () => setLang(lang === 'zh' ? 'en' : 'zh');

export async function initI18n() {
  await load('zh');
  await load(lang);
  applyI18n();
}
