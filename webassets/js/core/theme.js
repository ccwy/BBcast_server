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
  document.documentElement.dataset.bsTheme = effectiveTheme(mode);
  document.documentElement.dataset.bbThemeMode = mode;
  renderButtons();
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
