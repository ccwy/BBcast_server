// 定位管理（OpenStreetMap / 高德 / 百度）：地图、定位表格、标记
import { $, esc } from '../core/dom.js';
import { api } from '../core/auth.js';
import { currentDeviceId } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';

let send = () => {};
let provider = localStorage.getItem('bbcast-map-provider') || 'osm';
// 高德/百度的 AK 存服务端数据库（/api/settings），换浏览器或换设备登录后仍然生效；
// localStorage 只作离线缓存，网络异常时仍能画出地图。
let keyByProvider = { amap: localStorage.getItem('bbcast-map-key-amap') || '', baidu: localStorage.getItem('bbcast-map-key-baidu') || '' };
let mapKey = localStorage.getItem('bbcast-map-key') || '';
let locList = [];
let lmap = null, lmarkers = {}, amap = null, amapMarkers = {}, bmap = null, bmapMarkers = {};

export function initLocationFeature(deps) {
  send = (deps && deps.send) || send;
  $('#mapProvider').value = provider;
  $('#mapKey').value = keyOf(provider) || mapKey;
  $('#mapApply').onclick = () => {
    provider = $('#mapProvider').value;
    mapKey = $('#mapKey').value.trim();
    if (provider === 'amap' || provider === 'baidu') keyByProvider[provider] = mapKey;
    localStorage.setItem('bbcast-map-provider', provider);
    localStorage.setItem('bbcast-map-key', mapKey);
    localStorage.setItem('bbcast-map-key-' + provider, mapKey);
    saveMapSettings(provider, mapKey);
    buildMap();
    renderLocMarkers();
  };
  // 切换地图源时带出该源自己的 AK，避免把另一个源的 key 覆盖掉
  $('#mapProvider').onchange = () => {
    const p = $('#mapProvider').value;
    $('#mapKey').value = keyOf(p);
    $('#mapApply').click();
  };
  $('#locRefresh').onclick = loadLocations;
  $('#locStart').onclick = () => {
    if (!currentDeviceId()) { alert(t('need_device')); return; }
    send({ type: 'location', op: 'start' });
    setTimeout(loadLocations, 800);
  };
  $('#locStop').onclick = () => {
    if (!currentDeviceId()) { alert(t('need_device')); return; }
    send({ type: 'location', op: 'stop' });
  };
  buildMap();
  loadMapSettings();
  loadLocations();
  onLangChange(renderLocTable);
}

const keyOf = p => (p === 'amap' || p === 'baidu') ? (keyByProvider[p] || '') : '';

/** 从数据库读取定位配置（map.provider / map.key.amap / map.key.baidu） */
async function loadMapSettings() {
  let st = {};
  try {
    const r = await api('/api/settings');
    if (r.ok) st = ((await r.json()).settings) || {};
  } catch (_) { return; }
  if (st['map.provider']) provider = st['map.provider'];
  keyByProvider.amap = st['map.key.amap'] || '';
  keyByProvider.baidu = st['map.key.baidu'] || '';
  // 旧版本只把 AK 存在浏览器里：数据库为空时迁移一次，避免升级后要重填
  const legacyProvider = localStorage.getItem('bbcast-map-provider') || '';
  const legacyKey = (localStorage.getItem('bbcast-map-key') || '').trim();
  if (legacyKey && !keyByProvider.amap && !keyByProvider.baidu) {
    const lp = legacyProvider === 'baidu' ? 'baidu' : 'amap';
    keyByProvider[lp] = legacyKey;
    saveMapSettings(lp, legacyKey);
  }
  $('#mapProvider').value = provider;
  mapKey = keyOf(provider);
  $('#mapKey').value = mapKey;
  localStorage.setItem('bbcast-map-provider', provider);
  buildMap();
  renderLocMarkers();
}

/** 把定位配置写进数据库；失败只影响下次换浏览器，本次仍用本地缓存 */
async function saveMapSettings(p, k) {
  const items = { 'map.provider': provider };
  if (p === 'amap' || p === 'baidu') items['map.key.' + p] = k;
  try {
    await api('/api/settings', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ items }) });
  } catch (_) {}
}

function buildMap() {
  const el = $('#map');
  try { if (lmap) lmap.remove(); } catch (_) {}
  lmap = null; amap = null; bmap = null; lmarkers = {}; amapMarkers = {}; bmapMarkers = {};
  el.innerHTML = '';
  if (provider === 'osm') {
    if (!window.L) { el.textContent = 'Leaflet 未加载'; return; }
    lmap = L.map(el).setView([34.5, 108.9], 4);
    L.tileLayer('https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png', { maxZoom: 19, attribution: '© OpenStreetMap' }).addTo(lmap);
    setTimeout(() => { try { lmap.invalidateSize(); } catch (_) {} }, 120);
  } else if (provider === 'amap') {
    if (!mapKey) { el.innerHTML = '<div class="p-3 text-secondary small">高德地图：请填写 Web端 AK 后点“应用Key”。</div>'; return; }
    loadScript('https://webapi.amap.com/maps?v=2.0&key=' + encodeURIComponent(mapKey), () => {
      if (!window.AMap) { el.textContent = '高德地图加载失败（AK无效或网络）'; return; }
      amap = new AMap.Map(el, { zoom: 4, center: [108.9, 34.5] });
      renderLocMarkers();
    });
  } else if (provider === 'baidu') {
    if (!mapKey) { el.innerHTML = '<div class="p-3 text-secondary small">百度地图：请填写 Web端 AK 后点“应用Key”。</div>'; return; }
    window.__bmapInit = () => {
      if (!window.BMap) { el.textContent = '百度地图加载失败（AK无效或网络）'; return; }
      bmap = new BMap.Map(el);
      bmap.centerAndZoom(new BMap.Point(108.9, 34.5), 5);
      bmap.enableScrollWheelZoom(true);
      renderLocMarkers();
    };
    loadScript('https://api.map.baidu.com/api?v=3.0&type=webgl&ak=' + encodeURIComponent(mapKey) + '&callback=__bmapInit');
  }
}

function loadScript(src, cb) {
  const s = document.createElement('script');
  s.src = src;
  s.onload = () => { try { cb && cb(); } catch (_) {} };
  s.onerror = () => { try { cb && cb(); } catch (_) {} };
  document.head.appendChild(s);
}

async function loadLocations() {
  try {
    const r = await api('/api/locations');
    if (!r.ok) return;
    const d = await r.json();
    locList = d.locations || [];
    renderLocTable();
    renderLocMarkers();
  } catch (_) {}
}

export function onLocationFrame(data) {
  if (!data || !data.deviceId) return;
  const rec = { deviceId: data.deviceId, name: data.name, online: true, lat: data.lat, lng: data.lng, accuracy: data.accuracy, provider: data.provider, updatedAt: data.ts, hasLoc: true };
  const i = locList.findIndex(x => x.deviceId === data.deviceId);
  if (i >= 0) locList[i] = Object.assign(locList[i], rec);
  else locList.push(rec);
  renderLocTable();
  renderLocMarkers();
}

function renderLocTable() {
  const tb = $('#locTbody');
  if (!tb) return;
  tb.replaceChildren();
  if (!locList.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td colspan="3" class="text-secondary">' + t('no_devices') + '</td>';
    tb.appendChild(tr);
    return;
  }
  for (const d of locList) {
    const tr = document.createElement('tr');
    const status = d.online
      ? '<span class="badge text-bg-success">' + t('status_online') + '</span>'
      : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>';
    const loc = (d.hasLoc && d.lat) ? (Number(d.lat).toFixed(5) + ', ' + Number(d.lng).toFixed(5) + (d.accuracy ? ' ±' + Math.round(d.accuracy) + 'm' : '')) : '—';
    tr.innerHTML = '<td>' + esc(d.name || (d.deviceId || '').slice(0, 8)) + '</td><td>' + status + '</td><td class="small">' + loc + '</td>';
    tb.appendChild(tr);
  }
}

function renderLocMarkers() {
  for (const d of locList) { if (d.hasLoc && d.lat) placeMarker(d); }
}

// 设备侧 LocationManager 上报的是 WGS-84；高德要 GCJ-02，百度要 BD-09。
// 只在地图渲染时转换，数据库/表格里保留原始 WGS-84，避免重复转换。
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
  if (provider === 'baidu') {
    const g = wgs84ToGcj02(lat, lng);
    return gcj02ToBd09(g.lat, g.lng);
  }
  return { lat, lng }; // OSM / Leaflet 使用 WGS-84
}

function placeMarker(d) {
  const p = displayCoord(Number(d.lat), Number(d.lng));
  const lat = p.lat, lng = p.lng;
  if (provider === 'osm' && lmap && window.L) {
    if (lmarkers[d.deviceId]) lmarkers[d.deviceId].setLatLng([lat, lng]);
    else lmarkers[d.deviceId] = L.circleMarker([lat, lng], { radius: 8, color: '#2997ff', fillColor: '#2997ff', fillOpacity: .6 }).addTo(lmap).bindPopup(esc(d.name || d.deviceId));
    try { lmap.panTo([lat, lng]); } catch (_) {}
  } else if (provider === 'amap' && amap && window.AMap) {
    if (amapMarkers[d.deviceId]) amapMarkers[d.deviceId].setPosition([lng, lat]);
    else { const mk = new AMap.Marker({ position: [lng, lat] }); amap.add(mk); amapMarkers[d.deviceId] = mk; }
    try { amap.setCenter([lng, lat]); } catch (_) {}
  } else if (provider === 'baidu' && bmap && window.BMap) {
    const pt = new BMap.Point(lng, lat);
    if (bmapMarkers[d.deviceId]) bmapMarkers[d.deviceId].setPosition(pt);
    else { const mk = new BMap.Marker(pt); bmap.addOverlay(mk); bmapMarkers[d.deviceId] = mk; }
    try { bmap.panTo(pt); } catch (_) {}
  }
}
