// 定位管理：地图（OSM/高德/百度）+ 服务端轨迹记录 + 地图源设置模态框
import { $, esc, fmtDateTime, modalCloseButton } from '../core/dom.js';
import { api } from '../core/auth.js';
import { currentDeviceId, onDevicesChange, devState, deviceOnline } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';
import { friendlyError, permGranted } from '../core/remote.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';
import { onWake } from './ws.js';


const storeGet = k => { try { return localStorage.getItem(k) || ''; } catch (_) { return ''; } };
const storeSet = (k, v) => { try { localStorage.setItem(k, v); } catch (_) {} };
const storeDel = k => { try { localStorage.removeItem(k); } catch (_) {} };
let provider = storeGet('bbcast-map-provider') || 'osm';
// 高德/百度的 AK 存服务端数据库（/api/settings）；localStorage 只作离线缓存。
let keyByProvider = {
  amap: storeGet('bbcast-map-key-amap'),
  baidu: storeGet('bbcast-map-key-baidu'),
};
// 高德安全密钥（securityJsCode）：2021-12-02 后申请的 Web 端 Key 必须
// 与安全密钥一起用，否则 JSAPI 鉴权失败、地图空白。只存服务端设置，
// 不进 localStorage；加载 SDK 前写入 window._AMapSecurityConfig。
let amapSecurityCode = '';
// Web 服务 Key（轨迹逆地理）：与上面 Web端(JS API) Key 是两把不同的 Key，
// 服务端拿它查起终点地名；只存服务端设置，不进 localStorage。
let webKeyByProvider = { amap: '', baidu: '' };
// 地图设置未拉完前不加载高德/百度 SDK：先用 localStorage 旧 Key 抢先
// 加载、设置回来再换 Key/安全密钥重注入，两份脚本执行顺序不定，
// 后执行的旧脚本会重置 AMap 命名空间、孤儿化刚建好的地图。
let mapSettingsReady = false;
let currentLoc = null;
let tracks = [];
let trackQuery = '';
const trackSelected = new Set();
const trackRows = () => {
  let rows = trackQuery ? tracks.filter(x => (x.name||'').toLowerCase().includes(trackQuery)) : tracks;
  return rows.slice(0, parseInt(($('#trackLimit')||{}).value || '50', 10));
};
function syncTrackBatch() { const rows = trackRows().filter(x=>x.status!=='RECORDING'); syncSelectAll($('#trackSelectAll'), rows.length, rows.filter(x=>trackSelected.has(x.id)).length); syncBatchBtn($('#trackBatchDel'), trackSelected.size); }
let activeTrackId = '';
let viewedTrackId = '';
let trackPoints = new Map();
let follow = false;
let pendingLocate = false;
// 打开定位页时：若定位未关闭，首个位置（新鲜缓存或实时帧）按默认缩放居中；用户先手动操作地图则取消
let initialFocusPending = true;
let userAdjustedMap = false;
let locating = false;
let locMsgSeq = null; // 定位页共享消息序号基线：首次同步只建基线不误报历史
let buildToken = 0;
let pollTimer = null;
let locateTimer = null;

let lmap = null, lmarker = null, lacc = null, ltrack = null, ltrackStart = null, ltrackEnd = null;
let ltile = null;
// 免 Key 地图瓦片回退：OSM 官方瓦片（tile.openstreetmap.org）在国内
// 网络常被墙/超时，iOS 14 上表现为整图灰底无瓦片。瓦片连续失败时
// 自动切高德免 Key 瓦片（autonavi，GCJ-02 坐标，标记/轨迹同步转换），
// 并记住选择，下次直接用回退源不再干等超时。
let osmGcj = storeGet('bbcast-osm-tile-fallback') === '1';
let amap = null, amapMarker = null, amapAcc = null, amapLine = null, amapStart = null, amapEnd = null;
let bmap = null, bmapMarker = null, bmapAcc = null, bmapLine = null, bmapStart = null, bmapEnd = null;

const needDevice = () => !currentDeviceId();
// 无设备 / 设备离线：与通讯录页同款文案（err_no_device / err_device_offline）。
const deviceNotice = () => {
  const dev = devState.list.find(d => d.id === devState.currentId);
  if (!currentDeviceId() || (devState.loaded && !dev)) return t('err_no_device');
  if (dev && !dev.online) return t('err_device_offline');
  return '';
};
// 默认定位缩放：17 级时比例尺约 100 米（18 级约 50 米，太近）
const DEFAULT_ZOOM = 17;

export function initLocationFeature(deps) {
  onDevicesChange(() => { const n = deviceNotice(); if (n) setHint(n); else { if (locDeviceNoticeShown) setHint(''); refreshLocPermTip(); } syncLocButtons(); });
  bindUi();
  syncLocButton();
  syncLocButtons();
  buildMap();
  loadMapSettings();
  loadLocations();
  loadTracks();
  refreshLocPermTip();
  // 轨迹采样在服务端，这里只是刷新列表/当前查看的轨迹线。
  // 无条件 5 秒轮询（页面隐藏跳过）：别的浏览器开始/停止轨迹也要同步
  // activeTrackId 与开始/停止按钮，不能只在本地记录中才查。
  // 定位开关同理轮询权威 locating 兜底：另一端关定位后无定位帧，
  // location_share 广播丢失/WS 断线时靠轮询把按钮校准回“开始定位”。
  let trackPollBusy = false;
  const pollShare = async () => {
    if (trackPollBusy) return;
    trackPollBusy = true;
    try {
      const viewedBefore = viewedTrackId;
      const activeBefore = activeTrackId;
      const listEl = $('#trackList');
      const scrollTop = listEl ? listEl.scrollTop : 0;
      await Promise.all([loadTracks(), syncLocating()]);
      if (listEl) listEl.scrollTop = scrollTop; // 列表重渲染不跳回顶部
      // 查看的正是记录中轨迹时刷新轨迹线；另一端刚停掉这条轨迹也要补最后一段点；
      // loadTracks 刚自动打开的新轨迹已加载过点，不重复查。
      if (viewedBefore && (viewedBefore === activeTrackId || viewedBefore === activeBefore)) loadTrackPoints(viewedBefore, false);
    } finally { trackPollBusy = false; }
  };
  pollTimer = setInterval(() => { if (!document.hidden) pollShare(); }, 5000);
  // 标签页冻结回前台强制刷新共享状态（定位开关/轨迹），不等轮询周期；
  // Cookie 过期退出登录由 core/auth.js 的 onWake 统一处理。
  onWake(() => { pollShare(); });
  onLangChange(() => { renderTracks(); syncTrackButton(); syncLocButton(); const n = deviceNotice(); if (n) setHint(n); else if (locPermTipShown) setHint(t('loc_perm_tip')); });
  window.addEventListener('resize', () => resizeMap());
}

// 切换设备时清空上一台设备的标记/轨迹，再加载新设备的位置与轨迹。
export function resetLocationForDevice() {
  locPermState = null;
  currentLoc = null;
  follow = false;
  initialFocusPending = true;
  userAdjustedMap = false;
  locating = false;
  locMsgSeq = null;
  tracks = [];
  activeTrackId = '';
  viewedTrackId = '';
  trackPoints.clear();
  buildMap();
  renderTracks();
  syncTrackButton();
  syncLocButton();
  loadLocations();
  loadTracks();
}

function bindUi() {
  const settings = $('#mapSettingsBtn');
  if (settings) settings.onclick = openSettings;
  const stop = $('#locStop');
  if (stop) stop.onclick = toggleLocation;
  bindEnterSearch($('#trackSearch'), v => { trackQuery = v.toLowerCase(); renderTracks(); });
  const tLimit = $('#trackLimit');
  if (tLimit) ['input','change'].forEach(ev => tLimit.addEventListener(ev, loadTracks));
  const tAll = $('#trackSelectAll');
  if (tAll) tAll.onchange = e => { trackRows().filter(x=>x.status!=='RECORDING').forEach(x => e.target.checked ? trackSelected.add(x.id) : trackSelected.delete(x.id)); renderTracks(); };
  const tBatch = $('#trackBatchDel');
  if (tBatch) tBatch.onclick = async () => {
    const sel = tracks.filter(x => trackSelected.has(x.id) && x.status !== 'RECORDING');
    const r = await batchDelete(sel, async tr => {
      const rr = await api('/api/location/tracks/delete', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: tr.id }) });
      if (!rr.ok) throw new Error('HTTP ' + rr.status);
      if (viewedTrackId === tr.id) { viewedTrackId = ''; clearTrackLine(); }
    });
    if (!r) return;
    trackSelected.clear();
    await loadTracks();
    setHint(batchResultText(r));
  };
  const track = $('#trackBtn');
  if (track) track.onclick = toggleTrack;
  const locate = $('#mapLocateBtn');
  if (locate) locate.onclick = locateNow;
  const zin = $('#mapZoomIn');
  if (zin) zin.onclick = () => { userAdjustedMap = true; initialFocusPending = false; zoomMap(1); };
  const zout = $('#mapZoomOut');
  if (zout) zout.onclick = () => { userAdjustedMap = true; initialFocusPending = false; zoomMap(-1); };
  const mapEl = $('#map');
  if (mapEl) {
    const cancelInitial = () => { userAdjustedMap = true; initialFocusPending = false; };
    mapEl.addEventListener('wheel', cancelInitial, { passive: true });
    mapEl.addEventListener('pointerdown', cancelInitial);
    mapEl.addEventListener('touchstart', cancelInitial, { passive: true });
  }
}

const keyOf = p => (p === 'amap' || p === 'baidu') ? (keyByProvider[p] || '') : '';

// 与通讯录页同款：工具栏红色小字一条，只写 textContent 不变色。
let locPermTipShown = false;
let locDeviceNoticeShown = false;
function setHint(text) {
  const el = $('#locHint');
  if (!el) return;
  el.textContent = text || '';
  locPermTipShown = !!text && text === t('loc_perm_tip');
  locDeviceNoticeShown = !!text && (text === t('err_no_device') || text === t('err_device_offline'));
}

// 操作按钮禁用：无设备/离线/无定位权限（或权限状态未上报）时开启定位、开启轨迹、地图定位保持禁用；
// 已开启时停止按钮保留可用（轨迹在服务端记录，离线也要能停）。
let locPermState = null;
const locUsable = () => deviceOnline() && locPermState === true;
function syncLocButtons() {
  const loc = $('#locStop'); if (loc) loc.disabled = !locating && !locUsable();
  const track = $('#trackBtn'); if (track) track.disabled = !activeTrackId && !locUsable();
  const locate = $('#mapLocateBtn'); if (locate) locate.disabled = !locUsable();
}

// 无定位权限与通讯录页同款：进页面即在工具栏红色小字提示，不等点开始才报。
// 设备轮询会反复触发，用 in-flight 守卫；已授权后自动清掉提示。
let locPermCheckBusy = false;
async function refreshLocPermTip() {
  if (locPermCheckBusy || locating) return;
  locPermCheckBusy = true;
  try {
    const g = await permGranted('location');
    if (g !== null) locPermState = g;
    syncLocButtons();
    const cur = ($('#locHint') || {}).textContent || '';
    if (g === false && (!cur || cur === t('err_no_device') || cur === t('err_device_offline') || locPermTipShown)) setHint(t('loc_perm_tip'));
    else if (g === true && locPermTipShown) setHint('');
  } finally { locPermCheckBusy = false; }
}

async function loadMapSettings() {
  let st = {};
  let loaded = false;
  try {
    const r = await api('/api/settings');
    if (r.ok) { st = ((await r.json()).settings) || {}; loaded = true; }
  } catch (_) {
    // 离线时继续用本地缓存，但必须告诉用户当前看到的不一定是服务端最新设置。
    setHint(t('loc_settings_load_fail'));
  }
  // 服务端为准：新装服务端没保存过选择时默认免 Key 的 OSM，不能被浏览器里
  // 旧服务端留下的 localStorage（高德）顶掉；已保存的选择照常生效。
  if (loaded) provider = ['osm', 'amap', 'baidu'].includes(st['map.provider']) ? st['map.provider'] : 'osm';
  keyByProvider.amap = st['map.key.amap'] || '';
  keyByProvider.baidu = st['map.key.baidu'] || '';
  amapSecurityCode = st['map.security.amap'] || '';
  webKeyByProvider.amap = st['map.key.amap.webservice'] || '';
  webKeyByProvider.baidu = st['map.key.baidu.webservice'] || '';
  mapSettingsReady = true;
  // 服务端为准：数据库清空后同步清浏览器缓存，避免旧 Key 复活
  if (!keyByProvider.amap) storeDel('bbcast-map-key-amap');
  if (!keyByProvider.baidu) storeDel('bbcast-map-key-baidu');
  storeDel('bbcast-map-key');
  storeSet('bbcast-map-provider', provider);
  buildMap();
  if (!tryInitialFocus()) placeMarker(currentLoc);
  if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
}

async function saveMapSettings(items) {
  if (!items || !Object.keys(items).length) return;
  const r = await api('/api/settings', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ items }),
  });
  const j = await r.json().catch(() => ({}));
  if (!r.ok || j.ok === false) throw new Error(j.reason || ('HTTP ' + r.status));
}

async function openSettings() {
  await loadMapSettings(); // 打开前重拉，另一端刚改的不被 stale 快照顶回
  const snapProvider = provider;
  const snapKeys = { ...keyByProvider };
  const snapSecurity = amapSecurityCode;
  const snapWebKeys = { ...webKeyByProvider };
  if ($('#mapSettingsModal')) return;
  const mask = document.createElement('div');
  mask.className = 'bb-modal-mask';
  mask.id = 'mapSettingsModal';
  const box = document.createElement('div');
  box.className = 'bb-modal';
  box.setAttribute('role', 'dialog');
  box.setAttribute('aria-modal', 'true');

  const head = document.createElement('div');
  head.className = 'bb-modal-head d-flex align-items-center justify-content-between';
  const title = document.createElement('span');
  title.textContent = t('loc_settings_title');
  const close = () => mask.remove();
  const x = modalCloseButton(close);
  head.append(title, x);

  const body = document.createElement('div');
  body.className = 'bb-modal-body';
  const providerLabel = document.createElement('label');
  providerLabel.className = 'form-label small mb-0';
  providerLabel.textContent = t('loc_provider');
  const select = document.createElement('select');
  select.id = 'mapProvider';
  select.className = 'form-select form-select-sm';
  for (const [value, label] of [['osm', t('loc_osm')], ['amap', t('loc_amap')], ['baidu', t('loc_baidu')]]) {
    const opt = document.createElement('option');
    opt.value = value; opt.textContent = label;
    select.appendChild(opt);
  }
  select.value = provider;

  const keyLabel = document.createElement('label');
  keyLabel.className = 'form-label small mb-0';
  keyLabel.textContent = t('loc_key');
  const keyInput = document.createElement('input');
  keyInput.id = 'mapKey';
  keyInput.className = 'form-control form-control-sm';
  keyInput.type = 'text';
  keyInput.autocomplete = 'off';
  const keyTip = document.createElement('div');
  keyTip.className = 'small text-secondary';
  keyTip.textContent = t('loc_key_tip');
  // 高德安全密钥单独一项：与 Key 同在高德控制台该 Key 下查看，
  // 2021-12-02 后申请的 Key 不填安全密钥地图加载不出来。
  const securityLabel = document.createElement('label');
  securityLabel.className = 'form-label small mb-0';
  securityLabel.textContent = t('loc_amap_security');
  const securityInput = document.createElement('input');
  securityInput.id = 'mapAmapSecurity';
  securityInput.className = 'form-control form-control-sm';
  securityInput.type = 'text';
  securityInput.autocomplete = 'off';
  securityInput.placeholder = t('loc_amap_security_ph');
  // Web 服务 Key 单独一项：JS API Key 查不了地名，轨迹名会变坐标。
  const webKeyLabel = document.createElement('label');
  webKeyLabel.className = 'form-label small mb-0';
  webKeyLabel.textContent = t('loc_webservice_key');
  const webKeyInput = document.createElement('input');
  webKeyInput.id = 'mapWebServiceKey';
  webKeyInput.className = 'form-control form-control-sm';
  webKeyInput.type = 'text';
  webKeyInput.autocomplete = 'off';
  const msg = document.createElement('div');
  msg.className = 'small text-danger';

  const syncKey = () => {
    const p = select.value;
    keyInput.disabled = p === 'osm';
    keyInput.value = p === 'osm' ? '' : keyOf(p);
    securityLabel.style.display = p === 'amap' ? '' : 'none';
    securityInput.style.display = p === 'amap' ? '' : 'none';
    securityInput.value = p === 'amap' ? amapSecurityCode : '';
    webKeyLabel.style.display = p === 'osm' ? 'none' : '';
    webKeyInput.style.display = p === 'osm' ? 'none' : '';
    webKeyInput.value = p === 'osm' ? '' : (webKeyByProvider[p] || '');
    webKeyInput.placeholder = p === 'osm' ? '' : t(p === 'amap' ? 'loc_amap_webservice_ph' : 'loc_baidu_webservice_ph');
    keyInput.placeholder = p === 'osm' ? t('loc_no_key') : t(p === 'amap' ? 'loc_amap_key_ph' : 'loc_baidu_key_ph');
    keyTip.textContent = p === 'osm' ? t('loc_osm_tip') : t(p === 'amap' ? 'loc_amap_key_guide' : 'loc_baidu_key_guide');
    const url = p === 'amap' ? 'https://console.amap.com/dev/key/app' : 'https://lbsyun.baidu.com/apiconsole/key';
    if (p !== 'osm') {
      keyTip.append(' ');
      const a = document.createElement('a');
      a.href = url; a.target = '_blank'; a.rel = 'noopener noreferrer';
      a.textContent = t('loc_key_get');
      keyTip.appendChild(a);
    }
  };
  select.onchange = syncKey;
  syncKey();
  body.append(providerLabel, select, keyLabel, keyInput, securityLabel, securityInput, webKeyLabel, webKeyInput, keyTip, msg);

  const foot = document.createElement('div');
  foot.className = 'bb-modal-foot';
  const cancel = document.createElement('button');
  cancel.type = 'button'; cancel.id = 'mapSettingCancel'; cancel.className = 'btn btn-sm btn-outline-secondary'; cancel.textContent = t('loc_cancel');
  cancel.onclick = close;
  const save = document.createElement('button');
  save.type = 'button'; save.id = 'mapSettingSave'; save.className = 'btn btn-sm btn-outline-primary'; save.textContent = t('loc_save');
  foot.append(cancel, save);
  box.append(head, body, foot);
  mask.appendChild(box);
  document.body.appendChild(mask);
  mask.addEventListener('click', e => { if (e.target === mask) close(); });
  keyInput.focus();

  save.onclick = async () => {
    const p = select.value;
    const k = keyInput.value.trim();
    if ((p === 'amap' || p === 'baidu') && !k) {
      msg.textContent = t('loc_key_required');
      keyInput.focus();
      return;
    }
    if (p === 'amap' || p === 'baidu') keyByProvider[p] = k;
    const security = p === 'amap' ? securityInput.value.trim() : snapSecurity;
    if (p === 'amap') amapSecurityCode = security;
    const webKey = (p === 'amap' || p === 'baidu') ? webKeyInput.value.trim() : '';
    if (p === 'amap' || p === 'baidu') webKeyByProvider[p] = webKey;
    provider = p;
    storeSet('bbcast-map-provider', provider);
    if (k) storeSet('bbcast-map-key-' + p, k);
    save.disabled = true;
    const old = save.textContent;
    save.textContent = t('loc_saving');
    try {
      const items = {};
      if (p !== snapProvider) items['map.provider'] = p;
      if ((p === 'amap' || p === 'baidu') && k && k !== (snapKeys[p] || '')) items['map.key.' + p] = k;
      // 安全密钥允许清空（空串删服务端项）：旧 Key 不需要时可去掉。
      if (p === 'amap' && security !== snapSecurity) items['map.security.amap'] = security;
      // Web 服务 Key 允许清空（空串删服务端项），未填时服务端回退旧 Key。
      if ((p === 'amap' || p === 'baidu') && webKey !== (snapWebKeys[p] || '')) items['map.key.' + p + '.webservice'] = webKey;
      await saveMapSettings(items);
      close();
      buildMap();
      placeMarker(currentLoc);
      if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
      setHint(t('loc_saved'));
    } catch (e) {
      msg.textContent = t('loc_save_fail', friendlyError(e));
    } finally {
      save.disabled = false;
      save.textContent = old;
    }
  };
}

function resizeMap() {
  try { if (lmap) lmap.invalidateSize(); } catch (_) {}
  try { if (amap && amap.resize) amap.resize(); } catch (_) {}
}

// 左下角比例尺标签：明确标出当前缩放对应的实际距离（原生控件在部分地图源不显示数字）
function updateScaleLabel() {
  const el = $('#map');
  if (!el) return;
  let label = el.querySelector('.bb-map-scale-label');
  if (!label) {
    label = document.createElement('div');
    label.className = 'bb-map-scale-label';
    el.appendChild(label);
  }
  let zoom = null, lat = 34.5;
  try {
    if (lmap) { zoom = lmap.getZoom(); lat = lmap.getCenter().lat; }
    else if (amap) { zoom = amap.getZoom(); lat = amap.getCenter().lat; }
    else if (bmap) { zoom = bmap.getZoom(); lat = bmap.getCenter().lat; }
  } catch (_) {}
  if (zoom == null) { label.textContent = ''; return; }
  const mpp = 156543.03392 * Math.cos(lat * Math.PI / 180) / Math.pow(2, zoom);
  const raw = mpp * 100; // 100px 对应米数
  const nice = [1,2,5,10,20,50,100,200,500,1000,2000,5000,10000,20000,50000,100000,200000,500000]
    .reduce((a,b) => Math.abs(b-raw) < Math.abs(a-raw) ? b : a);
  const px = Math.round(nice / mpp);
  const txt = nice >= 1000 ? (nice/1000) + ' km' : nice + ' m';
  label.innerHTML = '<span class="bb-map-scale-bar" style="width:' + px + 'px"></span>' + txt;
}

setInterval(() => {
  const el = $('#map');
  if (el && el.offsetParent !== null) {
    updateScaleLabel();
    if (currentLoc && currentLoc.hasLoc) {
      const keepFollow = follow; follow = false;
      placeMarker(currentLoc);
      follow = keepFollow;
    }
  }
}, 500);

function buildMap() {
  const el = $('#map');
  if (!el) return;
  const token = ++buildToken;
  clearTrackLine();
  try { if (lmap) lmap.remove(); } catch (_) {}
  // 高德/百度旧实例必须 destroy：只清 innerHTML 会留孤儿实例占着已摘除的
  // DOM 与事件，新图/标识概率被旧实例干扰（空白、标识丢失）。
  try { if (amap) amap.destroy(); } catch (_) {}
  try { if (bmap && bmap.destroy) bmap.destroy(); } catch (_) {}
  lmap = null; lmarker = null; lacc = null; ltile = null;
  amap = null; amapMarker = null; amapAcc = null;
  bmap = null; bmapMarker = null; bmapAcc = null;
  el.innerHTML = '';
  if (provider === 'osm') {
    if (!window.L) { el.textContent = t('loc_leaflet_fail'); return; }
    lmap = L.map(el, { zoomControl: false }).setView([34.5, 108.9], 4);
    const addTiles = gcj => {
      ltile = L.tileLayer(gcj
        ? 'https://webrd0{s}.is.autonavi.com/appmaptile?lang=zh_cn&size=1&scale=1&style=8&x={x}&y={y}&z={z}'
        : 'https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png',
        { maxZoom: 19, subdomains: gcj ? '1234' : 'abc', attribution: gcj ? '© 高德地图' : '© OpenStreetMap' }).addTo(lmap);
      return ltile;
    };
    if (osmGcj) addTiles(true);
    else {
      const layer = addTiles(false);
      let loaded = 0, failed = 0, switched = false;
      const switchTiles = () => {
        if (switched || token !== buildToken || !lmap) return;
        switched = true;
        osmGcj = true;
        storeSet('bbcast-osm-tile-fallback', '1');
        try { lmap.removeLayer(layer); } catch (_) {}
        addTiles(true);
        // 瓦片坐标系变了（WGS-84→GCJ-02），标记/轨迹按新坐标系重放。
        if (currentLoc && !tryInitialFocus()) placeMarker(currentLoc);
        if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
      };
      layer.on('tileload', () => { loaded++; });
      layer.on('tileerror', () => { failed++; if (!loaded && failed >= 4) switchTiles(); });
      // 瓦片请求被墙时可能既不成功也不报错（长超时），8 秒无一瓦片
      // 加载成功就切回退源，不让用户对着灰底干等。
      setTimeout(() => { if (!loaded) switchTiles(); }, 8000);
    }
    // 左下角比例尺（公制）
    L.control.scale({ position: 'bottomleft', imperial: false, maxWidth: 120 }).addTo(lmap);
    lmap.on('dragstart', () => { follow = false; });
    lmap.on('zoom zoomend move moveend', updateScaleLabel);
    setTimeout(updateScaleLabel, 150);
    setTimeout(() => { try { lmap.invalidateSize(); } catch (_) {} }, 120);
  } else if (provider === 'amap') {
    if (!mapSettingsReady) { mapPlaceholder(t('loc_map_loading')); return; }
    if (!keyOf('amap')) { mapPlaceholder(t('loc_amap_key_required')); return; }
    mapPlaceholder(t('loc_map_loading'));
    // 高德官方要求：appendChild 异步加载必须用 &callback=，等 AMap 对象
    // 完整生成后再建图；只等 script onload 时子模块可能未就绪，建图抛错
    // 或出空白图（iOS 14 慢速下概率高）。脚本同 Key 只加载一次，
    // 重复执行会重置 AMap 命名空间、孤儿化已有地图与标识。
    loadAmap(keyOf('amap')).then(() => {
      if (token !== buildToken) return;
      if (!window.AMap) { mapPlaceholder(t('loc_amap_fail')); return; }
      el.innerHTML = '';
      try {
        amap = new AMap.Map(el, { zoom: 4, center: [108.9, 34.5], resizeEnable: true });
      } catch (_) { amap = null; mapPlaceholder(t('loc_amap_fail'), true); return; }
      // 左下角比例尺
      try {
        AMap.plugin(['AMap.Scale'], () => { try { amap.addControl(new AMap.Scale({ position: 'LB' })); } catch (_) {} });
      } catch (_) {}
      amap.on('dragstart', () => { follow = false; });
      amap.on('zoomchange', updateScaleLabel); amap.on('mapmove', updateScaleLabel); amap.on('moveend', updateScaleLabel);
      // 瓦片/覆盖物层就绪后再补放一次标识与轨迹：建图瞬间放的标识
      // 在慢设备上可能被首帧渲染吞掉。
      // iOS 14 上 JSAPI 建图后瓦片层不就绪时 complete 永不触发、
      // 整图空白且无任何报错：10 秒未 complete 明确报加载失败给重试，
      // 不静默空白（Key 类型不对/安全密钥不匹配也走这条）。
      let amapCompleted = false;
      setTimeout(() => {
        if (token !== buildToken || !amap || amapCompleted) return;
        try { amap.destroy(); } catch (_) {}
        amap = null; amapMarker = null; amapAcc = null;
        mapPlaceholder(t('loc_amap_fail'), true);
      }, 10000);
      amap.on('complete', () => {
        amapCompleted = true;
        if (token !== buildToken || !amap) return;
        try { if (amap.resize) amap.resize(); } catch (_) {}
        if (currentLoc && !tryInitialFocus()) placeMarker(currentLoc);
        if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
        updateScaleLabel();
      });
      setTimeout(updateScaleLabel, 150);
      if (currentLoc && !tryInitialFocus()) placeMarker(currentLoc);
      if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
    }).catch(() => { if (token === buildToken) mapPlaceholder(t('loc_amap_fail'), true); });
  } else if (provider === 'baidu') {
    if (!mapSettingsReady) { mapPlaceholder(t('loc_map_loading')); return; }
    if (!keyOf('baidu')) { mapPlaceholder(t('loc_baidu_key_required')); return; }
    mapPlaceholder(t('loc_map_loading'));
    loadBaidu(keyOf('baidu')).then(() => {
      if (token !== buildToken) return;
      if (!window.BMapGL) { mapPlaceholder(t('loc_baidu_fail')); return; }
      el.innerHTML = '';
      try {
        bmap = new BMapGL.Map(el);
        bmap.centerAndZoom(new BMapGL.Point(108.9, 34.5), 4);
      } catch (_) { bmap = null; mapPlaceholder(t('loc_baidu_fail'), true); return; }
      bmap.enableScrollWheelZoom(true);
      // 左下角比例尺
      try { bmap.addControl(new BMapGL.ScaleControl({ anchor: window.BMAP_ANCHOR_BOTTOM_LEFT })); } catch (_) {}
      bmap.addEventListener('dragstart', () => { follow = false; });
      bmap.addEventListener('zoomend', updateScaleLabel);
      bmap.addEventListener('moveend', updateScaleLabel);
      bmap.addEventListener('moving', updateScaleLabel);
      setTimeout(updateScaleLabel, 150);
      if (currentLoc && !tryInitialFocus()) placeMarker(currentLoc);
      if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
    }).catch(() => { if (token === buildToken) mapPlaceholder(t('loc_baidu_fail'), true); });
  }
}

function mapPlaceholder(text, retry) {
  const el = $('#map');
  if (!el) return;
  el.innerHTML = '';
  const box = document.createElement('div');
  box.className = 'p-3 text-secondary small';
  box.textContent = text;
  if (retry) {
    // 加载失败明确给重试入口：弱网/慢设备超时后不必刷新整页。
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'btn btn-sm btn-outline-primary ms-2';
    btn.textContent = t('loc_map_retry');
    btn.onclick = () => {
      buildMap();
      if (currentLoc && !tryInitialFocus()) placeMarker(currentLoc);
      if (viewedTrackId && trackPoints.has(viewedTrackId)) drawTrack(trackPoints.get(viewedTrackId), false);
    };
    box.appendChild(btn);
  }
  el.appendChild(box);
}

// 地图 SDK 单飞加载：同标识（Key+安全密钥+版本）只注入一次脚本，后续
// buildMap（切设备、保存设置都会重建）直接复用已就绪的全局对象。
// 失败清缓存允许下次重试；换 Key/安全密钥才重新注入。
const sdkLoads = {};
function loadSdk(name, identity, makeSrc, ready, beforeLoad) {
  const cur = sdkLoads[name];
  if (cur && cur.identity === identity) return cur.promise;
  const promise = new Promise((resolve, reject) => {
    const cbName = '__bbMapInit_' + name;
    let done = false;
    let poll = null;
    // 本份脚本是否已执行（callback 或 onload）：换 Key 重注入时旧 SDK 的
    // 全局对象还在，ready() 立即为真会误判新 Key 已就绪、拿旧 SDK 建图，
    // 随后新脚本执行重置命名空间把地图孤儿化（空白/标识丢失）。
    let scriptRan = false;
    const finish = ok => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      if (poll) clearInterval(poll);
      if (ok) resolve();
      else { if (sdkLoads[name] && sdkLoads[name].promise === promise) delete sdkLoads[name]; reject(new Error(name + ' load fail')); }
    };
    // 就绪判定轮询：callback 不一定可靠——Key 无效时高德只回一段
    // console.log 的小脚本、永不回调；慢设备/iOS 14 上 callback 也
    // 可能迟到或子模块（AMap.Map）晚于 callback 就绪。脚本执行后
    // 任一路先到都以 ready() 实测为准，不单等 callback 干等超时。
    const check = () => { if (scriptRan && ready()) finish(true); };
    poll = setInterval(check, 250);
    // 脚本已加载完仍不就绪（如 Error key 小脚本）8 秒判定失败，
    // 明确报错给重试入口；脚本本身慢（弱网）给满 30 秒。
    const timer = setTimeout(() => finish(false), 30000);
    window[cbName] = () => { scriptRan = true; check(); };
    if (beforeLoad) beforeLoad();
    const s = document.createElement('script');
    s.charset = 'utf-8';
    s.src = makeSrc(cbName);
    s.onload = () => {
      scriptRan = true;
      check();
      setTimeout(() => { if (!ready()) finish(false); }, 8000);
    };
    s.onerror = () => finish(false);
    document.head.appendChild(s);
  });
  sdkLoads[name] = { identity, promise };
  return promise;
}
// 高德 JSAPI 版本按浏览器分流：2.0 以 WebGL 为主渲染，iOS/Safari 14
// 上加载不出来（脚本执行后 AMap.Map 不就绪/建图空白）；14 及以下走
// 1.4.15（Canvas 渲染，官方仍提供在线加载，本页用到的 Map/Marker/
// Circle/Polyline/CircleMarker/Scale 接口 1.4 都有）。现代浏览器 2.0。
function amapSdkVersion() {
  const ua = navigator.userAgent || '';
  const ios = ua.match(/(?:iPhone|iPad|iPod)[^)]*OS (\d+)[_.]/);
  if (ios) return parseInt(ios[1], 10) < 15 ? '1.4.15' : '2.0';
  const safari = ua.match(/Version\/(\d+)[.\d]* Safari\//);
  if (safari && !/Chrome|Chromium|Edg|OPR/.test(ua)) return parseInt(safari[1], 10) < 15 ? '1.4.15' : '2.0';
  return '2.0';
}
const loadAmap = key => {
  const version = amapSdkVersion();
  const security = amapSecurityCode;
  return loadSdk('amap', version + '|' + key + '|' + security,
    cb => 'https://webapi.amap.com/maps?v=' + version + '&key=' + encodeURIComponent(key) + '&callback=' + cb,
    () => !!(window.AMap && window.AMap.Map),
    () => {
      // 安全密钥必须在 JSAPI 脚本加载前设置，之后设置无效；
      // 没填时清掉旧配置，避免换成旧 Key 后还带上一个 Key 的密钥。
      if (security) window._AMapSecurityConfig = { securityJsCode: security };
      else delete window._AMapSecurityConfig;
    });
};
const loadBaidu = key => loadSdk('baidu', key,
  cb => 'https://api.map.baidu.com/api?v=3.0&type=webgl&ak=' + encodeURIComponent(key) + '&callback=' + cb,
  () => !!(window.BMapGL && window.BMapGL.Map));

async function loadLocations() {
  const reqId = currentDeviceId();
  try {
    const r = await api('/api/locations');
    if (!r.ok) return;
    const d = await r.json();
    if (reqId !== currentDeviceId()) return; // 切设备后旧响应不覆盖新设备状态
    const id = reqId;
    const entry = (d.locations || []).find(x => x.deviceId === id);
    // 序号守卫：广播已告知更高序号时，迟到慢响应的旧快照整份丢弃，
    // 开关/标记不从新状态倒回旧状态（与录音页同一口径）。
    if (entry && typeof entry.msgSeq === 'number' && locMsgSeq !== null && entry.msgSeq < locMsgSeq) return;
    // 开关状态以服务端权威 locating 为准（停止后坐标仍新鲜，不能靠更新时间推断，否则刷新误显未关闭）
    if (entry) { locating = !!entry.locating; syncLocButton(); applyLocationMsg(entry.msgSeq, entry.msgKind, entry.msgReason); }
    const found = entry && entry.hasLoc ? entry : null;
    if (found) {
      currentLoc = found;
      if (initialFocusPending && locating) {
        if (!tryInitialFocus()) placeMarker(currentLoc);
      } else {
        placeMarker(currentLoc);
        if (follow) focusCurrent();
      }
    }
  } catch (_) {
    setHint(t('loc_locations_load_fail'));
  }
}

// 应用服务端权威定位开关（本页指令/定位帧/location_share 广播/轮询共用）：
// 远程关闭时清掉本页跟随与待定位等待，按钮跟随变回“开始定位”；
// 远程开启只同步按钮，不抢本页地图视角（跟随仍由本页点击定位决定）。
function applyLocating(on) {
  on = !!on;
  if (on === locating) return;
  locating = on;
  if (!on) { follow = false; pendingLocate = false; clearLocateTimeout(); }
  syncLocButton();
}

// 多浏览器共享广播：另一浏览器开/关定位、开/停轨迹后服务端下发权威状态，
// 最新指令为准，本页按钮立即跟随（关定位后无定位帧，只能靠此同步）。
// 定位页共享消息统一推送：任一浏览器开/关定位、开/停轨迹（含失败）
// 的消息由服务端记序号随 location_share 广播，全部定位页按序号递增
// 显示与发起端同一条；/api/locations 轮询带同序号兜底补显示。
// 首次同步只建基线，不把历史消息误报成刚发生的。
function applyLocationMsg(seq, kind, reason) {
  if (typeof seq !== 'number') return;
  if (locMsgSeq === null) { locMsgSeq = seq; return; }
  if (seq <= locMsgSeq) return;
  locMsgSeq = seq;
  const f = reason ? friendlyError(reason) : '';
  switch (kind) {
    case 'starting': setHint(t('loc_starting')); break;
    case 'started': setHint(t('loc_started')); break;
    case 'stopped': setHint(t('loc_stopped')); break;
    case 'start_fail_device': setHint(f || t('loc_start_fail_plain')); if (f === t('loc_perm_tip')) { locPermState = false; syncLocButtons(); } break;
    case 'start_fail': setHint(t('loc_start_fail', f)); break;
    case 'stop_fail': setHint(t('loc_stop_fail', f || t('loc_start_fail_plain'))); break;
    case 'track_started': setHint(t('loc_track_started')); break;
    case 'track_stopped': setHint(t('loc_track_stopped')); break;
    case 'track_error': setHint(/device offline|设备离线/i.test(reason || '') ? t('err_device_offline') : t('loc_track_error', f)); break;
  }
}

export function onLocationShare(data) {
  if (!data || !data.deviceId || data.deviceId !== currentDeviceId()) return;
  if (typeof data.locating === 'boolean') applyLocating(data.locating);
  applyLocationMsg(data.msgSeq, data.msgKind, data.msgReason);
  // 轨迹变化重拉列表同步轨迹按钮/记录中标记，不等 5 秒轮询。
  if (typeof data.trackId === 'string' && data.trackId !== activeTrackId) loadTracks();
}

// 轮询兜底校准定位开关：只读权威 locating，不动标记/视角/提示。
async function syncLocating() {
  const id = currentDeviceId();
  if (!id) return;
  try {
    const r = await api('/api/locations');
    if (!r.ok || id !== currentDeviceId()) return; // 切设备后旧响应不覆盖新设备
    const d = await r.json();
    if (id !== currentDeviceId()) return;
    const entry = (d.locations || []).find(x => x.deviceId === id);
    if (entry && typeof entry.msgSeq === 'number' && locMsgSeq !== null && entry.msgSeq < locMsgSeq) return; // 慢响应旧快照不倒带
    if (entry) { applyLocating(!!entry.locating); applyLocationMsg(entry.msgSeq, entry.msgKind, entry.msgReason); }
  } catch (_) { /* 轮询失败静默，下轮再校准 */ }
}

export function onLocationFrame(data) {
  if (!data || !data.deviceId || data.deviceId !== currentDeviceId()) return;
  currentLoc = {
    deviceId: data.deviceId, name: data.name, online: true,
    lat: data.lat, lng: data.lng, accuracy: data.accuracy,
    provider: data.provider, updatedAt: data.ts, hasLoc: true,
  };
  // 开关状态只认服务端权威 locating（帧里带）：停止后的迟到帧 locating=false，
  // 不能把按钮翻回“关闭定位”；旧服务端无此字段时保持现状，靠 loadLocations 回显。
  if (typeof data.locating === 'boolean') applyLocating(data.locating);
  // 打开页面后收到实时帧：首次按默认缩放居中
  if (initialFocusPending && !userAdjustedMap) {
    if (!tryInitialFocus()) placeMarker(currentLoc);
  } else {
    placeMarker(currentLoc);
  }
  if (pendingLocate) { pendingLocate = false; clearLocateTimeout(); focusCurrent(); }
}

function renderLocMarkers() {
  placeMarker(currentLoc);
}

// 打开页面时定位未关闭：按默认缩放居中到当前位置（只做一次，用户手动调整后不再抢）
function tryInitialFocus() {
  if (!initialFocusPending || userAdjustedMap || !currentLoc) return false;
  follow = true;
  placeMarker(currentLoc, true);
  // 地图源异步加载未就绪时 placeMarker 无效，保留 pending 等建图回调再试
  const ready = (provider === 'osm' && lmap) || (provider === 'amap' && amap) || (provider === 'baidu' && bmap);
  if (ready) initialFocusPending = false;
  return ready;
}

// 设备侧上报 WGS-84；高德要 GCJ-02，百度要 BD-09。只在地图渲染时转换。
const PI = Math.PI, GCJ_A = 6378245.0, GCJ_EE = 0.00669342162296594323;

function outOfChina(lat, lng) {
  return lng < 72.004 || lng > 137.8347 || lat < 0.8293 || lat > 55.8271;
}

function transformLat(x, y) {
  let r = -100 + 2 * x + 3 * y + 0.2 * y * y + 0.1 * x * y + 0.2 * Math.sqrt(Math.abs(x));
  r += (20 * Math.sin(6 * x * PI) + 20 * Math.sin(2 * x * PI)) * 2 / 3;
  r += (20 * Math.sin(y * PI) + 40 * Math.sin(y / 3 * PI)) * 2 / 3;
  r += (160 * Math.sin(y / 12 * PI) + 320 * Math.sin(y * PI / 30)) * 2 / 3;
  return r;
}

function transformLng(x, y) {
  let r = 300 + x + 2 * y + 0.1 * x * x + 0.1 * x * y + 0.1 * Math.sqrt(Math.abs(x));
  r += (20 * Math.sin(6 * x * PI) + 20 * Math.sin(2 * x * PI)) * 2 / 3;
  r += (20 * Math.sin(x * PI) + 40 * Math.sin(x / 3 * PI)) * 2 / 3;
  r += (150 * Math.sin(x / 12 * PI) + 300 * Math.sin(x / 30 * PI)) * 2 / 3;
  return r;
}

function wgs84ToGcj02(lat, lng) {
  if (outOfChina(lat, lng)) return { lat, lng };
  let dLat = transformLat(lng - 105, lat - 35);
  let dLng = transformLng(lng - 105, lat - 35);
  const radLat = lat / 180 * PI;
  let magic = Math.sin(radLat);
  magic = 1 - GCJ_EE * magic * magic;
  const sqrtMagic = Math.sqrt(magic);
  dLat = (dLat * 180) / ((GCJ_A * (1 - GCJ_EE)) / (magic * sqrtMagic) * PI);
  dLng = (dLng * 180) / (GCJ_A / sqrtMagic * Math.cos(radLat) * PI);
  return { lat: lat + dLat, lng: lng + dLng };
}

function gcj02ToBd09(lat, lng) {
  const z = Math.sqrt(lng * lng + lat * lat) + 0.00002 * Math.sin(lat * PI * 3000 / 180);
  const theta = Math.atan2(lat, lng) + 0.000003 * Math.cos(lng * PI * 3000 / 180);
  return { lat: z * Math.sin(theta) + 0.006, lng: z * Math.cos(theta) + 0.0065 };
}

function displayCoord(lat, lng) {
  if (provider === 'amap') return wgs84ToGcj02(lat, lng);
  // 免 Key 地图已回退高德瓦片时同样是 GCJ-02，标记/轨迹须转换，
  // 否则位置偏移几百米。
  if (provider === 'osm' && osmGcj) return wgs84ToGcj02(lat, lng);
  if (provider === 'baidu') {
    const g = wgs84ToGcj02(lat, lng);
    return gcj02ToBd09(g.lat, g.lng);
  }
  return { lat, lng };
}

function placeMarker(d, focusZoom = false) {
  if (!d || !d.hasLoc || d.lat == null || d.lng == null) return;
  const lat0 = Number(d.lat), lng0 = Number(d.lng);
  if (!isFinite(lat0) || !isFinite(lng0)) return;
  const p = displayCoord(lat0, lng0);
  const zoom = DEFAULT_ZOOM;
  const radius = Math.max(Number(d.accuracy) || 0, 30);
  if (provider === 'osm' && lmap && window.L) {
    if (lmarker) { lmarker.setLatLng([p.lat, p.lng]); if (!lmap.hasLayer(lmarker)) lmarker.addTo(lmap); lmarker.setZIndexOffset(1000); }
    else {
      const pin = L.divIcon({ className: 'bb-loc-pin', html: '<span class="bb-loc-pin-dot"></span>', iconSize: [28, 28], iconAnchor: [14, 14], popupAnchor: [0, -16] });
      lmarker = L.marker([p.lat, p.lng], { icon: pin, keyboard: false, zIndexOffset: 1000 }).addTo(lmap).bindPopup(esc(d.name || t('loc_current_pos')));
    }
    if (lacc) lacc.setLatLng([p.lat, p.lng]).setRadius(radius);
    else lacc = L.circle([p.lat, p.lng], { radius, color: '#1677d2', weight: 1, fillColor: '#1677d2', fillOpacity: .08 }).addTo(lmap);
    // 跟随定位只平移居中，不强行改缩放：滚轮/加减号调过的比例保持不变。
    // 仅显式点击定位（focusZoom）且当前太远时才拉到默认缩放。
    if (follow) {
      if (focusZoom && lmap.getZoom() < zoom) lmap.setView([p.lat, p.lng], zoom, { animate: true });
      else lmap.panTo([p.lat, p.lng], { animate: true });
    }
  } else if (provider === 'amap' && amap && window.AMap) {
    const ensureOnMap = overlay => {
      try { if (overlay.getMap && overlay.getMap() === null) amap.add(overlay); } catch (_) {}
    };
    if (amapMarker) {
      amapMarker.setCenter([p.lng, p.lat]);
      ensureOnMap(amapMarker);
    } else {
      // 定位点与精度圈同为 Canvas 矢量覆盖物（CircleMarker + Circle），
      // 圆心同坐标同层绘制。原 DOM Marker（content + anchor:'center'）
      // 在 iOS 14 的 JSAPI 1.4.15 上锚点/层投影与 Canvas 圈不一致，
      // 实测蓝点偏到精度圈边缘；CircleMarker 不依赖外链图标也不会丢。
      amapMarker = new AMap.CircleMarker({
        center: [p.lng, p.lat], radius: 9, zIndex: 1000,
        strokeColor: '#fff', strokeWeight: 3,
        fillColor: '#1677d2', fillOpacity: 1,
      });
      amap.add(amapMarker);
    }
    if (amapAcc) {
      amapAcc.setCenter([p.lng, p.lat]); amapAcc.setRadius(radius);
      ensureOnMap(amapAcc);
    } else {
      amapAcc = new AMap.Circle({ center: [p.lng, p.lat], radius, strokeColor: '#1677d2', strokeWeight: 1, fillColor: '#1677d2', fillOpacity: .08 });
      amap.add(amapAcc);
    }
    if (follow) {
      if (focusZoom && amap.getZoom() < zoom) amap.setZoomAndCenter(zoom, [p.lng, p.lat]);
      else amap.setCenter([p.lng, p.lat]);
    }
  } else if (provider === 'baidu' && bmap && window.BMapGL) {
    const pt = new BMapGL.Point(p.lng, p.lat);
    if (bmapMarker) { bmapMarker.setPosition(pt); if (!bmap.getOverlays().includes(bmapMarker)) bmap.addOverlay(bmapMarker); }
    else {
      // 与高德/OSM 一致的蓝点定位标（默认红色图钉在 WebGL 下常不显示）
      const svg = 'data:image/svg+xml;utf8,' + encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" width="28" height="28"><circle cx="14" cy="14" r="8" fill="#1677d2" stroke="#fff" stroke-width="3"/></svg>');
      const icon = new BMapGL.Icon(svg, new BMapGL.Size(28, 28), { anchor: new BMapGL.Size(14, 14) });
      bmapMarker = new BMapGL.Marker(pt, { icon });
      bmap.addOverlay(bmapMarker);
      try { bmapMarker.setZIndex(1000); } catch (_) {}
    }
    if (bmapAcc) {
      bmapAcc.setCenter(pt); bmapAcc.setRadius(radius);
      if (!bmap.getOverlays().includes(bmapAcc)) bmap.addOverlay(bmapAcc);
    }
    else { bmapAcc = new BMapGL.Circle(pt, radius, { strokeColor: '#1677d2', strokeWeight: 1, fillColor: '#1677d2', fillOpacity: .08 }); bmap.addOverlay(bmapAcc); }
    if (follow) {
      if (focusZoom && bmap.getZoom() < zoom) bmap.centerAndZoom(pt, zoom);
      else bmap.panTo(pt);
    }
  }
}

function focusCurrent() {
  if (!currentLoc || currentLoc.lat == null) { setHint(t('loc_no_loc')); return; }
  follow = true;
  pendingLocate = false;
  clearLocateTimeout();
  placeMarker(currentLoc, true);
  setHint(t('loc_located'));
}

// 判断一条定位是否足够“新”（默认 8 秒内）：点击定位时据此决定“直接居中”还是“等新帧”，避免用旧坐标。
function isFresh(d, maxMs = 8000) {
  if (!d || d.updatedAt == null) return false;
  const ts = typeof d.updatedAt === 'number' ? d.updatedAt : Date.parse(d.updatedAt);
  if (!isFinite(ts)) return false;
  return Date.now() - ts <= maxMs;
}

// 开启定位/点击定位后，若设备迟迟不返回任何“实时”定位帧（无信号/定位服务异常），给一次明确提示，
// 避免界面一直停在“正在请求设备定位…”。
function armLocateTimeout() {
  clearLocateTimeout();
  locateTimer = setTimeout(() => {
    locateTimer = null;
    if (pendingLocate) { pendingLocate = false; setHint(t('loc_no_fix')); }
  }, 15000);
}
function clearLocateTimeout() {
  if (locateTimer) { clearTimeout(locateTimer); locateTimer = null; }
}

async function locateNow() {
  // ◎ 按钮：每次点击都获取“实时”位置——坐标足够新才直接居中，否则等设备下一帧实时定位再居中（不用旧坐标）。
  const notice = deviceNotice(); if (notice) { setHint(notice); return; }
  follow = true;
  if (locating && isFresh(currentLoc)) { focusCurrent(); return; }
  pendingLocate = true;
  if (!locating) { await startLocation(); return; }
  setHint(t('loc_starting')); // 已开启，等待下一帧实时定位
  armLocateTimeout();
}

// 定位开关按钮文案/配色：关闭态显示“开始定位”（绿色），开启态显示“关闭定位”（红色）。
function syncLocButton() {
  const btn = $('#locStop');
  if (!btn) return;
  if (locating) {
    btn.textContent = t('loc_close_btn');
    btn.className = 'btn btn-sm btn-outline-danger';
  } else {
    btn.textContent = t('loc_start_btn');
    btn.className = 'btn btn-sm btn-outline-success';
  }
  syncLocButtons();
}

async function toggleLocation() {
  if (locating) { await stopLocation(); }
  else { await startLocation(); }
}

async function startLocation() {
  const notice = deviceNotice(); if (notice) { setHint(notice); return; }
  follow = true;
  // 不在旧坐标上居中：等设备上报的下一帧“实时”定位到达后再居中（见 onLocationFrame）。
  pendingLocate = true;
  setHint(t('loc_starting'));
  armLocateTimeout();
  try {
    const r = await api('/api/location/start', { method: 'POST' });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(j.reason || ('HTTP ' + r.status));
    // 设备侧明确返回失败（未授权/定位服务未开启/注册失败等）：给出与其它页面一致的可读提示，不误显示“已开始”
    if (j.ok === false) {
      locating = false; pendingLocate = false; clearLocateTimeout(); syncLocButton();
      const f = j.reason ? friendlyError(j.reason) : t('loc_start_fail_plain');
      if (f === t('loc_perm_tip')) locPermState = false;
      syncLocButtons();
      setHint(f);
      return;
    }
    locating = true;
    syncLocButton();
    setHint(t('loc_started'));
  } catch (e) {
    pendingLocate = false; clearLocateTimeout();
    setHint(t('loc_start_fail', friendlyError(e)));
  }
}

// 地图右侧缩放按钮：按当前地图源调用对应 SDK 的缩放。
function zoomMap(dir) {
  if (provider === 'osm' && lmap) {
    if (dir > 0) lmap.zoomIn(); else lmap.zoomOut();
  } else if (provider === 'amap' && amap) {
    if (dir > 0) amap.zoomIn(); else amap.zoomOut();
  } else if (provider === 'baidu' && bmap) {
    bmap.setZoom(bmap.getZoom() + dir);
  }
}

async function stopLocation() {
  follow = false;
  pendingLocate = false;
  clearLocateTimeout();
  try {
    const r = await api('/api/location/stop', { method: 'POST' });
    if (!r.ok) throw new Error('HTTP ' + r.status);
    locating = false;
    syncLocButton();
    setHint(t('loc_stopped'));
    await loadLocations();
    await loadTracks();
  } catch (e) {
    setHint(t('loc_stop_fail', friendlyError(e)));
  }
}

async function loadTracks() {
  const id = currentDeviceId();
  if (!id) {
    tracks = []; activeTrackId = ''; renderTracks(); syncTrackButton(); return;
  }
  try {
    const r = await api('/api/location/tracks?limit=' + parseInt(($('#trackLimit')||{}).value || '50', 10));
    if (!r.ok) return;
    const d = await r.json();
    if (id !== currentDeviceId()) return; // 切设备后旧响应不覆盖新设备轨迹
    tracks = d.tracks || [];
    activeTrackId = (tracks.find(x => x.status === 'RECORDING') || {}).id || '';
    renderTracks();
    syncTrackButton();
    // 首次进入/切换设备时，把正在记录的轨迹直接画出来，不必再点一次“查看”。
    if (activeTrackId && !viewedTrackId) {
      viewedTrackId = activeTrackId;
      renderTracks();
      loadTrackPoints(activeTrackId, true);
    }
  } catch (e) {
    setHint(t('loc_track_load_fail', friendlyError(e)));
  }
}

function syncTrackButton() {
  const btn = $('#trackBtn');
  if (!btn) return;
  const active = !!activeTrackId;
  btn.textContent = active ? t('loc_track_stop') : t('loc_track_start');
  btn.className = active ? 'btn btn-sm btn-outline-danger' : 'btn btn-sm btn-outline-primary';
  syncLocButtons();
}

function renderTracks() {
  const box = $('#trackList');
  if (!box) return;
  const count = $('#trackCount');
  if (count) count.textContent = tracks.length ? String(tracks.length) : '';
  box.textContent = '';
  const rows = trackRows();
  if (!rows.length) {
    const empty = document.createElement('div');
    empty.className = 'p-3 small text-secondary';
    empty.textContent = t('loc_track_empty');
    box.appendChild(empty);
    syncTrackBatch();
    return;
  }
  rows.forEach((tr, idx) => {
    const item = document.createElement('div');
    item.className = 'bb-track-item' + (tr.id === viewedTrackId ? ' active' : '');
    const top = document.createElement('div');
    top.className = 'bb-track-item-top';
    const chk = makeCheck(trackSelected.has(tr.id), on => { on ? trackSelected.add(tr.id) : trackSelected.delete(tr.id); syncTrackBatch(); }, tr.status === 'RECORDING');
    chk.classList.add('bb-track-check');
    top.appendChild(chk);
    const no = document.createElement('span');
    no.className = 'small text-secondary';
    no.textContent = String(idx + 1) + '.';
    top.appendChild(no);
    const name = document.createElement('div');
    name.className = 'bb-track-name';
    name.title = tr.name || tr.id;
    name.textContent = tr.name || t('loc_track_unnamed');
    const badge = document.createElement('span');
    badge.className = 'badge ' + (tr.status === 'RECORDING' ? 'text-bg-warning' : 'text-bg-secondary');
    badge.textContent = tr.status === 'RECORDING' ? t('loc_track_recording') : t('loc_track_finished');
    top.append(name, badge);

    const meta = document.createElement('div');
    meta.className = 'bb-track-meta';
    const dist = tr.distanceM > 0
      ? (tr.distanceM >= 1000 ? (tr.distanceM / 1000).toFixed(2) + ' km' : Math.round(tr.distanceM) + ' m')
      : '-';
    meta.textContent = fmtDateTime(tr.startedAt) + ' · ' + t('loc_track_distance') + ' ' + dist + ' · ' + t('loc_track_points', tr.pointCount || 0);

    const foot = document.createElement('div');
    foot.className = 'bb-track-foot';
    const view = document.createElement('button');
    view.type = 'button';
    view.className = 'btn btn-sm btn-outline-secondary';
    view.textContent = t('loc_track_view');
    view.onclick = e => { e.stopPropagation(); viewTrack(tr.id, true); };
    const rename = document.createElement('button');
    rename.type = 'button';
    rename.className = 'btn btn-sm btn-outline-secondary ms-1';
    rename.textContent = t('loc_track_rename');
    rename.onclick = async e => {
      e.stopPropagation();
      const v = prompt(t('loc_track_rename_prompt'), tr.name || '');
      if (!v || !v.trim()) return;
      try {
        const r = await api('/api/location/tracks/rename', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: tr.id, name: v.trim() }) });
        if (!r.ok) throw new Error('HTTP ' + r.status);
        await loadTracks();
      } catch (err) { setHint(friendlyError(err)); }
    };
    const del = document.createElement('button');
    del.type = 'button';
    del.className = 'btn btn-sm btn-outline-danger ms-1';
    del.textContent = t('loc_track_delete');
    del.disabled = tr.status === 'RECORDING';
    del.onclick = async e => {
      e.stopPropagation();
      if (!confirm(t('loc_track_delete_confirm'))) return;
      try {
        const r = await api('/api/location/tracks/delete', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: tr.id }) });
        if (!r.ok) throw new Error('HTTP ' + r.status);
        if (viewedTrackId === tr.id) { viewedTrackId = ''; clearTrackLine(); }
        await loadTracks();
      } catch (err) { setHint(friendlyError(err)); }
    };
    foot.append(view, rename, del);
    item.append(top, meta, foot);
    item.onclick = () => viewTrack(tr.id, true);
    box.appendChild(item);
  });
  syncTrackBatch();
}

async function viewTrack(id, fit) {
  if (!id) return;
  viewedTrackId = id;
  renderTracks();
  try {
    const r = await api('/api/location/tracks/points?id=' + encodeURIComponent(id));
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const d = await r.json();
    const pts = d.points || [];
    trackPoints.set(id, pts);
    if (!pts.length) { setHint(t('loc_track_empty_points')); clearTrackLine(); return; }
    drawTrack(pts, fit);
    setHint('');
  } catch (e) {
    setHint(t('loc_track_load_fail', friendlyError(e)));
  }
}

async function loadTrackPoints(id, fit) {
  try {
    const r = await api('/api/location/tracks/points?id=' + encodeURIComponent(id));
    if (!r.ok) return;
    const d = await r.json();
    const pts = d.points || [];
    trackPoints.set(id, pts);
    if (id === viewedTrackId) drawTrack(pts, fit);
  } catch (e) {
    // 轮询失败不反复刷错误；首次加载才提示。
    if (id === viewedTrackId && !trackPoints.has(id)) setHint(t('loc_track_load_fail', friendlyError(e)));
  }
}

function clearTrackLine() {
  try { if (lmap && ltrack) lmap.removeLayer(ltrack); } catch (_) {}
  try { if (lmap && ltrackStart) lmap.removeLayer(ltrackStart); } catch (_) {}
  try { if (lmap && ltrackEnd) lmap.removeLayer(ltrackEnd); } catch (_) {}
  try { if (amap && amapLine) amap.remove(amapLine); } catch (_) {}
  try { if (amap && amapStart) amap.remove(amapStart); } catch (_) {}
  try { if (amap && amapEnd) amap.remove(amapEnd); } catch (_) {}
  try { if (bmap && bmapLine) bmap.removeOverlay(bmapLine); } catch (_) {}
  try { if (bmap && bmapStart) bmap.removeOverlay(bmapStart); } catch (_) {}
  try { if (bmap && bmapEnd) bmap.removeOverlay(bmapEnd); } catch (_) {}
  ltrack = null; ltrackStart = null; ltrackEnd = null;
  amapLine = null; amapStart = null; amapEnd = null;
  bmapLine = null; bmapStart = null; bmapEnd = null;
}

function drawTrack(points, fit) {
  if (!points || !points.length) return;
  const coords = points
    .map(p => displayCoord(Number(p.lat), Number(p.lng)))
    .filter(p => isFinite(p.lat) && isFinite(p.lng));
  if (!coords.length) return;
  clearTrackLine();
  if (provider === 'osm' && lmap && window.L) {
    const latlngs = coords.map(p => [p.lat, p.lng]);
    ltrack = L.polyline(latlngs, { color: '#d97706', weight: 5, opacity: .9 }).addTo(lmap);
    ltrackStart = L.circleMarker(latlngs[0], { radius: 6, color: '#16a34a', fillColor: '#16a34a', fillOpacity: 1 }).addTo(lmap);
    ltrackEnd = L.circleMarker(latlngs[latlngs.length - 1], { radius: 6, color: '#dc2626', fillColor: '#dc2626', fillOpacity: 1 }).addTo(lmap);
    if (fit) lmap.fitBounds(ltrack.getBounds(), { padding: [30, 30], maxZoom: 17 });
  } else if (provider === 'amap' && amap && window.AMap) {
    const path = coords.map(p => [p.lng, p.lat]);
    amapLine = new AMap.Polyline({ path, strokeColor: '#d97706', strokeWeight: 5, strokeOpacity: .9, lineJoin: 'round' });
    amap.add(amapLine);
    amapStart = new AMap.CircleMarker({ center: path[0], radius: 7, strokeColor: '#16a34a', fillColor: '#16a34a', fillOpacity: 1 });
    amapEnd = new AMap.CircleMarker({ center: path[path.length - 1], radius: 7, strokeColor: '#dc2626', fillColor: '#dc2626', fillOpacity: 1 });
    amap.add([amapStart, amapEnd]);
    if (fit) amap.setFitView([amapLine], false, [30, 30, 30, 30], 17);
  } else if (provider === 'baidu' && bmap && window.BMapGL) {
    const pts = coords.map(p => new BMapGL.Point(p.lng, p.lat));
    bmapLine = new BMapGL.Polyline(pts, { strokeColor: '#d97706', strokeWeight: 5, strokeOpacity: .9 });
    bmap.addOverlay(bmapLine);
    bmapStart = new BMapGL.Circle(pts[0], 30, { strokeColor: '#16a34a', fillColor: '#16a34a', fillOpacity: 1 });
    bmapEnd = new BMapGL.Circle(pts[pts.length - 1], 30, { strokeColor: '#dc2626', fillColor: '#dc2626', fillOpacity: 1 });
    bmap.addOverlay(bmapStart); bmap.addOverlay(bmapEnd);
    if (fit) bmap.setViewport(pts, { margins: [30, 30, 30, 30] });
  }
}

async function toggleTrack() {
  const notice = deviceNotice();
  if (notice && !activeTrackId) { setHint(notice); return; }
  const active = !!activeTrackId;
  const btn = $('#trackBtn');
  if (btn) btn.disabled = true;
  try {
    if (active) {
      const r = await api('/api/location/tracks/stop', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: activeTrackId }),
      });
      const j = await r.json().catch(() => ({}));
      if (!r.ok) throw new Error(j.reason || ('HTTP ' + r.status));
      activeTrackId = '';
      setHint(t('loc_track_stopped'));
      await loadTracks();
      if (j.track && j.track.id) await viewTrack(j.track.id, true);
    } else {
      const r = await api('/api/location/tracks/start', { method: 'POST' });
      const j = await r.json().catch(() => ({}));
      if (!r.ok) throw new Error(j.reason || ('HTTP ' + r.status));
      setHint(t('loc_track_started'));
      await loadTracks();
      if (j.track && j.track.id) {
        activeTrackId = j.track.id;
        await viewTrack(j.track.id, true);
      }
      follow = true;
      if (currentLoc) focusCurrent();
    }
  } catch (e) {
    const raw = String(e.message || e);
    setHint(/device offline|设备离线/i.test(raw) ? t('err_device_offline') : t('loc_track_error', friendlyError(raw)));
  } finally {
    syncTrackButton();
  }
}
