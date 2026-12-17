// 待完成任务弹窗：右上角「任务」按钮打开，打开时拉 /api/tasks 聚合
// 通知待发、安装未终态、期望值未确认、证书/地址/显隐未生效等离线待办。
import { api } from '../core/auth.js';
import { t } from '../core/i18n.js';
import { friendlyError } from '../core/remote.js';

let mask = null;

function closeTasksModal() {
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
    case 'watchdogs_pending':
      body = t('tasks_watchdogs_pending');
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
  return [head, body, fmtTime(task.time)].filter(Boolean).join(' — ');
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
  head.className = 'bb-modal-head d-flex align-items-center justify-content-between';
  const title = document.createElement('span');
  title.textContent = t('tasks_title');
  const x = document.createElement('button');
  x.type = 'button';
  x.className = 'btn btn-sm btn-outline-secondary py-0';
  x.textContent = '×';
  x.onclick = closeTasksModal;
  head.append(title, x);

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
  close.className = 'btn btn-sm btn-primary';
  close.textContent = t('tasks_close');
  close.onclick = closeTasksModal;
  foot.append(refresh, close);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  document.addEventListener('keydown', onKey);
  mask.addEventListener('click', e => { if (e.target === mask) closeTasksModal(); });

  const load = async () => {
    msg.className = 'small text-secondary';
    msg.textContent = t('tasks_loading');
    body.replaceChildren(msg);
    refresh.disabled = true;
    try {
      const r = await api('/api/tasks');
      const j = await r.json().catch(() => ({}));
      if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
      const tasks = (j.data && j.data.tasks) || [];
      title.textContent = t('tasks_title') + (tasks.length ? ` (${tasks.length})` : '');
      if (!tasks.length) {
        msg.textContent = t('tasks_empty');
        return;
      }
      const list = document.createElement('div');
      list.className = 'bb-tasks-list';
      for (const task of tasks) {
        const row = document.createElement('div');
        row.className = 'bb-tasks-row small';
        const badge = document.createElement('span');
        badge.className = 'badge ' + (task.online ? 'text-bg-success' : 'text-bg-secondary');
        badge.textContent = t('tasks_kind_' + task.kind) || task.kind;
        const text = document.createElement('span');
        text.textContent = taskText(task);
        row.append(badge, text);
        list.appendChild(row);
      }
      body.replaceChildren(list);
    } catch (e) {
      msg.className = 'small text-danger';
      msg.textContent = t('tasks_err', friendlyError(e));
    } finally {
      refresh.disabled = false;
    }
  };
  refresh.onclick = load;
  load();
}
