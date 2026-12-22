// 录屏页：设备端录屏（成品存设备相册）/ 客户端录屏（停止后上传服务端
// 媒体库 screen-recordings 目录持久化，下方相册式网格预览播放/下载/删除）。
// 进行中状态以服务端内存为准，多浏览器共享、任一端可停（最新指令为准）。
import { $, fmtTime, fmtSize, fmtSpeed, fmtDuration, modalHead } from '../core/dom.js';
import { streamDownload, downloadProgressText } from '../core/download.js';
import { postData, friendlyError } from '../core/remote.js';
import { api } from '../core/auth.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { openMedia } from '../components/media.js';
import { devState, onDevicesChange, onDeviceChange, currentDeviceId, deviceOnline } from '../core/devices.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行。
(async () => {
  await i18nReady;

mountNav('screenrecord');

const SETTINGS_KEY = 'bbcast-screenrecord-settings';
const loadSettings = () => {
  try {
    const s = JSON.parse(localStorage.getItem(SETTINGS_KEY) || '{}');
    return {
      format: s.format === 'gif' ? 'gif' : 'mp4',
      sound: s.format === 'gif' ? false : s.sound === true,
      channel: ['projection', 'adb', 'accessibility'].includes(s.channel) ? s.channel : 'projection',
    };
  } catch (_) {
    return { format: 'mp4', sound: false, channel: 'projection' };
  }
};
let settings = loadSettings();

let active = null;        // 服务端进行中任务 {mode,format,channel,sound,name,startedAt}
let items = [];
let busy = false;         // 本页启停请求在途
let lastResultSeq = 0;
let query = '';
const selected = new Set();
const msg = s => { const el = $('#scrMsg'); if (el) el.textContent = s || ''; };

const channelLabel = c => t('scr_channel_' + c);
const formatLabel = f => t('scr_format_' + f);
function renderSummary() {
  const el = $('#scrSummary');
  if (el) {
    el.textContent = t('scr_summary', formatLabel(settings.format),
      settings.sound ? t('scr_sound_on') : t('scr_sound_off'), channelLabel(settings.channel));
  }
}

function renderButtons() {
  const online = deviceOnline();
  const dev = $('#scrDevice'), cli = $('#scrClient'), set = $('#scrSettings');
  const status = $('#scrStatus');
  if (dev) {
    dev.textContent = active && active.mode === 'device' ? t('scr_device_stop') : t('scr_device');
    dev.disabled = busy || !online || (active && active.mode !== 'device');
    dev.classList.toggle('btn-outline-danger', !!(active && active.mode === 'device'));
    dev.classList.toggle('btn-outline-primary', !(active && active.mode === 'device'));
  }
  if (cli) {
    cli.textContent = active && active.mode === 'client' ? t('scr_client_stop') : t('scr_client');
    cli.disabled = busy || !online || (active && active.mode !== 'client');
    cli.classList.toggle('btn-outline-danger', !!(active && active.mode === 'client'));
    cli.classList.toggle('btn-outline-success', !(active && active.mode === 'client'));
  }
  if (set) set.disabled = busy || !!active;
  if (status) {
    if (active) {
      const sec = Math.max(0, (Date.now() - (active.startedAt || Date.now())) / 1000);
      status.textContent = t('scr_recording',
        active.mode === 'device' ? t('scr_device') : t('scr_client'),
        channelLabel(active.channel) + ' · ' + formatLabel(active.format),
        fmtDuration(sec));
    } else if (!devState.list.length || !currentDeviceId()) {
      status.textContent = t('err_no_device');
    } else if (!online) {
      status.textContent = t('err_device_offline');
    } else {
      status.textContent = t('scr_idle');
    }
  }
  renderSummary();
}

const rows = () => {
  let out = query
    ? items.filter(x => ((x.name || '') + ' ' + (x.deviceName || '')).toLowerCase().includes(query))
    : items;
  const lim = parseInt(($('#scrLimit') || {}).value || '50', 10);
  return out.slice(0, lim);
};
function syncBatch() {
  const r = rows();
  syncSelectAll($('#scrSelectAll'), r.length, r.filter(x => selected.has(x.id)).length);
  syncBatchBtn($('#scrBatchDel'), selected.size);
}

async function downloadMedia(it) {
  const name = it.name || 'screen-recording';
  try {
    const { size, avg } = await streamDownload(
      '/api/media/file/' + encodeURIComponent(it.id) + '?download=1', name,
      (loaded, total, speed) => msg(downloadProgressText(name, loaded, total, speed, 'server-browser')),
      it.size || 0);
    msg(t('download') + ': ' + name + ' · ' + fmtSize(size) + ' · ' + fmtSpeed(avg));
  } catch (e) {
    msg(friendlyError(e));
  }
}
async function removeMedia(it) {
  if (!confirm(t('scr_delete_confirm'))) return;
  try {
    await postData('/api/media/delete', { id: it.id });
    selected.delete(it.id);
    await refresh();
  } catch (e) {
    msg(friendlyError(e));
  }
}

// 相册式瓦片：MP4 首帧预览+▶、GIF 动图预览，点击 openMedia 播放/预览。
function tile(it, idx) {
  const col = document.createElement('div');
  col.className = 'col-6 col-md-4 col-lg-3 col-xl-2';
  const box = document.createElement('div');
  box.className = 'cam-media-tile';
  box.title = it.name || '';
  const isVideo = it.kind === 'video' || it.ext === 'mp4';
  if (isVideo) {
    const v = document.createElement('video');
    v.preload = 'metadata';
    v.muted = true;
    v.playsInline = true;
    v.src = '/api/media/file/' + encodeURIComponent(it.id) + '#t=0.1';
    const badge = document.createElement('span');
    badge.className = 'badge text-bg-dark cam-badge';
    badge.textContent = 'MP4';
    const play = document.createElement('span');
    play.className = 'display-6 cam-play';
    play.textContent = '▶';
    box.append(v, badge, play);
  } else {
    const img = document.createElement('img');
    img.loading = 'lazy';
    img.src = '/api/media/file/' + encodeURIComponent(it.id);
    img.alt = it.name || '';
    const badge = document.createElement('span');
    badge.className = 'badge text-bg-dark cam-badge';
    badge.textContent = 'GIF';
    box.append(img, badge);
  }
  const time = document.createElement('div');
  time.className = 'cam-media-time';
  const devLabel = it.deviceName || (it.deviceId && it.deviceId !== 'unknown' ? it.deviceId.slice(0, 8) : t('media_device_unknown'));
  time.textContent = devLabel + ' · ' + fmtTime(it.createdAt ? new Date(it.createdAt).getTime() : 0) + ' · ' + fmtSize(it.size);
  box.appendChild(time);
  const acts = document.createElement('div');
  acts.className = 'cam-acts';
  const dl = document.createElement('button');
  dl.className = 'btn btn-sm btn-outline-dark';
  dl.type = 'button';
  dl.textContent = t('download');
  dl.onclick = e => { e.stopPropagation(); downloadMedia(it); };
  acts.appendChild(dl);
  box.appendChild(acts);
  const del = document.createElement('button');
  del.className = 'btn btn-sm btn-outline-danger cam-del';
  del.type = 'button';
  del.textContent = '×';
  del.title = t('scr_delete_confirm');
  del.onclick = e => { e.stopPropagation(); removeMedia(it); };
  box.appendChild(del);
  const chk = makeCheck(selected.has(it.id), on => { on ? selected.add(it.id) : selected.delete(it.id); syncBatch(); });
  chk.classList.add('bb-check');
  box.appendChild(chk);
  const no = document.createElement('span');
  no.className = 'badge text-bg-dark bb-no';
  no.textContent = String(idx + 1);
  box.appendChild(no);
  box.onclick = () => openMedia('/api/media/file/' + encodeURIComponent(it.id),
    isVideo ? 'video' : 'image', it.name, null,
    () => msg(t('gallery_play_fail', 'H.264')));
  col.appendChild(box);
  return col;
}

function renderMedia() {
  const grid = $('#scrMediaGrid');
  if (!grid) return;
  const r = rows();
  grid.textContent = '';
  r.forEach((it, i) => grid.appendChild(tile(it, i)));
  const empty = $('#scrMediaEmpty');
  if (empty) empty.classList.toggle('d-none', r.length > 0);
  const count = $('#scrCount');
  if (count) count.textContent = items.length ? String(items.length) : '';
  syncBatch();
}

let refreshBusy = false;
async function refresh() {
  if (refreshBusy) return;
  refreshBusy = true;
  try {
    const devId = currentDeviceId();
    const r = await api('/api/screen-recordings?deviceId=' + encodeURIComponent(devId || ''));
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    if (devId !== currentDeviceId()) return; // 切设备后旧响应不覆盖
    active = d.active || null;
    items = d.items || [];
    const result = d.result;
    if (result && result.seq > lastResultSeq) {
      const first = lastResultSeq === 0;
      lastResultSeq = result.seq;
      if (!first && !busy) {
        if (result.state === 'done') {
          msg(result.mode === 'device' ? t('scr_done_device', result.name || '') : t('scr_done_client', result.name || ''));
        } else if (result.state === 'error') {
          msg(t('scr_fail', result.reason || ''));
        }
      }
    }
    renderButtons();
    renderMedia();
  } catch (_) {
    // 服务端未就绪/离线：保留本页状态，下轮再试
  } finally {
    refreshBusy = false;
  }
}

async function toggle(mode) {
  if (busy) return;
  const devId = currentDeviceId();
  if (!devId || !deviceOnline()) { renderButtons(); return; }
  busy = true;
  msg(active ? t('scr_stopping') : t('scr_starting'));
  renderButtons();
  try {
    if (active) {
      const d = await postData('/api/screen-recordings/stop', { deviceId: devId });
      const data = (d && d.data) || {};
      msg(mode === 'device'
        ? t('scr_done_device', data.path || data.name || active.name || '')
        : t('scr_done_client', data.name || active.name || ''));
    } else {
      await postData('/api/screen-recordings/start', {
        mode, format: settings.format, sound: settings.sound,
        channel: settings.channel, deviceId: devId,
      });
      msg('');
    }
  } catch (e) {
    msg(t('scr_fail', friendlyError(e)));
  } finally {
    busy = false;
    await refresh();
    renderButtons();
  }
}

// 设置自定义弹窗：录制方式 mp4/gif、是否包含声音、录制通道三选一。
function openSettings() {
  const draft = { ...settings };
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask bb-modal-mask-center';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  box.setAttribute('role', 'dialog');
  box.setAttribute('aria-modal', 'true');
  const close = () => { mask.remove(); document.removeEventListener('keydown', onKey); };
  const onKey = e => { if (e.key === 'Escape') close(); };
  document.addEventListener('keydown', onKey);
  mask.onclick = e => { if (e.target === mask) close(); };
  box.appendChild(modalHead(t('scr_settings_title'), close, 'cancel'));
  const body = document.createElement('div');
  body.className = 'bb-modal-body';

  const radioGroup = (labelKey, name, options, value, onPick) => {
    const wrap = document.createElement('div');
    wrap.className = 'mb-3';
    const label = document.createElement('div');
    label.className = 'fw-semibold mb-1';
    label.textContent = t(labelKey);
    wrap.appendChild(label);
    for (const [v, key] of options) {
      const lab = document.createElement('label');
      lab.className = 'form-check form-check-inline';
      const input = document.createElement('input');
      input.type = 'radio';
      input.className = 'form-check-input';
      input.name = name;
      input.value = v;
      input.checked = v === value;
      input.onchange = () => { if (input.checked) onPick(v); };
      const span = document.createElement('span');
      span.className = 'form-check-label';
      span.textContent = t(key);
      lab.append(input, span);
      wrap.appendChild(lab);
    }
    return wrap;
  };

  const soundWrap = document.createElement('div');
  soundWrap.className = 'mb-3';
  const soundLab = document.createElement('label');
  soundLab.className = 'form-check form-switch';
  const soundInput = document.createElement('input');
  soundInput.type = 'checkbox';
  soundInput.className = 'form-check-input';
  soundInput.setAttribute('role', 'switch');
  soundInput.checked = draft.sound;
  soundInput.onchange = () => { draft.sound = soundInput.checked; };
  const soundSpan = document.createElement('span');
  soundSpan.className = 'form-check-label fw-semibold';
  soundSpan.textContent = t('scr_sound');
  soundLab.append(soundInput, soundSpan);
  const soundHint = document.createElement('div');
  soundHint.className = 'small text-secondary mt-1';
  soundHint.textContent = t('scr_sound_hint');
  soundWrap.append(soundLab, soundHint);

  const syncSound = () => {
    // GIF 无音频轨道：选 GIF 时声音开关禁用并关掉，不静默录无声 GIF 冒充含声音。
    const gif = draft.format === 'gif';
    soundInput.disabled = gif;
    if (gif) { draft.sound = false; soundInput.checked = false; }
  };

  body.appendChild(radioGroup('scr_format', 'scrFormat',
    [['mp4', 'scr_format_mp4'], ['gif', 'scr_format_gif']], draft.format,
    v => { draft.format = v; syncSound(); }));
  body.appendChild(soundWrap);
  body.appendChild(radioGroup('scr_channel', 'scrChannel',
    [['projection', 'scr_channel_projection'], ['adb', 'scr_channel_adb'], ['accessibility', 'scr_channel_accessibility']],
    draft.channel, v => { draft.channel = v; }));
  const chHint = document.createElement('div');
  chHint.className = 'small text-secondary';
  chHint.textContent = t('scr_channel_hint');
  body.appendChild(chHint);
  syncSound();

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.type = 'button';
  cancel.className = 'btn btn-sm btn-outline-secondary';
  cancel.textContent = t('cancel');
  cancel.onclick = close;
  const save = document.createElement('button');
  save.type = 'button';
  save.className = 'btn btn-sm btn-outline-success';
  save.textContent = t('scr_save');
  save.onclick = () => {
    settings = draft;
    try { localStorage.setItem(SETTINGS_KEY, JSON.stringify(settings)); } catch (_) {}
    close();
    renderButtons();
  };
  foot.append(cancel, save);
  box.append(body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
}

$('#scrDevice').onclick = () => toggle('device');
$('#scrClient').onclick = () => toggle('client');
$('#scrSettings').onclick = openSettings;
bindEnterSearch($('#scrSearch'), v => { query = v.toLowerCase(); renderMedia(); });
$('#scrLimit').onchange = renderMedia;
$('#scrSelectAll').onchange = e => {
  const r = rows();
  if (e.target.checked) r.forEach(x => selected.add(x.id));
  else r.forEach(x => selected.delete(x.id));
  renderMedia();
};
$('#scrBatchDel').onclick = async () => {
  const sel = items.filter(x => selected.has(x.id));
  const r = await batchDelete(sel, it => postData('/api/media/delete', { id: it.id }));
  if (r) {
    selected.clear();
    msg(batchResultText(r));
    await refresh();
  }
};

onDevicesChange(() => { renderButtons(); refresh(); });
onDeviceChange(() => { active = null; lastResultSeq = 0; selected.clear(); renderButtons(); refresh(); });
onLangChange(() => { renderButtons(); renderMedia(); });

// 多浏览器同步：WS 唤醒帧即重拉服务端状态，2 秒轮询兜底；
// 已录时长每秒本地刷新，不发请求。
createSocket({
  page: 'screenrecord',
  onMessage(m) {
    if (m && m.type === 'screen_recording_share' && m.deviceId === currentDeviceId()) refresh();
  },
});
setInterval(refresh, 2000);
setInterval(() => { if (active) renderButtons(); }, 1000);
await initI18n();
renderButtons();
refresh();
})();
