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

function render() {
  const sel = $('#softwareSelect');
  if (sel) {
    const names = new Set(files.map(f => f.name));
    for (const n of [...selected]) if (!names.has(n)) selected.delete(n);
    const sig = files.map(f => f.name + ':' + f.size).join('|') + '#' + [...selected].join('|');
    if (sig !== filesSig) { filesSig = sig;
    sel.innerHTML = files.map(f =>
      '<option value="' + esc(f.name) + '"' + (selected.has(f.name) ? ' selected' : '') + '>' +
      esc(f.name) + '（' + fmtSize(f.size) + '）</option>').join('');
    }
  }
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
        ? '<button class="btn btn-sm btn-outline-danger" data-cancel="' + esc(x.id) + '">' + t('act_cancel') + '</button>' : '';
      const bar = x.status === 'downloading'
        ? '<div class="progress flex-grow-1" style="height:6px"><div class="progress-bar" style="width:' + pct + '%"></div></div>' : '';
      return '<div class="d-flex align-items-center gap-2 mt-1">' + bar +
        '<span class="small text-secondary text-break">' + line + '</span>' + cancel + '</div>';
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
  const sel = $('#softwareSelect');
  if (sel) sel.onchange = () => {
    selected.clear();
    [...sel.selectedOptions].forEach(o => selected.add(o.value));
    syncButtons();
  };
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
    hint(t('software_delete_ok', body.deleted || 0));
    refresh();
  };
  onLangChange(render);
  refresh();
  // 轮询任务进度与目录文件（外部删文件同步）；无任务也低频刷列表。
  setInterval(refresh, 1500);
}
