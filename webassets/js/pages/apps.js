// 应用列表页：查看设备已安装应用并远程启动
import { $, esc } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { deviceOnline, onDevicesChange, currentDeviceId } from '../core/devices.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;

mountNav('apps');

let items = [];
let adbAvailable = false; // 设备上报 ADB shell 可用时，系统应用也显示“关闭”（走 shell 强停）
let lastDeviceId = currentDeviceId(), lastOnline = null;
onDevicesChange(() => {
  const id = currentDeviceId(), online = deviceOnline();
  const idChanged = id !== lastDeviceId, cameOnline = lastOnline === false && online, onlineChanged = lastOnline !== null && online !== lastOnline;
  lastDeviceId = id; lastOnline = online;
  if (idChanged || cameOnline) load(); else if (onlineChanged) render();
});

const msg = s => { const el = $('#appsMsg'); if (el) el.textContent = s; };

function render() {
  const tb = $('#appsTbody');
  if (!tb) return;
  const q = ($('#appsSearch').value || '').trim().toLowerCase();
  const rows = q
    ? items.filter(x => (x.label || '').toLowerCase().includes(q) || (x.package || '').toLowerCase().includes(q))
    : items;
  tb.replaceChildren();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="5" class="text-secondary">' + esc(t('apps_empty')) + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const it of rows) {
    const tr = document.createElement('tr');
    tr.innerHTML =
      '<td class="text-nowrap">' + esc(it.label || '-') + '</td>' +
      '<td class="small text-secondary"><span class="cell-ellipsis" title="' + esc(it.package || '') + '">' + esc(it.package || '') + '</span></td>' +
      '<td class="small text-secondary text-nowrap">' + esc(it.version || '-') + '</td>' +
      '<td class="text-nowrap"><span class="badge ' + (it.system ? 'text-bg-secondary' : 'text-bg-info') + '">' +
        esc(it.system ? t('apps_system') : t('apps_user')) + '</span></td>' +
      '<td class="text-end text-nowrap"></td>';
    const acts = document.createElement('span');
    acts.className = 'act-btns';
    tr.lastElementChild.appendChild(acts);
    const perm = document.createElement('button');
    perm.className = 'btn btn-sm btn-outline-secondary';
    perm.textContent = t('apps_permissions');
    perm.disabled = !deviceOnline();
    perm.onclick = () => showPermissions(it);
    acts.appendChild(perm);
    if (it.launchable) {
      const btn = document.createElement('button');
      btn.className = 'btn btn-sm btn-outline-primary';
      btn.textContent = t('apps_open');
      btn.disabled = !deviceOnline();
      btn.onclick = () => openApp(it, btn);
      acts.appendChild(btn);
    }
    if (it.running && (!it.system || adbAvailable)) {
      const close = document.createElement('button');
      close.className = 'btn btn-sm btn-outline-warning';
      close.textContent = t('apps_close');
      close.disabled = !deviceOnline();
      close.onclick = () => closeApp(it, close);
      acts.appendChild(close);
    }
    if (!it.system) {
      const del = document.createElement('button');
      del.className = 'btn btn-sm btn-outline-danger';
      del.textContent = t('apps_uninstall');
      del.disabled = !deviceOnline();
      del.onclick = () => uninstall(it, del);
      acts.appendChild(del);
    }
    tb.appendChild(tr);
  }
}

async function openApp(it, btn) {
  const name = it.label || it.package;
  if (btn) { btn.disabled = true; btn.textContent = t('apps_opening'); }
  msg(t('loading'));
  try {
    await postData('/api/apps/open', { package: it.package });
    msg(t('apps_opened') + ': ' + name);
    if (btn) btn.textContent = t('apps_opened_btn');
    // 打开后刷新一次，前台包名变化后即出现“关闭”
    setTimeout(() => { load().then(() => msg(t('apps_opened') + ': ' + name)); }, 900);
  } catch (e) {
    msg(friendlyError(e));
    if (btn) btn.textContent = t('apps_open');
  } finally {
    if (btn) {
      setTimeout(() => { btn.disabled = false; btn.textContent = t('apps_open'); }, 1500);
    }
  }
}

async function closeApp(it, btn) {
  const name = it.label || it.package;
  if (!confirm(t('apps_close_confirm', name))) return;
  if (btn) { btn.disabled = true; btn.textContent = t('loading'); }
  msg(t('loading'));
  try {
    await postData('/api/apps/close', { package: it.package });
    msg(t('apps_closed') + ': ' + name);
    await load();
  } catch (e) {
    msg(friendlyError(e));
    if (btn) { btn.disabled = false; btn.textContent = t('apps_close'); }
  }
}

async function uninstall(it, btn) {
  const name = it.label || it.package;
  if (!confirm(t('apps_uninstall_confirm', name))) return;
  if (btn) { btn.disabled = true; btn.textContent = t('loading'); }
  msg(t('loading'));
  try {
    const d = await postData('/api/apps/uninstall', { package: it.package });
    if (d && d.uninstalled) {
      msg(t('apps_uninstalled'));
      await load();
    } else {
      // 设备弹出系统卸载确认框，用户确认需要时间：轮询应用列表，直到包消失或超时
      msg(t('apps_uninstall_confirm_dev'));
      await pollUninstalled(it.package);
    }
  } catch (e) {
    msg(friendlyError(e));
  } finally {
    if (btn) { btn.disabled = false; btn.textContent = t('apps_uninstall'); }
  }
}

async function pollUninstalled(pkg) {
  for (let i = 0; i < 6; i++) {
    await new Promise(r => setTimeout(r, 1500));
    try {
      const d = await getData('/api/apps', { limit: $('#appsLimit').value });
      items = d.items || [];
      adbAvailable = d.adb === true;
      render();
      if (!items.some(x => x.package === pkg)) { msg(t('apps_uninstalled')); return; }
    } catch (_) {}
  }
  msg(t('apps_uninstall_confirm_dev'));
}

async function load() {
  msg(t('loading'));
  try {
    const d = await getData('/api/apps', { limit: $('#appsLimit').value });
    items = d.items || [];
    adbAvailable = d.adb === true;
    render();
    msg('');
  } catch (e) {
    items = [];
    adbAvailable = false;
    render();
    msg(friendlyError(e));
  }
}

$('#appsSearch').oninput = render;
$('#appsRefresh').onclick = load;
['input','change'].forEach(ev => $('#appsLimit').addEventListener(ev, load));
onLangChange(() => render());

  await initI18n();
  await load();

/** 应用权限弹窗：声明权限 + 是否已授权 */
async function showPermissions(it) {
  msg(t('loading'));
  let items = [];
  try {
    const d = await postData('/api/apps/permissions', { package: it.package });
    items = d.items || [];
    msg('');
  } catch (e) { msg(friendlyError(e)); return; }
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  const box = document.createElement('div');
  box.className = 'bb-modal bb-modal-wide';
  const head = document.createElement('div');
  head.className = 'bb-modal-head';
  head.textContent = (it.label || it.package) + ' · ' + t('apps_permissions') + ' (' + items.length + ')';
  const body = document.createElement('div');
  body.className = 'bb-modal-body';
  body.style.maxHeight = '60vh';
  body.style.overflowY = 'auto';
  if (!items.length) body.textContent = t('apps_no_permissions');
  for (const p of items) {
    const row = document.createElement('div');
    row.className = 'd-flex justify-content-between gap-2 py-1 border-bottom';
    const left = document.createElement('span');
    left.innerHTML = esc(p.label || p.name) + '<br><span class="small text-secondary">' + esc(p.name) + '</span>';
    const badge = document.createElement('span');
    badge.className = 'badge ' + (p.granted ? 'text-bg-success' : 'text-bg-secondary');
    badge.textContent = p.granted ? t('apps_granted') : t('apps_not_granted');
    row.append(left, badge);
    body.appendChild(row);
  }
  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const ok = document.createElement('button');
  ok.className = 'btn btn-sm btn-primary';
  ok.textContent = t('close');
  const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };
  ok.onclick = close;
  foot.append(ok);
  box.append(head, body, foot);
  mask.appendChild(box);
  mask.onclick = e => { if (e.target === mask) close(); };
  document.body.appendChild(mask);
}
onWake(() => { void load(); }); // 唤醒强制刷新状态
})();
