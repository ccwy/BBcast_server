// 待完成任务弹窗：右上角「任务」按钮打开，打开时拉 /api/tasks 聚合
// 通知待发、安装未终态、期望值未确认、证书/地址/显隐未生效等离线待办。
import { api } from '../core/auth.js';
import { t } from '../core/i18n.js';
import { friendlyError } from '../core/remote.js';
import { modalCloseButton } from '../core/dom.js';

let mask = null;
let tasksTimer = null;

function closeTasksModal() {
  if (tasksTimer) { clearInterval(tasksTimer); tasksTimer = null; }
  if (!mask) return;
  mask.remove();
  mask = null;
  document.removeEventListener('keydown', onKey);
}

function onKey(e) {
  if (e.key === 'Escape') closeTasksModal();
}

function fmtTime(ms) {
  if (!ms) return '';
  const d = new Date(ms);
  const p = n => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

function showHide(v) {
  return t(v ? 'tasks_show' : 'tasks_hide');
}

// 单条任务文案：类型 + 设备（在线/离线）+ 详情，全部走 i18n。
function taskText(task) {
  const dev = task.deviceName || task.deviceId || '';
  const state = task.deviceId ? t(task.online ? 'tasks_online' : 'tasks_offline') : '';
  const head = [dev, state].filter(Boolean).join(' · ');
  let body = '';
  switch (task.kind) {
    case 'notify':
      body = t('tasks_notify', [task.title, task.detail].filter(Boolean).join(' '));
      break;
    case 'push': {
      const statusKey = {
        PENDING: 'st_pending', CONFIRMING: 'st_pending', QUEUED: 'st_queued',
        WAITING: 'st_waiting_install', UPLOADED: 'st_uploaded',
        DOWNLOADING: 'st_downloading', DOWNLOADED: 'st_downloaded', INSTALLING: 'st_installing',
      }[task.status];
      body = t('tasks_push', task.title || '', statusKey ? t(statusKey) : (task.status || ''));
      break;
    }
    case 'name_pending':
      body = t('tasks_name_pending', task.detail || '');
      break;
    case 'autostart_pending':
      body = t('tasks_autostart_pending', t(task.desired ? 'tasks_on' : 'tasks_off'));
      break;
    case 'calc_start_pending':
      body = t('tasks_calc_start_pending', t(task.desired ? 'tasks_on' : 'tasks_off'));
      break;
    case 'calc_password_pending':
      body = t('tasks_calc_password_pending');
      break;
    case 'watchdogs_pending':
      body = t('tasks_watchdogs_pending');
      break;
    case 'diag_entry':
      body = t('tasks_diag_entry', showHide(task.desired));
      break;
    case 'addr_input':
      body = t('tasks_addr_input', showHide(task.desired));
      break;
    case 'cert_pick':
      body = t('tasks_cert_pick', showHide(task.desired));
      break;
    case 'server_addr':
      body = t('tasks_server_addr', task.detail || '');
      break;
    case 'cert_pending':
      body = t('tasks_cert_pending', task.title || task.detail || '');
      break;
    case 'cert_stale':
      body = t('tasks_cert_stale');
      break;
    default:
      body = task.kind;
  }
  return [head, body].filter(Boolean).join(' — ');
}

export async function openTasksModal() {
  if (mask) return;
  mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  mask.id = 'tasksModal';
  const box = document.createElement('div');
  box.className = 'bb-modal bb-modal-wide';
  box.setAttribute('role', 'dialog');
  box.setAttribute('aria-modal', 'true');

  const head = document.createElement('div');
  head.className = 'bb-modal-head d-flex align-items-center gap-2';
  const title = document.createElement('span');
  title.textContent = t('tasks_title');
  const cancelAll = document.createElement('button');
  cancelAll.type = 'button';
  cancelAll.className = 'btn btn-sm btn-outline-danger py-0';
  cancelAll.textContent = t('tasks_cancel_all');
  cancelAll.hidden = true;
  const x = modalCloseButton(closeTasksModal);
  head.append(title, cancelAll, x);

  const body = document.createElement('div');
  body.className = 'bb-modal-body bb-tasks-body';
  const msg = document.createElement('div');
  msg.className = 'small text-secondary';
  msg.textContent = t('tasks_loading');
  body.appendChild(msg);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const refresh = document.createElement('button');
  refresh.type = 'button';
  refresh.className = 'btn btn-sm btn-outline-secondary';
  refresh.textContent = t('tasks_refresh');
  const close = document.createElement('button');
  close.type = 'button';
  close.className = 'btn btn-sm btn-outline-primary';
  close.textContent = t('tasks_close');
  close.onclick = closeTasksModal;
  foot.append(refresh, close);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  document.addEventListener('keydown', onKey);
  mask.addEventListener('click', e => { if (e.target === mask) closeTasksModal(); });

  const doCancel = async payload => {
    const r = await api('/api/tasks/cancel', {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
    return j.data || {};
  };
  // 弹窗打开期间 5 秒自动刷新（页面隐藏/取消操作中跳过，见下方定时器）；
  // silent 刷新不闪“读取中”、保留滚动位置，失败保留旧列表不打扰。
  let cancelBusy = false;
  let loadBusy = false;
  const load = async silent => {
    if (loadBusy) return;
    loadBusy = true;
    const scrollTop = body.scrollTop;
    if (!silent) {
      msg.className = 'small text-secondary';
      msg.textContent = t('tasks_loading');
      body.textContent = ''; body.appendChild(msg);
      refresh.disabled = true;
    }
    try {
      const r = await api('/api/tasks');
      const j = await r.json().catch(() => ({}));
      if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
      const tasks = (j.data && j.data.tasks) || [];
      title.textContent = t('tasks_title') + (tasks.length ? ` (${tasks.length})` : '');
      cancelAll.hidden = !tasks.some(task => task.cancellable);
      if (!tasks.length) {
        msg.className = 'small text-secondary';
        msg.textContent = t('tasks_empty');
        body.textContent = ''; body.appendChild(msg);
        return;
      }
      const list = document.createElement('div');
      list.className = 'bb-tasks-list';
      const headRow = document.createElement('div');
      headRow.className = 'bb-tasks-row bb-tasks-head small text-secondary';
      for (const key of ['tasks_col_kind', 'tasks_col_task', 'tasks_col_source', 'tasks_col_time', 'tasks_col_action']) {
        const c = document.createElement('span');
        c.textContent = t(key);
        headRow.appendChild(c);
      }
      list.appendChild(headRow);
      for (const task of tasks) {
        const row = document.createElement('div');
        row.className = 'bb-tasks-row small';
        const badge = document.createElement('span');
        badge.className = 'badge ' + (task.online ? 'text-bg-success' : 'text-bg-secondary');
        badge.textContent = t('tasks_kind_' + task.kind) || task.kind;
        const text = document.createElement('span');
        text.textContent = taskText(task);
        const source = document.createElement('span');
        source.className = 'bb-tasks-source text-secondary';
        source.textContent = task.source ? t('tab_' + task.source) : '—';
        const time = document.createElement('span');
        time.className = 'bb-tasks-time text-secondary';
        time.textContent = fmtTime(task.time) || '—';
        if (task.time) time.title = new Date(task.time).toLocaleString();
        row.append(badge, text, source, time);
        if (task.cancellable) {
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'btn btn-sm btn-outline-danger py-0 flex-shrink-0';
          btn.textContent = t('tasks_cancel');
          btn.onclick = async () => {
            cancelBusy = true;
            try {
              if (!confirm(t('tasks_cancel_confirm'))) return;
              btn.disabled = true;
              await doCancel({ kind: task.kind, id: task.id || '', deviceId: task.deviceId || '' });
              load();
            } catch (e) {
              btn.disabled = false;
              alert(t('tasks_cancel_err', friendlyError(e)));
            } finally { cancelBusy = false; }
          };
          row.appendChild(btn);
        } else {
          const note = document.createElement('span');
          note.className = 'text-secondary';
          note.textContent = task.noteKey ? t(task.noteKey) : '';
          row.appendChild(note);
        }
        list.appendChild(row);
      }
      body.textContent = ''; body.appendChild(list);
      if (silent) body.scrollTop = scrollTop;
    } catch (e) {
      if (!silent) {
        msg.className = 'small text-danger';
        msg.textContent = t('tasks_err', friendlyError(e));
        body.textContent = ''; body.appendChild(msg);
      }
    } finally {
      loadBusy = false;
      refresh.disabled = false;
    }
  };
  cancelAll.onclick = async () => {
    cancelBusy = true;
    try {
      if (!confirm(t('tasks_cancel_all_confirm'))) return;
      cancelAll.disabled = true;
      const d = await doCancel({ all: true });
      alert(t('tasks_cancelled', d.cancelled || 0, d.skipped || 0));
      load();
    } catch (e) {
      alert(t('tasks_cancel_err', friendlyError(e)));
    } finally {
      cancelAll.disabled = false;
      cancelBusy = false;
    }
  };
  refresh.onclick = () => load();
  tasksTimer = setInterval(() => {
    if (document.hidden || cancelBusy) return;
    load(true);
  }, 5000);
  load();
}
