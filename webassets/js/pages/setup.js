// 首次使用页：创建管理员（403/409 跳 /login，成功跳 /login）
import { initI18n, t, toggleLang } from '../core/i18n.js';

const $ = s => document.querySelector(s);
const msg = $('#msg');
const btn = $('#go');

const langBtn = document.getElementById('langBtn');
if (langBtn) langBtn.onclick = () => toggleLang();

await initI18n();

function setMsg(text, cls) {
  msg.className = 'msg ' + (cls || '');
  msg.textContent = text || '';
}

async function submit() {
  const username = $('#u').value.trim();
  const p = $('#p').value, p2 = $('#p2').value;
  setMsg('');
  if (username.length < 3) { setMsg(t('setup_err_user'), 'err'); return; }
  if (p.length < 6) { setMsg(t('setup_err_pass'), 'err'); return; }
  if (p !== p2) { setMsg(t('setup_err_match'), 'err'); return; }

  btn.disabled = true;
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
      setMsg(j.reason || t('setup_fail', r.status), 'err');
      btn.disabled = false;
      return;
    }
    setMsg(t('setup_ok'), 'ok');
    setTimeout(() => { location.replace('/login'); }, 700);
  } catch (e) {
    setMsg(t('setup_network', e), 'err');
    btn.disabled = false;
  }
}

btn.onclick = submit;
document.addEventListener('keydown', e => { if (e.key === 'Enter') submit(); });
$('#u').focus();
