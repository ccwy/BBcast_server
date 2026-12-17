// 安装页大卡片右侧：服务端下载软件任务 + 已下载多选下发/删除。
// 下载在 Go 后端进行，前端只轮询任务进度/速度与目录文件列表。
// 任务列表只留进行中；已完成/已失败/已取消改走标题后消息栏通知，自动消失可关，不永久留记录。
import { $, esc, fmtSize, fmtSpeed } from '../core/dom.js';
import { api } from '../core/auth.js';
import { friendlyError } from '../core/remote.js';
import { t, onLangChange } from '../core/i18n.js';
import { isInstallUsable } from './push.js';

let inited = false;
let files = [];
let tasks = [];
const selected = new Set();
let filesSig = '';
let pickOpen = false;
let tasksLoaded = false; // 首轮只登记已有终态不通知，旧完成记录不重现
const taskStatus = new Map(); // id -> 上轮状态，终态跃迁才通知一次

const STAGE_KEY = {
  resolving: 'upgrade_resolving_hint', downloading: 'upgrade_file_downloading',
  verifying: 'upgrade_file_verifying', done: 'upgrade_file_done',
  error: 'upgrade_file_error', canceled: 'upgrade_download_canceled',
};

// 标题后消息栏通知：自动消失、可手动关；kind: success|danger|secondary
// 防刷屏：同文案+同类型合并计数并重置消失计时，栏内最多 5 条，超限删最旧。
const notifyLive = new Map(); // kind+'\n'+msg -> { item, text, timer, count }
function notify(msg, kind = 'secondary') {
  const bar = $('#installMsgBar');
  if (!bar || !msg) return;
  const key = kind + '\n' + msg;
  const old = notifyLive.get(key);
  if (old && old.item.isConnected) {
    old.count++;
    old.text.textContent = msg + ' (×' + old.count + ')';
    clearTimeout(old.timer);
    old.timer = setTimeout(() => { old.item.remove(); notifyLive.delete(key); }, kind === 'danger' ? 10000 : 6000);
    return;
  }
  const item = document.createElement('div');
  item.className = 'd-flex align-items-center gap-2 small text-' + kind;
  const text = document.createElement('span');
  text.className = 'text-break flex-grow-1';
  text.style.minWidth = '0';
  text.textContent = msg;
  const close = document.createElement('button');
  close.type = 'button';
  close.className = 'btn-close flex-shrink-0';
  close.style.fontSize = '10px';
  close.setAttribute('aria-label', t('close'));
  close.title = t('close');
  const entry = { item, text, count: 1, timer: null };
  entry.timer = setTimeout(() => { item.remove(); notifyLive.delete(key); }, kind === 'danger' ? 10000 : 6000);
  close.onclick = () => { clearTimeout(entry.timer); item.remove(); notifyLive.delete(key); };
  item.append(text, close);
  bar.appendChild(item);
  notifyLive.set(key, entry);
  while (notifyLive.size > 5) {
    const [k, v] = notifyLive.entries().next().value;
    clearTimeout(v.timer); v.item.remove(); notifyLive.delete(k);
  }
}

function hint(msg, kind) { if (msg) notify(msg, kind); }

// 终态跃迁通知一次；首轮已有终态（旧记录）只登记不通知。
function notifyFinished(list) {
  for (const x of list) {
    const prev = taskStatus.get(x.id);
    taskStatus.set(x.id, x.status);
    if (!tasksLoaded || x.status === 'downloading' || prev === x.status) continue;
    const label = x.name || x.url || x.id;
    if (x.status === 'done') notify(t('software_task_done', label), 'success');
    else if (x.status === 'error') notify(t('software_task_failed', label, friendlyError(x.error || '')), 'danger');
    else if (x.status === 'canceled') notify(t('software_task_canceled', label));
  }
  const ids = new Set(list.map(x => x.id));
  for (const id of [...taskStatus.keys()]) if (!ids.has(id)) taskStatus.delete(id);
  tasksLoaded = true;
}

let downloading = false; // 下载请求提交中防连点重复建任务/刷通知
function syncButtons() {
  const has = selected.size > 0;
  const dl = $('#softwareDownloadBtn');
  const url = $('#softwareUrl');
  if (dl) dl.disabled = downloading || !(url && url.value.trim());
  const inst = $('#softwareInstallBtn'); if (inst) inst.disabled = !has || !isInstallUsable();
  const del = $('#softwareDeleteBtn'); if (del) del.disabled = !has;
  const cancelAll = $('#softwareCancelAllBtn');
  if (cancelAll) cancelAll.disabled = !tasks.some(x => x.status === 'downloading');
}

function setPickOpen(open) {
  pickOpen = open;
  const panel = $('#softwarePickPanel');
  const btn = $('#softwarePickBtn');
  if (panel) panel.hidden = !open;
  if (btn) btn.setAttribute('aria-expanded', open ? 'true' : 'false');
}

// 已下载软件勾选面板（同通知页多选设备）：checkbox 列表勾选，
// 轮询刷新只更新列表、不关面板、不丢勾选；签名未变不重建，保滚动位置。
function renderPick() {
  const btn = $('#softwarePickBtn');
  const list = $('#softwarePickList');
  if (!btn || !list) return;
  const names = new Set(files.map(f => f.name));
  for (const n of [...selected]) if (!names.has(n)) selected.delete(n);
  btn.disabled = !files.length;
  btn.textContent = (!files.length ? t('software_pick_empty')
    : selected.size ? t('software_pick_selected', selected.size) : t('software_pick_none')) + ' \u25be';
  if (!files.length && pickOpen) setPickOpen(false);
  const allBtn = $('#softwarePickAll');
  const clearBtn = $('#softwarePickClear');
  if (allBtn) allBtn.disabled = !files.length || selected.size === files.length;
  if (clearBtn) clearBtn.disabled = !selected.size;
  const sig = files.map(f => f.name + ':' + f.size).join('|');
  if (sig === filesSig) return;
  filesSig = sig;
  const scrollTop = list.scrollTop;
  list.replaceChildren();
  for (const f of files) {
    const label = document.createElement('label');
    label.className = 'bb-device-pick-item';
    const check = document.createElement('input');
    check.type = 'checkbox'; check.className = 'form-check-input';
    check.checked = selected.has(f.name);
    check.onchange = () => {
      check.checked ? selected.add(f.name) : selected.delete(f.name);
      renderPick();
      syncButtons();
    };
    const name = document.createElement('span');
    name.className = 'bb-device-pick-name';
    name.textContent = f.name + '（' + fmtSize(f.size) + '）';
    name.title = f.name;
    label.append(check, name);
    list.appendChild(label);
  }
  list.scrollTop = scrollTop;
}

function render() {
  renderPick();
  const box = $('#softwareTasks');
  if (box) {
    box.innerHTML = tasks.filter(x => x.status === 'downloading').map(x => {
      const pct = x.total > 0 ? Math.min(100, Math.floor((x.read || 0) / x.total * 100)) : 0;
      const stage = t(STAGE_KEY[x.stage] || 'upgrade_file_downloading');
      const label = x.name || x.url || x.id;
      const line = esc(label) + ' · ' + esc(stage) + ' ' + pct + '%' +
        (x.speed > 0 ? ' · ' + fmtSpeed(x.speed) : '') +
        (x.total > 0 ? ' · ' + fmtSize(x.read || 0) + '/' + fmtSize(x.total) : '');
      const cancel = '<button class="btn btn-sm btn-outline-danger flex-shrink-0 text-nowrap" data-cancel="' + esc(x.id) + '">' + t('act_cancel') + '</button>';
      const bar = '<div class="progress flex-grow-1" style="height:6px"><div class="progress-bar" style="width:' + pct + '%"></div></div>';
      return '<div class="d-flex align-items-center gap-2 mt-1">' + bar +
        '<span class="small text-secondary text-break flex-grow-1" style="min-width:0">' + line + '</span>' + cancel + '</div>';
    }).join('');
    box.querySelectorAll('[data-cancel]').forEach(b => {
      b.onclick = async () => {
        await api('/api/software/download/cancel', { method: 'POST', body: JSON.stringify({ id: b.dataset.cancel }), headers: { 'Content-Type': 'application/json' } }).catch(() => {});
        refresh();
      };
    });
  }
  syncButtons();
}

async function refresh() {
  if (document.hidden) return;
  try {
    const r = await api('/api/software');
    if (!r.ok) return;
    const d = await r.json();
    files = d.files || [];
    tasks = d.tasks || [];
    notifyFinished(tasks);
    render();
  } catch (_) {}
}

export function initSoftware() {
  if (inited) return;
  inited = true;
  const pickBtn = $('#softwarePickBtn');
  if (pickBtn) pickBtn.onclick = () => setPickOpen(!pickOpen);
  const pickAll = $('#softwarePickAll');
  if (pickAll) pickAll.onclick = () => { files.forEach(f => selected.add(f.name)); filesSig = ''; renderPick(); syncButtons(); };
  const pickClear = $('#softwarePickClear');
  if (pickClear) pickClear.onclick = () => { selected.clear(); filesSig = ''; renderPick(); syncButtons(); };
  document.addEventListener('click', e => {
    if (pickOpen && !e.target.closest?.('#softwarePick')) setPickOpen(false);
  });
  document.addEventListener('keydown', e => { if (e.key === 'Escape' && pickOpen) setPickOpen(false); });
  const dl = $('#softwareDownloadBtn');
  if (dl) dl.onclick = async () => {
    if (downloading) return;
    const url = ($('#softwareUrl').value || '').trim();
    if (!url) { syncButtons(); return; }
    downloading = true; syncButtons();
    try {
      const r = await api('/api/software/download', { method: 'POST', body: JSON.stringify({ url }), headers: { 'Content-Type': 'application/json' } });
      const body = await r.json().catch(() => ({}));
      if (!r.ok) { hint(friendlyError(body.reason || ('HTTP ' + r.status)), 'danger'); return; }
      $('#softwareUrl').value = '';
      refresh();
    } catch (e) { hint(friendlyError(e), 'danger'); }
    finally { downloading = false; syncButtons(); }
  };
  const urlInput = $('#softwareUrl');
  if (urlInput) {
    urlInput.addEventListener('input', syncButtons);
    urlInput.onkeydown = e => { if (e.key === 'Enter' && !dl.disabled) dl.click(); };
  }
  syncButtons();
  const cancelAll = $('#softwareCancelAllBtn');
  if (cancelAll) cancelAll.onclick = async () => {
    await api('/api/software/download/cancel', { method: 'POST', body: JSON.stringify({ all: true }), headers: { 'Content-Type': 'application/json' } }).catch(() => {});
    refresh();
  };
  const inst = $('#softwareInstallBtn');
  if (inst) inst.onclick = async () => {
    const names = [...selected];
    if (!names.length) return;
    inst.disabled = true;
    try {
      const r = await api('/api/software/install', {
        method: 'POST',
        body: JSON.stringify({ names, silent: true }), // 静默由看门狗 silentInstall 控制
        headers: { 'Content-Type': 'application/json' },
      });
      const body = await r.json().catch(() => ({}));
      if (!r.ok) { hint(friendlyError(body.reason || ('HTTP ' + r.status)), 'danger'); return; }
      const ok = (body.results || []).filter(x => x.pushId).length;
      const bad = (body.results || []).filter(x => x.error);
      hint(t('software_install_ok', ok) + (bad.length ? '；' + bad.map(x => x.name + '：' + x.error).join('；') : ''), bad.length ? 'danger' : 'success');
    } finally { syncButtons(); }
  };
  const del = $('#softwareDeleteBtn');
  if (del) del.onclick = async () => {
    const names = [...selected];
    if (!names.length) return;
    const r = await api('/api/software/delete', { method: 'POST', body: JSON.stringify({ names }), headers: { 'Content-Type': 'application/json' } });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) { hint(friendlyError(body.reason || ('HTTP ' + r.status)), 'danger'); return; }
    selected.clear();
    filesSig = '';
    hint(t('software_delete_ok', body.deleted || 0), 'success');
    refresh();
  };
  onLangChange(() => { filesSig = ''; render(); });
  refresh();
  // 轮询任务进度与目录文件（外部删文件同步）；无任务也低频刷列表。
  setInterval(refresh, 1500);
}
