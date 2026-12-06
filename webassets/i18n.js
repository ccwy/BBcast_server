// 网页文字的多语言：按浏览器语言取五种之一，规则和电视端 Lang.of 一致，其他语言一律英文。
// 电视推过来的状态文字也按这个语言生成：接口请求带 X-BB-Lang（auth.js），实时连接带 lang 参数（link.js）。
import en from './i18n-en.js';
import zhCN from './i18n-zh-CN.js';
import zhTW from './i18n-zh-TW.js';
import ja from './i18n-ja.js';
import ko from './i18n-ko.js';

export const LANG = (() => {
  const tag = (navigator.language || '').toLowerCase();
  if (tag.startsWith('zh')) return /hant|-tw|-hk|-mo/.test(tag) ? 'zh-TW' : 'zh-CN';
  if (tag.startsWith('ja')) return 'ja';
  if (tag.startsWith('ko')) return 'ko';
  return 'en';
})();

const dict = { en, 'zh-CN': zhCN, 'zh-TW': zhTW, ja, ko }[LANG];

// t('key', a, b)：文案里的 {0}、{1} 换成参数
export function t(key, ...args) {
  return dict[key].replace(/\{(\d)\}/g, (_, i) => args[i]);
}

// 页面里的固定文字：data-i18n 换内容，data-i18n-title / -aria / -ph 换 title、aria-label、placeholder
export function applyI18n() {
  document.documentElement.lang = LANG;
  for (const el of document.querySelectorAll('[data-i18n]')) el.textContent = t(el.dataset.i18n);
  for (const el of document.querySelectorAll('[data-i18n-title]')) el.title = t(el.dataset.i18nTitle);
  for (const el of document.querySelectorAll('[data-i18n-aria]')) el.setAttribute('aria-label', t(el.dataset.i18nAria));
  for (const el of document.querySelectorAll('[data-i18n-ph]')) el.placeholder = t(el.dataset.i18nPh);
}
