// 录屏页：服务端录制（实时帧上报服务端内存缓冲，停止后服务端封装）/
// 客户端录制（进行中只在设备本地，停止后上传）。成品都落服务端媒体库
// screen-recordings 目录持久化；截屏按钮（同实时画面页）落 screenshots
// 目录。录屏与截屏同在下方相册式网格预览播放/下载/删除。
// 进行中状态以服务端内存为准，多浏览器共享、任一端可停（最新指令为准）。
import { $, fmtTime, fmtSize, fmtSpeed, fmtDuration, modalHead, createSpeedTracker } from '../core/dom.js';
import { streamDownload, downloadProgressText } from '../core/download.js';
import { postData, friendlyError } from '../core/remote.js';
import { api } from '../core/auth.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { createSocket } from '../features/ws.js';
import { openMedia } from '../components/media.js';
import { devState, onDevicesChange, onDeviceChange, currentDeviceId, deviceOnline } from '../core/devices.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';
import { screenshotBlockedByCapture } from '../core/shotgate.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行。
(async () => {
  await i18nReady;

mountNav('screenrecord');

const SETTINGS_KEY = 'bbcast-screenrecord-settings';
const loadSettings = () => {
  try {
    const s = JSON.parse(localStorage.getItem(SETTINGS_KEY) || '{}');
    // 旧设置 sound 布尔迁移：true -> screen（屏幕录制内录），false -> none。
    let soundSource = ['none', 'shell', 'screen'].includes(s.soundSource)
      ? s.soundSource : (s.sound === true ? 'screen' : 'none');
    if (s.format === 'gif') soundSource = 'none';
    return {
      format: s.format === 'gif' ? 'gif' : 'mp4',
      soundSource,
      channel: ['projection', 'adb', 'accessibility'].includes(s.channel) ? s.channel : 'projection',
    };
  } catch (_) {
    return { format: 'mp4', soundSource: 'none', channel: 'projection' };
  }
};
let settings = loadSettings();

let active = null;        // 服务端进行中任务 {mode,format,channel,sound,soundSource,name,startedAt,received}
// 服务端录制实时流量（同录音页）：轮询 active.received 累计字节，
// createSpeedTracker 滑窗算速度；新一轮录制/切设备重置，不串上一轮。
const streamTracker = createSpeedTracker();
let streamKey = '';
let items = [];
let busy = false;         // 本页启停请求在途
let shotBusy = false;     // 截屏请求在途，防重复点击连截
let shotPerms = null;     // 截屏通道权限三态 {screen,adb,accessibility}，/api/state?scope=perms 拉取，未拉到为 null
let lastResultSeq = 0;
let query = '';
const selected = new Set();
const msg = s => { const el = $('#scrMsg'); if (el) el.textContent = s || ''; };

const channelLabel = c => t('scr_channel_' + c);
const formatLabel = f => t('scr_format_' + f);
const soundLabel = s => t('scr_sound_' + (s || 'none'));
function renderSummary() {
  const el = $('#scrSummary');
  if (el) {
    el.textContent = t('scr_summary', formatLabel(settings.format),
      soundLabel(settings.soundSource), channelLabel(settings.channel));
  }
}

// 仅投影截屏通道且屏幕采集录屏中：截屏禁用（同实时画面页口径，见
// shotgate）。投影录制占用 VirtualDisplay 输出面，此时投影截帧挂载
// 会抢占录制面；无障碍/ADB 任一通道可用时截屏不经投影，照常可用。
function scrShotBlockedByCapture() {
  const dev = devState.list.find(x => x.id === currentDeviceId());
  return screenshotBlockedByCapture({
    captureInUse: !!(active && active.channel === 'projection'),
    screen: shotPerms ? shotPerms.screen : null,
    adb: shotPerms ? shotPerms.adb : null,
    sdk: dev ? dev.sdk : 0,
    accessibility: shotPerms ? shotPerms.accessibility : null,
  });
}

// 截屏通道权限：录屏页不消费 state 全帧，按需拉 perms 分片（服务端据此
// 登记需求让客户端上报权限分片）；随 refresh 轮询，不阻塞录屏状态刷新。
let shotPermsBusy = false;
async function fetchShotPerms() {
  const devId = currentDeviceId();
  if (shotPermsBusy || !devId || !deviceOnline()) return;
  shotPermsBusy = true;
  try {
    const r = await api('/api/state?scope=perms');
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    if (devId !== currentDeviceId()) return; // 切设备后旧响应不覆盖
    const perms = Array.isArray(d.perms) ? d.perms : null;
    if (!perms) return;
    const granted = id => {
      const p = perms.find(x => x.id === id);
      return p ? !!p.granted : null;
    };
    shotPerms = {
      screen: granted('screen'),
      adb: granted('adb'),
      // 状态帧带 accessibilityReady（实例已绑定）时以它为准，否则用权限项。
      accessibility: typeof d.accessibilityReady === 'boolean' ? d.accessibilityReady : granted('accessibility'),
    };
    renderButtons();
  } catch (_) {
    // 拉取失败保留旧值，下轮 refresh 再试；未知不禁用。
  } finally {
    shotPermsBusy = false;
  }
}

function renderButtons() {
  const online = deviceOnline();
  const srv = $('#scrServer'), cli = $('#scrClient'), set = $('#scrSettings'), shot = $('#scrShotCapture');
  const status = $('#scrStatus');
  if (srv) {
    srv.textContent = active && active.mode === 'server' ? t('scr_server_stop') : t('scr_server');
    srv.disabled = busy || !online || (active && active.mode !== 'server');
    srv.classList.toggle('btn-outline-danger', !!(active && active.mode === 'server'));
    srv.classList.toggle('btn-outline-primary', !(active && active.mode === 'server'));
  }
  if (cli) {
    cli.textContent = active && active.mode === 'client' ? t('scr_client_stop') : t('scr_client');
    cli.disabled = busy || !online || (active && active.mode !== 'client');
    cli.classList.toggle('btn-outline-danger', !!(active && active.mode === 'client'));
    cli.classList.toggle('btn-outline-success', !(active && active.mode === 'client'));
  }
  if (set) set.disabled = busy || !!active;
  // 截屏：无障碍/ADB/已授权投影任一可用直接截，皆无由客户端触发
  // 屏幕共享授权后截帧（同实时画面页口径），不按权限隐藏；离线/无设备
  // 禁用，原因走状态栏提示。仅投影通道且屏幕采集录屏中禁用（见上）。
  if (shot) {
    const shotBlocked = scrShotBlockedByCapture();
    shot.disabled = shotBusy || !online || shotBlocked;
    shot.title = shotBlocked ? t('screenshot_capture_busy') : t('scr_screenshot_title');
  }
  if (status) {
    if (active) {
      const sec = Math.max(0, (Date.now() - (active.startedAt || Date.now())) / 1000);
      status.textContent = t('scr_recording',
        active.mode === 'server' ? t('scr_server') : t('scr_client'),
        channelLabel(active.channel) + ' · ' + formatLabel(active.format),
        fmtDuration(sec));
      // 服务端录制实时流量：累计已接收 + 实时速度（同录音页口径）；
      // 客户端录制进行中不上传，无实时流量不显示。
      if (active.mode === 'server') {
        const received = active.received || 0;
        status.textContent += ' · ' + fmtSize(received) +
          ' · ' + fmtSpeed(streamTracker.sample(received));
      }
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
// 瓦片按 id 复用（同相机页口径）：2 秒轮询刷新不再全量重建
// img/video 元素，否则每个周期 GIF 重新请求/解码、MP4 重新拉
// 元数据首帧，服务端与浏览器都白耗资源。GIF 动起来本身只是
// 浏览器本地解码循环，首次加载后走缓存（max-age=300），不持续
// 占服务端；MP4 只 preload=metadata 拉首帧附近 Range 数据。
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
    // 截屏（jpg/png）与 GIF 录屏同网格：徽标按实际扩展名，不把截屏标成 GIF。
    badge.textContent = (it.ext || 'gif').toUpperCase();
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
    isVideo ? () => msg(t('gallery_play_fail', 'H.264')) : null);
  col.appendChild(box);
  col._refs = { box, time, dl, del, chk, no, isVideo };
  return col;
}

const tileCache = new Map();
function updateTile(col, it, idx) {
  const r = col._refs;
  r.box.title = it.name || '';
  const devLabel = it.deviceName || (it.deviceId && it.deviceId !== 'unknown' ? it.deviceId.slice(0, 8) : t('media_device_unknown'));
  r.time.textContent = devLabel + ' · ' + fmtTime(it.createdAt ? new Date(it.createdAt).getTime() : 0) + ' · ' + fmtSize(it.size);
  r.dl.textContent = t('download');
  r.dl.onclick = e => { e.stopPropagation(); downloadMedia(it); };
  r.del.title = t('scr_delete_confirm');
  r.del.onclick = e => { e.stopPropagation(); removeMedia(it); };
  r.chk.checked = selected.has(it.id);
  r.chk.onchange = () => { r.chk.checked ? selected.add(it.id) : selected.delete(it.id); syncBatch(); };
  r.no.textContent = String(idx + 1);
  r.box.onclick = () => openMedia('/api/media/file/' + encodeURIComponent(it.id),
    r.isVideo ? 'video' : 'image', it.name, null,
    r.isVideo ? () => msg(t('gallery_play_fail', 'H.264')) : null);
  return col;
}

function renderMedia() {
  const grid = $('#scrMediaGrid');
  if (!grid) return;
  const r = rows();
  // 清掉已删除项的瓦片缓存（搜索过滤掉的仍在 items 里，保留复用）
  const alive = new Set(items.map(x => x.id));
  for (const id of [...tileCache.keys()]) if (!alive.has(id)) tileCache.delete(id);
  const keep = new Set();
  r.forEach((it, i) => {
    let col = tileCache.get(it.id);
    if (col) updateTile(col, it, i);
    else { col = tile(it, i); tileCache.set(it.id, col); }
    keep.add(col);
    // 已在正确位置不动（移动 video 节点可能重拉元数据），位置不对才插入
    if (grid.children[i] !== col) grid.insertBefore(col, grid.children[i] || null);
  });
  for (const col of [...grid.children]) if (!keep.has(col)) col.remove();
  const empty = $('#scrMediaEmpty');
  if (empty) empty.classList.toggle('d-none', r.length > 0);
  const count = $('#scrCount');
  if (count) count.textContent = items.length ? String(items.length) : '';
  syncBatch();
}

let refreshBusy = false;
async function refresh() {
  fetchShotPerms();
  if (refreshBusy) return;
  refreshBusy = true;
  try {
    const devId = currentDeviceId();
    const r = await api('/api/screen-recordings?deviceId=' + encodeURIComponent(devId || ''));
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    if (devId !== currentDeviceId()) return; // 切设备后旧响应不覆盖
    active = d.active || null;
    const key = active ? active.mode + ':' + active.startedAt + ':' + active.name : '';
    if (key !== streamKey) { streamKey = key; streamTracker.reset(); }
    items = d.items || [];
    const result = d.result;
    if (result && result.seq > lastResultSeq) {
      const first = lastResultSeq === 0;
      lastResultSeq = result.seq;
      if (!first && !busy) {
        if (result.state === 'done') {
          msg(result.mode === 'server' ? t('scr_done_server', result.name || '') : t('scr_done_client', result.name || ''));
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
      msg(mode === 'server'
        ? t('scr_done_server', data.name || active.name || '')
        : t('scr_done_client', data.name || active.name || ''));
    } else {
      await postData('/api/screen-recordings/start', {
        mode, format: settings.format, soundSource: settings.soundSource,
        sound: settings.soundSource !== 'none',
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

// 设置自定义弹窗：录制方式 mp4/gif、声音来源 none/shell/screen、录制通道三选一。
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

  // 声音来源三选一：none 无声 / shell 整机输出内录 / screen 屏幕录制内录。
  const soundGroup = radioGroup('scr_sound', 'scrSoundSource',
    [['none', 'scr_sound_none'], ['shell', 'scr_sound_shell'], ['screen', 'scr_sound_screen']],
    draft.soundSource, v => { draft.soundSource = v; });
  const soundHint = document.createElement('div');
  soundHint.className = 'small text-secondary mt-1';
  soundHint.textContent = t('scr_sound_hint');
  soundGroup.appendChild(soundHint);

  const syncSound = () => {
    // GIF 无音频轨道：选 GIF 时强制无声并禁用 shell/screen，
    // 不静默录无声 GIF 冒充含声音。
    const gif = draft.format === 'gif';
    if (gif) draft.soundSource = 'none';
    soundGroup.querySelectorAll('input').forEach(input => {
      input.disabled = gif && input.value !== 'none';
      input.checked = input.value === draft.soundSource;
    });
  };

  body.appendChild(radioGroup('scr_format', 'scrFormat',
    [['mp4', 'scr_format_mp4'], ['gif', 'scr_format_gif']], draft.format,
    v => { draft.format = v; syncSound(); }));
  body.appendChild(soundGroup);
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

// 截屏：设备端真截屏（无障碍/ADB/投影），服务端存媒体库 screenshots
// 文件夹，成功后刷新下方网格直接可见（不再去相机页找）。
async function captureShot() {
  if (shotBusy || !deviceOnline() || scrShotBlockedByCapture()) { renderButtons(); return; }
  shotBusy = true;
  msg(t('scr_shot_doing'));
  renderButtons();
  try {
    const r = await api('/api/screenshot', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
    const j = await r.json().catch(() => ({}));
    if (!r.ok || !j.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    msg(t('scr_shot_saved'));
    await refresh();
  } catch (e) {
    msg(t('scr_shot_fail', e && e.message ? e.message : e));
  } finally {
    shotBusy = false;
    renderButtons();
  }
}

$('#scrServer').onclick = () => toggle('server');
$('#scrClient').onclick = () => toggle('client');
$('#scrSettings').onclick = openSettings;
$('#scrShotCapture').onclick = captureShot;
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
onDeviceChange(() => { active = null; shotPerms = null; streamKey = ''; streamTracker.reset(); lastResultSeq = 0; selected.clear(); renderButtons(); refresh(); });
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
