// 服务端文件页：上部 URL 多任务下载（后端内存合并后落 data/downloads），
// 下部直接读服务端目录管理文件；本机文件/文件夹可上传到当前目录。
import { $, esc, fmtSize, fmtDateTime, fmtSpeed, fmtDuration, createSpeedTracker, modalHead } from '../core/dom.js';
import { api } from '../core/auth.js';
import { friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch } from '../core/batch.js';
import { onWake } from '../features/ws.js';

(async () => {
  await i18nReady;
  mountNav('serverfiles');

  let cur = '';
  let entries = [];
  let tasks = [];
  let query = '';
  let submitting = false;
  let tasksLoaded = false;
  const selected = new Set();
  const taskStatus = new Map();

  const STAGE_KEY = {
    queued: 'st_queued', resolving: 'upgrade_resolving_hint', downloading: 'upgrade_file_downloading',
    verifying: 'upgrade_file_verifying', done: 'upgrade_file_done',
    error: 'upgrade_file_error', canceled: 'upgrade_download_canceled',
  };

  const msg = (text, ok) => {
    const el = $('#serverFilesMsg');
    if (!el) return;
    el.textContent = text || '';
    el.className = 'small mt-2 ' + (ok ? 'text-success' : 'text-danger');
  };

  async function reqJson(url, opts) {
    const r = await api(url, opts || {});
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
    return j;
  }
  const postJson = (url, body) => reqJson(url, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
  });

  const rows = () => query
    ? entries.filter(x => (x.name || '').toLowerCase().includes(query))
    : entries;

  function syncButtons() {
    const url = $('#serverFilesUrl');
    const dl = $('#serverFilesDownloadBtn');
    if (dl) dl.disabled = submitting || !(url && url.value.trim());
    const cancelAll = $('#serverFilesCancelAllBtn');
    if (cancelAll) cancelAll.disabled = !tasks.some(x => x.status === 'downloading' || x.status === 'queued');
    const up = $('#serverFilesUp');
    if (up) up.disabled = !cur;
    syncBatchBtn($('#serverFilesBatchDel'), selected.size);
    const list = rows();
    syncSelectAll($('#serverFilesSelectAll'), list.length,
      list.filter(x => selected.has(x.path)).length);
  }

  function renderCrumb() {
    const el = $('#serverFilesCrumb');
    if (!el) return;
    el.textContent = '';
    const parts = cur ? cur.split('/').filter(Boolean) : [];
    const add = (label, path, last) => {
      if (el.childNodes.length) {
        const sep = document.createElement('span');
        sep.className = 'crumb-sep';
        sep.textContent = '›';
        el.appendChild(sep);
      }
      const b = document.createElement('button');
      b.type = 'button';
      b.className = 'btn btn-link btn-sm p-0 files-crumb-link' + (last ? ' text-secondary' : '');
      b.textContent = label;
      b.disabled = last;
      if (!last) b.onclick = () => load(path);
      el.appendChild(b);
    };
    add(t('serverfiles_root'), '', parts.length === 0);
    let acc = '';
    parts.forEach((part, i) => {
      acc = acc ? acc + '/' + part : part;
      add(part, acc, i === parts.length - 1);
    });
  }

  function renderTasks() {
    const box = $('#serverFilesTasks');
    if (!box) return;
    box.innerHTML = tasks.filter(x => x.status === 'downloading' || x.status === 'queued').map(x => {
      const pct = x.total > 0 ? Math.min(100, Math.floor((x.read || 0) / x.total * 100)) : 0;
      const label = x.name || x.url || x.id;
      const line = esc(label) + ' · ' + esc(t(STAGE_KEY[x.stage] || 'upgrade_file_downloading')) + ' ' + pct + '%' +
        (x.speed > 0 ? ' · ' + fmtSpeed(x.speed) : '') +
        (x.total > 0 ? ' · ' + fmtSize(x.read || 0) + '/' + fmtSize(x.total) : '');
      const targetPath = '/' + (x.path ? x.path + '/' : '') + (x.name || '');
      return '<div class="mt-2">' +
        '<div class="d-flex align-items-center gap-2">' +
        '<div class="progress flex-grow-1" style="height:6px"><div class="progress-bar" style="width:' + pct + '%"></div></div>' +
        '<span class="small text-secondary text-break flex-grow-1" style="min-width:0">' + line + '</span>' +
        '<button class="btn btn-sm btn-outline-danger flex-shrink-0 text-nowrap" data-cancel="' + esc(x.id) + '">' + t('act_cancel') + '</button></div>' +
        '<div class="small text-secondary text-end text-break mt-1" title="' + esc(targetPath) + '">' + esc(targetPath) + '</div></div>';
    }).join('');
    box.querySelectorAll('[data-cancel]').forEach(b => {
      b.onclick = async () => {
        await postJson('/api/server-files/download/cancel', { id: b.dataset.cancel }).catch(() => {});
        refresh();
      };
    });
  }

  function notifyFinished(list) {
    let changed = false;
    for (const x of list) {
      const prev = taskStatus.get(x.id);
      taskStatus.set(x.id, x.status);
      if (!tasksLoaded || x.status === 'downloading' || x.status === 'queued' || prev === x.status) continue;
      changed = true;
      const label = x.name || x.url || x.id;
      if (x.status === 'done') msg(t('serverfiles_task_done', label), true);
      else if (x.status === 'error') msg(t('serverfiles_task_failed', label, friendlyError(x.error || '')));
      else if (x.status === 'canceled') msg(t('serverfiles_task_canceled', label), true);
    }
    const ids = new Set(list.map(x => x.id));
    for (const id of [...taskStatus.keys()]) if (!ids.has(id)) taskStatus.delete(id);
    tasksLoaded = true;
    return changed;
  }

  function render() {
    renderCrumb();
    renderTasks();
    const tb = $('#serverFilesTbody');
    if (!tb) return;
    tb.textContent = '';
    const list = rows();
    if (!list.length) {
      const tr = document.createElement('tr');
      tr.innerHTML = '<td colspan="7" class="text-secondary">' + esc(t('serverfiles_empty')) + '</td>';
      tb.appendChild(tr);
      syncButtons();
      return;
    }
    list.forEach((it, idx) => {
      const tr = document.createElement('tr');
      const chkTd = document.createElement('td');
      chkTd.appendChild(makeCheck(selected.has(it.path), on => {
        on ? selected.add(it.path) : selected.delete(it.path);
        syncButtons();
      }));
      const noTd = document.createElement('td');
      noTd.className = 'small text-secondary';
      noTd.textContent = String(idx + 1);

      const nameTd = document.createElement('td');
      nameTd.className = it.dir ? 'text-primary' : '';
      nameTd.style.cursor = it.dir ? 'pointer' : 'default';
      nameTd.textContent = it.name || '';
      nameTd.title = it.path || '';
      if (it.dir) nameTd.onclick = () => load(it.path);

      const sizeTd = document.createElement('td');
      sizeTd.className = 'small text-secondary';
      sizeTd.textContent = it.dir ? '-' : fmtSize(it.size || 0);

      const typeTd = document.createElement('td');
      typeTd.className = 'small text-secondary';
      typeTd.textContent = it.dir ? t('files_dir') : (it.type && it.type !== 'file' ? it.type.toUpperCase() : t('files_file'));

      const modTd = document.createElement('td');
      modTd.className = 'small text-secondary text-nowrap';
      modTd.textContent = it.time ? fmtDateTime(it.time) : '-';

      const actTd = document.createElement('td');
      actTd.className = 'text-end';
      const acts = document.createElement('span');
      acts.className = 'act-btns';
      const dl = document.createElement('button');
      dl.className = 'btn btn-sm btn-outline-primary';
      dl.textContent = t('download');
      dl.disabled = !!it.dir;
      dl.title = it.dir ? t('serverfiles_folder_download_unsupported') : '';
      dl.onclick = () => {
        const a = document.createElement('a');
        a.href = '/api/server-files/file?path=' + encodeURIComponent(it.path);
        a.download = it.name || '';
        document.body.appendChild(a);
        a.click();
        a.remove();
      };
      const rn = document.createElement('button');
      rn.className = 'btn btn-sm btn-outline-secondary';
      rn.textContent = t('files_rename');
      rn.onclick = () => renameItem(it);
      const del = document.createElement('button');
      del.className = 'btn btn-sm btn-outline-danger';
      del.textContent = t('act_delete');
      del.onclick = () => deleteItems([it]);
      acts.append(dl, rn, del);
      const pathLine = document.createElement('div');
      pathLine.className = 'small text-secondary mt-1';
      pathLine.style.wordBreak = 'break-all';
      pathLine.textContent = '/' + (it.path || '');
      pathLine.title = pathLine.textContent;
      actTd.append(acts, pathLine);

      tr.append(chkTd, noTd, nameTd, sizeTd, typeTd, modTd, actTd);
      tb.appendChild(tr);
    });
    syncButtons();
  }

  async function load(path) {
    try {
      const d = await reqJson('/api/server-files?path=' + encodeURIComponent(path || ''));
      cur = d.path || '';
      entries = d.entries || [];
      tasks = d.tasks || [];
      const names = new Set(entries.map(x => x.path));
      for (const p of [...selected]) if (!names.has(p)) selected.delete(p);
      notifyFinished(tasks);
      render();
    } catch (e) {
      msg(friendlyError(e));
    }
  }

  async function refresh() {
    if (document.hidden) return;
    const before = tasks.some(x => x.status === 'downloading' || x.status === 'queued');
    await load(cur);
    if (before && !tasks.some(x => x.status === 'downloading' || x.status === 'queued')) await load(cur);
  }

  async function renameItem(it) {
    const name = prompt(t('files_rename_prompt'), it.name || '');
    if (name === null) return;
    const newName = name.trim();
    if (!newName || newName === it.name) return;
    try {
      await postJson('/api/server-files/rename', { path: it.path, name: newName });
      selected.delete(it.path);
      msg(t('serverfiles_renamed', newName), true);
      await load(cur);
    } catch (e) { msg(friendlyError(e)); }
  }

  async function deleteItems(items) {
    if (!items.length) return;
    const label = items.length === 1 ? items[0].name : String(items.length);
    if (!confirm(t('files_delete_confirm', label))) return;
    try {
      const d = await postJson('/api/server-files/delete', { paths: items.map(x => x.path) });
      items.forEach(x => selected.delete(x.path));
      const failed = (d.failed || []).length;
      msg(failed ? t('serverfiles_delete_partial', d.deleted || 0, failed)
        : t('serverfiles_deleted', d.deleted || 0), !failed);
      await load(cur);
    } catch (e) { msg(friendlyError(e)); }
  }

  function uploadOne(file, relPath, onProgress, signal) {
    return new Promise((resolve, reject) => {
      const xhr = new XMLHttpRequest();
      xhr.open('POST', '/api/server-files/upload?path=' + encodeURIComponent(relPath));
      xhr.setRequestHeader('Content-Type', 'application/octet-stream');
      xhr.upload.onprogress = e => {
        if (e.lengthComputable) onProgress(Math.min(e.loaded, file.size));
      };
      const onAbort = () => { try { xhr.abort(); } catch (_) {} };
      if (signal) {
        if (signal.aborted) { reject(new Error('cancelled')); return; }
        signal.addEventListener('abort', onAbort, { once: true });
      }
      const settle = fn => v => {
        if (signal) signal.removeEventListener('abort', onAbort);
        fn(v);
      };
      xhr.onload = settle(() => {
        let j = null;
        try { j = JSON.parse(xhr.responseText); } catch (_) {}
        if (xhr.status >= 200 && xhr.status < 300 && j && j.ok !== false) resolve(j);
        else reject(new Error((j && j.reason) || ('HTTP ' + xhr.status)));
      });
      xhr.onerror = settle(() => reject(new Error('network error')));
      xhr.onabort = settle(() => reject(new Error('cancelled')));
      xhr.send(file);
    });
  }

  function showUploadModal() {
    const mask = document.createElement('div');
    mask.className = 'bb-modal-mask';
    const box = document.createElement('div');
    box.className = 'bb-modal bb-modal-wide';
    let uploading = false;
    let ctl = null;
    const close = () => { if (mask.parentNode) mask.parentNode.removeChild(mask); };
    const cancelOrClose = () => {
      if (uploading && ctl) { cancel.disabled = true; ctl.abort(); }
      else if (!uploading) close();
    };
    const head = modalHead(t('serverfiles_upload_title'), cancelOrClose, 'cancel');
    const body = document.createElement('div');
    body.className = 'bb-modal-body';

    const dirLabel = document.createElement('div');
    dirLabel.className = 'small text-secondary';
    dirLabel.textContent = t('serverfiles_upload_to') + ': /' + cur;

    const fileInput = document.createElement('input');
    fileInput.type = 'file';
    fileInput.multiple = true;
    fileInput.hidden = true;
    const folderInput = document.createElement('input');
    folderInput.type = 'file';
    folderInput.multiple = true;
    folderInput.hidden = true;
    folderInput.setAttribute('webkitdirectory', '');
    folderInput.setAttribute('directory', '');

    let picked = [];
    const pickRow = document.createElement('div');
    pickRow.className = 'd-flex flex-wrap align-items-center gap-2';
    const pickFilesBtn = document.createElement('button');
    pickFilesBtn.type = 'button';
    pickFilesBtn.className = 'btn btn-sm btn-outline-secondary text-nowrap';
    pickFilesBtn.textContent = t('serverfiles_choose_files');
    const pickFolderBtn = document.createElement('button');
    pickFolderBtn.type = 'button';
    pickFolderBtn.className = 'btn btn-sm btn-outline-secondary text-nowrap';
    pickFolderBtn.textContent = t('serverfiles_choose_folder');
    const pickName = document.createElement('span');
    pickName.className = 'small text-secondary text-truncate';
    pickName.textContent = t('file_none');
    pickFilesBtn.onclick = () => fileInput.click();
    pickFolderBtn.onclick = () => folderInput.click();
    const onPick = input => {
      picked = input.files ? [...input.files] : [];
      pickName.textContent = !picked.length ? t('file_none')
        : picked.length === 1 ? (picked[0].webkitRelativePath || picked[0].name)
        : t('file_selected_n', picked.length);
      pickName.title = picked.length === 1 ? pickName.textContent : '';
    };
    fileInput.onchange = () => onPick(fileInput);
    folderInput.onchange = () => onPick(folderInput);
    pickRow.append(pickFilesBtn, pickFolderBtn, pickName, fileInput, folderInput);

    const note = document.createElement('div');
    note.className = 'small text-secondary';
    note.textContent = t('serverfiles_upload_note');

    const prog = document.createElement('div');
    prog.hidden = true;
    const bar = document.createElement('div');
    bar.className = 'progress';
    bar.style.height = '8px';
    const fill = document.createElement('div');
    fill.className = 'progress-bar';
    fill.style.width = '0%';
    bar.appendChild(fill);
    const detail = document.createElement('div');
    detail.className = 'small text-secondary mt-1';
    const current = document.createElement('div');
    current.className = 'small text-truncate';
    prog.append(bar, detail, current);

    body.append(dirLabel, pickRow, note, prog);
    const foot = document.createElement('div');
    foot.className = 'bb-modal-foot';
    const cancel = document.createElement('button');
    cancel.className = 'btn btn-sm btn-outline-secondary';
    cancel.textContent = t('cancel');
    const ok = document.createElement('button');
    ok.className = 'btn btn-sm btn-outline-primary';
    ok.textContent = t('serverfiles_upload');
    cancel.onclick = cancelOrClose;
    ok.onclick = async () => {
      if (uploading) return;
      if (!picked.length) { msg(t('files_choose')); return; }
      uploading = true;
      ctl = new AbortController();
      ok.disabled = true;
      pickFilesBtn.disabled = true;
      pickFolderBtn.disabled = true;
      prog.hidden = false;
      msg(t('serverfiles_uploading'), true);
      const total = picked.reduce((n, f) => n + f.size, 0);
      let doneBytes = 0;
      let doneFiles = 0;
      const tracker = createSpeedTracker();
      const show = loaded => {
        const speed = tracker.sample(loaded);
        const pct = total > 0 ? Math.min(100, loaded / total * 100) : 100;
        fill.style.width = pct.toFixed(1) + '%';
        let text = fmtSize(loaded) + ' / ' + fmtSize(total) + ' · ' + pct.toFixed(0) + '%';
        if (speed > 0) {
          text += ' · ' + fmtSpeed(speed);
          if (total > loaded) text += ' · ' + t('files_eta', fmtDuration((total - loaded) / speed));
        }
        detail.textContent = text;
      };
      try {
        // 文件夹里的空目录浏览器不提供文件条目，无法还原；有文件的目录由相对路径创建。
        for (const file of picked) {
          const rel = file.webkitRelativePath || file.name;
          const target = cur ? cur + '/' + rel : rel;
          current.textContent = rel;
          current.title = rel;
          await uploadOne(file, target, loaded => show(doneBytes + loaded), ctl.signal);
          doneBytes += file.size;
          doneFiles++;
          show(doneBytes);
        }
        uploading = false;
        ctl = null;
        close();
        msg(t('serverfiles_upload_ok', doneFiles), true);
        await load(cur);
      } catch (e) {
        uploading = false;
        ctl = null;
        ok.disabled = false;
        cancel.disabled = false;
        pickFilesBtn.disabled = false;
        pickFolderBtn.disabled = false;
        detail.textContent = e && e.message === 'cancelled'
          ? t('files_transfer_cancelled') : friendlyError(e);
        detail.className = 'small text-danger mt-1';
        msg(detail.textContent);
        await load(cur);
      }
    };
    mask.onclick = e => { if (e.target === mask && !uploading) close(); };
    foot.append(cancel, ok);
    box.append(head, body, foot);
    mask.appendChild(box);
    document.body.appendChild(mask);
  }

  const urlInput = $('#serverFilesUrl');
  const downloadBtn = $('#serverFilesDownloadBtn');
  if (urlInput) {
    urlInput.addEventListener('input', syncButtons);
    urlInput.onkeydown = e => { if (e.key === 'Enter' && downloadBtn && !downloadBtn.disabled) downloadBtn.click(); };
  }
  if (downloadBtn) downloadBtn.onclick = async () => {
    if (submitting) return;
    const url = (urlInput.value || '').trim();
    if (!url) { syncButtons(); return; }
    submitting = true;
    syncButtons();
    try {
      await postJson('/api/server-files/download', { url, path: cur });
      urlInput.value = '';
      msg('', true);
      await refresh();
    } catch (e) {
      msg(friendlyError(e));
    } finally {
      submitting = false;
      syncButtons();
    }
  };
  const cancelAll = $('#serverFilesCancelAllBtn');
  if (cancelAll) cancelAll.onclick = async () => {
    await postJson('/api/server-files/download/cancel', { all: true }).catch(() => {});
    refresh();
  };
  $('#serverFilesUp').onclick = () => {
    const parent = cur.includes('/') ? cur.slice(0, cur.lastIndexOf('/')) : '';
    load(parent);
  };
  $('#serverFilesRefresh').onclick = () => load(cur);
  bindEnterSearch($('#serverFilesSearch'), v => { query = v.toLowerCase(); render(); });
  $('#serverFilesSelectAll').onchange = e => {
    rows().forEach(x => e.target.checked ? selected.add(x.path) : selected.delete(x.path));
    render();
  };
  $('#serverFilesBatchDel').onclick = () => deleteItems(entries.filter(x => selected.has(x.path)));
  $('#serverFilesUploadBtn').onclick = showUploadModal;
  $('#serverFilesNewFolderBtn').onclick = async () => {
    const name = prompt(t('serverfiles_new_folder_prompt'), '');
    if (name === null) return;
    const clean = name.trim();
    if (!clean) return;
    try {
      await postJson('/api/server-files/mkdir', { path: cur ? cur + '/' + clean : clean });
      await load(cur);
    } catch (e) { msg(friendlyError(e)); }
  };

  onLangChange(() => render());
  onWake(() => load(cur));
  await initI18n();
  await load('');
  setInterval(refresh, 1500);
})();
