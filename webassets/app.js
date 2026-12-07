// 中心化模式：没有登录令牌直接去登录页
if (!localStorage.getItem('bbcast-token')) {
  location.replace('/login');
  throw new Error('no bbcast-token, redirecting to /login');
}

import { authorize, api, tokenQuery } from './auth.js';
import { connect } from './link.js';
import { t, LANG, applyI18n } from './i18n.js';

applyI18n();

// 访问端网页：同一页面，按宽度和输入方式切换手机版 / 电脑版。
const $ = s => document.querySelector(s);
const $$ = s => document.querySelectorAll(s);

// 地址里的 p 指定起始页：电视键盘页的二维码带 p=input，从别的电视切过来时带切换前所在的页。
// authorize 会清掉地址栏里的 #，先读出来
const hashPage = new URLSearchParams(location.hash.slice(1)).get('p');
const startPage = ['upload', 'input', 'remote', 'live'].includes(hashPage) ? hashPage : null;

// ---------- 授权 ----------
const gate = $('#gate');
let countdown;
try {
  await authorize(() => {
    gate.className = 'gate waiting';
    $('#gateTitle').textContent = t('gate_allow_on_tv');
    $('#gateText').textContent = t('gate_prompt_on', location.hostname);
    let left = 60;
    const tick = () => { $('#gateCount').textContent = t('seconds', left); left = Math.max(0, left - 1); };
    tick();
    countdown = setInterval(tick, 1000);
  });
} catch (e) {
  clearInterval(countdown);
  gate.className = 'gate refused';
  $('#gateTitle').textContent = t('gate_denied');
  // 连不上电视时 fetch 抛 TypeError，原文对用户没有意义
  $('#gateText').textContent = e instanceof TypeError ? t('gate_unreachable') : e.denied ? t('gate_denied_note') : e.message;
  $('#gateCount').textContent = '';
  $('#gateRetry').hidden = false;
  $('#gateRetry').onclick = () => location.reload();
  throw e;
}
clearInterval(countdown);
gate.hidden = true;
$('#app').hidden = false;
$$('.diag').forEach(a => a.href = '/api/diag?' + tokenQuery());

let devices = [];
let currentDeviceId = '';
let deviceOnline = true;
let devicePollTimer = null;
// ---------- 设备列表轮询 ----------
fetchDevices();
devicePollTimer = setInterval(fetchDevices, 5000);

// ---------- 布局与页面切换 ----------
// 不看 UA：iPad 的 Safari 会报成 Mac，电脑窗口拖窄后 UA 也不变
const deskQuery = matchMedia('(min-width: 900px) and (pointer: fine)');
const isDesk = () => deskQuery.matches;
const tpad = $('#tpad');
const syncTpadHint = () => { tpad.dataset.hint = t(isDesk() ? 'touch_desk_hint' : 'touch_hint'); };
deskQuery.addEventListener('change', () => { document.body.classList.toggle('desk', isDesk()); syncTpadHint(); });
document.body.classList.toggle('desk', isDesk());
syncTpadHint();

let page;
let rmode = 'keys';
let ws = null;
// 实时画面状态（提前声明：go() 在初始化阶段就会被调用，若延后声明会触发 TDZ）
let livePlaying = false;
let liveFps = 24;
let liveFrames = 0;
let liveTimer = 0;
function go(p) {
  const wasRemote = page === 'remote';
  page = p;
  for (const s of $$('.panel')) s.classList.toggle('on', s.id === 'p-' + p);
  for (const b of $$('[data-page]')) b.setAttribute('aria-selected', b.dataset.page === p);
  renderTitle();
  if (rmode === 'touch' && p !== (wasRemote ? 'remote' : '')) {
    ws?.send({ type: 'mouse', op: p === 'remote' ? 'open' : 'close' });
  }
  // 电脑版遥控页常驻截屏大图，进来先截一张
  if (p === 'remote' && !lastShot && shotOk()) shoot();
  // 实时画面页：进入时恢复播放，离开时停止
  if (p === 'live' && !livePlaying) liveStart();
  if (p !== 'live' && livePlaying) liveStop();
}
$$('[data-page]').forEach(b => b.onclick = () => go(b.dataset.page));

// ---------- 设备列表（中心化模式）----------
// 从服务端 /api/devices 获取设备列表，点击切换当前控制的设备

async function fetchDevices() {
  try {
    const r = await api('/api/devices');
    if (!r.ok) {
      console.error('fetchDevices: API returned', r.status);
      const side = document.querySelector('#sideDevices');
      if (side) side.innerHTML = '<div class="si" style="opacity:.5;color:#f66"><span>设备列表加载失败 (' + r.status + ')</span></div>';
      return;
    }
    const data = await r.json();
    devices = data.devices || [];
    console.log('fetchDevices: got', devices.length, 'devices');
    // 推断当前设备：优先匹配 tv.name，否则取第一个在线设备
    if (tv) {
      const match = devices.find(d => d.name === tv.name);
      if (match) currentDeviceId = match.id;
    }
    if (!currentDeviceId) {
      const online = devices.find(d => d.online);
      currentDeviceId = online ? online.id : (devices[0]?.id || '');
    }
    const _cd = devices.find(d => d.id === currentDeviceId);
    deviceOnline = _cd ? !!_cd.online : false;
    updateLiveBadge();
    renderDevices();
  } catch (e) {
    console.error('fetchDevices error:', e);
    const side = document.querySelector('#sideDevices');
    if (side) side.innerHTML = '<div class="si" style="opacity:.5;color:#f66"><span>设备列表加载异常: ' + (e.message || e) + '</span></div>';
  }
}

function renderDevices() {
  // 电脑版侧边栏
  const side = $('#sideDevices');
  if (side) {
    if (!devices.length) {
      side.innerHTML = '<div class="si" style="opacity:.5"><svg class="ic"><use href="#i-tv"/></svg><span>暂无设备</span></div>';
    } else {
      side.replaceChildren(...devices.map(d => {
        const btn = document.createElement('button');
        btn.className = 'si' + (d.id === currentDeviceId ? ' on' : '');
        btn.innerHTML = '<svg class="ic"><use href="#i-tv"/></svg><span></span><i class="dt"></i>';
        btn.querySelector('span').textContent = d.name || d.id.slice(0, 8);
        btn.querySelector('.dt').style.background = d.online ? 'var(--green)' : 'var(--ink4)';
        btn.onclick = () => selectDevice(d.id);
        return btn;
      }));
    }
  }
  // 手机版下拉菜单
  const menu = $('#tvMenuDevices');
  if (menu) {
    menu.replaceChildren(...devices.map(d => {
      const row = document.createElement('button');
      row.className = 'tvrow' + (d.id === currentDeviceId ? ' cur' : '');
      row.innerHTML = '<svg class="ic"><use href="#i-tv"/></svg><span></span><i class="dt"></i>';
      row.querySelector('span').textContent = d.name || d.id.slice(0, 8);
      const dt = row.querySelector('.dt');
      dt.style.background = d.online ? 'var(--green)' : 'var(--ink4)';
      if (d.id === currentDeviceId) {
        dt.style.background = 'var(--blue2)';
        dt.style.width = 'auto';
        dt.innerHTML = '<svg class="ic" style="width:16px;height:16px"><use href="#i-checkc"/></svg>';
      }
      row.onclick = () => selectDevice(d.id);
      return row;
    }));
  }
  // 手机版电视名显示
  if (tv) $$('.tvname').forEach(e => e.textContent = tv.name);
  // 多设备时显示下拉箭头
  const pick = $('#tvPick');
  if (pick) pick.classList.toggle('multi', devices.length > 1);
}

async function selectDevice(id) {
  console.log('[selectDevice] clicked id=', id, 'currentDeviceId=', currentDeviceId);
  if (id === currentDeviceId) { console.log('[selectDevice] same device, skip'); const m = $('#tvMenu'); if (m) m.hidden = true; return; }
  // Show visual feedback immediately
  const side = $('#sideDevices');
  if (side) side.querySelectorAll('.si').forEach(b => b.style.opacity = '0.5');
  try {
    const r = await api('/api/select-device', { method: 'POST', body: JSON.stringify({ id }), headers: { 'Content-Type': 'application/json' } });
    console.log('[selectDevice] API response status=', r.status, 'ok=', r.ok);
    if (r.ok) {
      currentDeviceId = id;
      console.log('[selectDevice] switching to', id, 'reloading...');
      location.reload();
    } else {
      console.error('[selectDevice] API returned non-OK:', r.status);
      if (side) side.querySelectorAll('.si').forEach(b => b.style.opacity = '1');
    }
  } catch (e) {
    console.error('[selectDevice] error:', e);
    if (side) {
      side.innerHTML = '<div class="si" style="color:#f66"><span>切换设备失败: ' + (e.message||e) + '</span></div>';
    }
  }
}
$('#tvPick').onclick = () => { $('#tvMenu').hidden = !$('#tvMenu').hidden; };

// ---------- 电视状态 ----------
let tv = null;
let online = false;
const feature = id => tv?.features.find(f => f.id === id);
const shotOk = () => feature('shot')?.state === 'OK';

function renderTitle() {
  const name = tv?.name ?? t('side_tv');
  $('#title').textContent = { upload: t('title_upload', name), input: t('nav_input'), remote: t('title_remote', name) }[page];
}

function render() {
  // online = 浏览器→服务器 WS 连接；tv?.offline = 设备离线（来自状态响应）
  const deviceOnline = online && !tv?.offline;
  document.body.classList.toggle('off', !deviceOnline);
  $$('.conn').forEach(e => e.textContent = !online ? t('reconnecting') : (tv?.offline ? t('device_offline') : t('connected')));
  if (!tv) return;
  // 中心化模式：设备状态可能缺少部分字段，做防御性检查
  if (!tv.features) tv.features = [];
  if (!tv.remote) tv.remote = { mode: 'STANDARD', connecting: false, error: '', label: '' };
  if (!tv.peers) tv.peers = [];
  if (tv.volume === undefined) tv.volume = 0;
  if (tv.muted === undefined) tv.muted = false;
  if (tv.imeIsOurs === undefined) tv.imeIsOurs = false;
  if (tv.accessibilityOn === undefined) tv.accessibilityOn = false;
  if (tv.sdk === undefined) tv.sdk = 0;
  $$('.tvname').forEach(e => e.textContent = tv.name);
  $$('.ver').forEach(e => e.textContent = 'BB Cast ' + tv.version);
  document.title = `BB Cast · ${tv.name}`;
  renderTitle();
  // 功能不可用时直接说明原因，避免用户点了没反应
  for (const el of $$('[data-feature]')) {
    const f = feature(el.dataset.feature);
    el.hidden = f.state === 'OK';
    el.classList.toggle('bad', f.state === 'BAD');
    el.querySelector('span').textContent = t('feature_down', f.name, f.note);
  }
  // 遥控方式：标准模式方向键走输入法，输入法不可用时退到无障碍；增强模式走 IP 控制或 ADB，连不上时方向键、菜单、电源都不可用。
  // 返回、主页两种方式都只走无障碍
  const r = tv.remote;
  const standard = r.mode === 'STANDARD';
  const enhancedDown = !standard && (r.connecting || r.error !== '');
  for (const e of $$('.mode')) {
    e.hidden = false;
    e.textContent = standard ? t('mode_standard') : t('mode_enhanced');
    e.className = 'mode' + (standard ? ' std' : enhancedDown ? ' warn' : '');
  }
  $('#pad').classList.toggle('dim', standard ? !tv.imeIsOurs && !tv.accessibilityOn : enhancedDown);
  tpad.classList.toggle('dim', !tv.accessibilityOn || (r.mode === 'ADB' && enhancedDown));
  $('.rk[data-key=MENU]').classList.toggle('dim', standard ? !tv.imeIsOurs : enhancedDown);
  $('#power').classList.toggle('dim', standard ? !tv.accessibilityOn : enhancedDown);
  for (const k of ['BACK', 'HOME']) $(`.rk[data-key=${k}]`).classList.toggle('dim', !tv.accessibilityOn);
  const remote = feature('remote');
  // 增强模式连不上时不悄悄退回标准模式：说明原因，由用户选“重试”或“用标准模式”
  remoteWarn = !standard && r.connecting ? [t('enhanced_connecting'), r.label]
    : enhancedDown ? [t('enhanced_down'), t('enhanced_down_note', r.label, r.error), true]
    : remote.state === 'OK' ? null : [t('keys_partly_down'), remote.note];
  if (!flashTimer) showToast(remoteWarn);
  $('#vol').classList.toggle('muted', tv.muted);
  $('#muteKey').classList.toggle('on', tv.muted);
  $('#volBar').style.width = tv.volume + '%';
  $('#volNum').textContent = tv.muted ? t('k_mute') : tv.volume;
  // 不能截屏时去掉刷新、查看大图这些入口；安卓 11 以下是永久不支持，无障碍没开是暂时的
  $('#shotMeta').hidden = $('#shotHint').hidden = !shotOk();
  if (!shotOk() && !shotUrl) {
    const span = document.createElement('span');
    span.append(tv.sdk < 30 ? t('shot_unsupported') : t('shot_unavailable'), document.createElement('br'), feature('shot').note);
    $('#bigshot').replaceChildren(span);
  }
  renderPushes();
  renderInput();
  // 打开页面时还没收到状态，不知道能不能截屏；收到后补截第一张
  if (page === 'remote' && !lastShot && shotOk()) shoot();
}

ws = connect(
  s => { tv = s; render(); },
  c => { online = c; render(); if (c && page === 'remote' && rmode === 'touch') ws.send({ type: 'mouse', op: 'open' }); if (c && page === 'live' && !livePlaying) liveStart(); },
  m => {
    if (m.type === 'mouseError') mouseFailed(m.reason);
    if (m.type === 'screen_frame') onScreenFrame(m.data);
    if (m.type === 'screen_config') onScreenConfig(m.data);
    if (m.type === 'audio') onAudioFrame(m.data);
  },
);

// ---------- 遥控 ----------
// 遥控面板底部的提示：功能受限时常驻
let remoteWarn = null;
// msg：[标题, 说明, 是否显示“重试 / 用标准模式”]
function showToast(msg) {
  $('#rtoast').hidden = !msg;
  if (!msg) return;
  $('#rtoastTitle').textContent = msg[0];
  $('#rtoastNote').textContent = msg[1];
  $('#rtoastActions').hidden = !msg[2];
}
$('#remoteRetry').onclick = () => api('/api/remote/retry', { method: 'POST' });
$('#remoteStandard').onclick = () => api('/api/remote/standard', { method: 'POST' });

// 按键没有生效时短暂提示 4 秒，之后恢复常驻的提示（如果有）
let flashTimer = null;
function flash(msg) {
  clearTimeout(flashTimer);
  showToast(msg);
  flashTimer = setTimeout(() => { flashTimer = null; showToast(remoteWarn); }, 4000);
}
function keyFailed(reason) {
  // 增强模式没连上时已有常驻提示，不再重复
  if (tv?.remote.mode !== 'STANDARD' && tv?.remote.error) return;
  flash(tv?.remote.mode === 'STANDARD'
    ? [t('std_unavailable'), t('std_unavailable_note', reason)]
    : [t('key_no_effect'), reason]);
}
function mouseFailed(reason) {
  if (tv?.remote.mode !== 'STANDARD' && tv?.remote.error) return;
  flash(tv?.remote.mode === 'STANDARD'
    ? [t('std_unavailable'), t('std_unavailable_note', reason)]
    : [t('touch_no_effect'), reason]);
}

// 按键依次发送，保证不乱序、不丢键；只有长按连发时，前一个还没发完就跳过这一次，松手后不会继续移动
let keyChain = Promise.resolve();
let backlog = 0;
function key(k, repeat = false) {
  if (repeat && backlog) return;
  backlog++;
  return keyChain = keyChain.then(async () => {
    const r = await (await api(`/api/key?key=${k}`, { method: 'POST' })).json();
    if (!r.ok) keyFailed(r.result);
  }).catch(() => {}).then(() => backlog--);
}

// 电源：误按了没法从网页开机，所以按一次先提示，3 秒内再按才待机
let powerArmed = 0;
$('#power').onclick = () => {
  if (Date.now() - powerArmed > 3000) {
    powerArmed = Date.now();
    $('#power').classList.add('arm');
    flash([t('power_again'), t('power_note')]);
    setTimeout(() => { if (Date.now() - powerArmed >= 3000) { powerArmed = 0; $('#power').classList.remove('arm'); } }, 3000);
    return;
  }
  powerArmed = 0;
  $('#power').classList.remove('arm');
  key('POWER');
};

// 方向键、音量支持按住连发：400 ms 后每 120 ms 一次
const holdable = new Set(['UP', 'DOWN', 'LEFT', 'RIGHT', 'VOL_UP', 'VOL_DOWN']);
for (const b of $$('[data-key]')) {
  const k = b.dataset.key;
  if (!holdable.has(k)) { b.onclick = () => key(k); continue; }
  let delay, repeat;
  const stop = () => { clearTimeout(delay); clearInterval(repeat); };
  b.addEventListener('pointerdown', e => {
    e.preventDefault();
    key(k);
    delay = setTimeout(() => repeat = setInterval(() => key(k, true), 120), 400);
  });
  for (const ev of ['pointerup', 'pointerleave', 'pointercancel']) b.addEventListener(ev, stop);
  // 键盘聚焦到按钮后按回车（无 pointer 事件）
  b.addEventListener('click', e => { if (e.detail === 0) key(k); });
}
$('#toInput').onclick = () => go('input');

// ---------- 触控板（虚拟鼠标） ----------
function setRmode(m) {
  if (rmode === m) return;
  rmode = m;
  $('#p-remote').classList.toggle('touch', m === 'touch');
  $('#pad').hidden = m === 'touch';
  tpad.hidden = m !== 'touch';
  for (const b of $$('[data-rmode]')) b.setAttribute('aria-selected', b.dataset.rmode === m);
  ws.send({ type: 'mouse', op: m === 'touch' ? 'open' : 'close' });
}
$$('[data-rmode]').forEach(b => b.onclick = () => setRmode(b.dataset.rmode));
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'hidden' && rmode === 'touch') ws.send({ type: 'mouse', op: 'close' });
});

// 封锁浏览器长按复制/选择菜单与图片拖拽
for (const ev of ['contextmenu', 'selectstart', 'dragstart']) {
  tpad.addEventListener(ev, e => e.preventDefault());
}

let pendX = 0, pendY = 0, pendScroll = 0, rafId = 0;
function flushMouse() {
  rafId = 0;
  const dx = Math.trunc(pendX), dy = Math.trunc(pendY);
  if (dx || dy) {
    pendX -= dx; pendY -= dy;
    ws.send({ type: 'mouse', op: 'move', dx, dy });
  }
  if (pendScroll) {
    const s = pendScroll; pendScroll = 0;
    ws.send({ type: 'mouse', op: 'scroll', dy: s });
  }
}
function queueMove(dx, dy) {
  pendX += dx; pendY += dy;
  if (!rafId) rafId = requestAnimationFrame(flushMouse);
}
function queueScroll(step) {
  pendScroll += step;
  if (!rafId) rafId = requestAnimationFrame(flushMouse);
}
function setSpot(cx, cy) {
  const r = tpad.getBoundingClientRect();
  tpad.style.setProperty('--tx', `${cx - r.left}px`);
  tpad.style.setProperty('--ty', `${cy - r.top}px`);
}

let tState = null;
tpad.addEventListener('touchstart', e => {
  e.preventDefault();
  tpad.classList.add('active');
  if (e.touches.length === 1 && !tState) {
    const p = e.touches[0];
    setSpot(p.clientX, p.clientY);
    const now = performance.now();
    tState = {
      id: p.identifier, startX: p.clientX, startY: p.clientY, lastX: p.clientX, lastY: p.clientY,
      startT: now, lastT: now, moved: false, multi: false, holding: false, scrollAcc: 0,
      holdTimer: setTimeout(() => {
        if (!tState || tState.moved || tState.multi) return;
        tState.holding = true;
        tpad.classList.add('holding');
        navigator.vibrate?.(12);
        ws.send({ type: 'mouse', op: 'down' });
      }, 350),
    };
  } else if (e.touches.length >= 2) {
    clearTimeout(tState?.holdTimer);
    if (tState?.holding) { ws.send({ type: 'mouse', op: 'up' }); tpad.classList.remove('holding'); }
    const avgY = (e.touches[0].clientY + e.touches[1].clientY) / 2;
    tState = { ...(tState ?? {}), multi: true, moved: true, holding: false, lastAvgY: avgY, scrollAcc: 0, holdTimer: 0 };
  }
}, { passive: false });

tpad.addEventListener('touchmove', e => {
  e.preventDefault();
  if (!tState) return;
  if (e.touches.length >= 2 || tState.multi) {
    if (e.touches.length >= 2) {
      const avgY = (e.touches[0].clientY + e.touches[1].clientY) / 2;
      tState.scrollAcc += avgY - (tState.lastAvgY ?? avgY);
      tState.lastAvgY = avgY;
      const steps = Math.trunc(tState.scrollAcc / 26);
      if (steps) { tState.scrollAcc -= steps * 26; queueScroll(steps); }
    }
    return;
  }
  const p = [...e.touches].find(x => x.identifier === tState.id) ?? e.touches[0];
  setSpot(p.clientX, p.clientY);
  const rawDx = p.clientX - tState.lastX, rawDy = p.clientY - tState.lastY;
  const now = performance.now(), dt = Math.max(8, now - tState.lastT);
  tState.lastX = p.clientX; tState.lastY = p.clientY; tState.lastT = now;
  if (!tState.moved && Math.hypot(p.clientX - tState.startX, p.clientY - tState.startY) >= 7) {
    tState.moved = true;
    clearTimeout(tState.holdTimer);
  }
  if (tState.moved || tState.holding) {
    const gain = Math.min(4.2, 1.35 + (Math.hypot(rawDx, rawDy) / dt) * 1.55);
    queueMove(rawDx * gain, rawDy * gain);
  }
}, { passive: false });

for (const ev of ['touchend', 'touchcancel']) {
  tpad.addEventListener(ev, e => {
    e.preventDefault();
    if (e.touches.length > 0) return;
    tpad.classList.remove('active', 'holding');
    if (!tState) return;
    const st = tState; tState = null;
    clearTimeout(st.holdTimer);
    if (rafId) { cancelAnimationFrame(rafId); flushMouse(); }
    if (ev === 'touchcancel') {
      if (st.holding) ws.send({ type: 'mouse', op: 'up' });
      return;
    }
    if (st.holding) ws.send({ type: 'mouse', op: 'up' });
    else if (!st.multi && !st.moved && performance.now() - st.startT < 350) ws.send({ type: 'mouse', op: 'click' });
  }, { passive: false });
}

// 电脑版鼠标在触控板内操作：移动指针、左键点击与拖拽、滚轮、右键返回
let lastMouse = null, mouseDown = null, wheelAcc = 0;
tpad.addEventListener('pointermove', e => {
  if (e.pointerType !== 'mouse') return;
  setSpot(e.clientX, e.clientY);
  tpad.classList.add('active');
  const dx = e.movementX || (lastMouse ? e.clientX - lastMouse.x : 0);
  const dy = e.movementY || (lastMouse ? e.clientY - lastMouse.y : 0);
  lastMouse = { x: e.clientX, y: e.clientY };
  if (mouseDown && !mouseDown.dragged && Math.hypot(e.clientX - mouseDown.x, e.clientY - mouseDown.y) >= 5) {
    mouseDown.dragged = true;
    tpad.classList.add('holding');
    ws.send({ type: 'mouse', op: 'down' });
  }
  if (dx || dy) queueMove(dx * 1.8, dy * 1.8);
});
tpad.addEventListener('pointerleave', e => {
  if (e.pointerType !== 'mouse') return;
  lastMouse = null;
  tpad.classList.remove('active', 'holding');
  if (mouseDown?.dragged) ws.send({ type: 'mouse', op: 'up' });
  mouseDown = null;
});
tpad.addEventListener('pointerdown', e => {
  if (e.pointerType !== 'mouse') return;
  e.preventDefault();
  lastMouse = { x: e.clientX, y: e.clientY };
  if (e.button === 2) { key('BACK'); return; }
  if (e.button === 0) mouseDown = { x: e.clientX, y: e.clientY, dragged: false };
});
tpad.addEventListener('pointerup', e => {
  if (e.pointerType !== 'mouse' || e.button !== 0 || !mouseDown) return;
  if (rafId) { cancelAnimationFrame(rafId); flushMouse(); }
  if (mouseDown.dragged) { tpad.classList.remove('holding'); ws.send({ type: 'mouse', op: 'up' }); }
  else ws.send({ type: 'mouse', op: 'click' });
  mouseDown = null;
});
tpad.addEventListener('wheel', e => {
  e.preventDefault();
  wheelAcc += e.deltaY;
  const steps = Math.trunc(wheelAcc / 40);
  if (steps) { wheelAcc -= steps * 40; queueScroll(-steps); }
}, { passive: false });

// 电脑版：在遥控页直接用键盘控制电视；光标在输入框里时不触发
const KEYMAP = { ArrowUp: 'UP', ArrowDown: 'DOWN', ArrowLeft: 'LEFT', ArrowRight: 'RIGHT', Enter: 'OK', Escape: 'BACK', ' ': 'OK' };
document.addEventListener('keydown', e => {
  if (page !== 'remote' || !isDesk() || e.target.closest('input, textarea') || e.metaKey || e.ctrlKey || e.altKey) return;
  const k = KEYMAP[e.key];
  if (!k) return;
  e.preventDefault();
  // 按住键盘方向键时浏览器会自动重复 keydown，按长按连发处理
  key(k, e.repeat);
  const b = $(`.pad [data-key=${k}], .rk[data-key=${k}]`);
  b.classList.add('pressed');
  setTimeout(() => b.classList.remove('pressed'), 120);
});

// ---------- 截屏 ----------
let shotUrl = null;
let lastShot = 0;
async function shoot() {
  // 连续截屏间隔不短于 1 秒，防止误连点
  if (Date.now() - lastShot < 1000) return;
  lastShot = Date.now();
  for (const s of [$('#bigshot'), $('#sheetShot')]) s.classList.add('busy');
  try {
    const r = await api('/api/screenshot');
    if (!r.ok) throw new Error(await r.text());
    if (shotUrl) URL.revokeObjectURL(shotUrl);
    shotUrl = URL.createObjectURL(await r.blob());
    const time = new Date().toLocaleTimeString(LANG, { hour12: false });
    $('#bigshot').innerHTML = `<img src="${shotUrl}" alt="${t('tv_screen')}"><span class="tm num">${time}<span class="desk-only"> · ${t('tap_refresh')}</span></span>`;
    $('#sheetShot').innerHTML = `<img src="${shotUrl}" alt="${t('tv_screen')}">`;
    $('#sheetShot').href = shotUrl;
    $('#sheetTime').textContent = time;
    $('#save').href = shotUrl;
    $('#save').download = `${t('shot_file')}-${time.replace(/:/g, '')}.jpg`;
  } catch (e) {
    const msg = t('shot_failed', e instanceof TypeError ? t('disconnected') : e.message);
    const big = document.createElement('span');
    big.append(msg, document.createElement('br'), t('tap_retry'));
    $('#bigshot').replaceChildren(big);
    const small = document.createElement('span');
    small.textContent = msg;
    $('#sheetShot').replaceChildren(small);
  } finally {
    for (const s of [$('#bigshot'), $('#sheetShot')]) s.classList.remove('busy');
  }
}
$('#bigshot').onclick = () => shotOk() && shoot();
function sheet(open) { $('#sheet').hidden = $('#mask').hidden = !open; }
// 手机版：看大图、存储
$('#viewShot').onclick = () => { if (shotUrl) sheet(true); else if (shotOk()) { sheet(true); shoot(); } };
$('#again').onclick = shoot;
$('#mask').onclick = () => sheet(false);
$('.grab').onclick = () => sheet(false);

// ---------- 输入 ----------
// 输入框里的文字实时显示在电视输入框里（还没上屏，可以继续改）；“发送”才真正上屏
const ta = $('#text');
const hint = $('#inputHint');
let textChain = Promise.resolve();
const queueText = fn => textChain = textChain.then(fn).catch(e => hint.textContent = e instanceof TypeError ? t('disconnected') : e.message);

async function text(value, composing) {
  const r = await api(`/api/text?composing=${composing ? 1 : 0}`, { method: 'POST', body: value });
  if (!r.ok) throw new Error(await r.text());
  // 失败时显示原因；“还没有打开输入框”上方的状态行已经写了
  const { ok, result } = await r.json();
  hint.textContent = ok || !tv.input.active ? '' : result;
}

// 电视输入框的状态（TvState.input）
let lastSession = null;
let wasActive = false;
function renderInput() {
  const i = tv.input;
  const tag = $('#tvInput');
  tag.className = 'tag' + (i.active ? ' ok' : '');
  tag.querySelector('span').textContent = !i.active ? t('no_input') : i.password ? t('input_password') : t('input_waiting');
  tag.querySelector('small').textContent = i.active ? i.action : '';
  // 电视输入框里现在的文字：手机框空着时按“退格”删的就是这些
  $('#tvText').hidden = !i.active || i.password || !i.text;
  $('#tvText').textContent = t('tv_text', i.text);
  ta.classList.toggle('password', i.active && i.password);
  // 输入框结束、换了一个，或者电视键盘接着打字：手机上还没发送的字电视那边已经确认下来了，
  // 手机框要清空，否则下次同步会重复一遍
  if (lastSession !== null && i.session !== lastSession) ta.value = '';
  lastSession = i.session;
  // 电视上点开输入框时自动切到“输入”
  if (i.active && !wasActive && page !== 'input') go('input');
  wasActive = i.active;
}

// 打字很快时只同步最新内容，不逐字排队
let syncQueued = false;
function sync() {
  if (syncQueued) return;
  syncQueued = true;
  queueText(() => { syncQueued = false; return text(ta.value, true); });
}
// 拼音输入过程中不同步，电视上只出现最终的汉字
let composing = false;
ta.addEventListener('compositionstart', () => composing = true);
ta.addEventListener('compositionend', () => { composing = false; sync(); });
ta.addEventListener('input', () => { if (!composing) sync(); });

const RECENT = 'bbcast-recent';
let recent = JSON.parse(localStorage.getItem(RECENT) ?? '[]');
function renderRecent() {
  const box = $('#recent');
  box.replaceChildren(...recent.map(t => {
    const b = document.createElement('button');
    b.textContent = t;
    b.onclick = () => { ta.value = t; sync(); };
    return b;
  }));
  $('#recentTitle').hidden = !recent.length;
}
renderRecent();
$('#clearRecent').onclick = () => { recent = []; localStorage.removeItem(RECENT); renderRecent(); };

function commit() {
  const value = ta.value;
  ta.value = '';
  if (!value) return;
  queueText(() => text(value, false));
  // 密码框的内容不保存
  if (tv.input.password) return;
  recent = [value, ...recent.filter(t => t !== value)].slice(0, 3);
  localStorage.setItem(RECENT, JSON.stringify(recent));
  renderRecent();
}
$('#send').onclick = commit;
$('#tEnter').onclick = () => { commit(); queueText(() => key('ENTER')); };
// 手机框里还有字时删手机框里的；空了再删电视输入框里已经上屏的
$('#tBack').onclick = () => {
  if (ta.value) { ta.value = [...ta.value].slice(0, -1).join(''); sync(); } else queueText(() => key('DEL'));
};
// 清空电视输入框里的全部文字（包括电视键盘打的），手机框也一起清空
$('#tClear').onclick = () => {
  ta.value = '';
  queueText(async () => {
    const r = await api('/api/text/clear', { method: 'POST' });
    const { ok, result } = await r.json();
    hint.textContent = ok || !tv.input.active ? '' : result;
  });
};
$('#tPaste').onclick = async () => {
  // 剪贴板接口只在 https 或 localhost 下可用，局域网 http 地址读不到
  if (!navigator.clipboard?.readText) {
    hint.textContent = t('clipboard_unavailable');
    ta.focus();
    return;
  }
  try { ta.value += await navigator.clipboard.readText(); sync(); } catch { hint.textContent = t('clipboard_denied'); }
};
// 电脑版：回车发送，Shift+回车换行
ta.addEventListener('keydown', e => {
  if (isDesk() && e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); commit(); }
});

// ---------- 上传 ----------
// 列表就是电视上的推送记录（所有页面看到的一样）；本页正在传的文件叠加实时进度和“取消”。
// 一次选的多个文件先整批请电视确认（设计稿“接收 3 个安装包？”），确认后一个个上传
const fileInput = $('#file');
$('#drop').onclick = () => fileInput.click();
fileInput.onchange = () => { addFiles([...fileInput.files]); fileInput.value = ''; };

const pushHint = $('#pushHint');
const rejected = []; // 不是 APK 的文件，只在本页显示
const queue = []; // 已确认、等待上传：{ id, file }
const mine = new Set(); // 本页确认过的记录，可以取消
const progress = {}; // 记录 id → 本页上传进度
let current = null; // 正在上传：{ id, xhr }

// 与电视端 Ui.mb 一致：不到 1 MB 的显示 KB
const mb = n => n < 1048576 ? Math.ceil(n / 1024) + ' KB' : (n / 1048576).toFixed(1) + ' MB';
// 与电视端 Ui.day 一致：今天“21:02”，昨天“昨天”，更早“11-17”
function day(time) {
  const d = new Date(time), now = new Date();
  const pad = n => String(n).padStart(2, '0');
  const days = (new Date(now.toDateString()) - new Date(d.toDateString())) / 86400000;
  return days === 0 ? `${pad(d.getHours())}:${pad(d.getMinutes())}` : days === 1 ? t('yesterday') : `${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}
// 与电视端 Ui.appColors 一致
const color = name => [...name].reduce((h, c) => h + c.charCodeAt(0), 0) % 6;

async function addFiles(files) {
  pushHint.textContent = '';
  const apks = files.filter(f => /\.apk$/i.test(f.name));
  for (const f of files) if (!apks.includes(f)) rejected.unshift(f.name);
  renderPushes();
  if (!apks.length) return;
  const r = await api('/api/push', { method: 'POST', body: JSON.stringify({ files: apks.map(f => ({ name: f.name, size: f.size })) }) });
  const body = await r.json();
  // 电视拒绝时记录里会写“电视已拒绝”；弹不出确认、空间不足等没有记录，在这里说明
  if (!r.ok) { pushHint.textContent = body.reason; return; }
  body.ids.forEach((id, i) => { mine.add(id); queue.push({ id, file: apks[i] }); });
  next();
}

function next() {
  if (current || !queue.length) return;
  const { id, file } = queue.shift();
  const xhr = new XMLHttpRequest();
  current = { id, xhr };
  progress[id] = 0;
  const done = () => { delete progress[id]; current = null; renderPushes(); next(); };
  xhr.open('POST', `/api/push/${id}?` + tokenQuery());
  xhr.upload.onprogress = e => { progress[id] = Math.floor(e.loaded / e.total * 100); renderPushes(); };
  xhr.onload = () => { if (xhr.status === 401) location.reload(); done(); };
  xhr.onerror = xhr.onabort = done;
  xhr.send(file);
}

function cancel(id) {
  api(`/api/push/${id}/cancel`, { method: 'POST' });
  const i = queue.findIndex(q => q.id === id);
  if (i >= 0) queue.splice(i, 1);
  if (current?.id === id) current.xhr.abort();
}

// 打开已安装的应用 / 把被关掉的安装确认页再弹出来，都在电视上发生
async function pushAction(id, action) {
  const r = await api(`/api/push/${id}/${action}`, { method: 'POST' });
  pushHint.textContent = (await r.json()).result;
}

// 删除单条推送记录
function deletePush(id) {
  api(`/api/push/${id}/delete`, { method: 'POST' });
}

// 重新推送：用已保存的 artifact 再发一次
async function retryPush(id) {
  const r = await api(`/api/push/${id}/retry`, { method: 'POST' });
  if (r.ok) pushHint.textContent = t('re_push');
}

// 清除推送记录：电视上只清已结束的，本页被拒绝的非 APK 一起清掉
$('#clearPushes').onclick = () => {
  rejected.length = 0;
  api('/api/pushes/clear', { method: 'POST' });
  renderPushes();
};

function pushStatusLabel(status) {
  const map = {
    PENDING: 'push_pending', CONFIRMING: 'push_pending', QUEUED: 'push_queued',
    UPLOADED: 'push_uploaded', UPLOADING: 'push_uploading',
    DOWNLOADING: 'push_downloading', DOWNLOADED: 'push_downloaded',
    INSTALLING: 'push_installing', INSTALLED: 'push_installed',
    FAILED: 'push_failed', CANCELED: 'push_canceled',
  };
  return t(map[status] || 'push_pending');
}

function renderPushes() {
  const rows = rejected.map(name => ({ name, cls: 'bad', small: t('not_apk_small', name), status: t('not_apk'), size: '', end: 'xc' }));
  for (const p of tv?.pushes ?? []) {
    const pct = progress[p.id];
    const uploading = pct !== undefined;
    const ok = p.status === 'INSTALLED' && p.action === 'OPEN';
    const statusLabel = pushStatusLabel(p.status);
    // 推送结果：状态标签 + 失败原因
    const resultText = p.status === 'FAILED' && p.note ? `${statusLabel}：${p.note}` : statusLabel;
    const status = uploading ? t('uploading', pct) : ok ? day(p.time) : resultText;
    rows.push({
      ...p, pct, status, size: mb(p.size),
      small: ok ? `${mb(p.size)} · ${day(p.time)}` : resultText,
      cls: p.status === 'FAILED' ? 'bad' : ok ? 'ok' : '',
      end: p.status === 'FAILED' ? 'xc' : p.status === 'INSTALLED' && p.action !== 'NONE' ? 'checkc' : '',
      cancel: mine.has(p.id) && (p.status === 'QUEUED' || p.status === 'UPLOADING'),
      canRetry: !!p.artifactId && p.status !== 'PENDING' && p.status !== 'QUEUED' && p.status !== 'UPLOADING',
      canDelete: true,
    });
  }
  $('#pushHead').hidden = !rejected.length && !(tv?.pushes ?? []).length;
  $('#files').replaceChildren(...rows.map(r => {
    const el = document.createElement('div');
    el.className = 'row ' + r.cls;
    el.innerHTML = `<span class="ap2 c${color(r.name)}"></span><span style="min-width:0"><b></b>${r.pct !== undefined ? `<div class="pb"><i style="width:${r.pct}%"></i></div>` : ''}<small></small></span>
      <span class="size num"></span><span class="pct num"></span><span class="end">${r.end ? `<svg class="ic"><use href="#i-${r.end}"/></svg>` : ''}</span>`;
    el.querySelector('.ap2').textContent = [...r.name][0]?.toUpperCase() ?? '';
    el.querySelector('b').textContent = r.name;
    el.querySelector('small').textContent = r.small;
    el.querySelector('.size').textContent = r.size;
    el.querySelector('.pct').textContent = r.status;
    const end = el.querySelector('.end');
    if (r.cancel) end.append(button(t('cancel'), 'wbtn', () => cancel(r.id)));
    if (r.action === 'OPEN') end.append(button(t('open'), 'obtn', () => pushAction(r.id, 'open')));
    if (r.action === 'NO_LAUNCHER') end.append(button(t('open'), 'obtn', null));
    if (r.action === 'INSTALL') end.append(button(t('install'), 'obtn', () => pushAction(r.id, 'install')));
    if (r.canRetry) end.append(button(t('re_push'), 'wbtn', () => retryPush(r.id)));
    if (r.canDelete) end.append(button(t('delete_record'), 'wbtn', () => deletePush(r.id)));
    return el;
  }));
}

function button(text, cls, onclick) {
  const b = document.createElement('button');
  b.className = cls;
  b.textContent = text;
  b.disabled = !onclick;
  if (onclick) b.onclick = onclick;
  else b.title = t('no_launcher');
  return b;
}

// 电脑版：整个窗口都能拖入文件
let dragDepth = 0;
const hasFiles = e => e.dataTransfer?.types.includes('Files');
window.addEventListener('dragenter', e => { if (hasFiles(e)) { dragDepth++; $('#dropmask').hidden = false; } });
window.addEventListener('dragleave', e => { if (hasFiles(e) && --dragDepth === 0) $('#dropmask').hidden = true; });
window.addEventListener('dragover', e => { if (hasFiles(e)) e.preventDefault(); });
window.addEventListener('drop', e => {
  if (!hasFiles(e)) return;
  e.preventDefault();
  dragDepth = 0;
  $('#dropmask').hidden = true;
  go('upload');
  addFiles([...e.dataTransfer.files]);
});

go(startPage ?? 'live');

// ---------- 实时画面 ----------
// livePlaying / liveFps / liveFrames / liveTimer 已在文件前部（go() 之前）统一声明，避免 TDZ
const liveImg = $('#liveImg');
const liveCanvas = $('#liveCanvas');
const liveCtx = (liveCanvas && liveCanvas.getContext) ? liveCanvas.getContext('2d') : null;
const livePlaceholder = $('#livePlaceholder');
const liveBadge = $('#liveBadge');
const liveFpsTag = $('#liveFpsTag');
const liveInfo = $('#liveInfo');

// 视频：H.264 经 WebCodecs VideoDecoder 解码后画到 canvas
const hasWebCodecs = ('VideoDecoder' in window);
let vdec = null, vConfigured = false, vTs = 0;
let lastKFReq = 0;
function reqKeyframe() {
  const now = performance.now();
  if (now - lastKFReq < 500) return;
  lastKFReq = now;
  try { if (ws) ws.send({ type: 'screen', op: 'keyframe' }); } catch (_) {}
}

function initDecoder() {
  if (vdec || !hasWebCodecs) return;
  vdec = new VideoDecoder({
    output: (frame) => {
      try {
        if (liveCanvas) {
          if (liveCanvas.width !== frame.displayWidth || liveCanvas.height !== frame.displayHeight) {
            liveCanvas.width = frame.displayWidth;
            liveCanvas.height = frame.displayHeight;
          }
          liveCtx.drawImage(frame, 0, 0);
        }
        showLiveSurface();
      } finally { frame.close(); }
    },
    error: (e) => { console.error('VideoDecoder error', e); vConfigured = false; reqKeyframe(); try { vdec.reset(); } catch (_) {} },
  });
}

function setBadge(isLive) {
  if (!liveBadge) return;
  liveBadge.hidden = false;
  const txt = liveBadge.querySelector('span:last-child');
  if (isLive) { liveBadge.classList.remove('paused'); if (txt) txt.textContent = t('live_live') || '实时'; }
  else { liveBadge.classList.add('paused'); if (txt) txt.textContent = '离线'; }
}
function updateLiveBadge() {
  if (!deviceOnline) setBadge(false); // 客户端掉线 -> 徽标显示“离线”
}
// 直播画面鼠标/触摸 → 归一化坐标 → 透传到客户端远程操作（RustDesk 式穿透点击）
function canvasNorm(clientX, clientY) {
  if (!liveCanvas) return { x: 0, y: 0 };
  const rect = liveCanvas.getBoundingClientRect();
  const cw = liveCanvas.width || 1, ch = liveCanvas.height || 1;
  const scale = Math.min(rect.width / cw, rect.height / ch);
  const dispW = cw * scale, dispH = ch * scale;
  const offX = rect.left + (rect.width - dispW) / 2;
  const offY = rect.top + (rect.height - dispH) / 2;
  return {
    x: Math.min(1, Math.max(0, (clientX - offX) / dispW)),
    y: Math.min(1, Math.max(0, (clientY - offY) / dispH)),
  };
}
function sendTouch(obj) { try { ws && ws.send(Object.assign({ type: 'touch' }, obj)); } catch (_) {} }
function showRipple(clientX, clientY) {
  const area = $('#liveArea'); if (!area) return;
  const rect = area.getBoundingClientRect();
  const el = document.createElement('div');
  el.className = 'live-ripple';
  el.style.left = (clientX - rect.left) + 'px';
  el.style.top = (clientY - rect.top) + 'px';
  area.appendChild(el);
  setTimeout(() => { el.remove(); }, 430);
}
(function setupLiveTouch() {
  if (!liveCanvas) return;
  let ptr = null, longTimer = null;
  const cancelLong = () => { if (longTimer) { clearTimeout(longTimer); longTimer = null; } };
  liveCanvas.addEventListener('pointerdown', (e) => {
    if (!livePlaying) return;
    e.preventDefault();
    showRipple(e.clientX, e.clientY);
    const p = canvasNorm(e.clientX, e.clientY);
    ptr = { x0: p.x, y0: p.y, t0: performance.now(), moved: false, longFired: false };
    cancelLong();
    longTimer = setTimeout(() => { if (ptr && !ptr.moved) { ptr.longFired = true; sendTouch({ a: 'long', x: ptr.x0, y: ptr.y0 }); } }, 650);
    try { liveCanvas.setPointerCapture(e.pointerId); } catch (_) {}
  });
  liveCanvas.addEventListener('pointermove', (e) => {
    if (!ptr) return;
    const p = canvasNorm(e.clientX, e.clientY);
    if (Math.abs(p.x - ptr.x0) > 0.02 || Math.abs(p.y - ptr.y0) > 0.02) { ptr.moved = true; cancelLong(); }
  });
  const endHandler = (e) => {
    if (!ptr) return;
    cancelLong();
    const p = canvasNorm(e.clientX, e.clientY);
    const dt = performance.now() - ptr.t0;
    if (!ptr.longFired) {
      if (!ptr.moved && dt < 350) sendTouch({ a: 'tap', x: ptr.x0, y: ptr.y0 });
      else if (ptr.moved) sendTouch({ a: 'swipe', x: ptr.x0, y: ptr.y0, x2: p.x, y2: p.y, ms: Math.min(600, Math.max(80, dt)) });
    }
    ptr = null;
  };
  liveCanvas.addEventListener('pointerup', endHandler);
  liveCanvas.addEventListener('pointercancel', () => { cancelLong(); ptr = null; });
  liveCanvas.addEventListener('wheel', (e) => {
    if (!livePlaying) return;
    e.preventDefault();
    const p = canvasNorm(e.clientX, e.clientY);
    sendTouch({ a: 'scroll', x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });
  if (livePlaceholder) livePlaceholder.onclick = () => { if (!livePlaying) liveStart(); };
})();

// ---------- 音频：内置声音 / 麦克风（服务端页面控制，WebAudio 播放）----------
let audioOn = false, audioCtx = null, audioNextTime = 0;
function ensureAudioCtx() {
  if (!audioCtx) { const AC = window.AudioContext || window.webkitAudioContext; if (AC) audioCtx = new AC(); }
  if (audioCtx && audioCtx.state === 'suspended') audioCtx.resume();
  return audioCtx;
}
function onAudioFrame(data) {
  if (!data || !data.pcm) return;
  const ctx = ensureAudioCtx(); if (!ctx) return;
  let bytes;
  try { const bin = atob(data.pcm); bytes = new Uint8Array(bin.length); for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i); } catch (_) { return; }
  const pcm = new Int16Array(bytes.buffer, 0, Math.floor(bytes.length / 2));
  const sr = data.sr || 44100;
  const buf = ctx.createBuffer(1, pcm.length, sr);
  const ch = buf.getChannelData(0);
  for (let i = 0; i < pcm.length; i++) ch[i] = pcm[i] / 32768;
  const src = ctx.createBufferSource(); src.buffer = buf; src.connect(ctx.destination);
  const now = ctx.currentTime;
  if (audioNextTime < now + 0.12) audioNextTime = now + 0.12;
  try { src.start(audioNextTime); } catch (_) {}
  audioNextTime += buf.duration;
}
function audioSend(op) { try { if (ws) ws.send({ type: 'audio', op: op, source: (($('#audioSrc') || {}).value) || 'mic' }); } catch (_) {} }
(function setupAudioUI() {
  const btn = $('#audioBtn'), src = $('#audioSrc');
  if (btn) btn.onclick = () => {
    audioOn = !audioOn;
    if (audioOn) { ensureAudioCtx(); audioSend('start'); } else audioSend('stop');
    btn.textContent = audioOn ? '🔊 音频：开' : '🔊 音频：关';
    btn.classList.toggle('on', audioOn);
  };
  if (src) src.onchange = () => { if (audioOn) { audioSend('stop'); setTimeout(() => audioSend('start'), 250); } };
})();

function showLiveSurface() {
  if (liveCanvas) liveCanvas.hidden = false;
  liveImg.hidden = true;
  livePlaceholder.hidden = true;
  setBadge(true);
  liveFpsTag.hidden = false;
  liveFpsTag.textContent = liveFps + ' fps';
}

function onScreenConfig(cfg) {
  if (!cfg || !cfg.codec) return;
  if (!hasWebCodecs) { console.warn('浏览器不支持 WebCodecs，无法播放 H.264 视频'); return; }
  initDecoder();
  try {
    vdec.configure({ codec: cfg.codec, optimizeForLatency: true }); // Annex-B 模式（无 description）
    vConfigured = true;
  } catch (e) {
    console.error('VideoDecoder.configure 失败', e, cfg.codec);
    vConfigured = false;
  }
}

function onScreenFrame(data) {
  if (!livePlaying || !data) return;
  liveFrames++;
  // 视频帧（H.264）
  if (data.h264) {
    if (!hasWebCodecs || !vConfigured || !vdec) return; // 等配置到达
    const bin = atob(data.h264);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    try {
      vdec.decode(new EncodedVideoChunk({ type: data.key ? 'key' : 'delta', timestamp: (vTs += 1000), data: bytes }));
    } catch (e) { console.error('decode 失败', e); reqKeyframe(); }
    if (liveFrames % 20 === 0) liveInfo.textContent = t('live_frames', liveFrames);
    return;
  }
  // 兼容旧的 JPEG 逐帧（浏览器不支持 WebCodecs 时的回退）
  if (data.jpegBase64) {
    liveImg.src = 'data:image/jpeg;base64,' + data.jpegBase64;
    liveImg.hidden = false;
    if (liveCanvas) liveCanvas.hidden = true;
    livePlaceholder.hidden = true;
    liveBadge.hidden = false;
    liveBadge.classList.remove('paused');
    liveFpsTag.hidden = false;
    liveFpsTag.textContent = liveFps + ' fps';
    if (liveFrames % 10 === 0) liveInfo.textContent = t('live_frames', liveFrames);
  }
}

function updateLiveToggle(on) {
  const btn = $('#livePlay'); if (!btn) return;
  const use = btn.querySelector('use'); if (use) use.setAttribute('href', on ? '#i-xc' : '#i-remote');
  const lbl = $('#livePlayLabel'); if (lbl) lbl.textContent = on ? '停止实时画面' : '开启实时画面';
  btn.classList.toggle('on', !!on);
}
function liveStart() {
  if (!ws || !currentDeviceId) return;
  livePlaying = true;
  liveFrames = 0;
  vConfigured = false;
  try { if (vdec) vdec.reset(); } catch (_) {}
  liveBadge.hidden = false;
  liveBadge.classList.remove('paused');
  liveFpsTag.hidden = false;
  liveFpsTag.textContent = liveFps + ' fps';
  livePlaceholder.querySelector('span').textContent = t('live_loading');
  ws.send({ type: 'screen', op: 'start', fps: liveFps });
  window.__liveHint && clearTimeout(window.__liveHint);
  window.__liveHint = setTimeout(function () {
    if (livePlaying && liveFrames === 0) {
      liveInfo.textContent = '未收到画面：请先在设备上点“开启屏幕共享”完成授权';
    }
  }, 8000);
  updateLiveToggle(true);
}

function liveStop() {
  if (!ws) return;
  window.__liveHint && clearTimeout(window.__liveHint);
  livePlaying = false;
  ws.send({ type: 'screen', op: 'stop' });
  liveBadge.classList.add('paused');
  updateLiveToggle(false);
  liveInfo.textContent = t('live_stopped', liveFrames);
}

$('#livePlay').onclick = () => {
  if (livePlaying) liveStop();
  else liveStart();
};

// FPS 选择
$('#fpsSel').querySelectorAll('button').forEach(b => {
  b.onclick = () => {
    liveFps = parseInt(b.dataset.fps);
    for (const x of $('#fpsSel').querySelectorAll('button')) {
      x.setAttribute('aria-selected', x === b);
    }
    liveFpsTag.textContent = liveFps + ' fps';
    if (livePlaying) { liveStop(); setTimeout(liveStart, 200); }
  };
});

// 直播画面底部三个虚拟导航键（返回/主页/最近任务）→ 发送按键
for (const b of $('#liveNavbar').querySelectorAll('[data-key]')) {
  b.onclick = () => key(b.dataset.key);
}

// 页面不可见时停止实时画面（省电）
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'hidden' && livePlaying) {
    ws?.send({ type: 'screen', op: 'stop' });
  } else if (document.visibilityState === 'visible' && livePlaying && page === 'live') {
    ws?.send({ type: 'screen', op: 'start', fps: liveFps });
  }
});
