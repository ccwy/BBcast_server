// 定位管理（OpenStreetMap / 高德 / 百度）：地图、定位表格、标记
import { $, esc } from '../core/dom.js';
import { api } from '../core/auth.js';
import { currentDeviceId } from '../core/devices.js';
import { t, onLangChange } from '../core/i18n.js';

let send = () => {};
let provider = localStorage.getItem('bbcast-map-provider') || 'osm';
let mapKey = localStorage.getItem('bbcast-map-key') || '';
let locList = [];
let lmap = null, lmarkers = {}, amap = null, amapMarkers = {}, bmap = null, bmapMarkers = {};

export function initLocationFeature(deps) {
  send = (deps && deps.send) || send;
  $('#mapProvider').value = provider;
  $('#mapKey').value = mapKey;
  $('#mapApply').onclick = () => {
    provider = $('#mapProvider').value;
    mapKey = $('#mapKey').value.trim();
    localStorage.setItem('bbcast-map-provider', provider);
    localStorage.setItem('bbcast-map-key', mapKey);
    buildMap();
    renderLocMarkers();
  };
  $('#mapProvider').onchange = () => { $('#mapApply').click(); };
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
  loadLocations();
  onLangChange(renderLocTable);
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

function placeMarker(d) {
  const lat = Number(d.lat), lng = Number(d.lng);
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
