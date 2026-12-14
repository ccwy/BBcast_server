// 主题：auto 跟随设备系统深浅色，light/dark 手动固定；按钮三态循环 auto → light → dark。
import { t, onLangChange } from './i18n.js';

const KEY = 'bbcast-theme';
const MODES = ['auto', 'light', 'dark'];
const media = window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)') : null;

export function themeMode() {
  try {
    const m = localStorage.getItem(KEY);
    return MODES.includes(m) ? m : 'auto';
  } catch (_) { return 'auto'; }
}

export function effectiveTheme(mode = themeMode()) {
  if (mode === 'light' || mode === 'dark') return mode;
  return media && media.matches ? 'dark' : 'light';
}

function renderButtons() {
  const mode = themeMode();
  const eff = effectiveTheme(mode);
  document.querySelectorAll('[data-theme-toggle]').forEach(btn => {
    btn.textContent = eff === 'dark' ? '🌛' : '🌞';
    btn.dataset.mode = mode;
    const label = t('theme_' + mode);
    btn.title = label;
    btn.setAttribute('aria-label', label);
  });
}

export function applyTheme() {
  const mode = themeMode();
  const eff = effectiveTheme(mode);
  const root = document.documentElement;
  // 切换瞬间禁过渡：否则带 transition 的元素慢慢变色、其余立即变色，看起来闪烁残影
  root.classList.add('bb-theme-switching');
  root.dataset.bsTheme = eff;
  root.dataset.bbThemeMode = mode;
  // 浏览器顶栏颜色跟随主题，避免浅色页面配深色顶栏（或反之）
  let meta = document.querySelector('meta[name="theme-color"]');
  if (!meta) { meta = document.createElement('meta'); meta.name = 'theme-color'; document.head.appendChild(meta); }
  meta.content = eff === 'dark' ? '#0d0d0f' : '#eceef1';
  renderButtons();
  requestAnimationFrame(() => requestAnimationFrame(() => root.classList.remove('bb-theme-switching')));
}

export function cycleTheme() {
  const next = MODES[(MODES.indexOf(themeMode()) + 1) % MODES.length];
  try { localStorage.setItem(KEY, next); } catch (_) {}
  applyTheme();
}

let mounted = false;
export function mountTheme() {
  applyTheme();
  if (mounted) return;
  mounted = true;
  document.querySelectorAll('[data-theme-toggle]').forEach(btn => {
    btn.addEventListener('click', cycleTheme);
  });
  // auto 时设备系统切换深浅色立即跟随，不刷新页面。
  if (media) {
    const onChange = () => { if (themeMode() === 'auto') applyTheme(); };
    if (media.addEventListener) media.addEventListener('change', onChange);
    else if (media.addListener) media.addListener(onChange);
  }
  onLangChange(renderButtons);
  // 其他标签页改了主题，本页同步。
  window.addEventListener('storage', e => { if (e.key === KEY) applyTheme(); });
}
