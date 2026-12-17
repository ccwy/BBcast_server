// 安装页右侧：服务端下载软件任务 + 已下载多选下发/删除。
// 下载在 Go 后端进行，前端只轮询任务进度/速度与目录文件列表。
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

const STAGE_KEY = {
  resolving: 'upgrade_resolving_hint', downloading: 'upgrade_file_downloading',
  verifying: 'upgrade_file_verifying', done: 'upgrade_file_done',
  error: 'upgrade_file_error', canceled: 'upgrade_download_canceled',
};

function hint(msg) { const h = $('#softwareHint'); if (h) h.textContent = msg || ''; }

function syncButtons() {
  const has = selected.size > 0;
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
    box.innerHTML = tasks.map(x => {
      const pct = x.total > 0 ? Math.min(100, Math.floor((x.read || 0) / x.total * 100)) : 0;
      const stage = t(STAGE_KEY[x.stage] || 'upgrade_file_downloading');
      const label = x.name || x.url || x.id;
      let line = esc(label) + ' · ' + esc(stage);
      if (x.status === 'downloading') {
        line += ' ' + pct + '%' + (x.speed > 0 ? ' · ' + fmtSpeed(x.speed) : '') +
          (x.total > 0 ? ' · ' + fmtSize(x.read || 0) + '/' + fmtSize(x.total) : '');
      }
      if (x.error && x.status === 'error') line += '：' + esc(friendlyError(x.error));
      const cancel = x.status === 'downloading'
        ? '<button class="btn btn-sm btn-outline-danger flex-shrink-0 text-nowrap" data-cancel="' + esc(x.id) + '">' + t('act_cancel') + '</button>' : '';
      const bar = x.status === 'downloading'
        ? '<div class="progress flex-grow-1" style="height:6px"><div class="progress-bar" style="width:' + pct + '%"></div></div>' : '';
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
    const url = ($('#softwareUrl').value || '').trim();
    if (!url) { hint(t('software_url_required')); return; }
    hint('');
    const r = await api('/api/software/download', { method: 'POST', body: JSON.stringify({ url }), headers: { 'Content-Type': 'application/json' } });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) { hint(friendlyError(body.reason || ('HTTP ' + r.status))); return; }
    $('#softwareUrl').value = '';
    refresh();
  };
  const urlInput = $('#softwareUrl');
  if (urlInput) urlInput.onkeydown = e => { if (e.key === 'Enter') dl.click(); };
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
        body: JSON.stringify({ names, silent: !!($('#pushSilent') && $('#pushSilent').checked) }),
        headers: { 'Content-Type': 'application/json' },
      });
      const body = await r.json().catch(() => ({}));
      if (!r.ok) { hint(friendlyError(body.reason || ('HTTP ' + r.status))); return; }
      const ok = (body.results || []).filter(x => x.pushId).length;
      const bad = (body.results || []).filter(x => x.error);
      hint(t('software_install_ok', ok) + (bad.length ? '；' + bad.map(x => x.name + '：' + x.error).join('；') : ''));
    } finally { syncButtons(); }
  };
  const del = $('#softwareDeleteBtn');
  if (del) del.onclick = async () => {
    const names = [...selected];
    if (!names.length) return;
    const r = await api('/api/software/delete', { method: 'POST', body: JSON.stringify({ names }), headers: { 'Content-Type': 'application/json' } });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) { hint(friendlyError(body.reason || ('HTTP ' + r.status))); return; }
    selected.clear();
    filesSig = '';
    hint(t('software_delete_ok', body.deleted || 0));
    refresh();
  };
  onLangChange(() => { filesSig = ''; render(); });
  refresh();
  // 轮询任务进度与目录文件（外部删文件同步）；无任务也低频刷列表。
  setInterval(refresh, 1500);
}
