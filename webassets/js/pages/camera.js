// 相机页：设备相机实时预览（WS 帧）、拍照/录像并保存到服务端媒体库、浏览与删除。
import { $, fmtTime, fmtSize, fmtSpeed } from '../core/dom.js';
import { streamDownload, downloadProgressText } from '../core/download.js';
import { postData, friendlyError, permGranted } from '../core/remote.js';
import { api } from '../core/auth.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { createSocket, onWake } from '../features/ws.js';
import { openMedia } from '../components/media.js';
import { devState, onDevicesChange, onDeviceChange, fetchDevices } from '../core/devices.js';
import { makeCheck, syncSelectAll, syncBatchBtn, bindEnterSearch, batchDelete, batchResultText } from '../core/batch.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;


mountNav('camera');

const state = { preview: false, recording: false, shooting: false, mineShooting: false, mineRecording: false, items: [], gotFrame: false, permDenied: false, permKnown: false, noticeText: '' };
// 多浏览器共享：本页实例 ID，预览 start/续租登记观看者租约（服务端 TTL 45 秒）；
// 任一浏览器主动点停止=真停、全部同步停；切设备/关页只本地停，不发 off
// 误停别人，唯一观看者时靠租约过期/服务端兜底（与 live 页同模型）。
const viewerId = ((typeof crypto !== 'undefined' && crypto.randomUUID) ? crypto.randomUUID() : String(Date.now()) + Math.random()).slice(0, 64);
let camBusy = false; // 本页操作进行中：share/state 轮询不覆盖本页正在操作的状态
let camOpSeq = 0; // 本页操作序号：轮询请求发出后本页又操作，丢弃该轮询结果
let previewJoined = false; // 本页已登记为预览观看者（自己开启或接管加入）
let previewJoinPromise = null;
let previewRenewPromise = null; // 续租在途：主动停止/切朝向前先等它落地，防 off 后被续租 on 重启
let previewStopping = false; // 本页停止/切朝向进行中：期间不再发续租 on
let previewJoinRetryAt = 0;
let previewEpoch = 0; // 预览开关代次：接管加入途中状态已变，加入结果作废
let leftPreviewShare = false; // 本页主动停止/启动失败后不再自动接管同一路预览，全停同步后清位（不挡同步停）
let shareDeviceId = '';
let shareGen = 0; // 服务端预览代次：停后重开代次变化，识别新一路重新接管
let lastPhotoSeq = null;
let lastPhotoFailSeq = null; // 服务端成功拍照计数基线：递增=任一端拍照成功，同步提示/刷媒体
let camDeviceGen = 0; // 设备代次：切设备递增，停止/启动在途的旧收尾凭此作废，不覆盖新设备
const camStale = (gen, devId) => gen !== camDeviceGen || devId !== devState.currentId;
let camQuery = '';
const camSelected = new Set();
const camRows = () => {
  let rows = camQuery ? state.items.filter(x => ((x.name||'') + ' ' + (x.deviceName||'')).toLowerCase().includes(camQuery)) : state.items;
  const lim = parseInt(($('#camLimit')||{}).value || '50', 10);
  return rows.slice(0, lim);
};
function syncCamBatch() { const rows = camRows(); syncSelectAll($('#camSelectAll'), rows.length, rows.filter(x=>camSelected.has(x.id)).length); syncBatchBtn($('#camBatchDel'), camSelected.size); }
let frameTimer = null;
let frameWaiter = null;
let frameRejecter = null;
const msg = s => { const el = $('#camMsg'); if (el) el.textContent = s; };

const currentDevice = () => devState.list.find(d => d.id === devState.currentId);
const facing = () => ($('#camFacing') && $('#camFacing').value === 'front') ? 'front' : 'back';

// 无设备 / 设备离线 / 权限异常：与通讯录页一致，提示写在工具栏红色小字消息位置
function renderNotice(extra) {
  const dev = currentDevice();
  let text = extra || '';
  if (!text) {
    if (!devState.list.length || !dev) text = t('err_no_device');
    else if (!dev.online) text = t('err_device_offline');
    // 无相机权限与通讯录页同款红色小字常驻提示，不被按钮状态刷新清掉
    else if (state.permDenied && !state.preview) text = t('camera_perm_tip');
  }
  const el = $('#camMsg');
  // 常驻提示不覆盖操作临时消息（拍照成功/录像完成/下载进度/报错）：
  // 与录音页同款，只在有常驻提示、或当前显示的正是上一条常驻提示时才写。
  // 此前无条件覆盖，shoot() 写完 camera_ok 后 finally 的 updateButtons()->renderNotice()
  // 立刻把成功消息清掉，表现为瞬间消失。
  if (el && (extra || text || el.textContent === state.noticeText)) el.textContent = text;
  if (!extra) state.noticeText = text;
  const usable = !!(dev && dev.online) && state.permKnown && !state.permDenied;
  // 拍照中其他浏览器按钮禁用、完成释放；录像中其他浏览器拍照/朝向
  // 禁用，但停止录像与关预览任一端可用（最新指令为准，服务端先
  // 保存录像），停止后 share state 同步清状态即释放。
  const shootingByOther = state.shooting && !state.mineShooting;
  const lockedByOther = shootingByOther || (state.recording && !state.mineRecording);
  // 拍照/录像必须先开启预览；已开启的预览/录像停止按钮保留可用
  const previewBtn = $('#camPreviewBtn');
  // 任一停全停：录像中任一端也可停预览（服务端先停录像保存再停预览）
  if (previewBtn) previewBtn.disabled = shootingByOther || state.shooting || (!state.preview && !usable);
  const shot = $('#camShot');
  if (shot) shot.disabled = lockedByOther || !usable || !state.preview || state.recording || state.shooting;
  const rec = $('#camRec');
  // 录像中按钮即停止：发起页与其他浏览器都可停，不受 lockedByOther 挡
  if (rec) rec.disabled = shootingByOther || (!state.recording && (!usable || !state.preview || state.shooting));
  const facing = $('#camFacing');
  if (facing) facing.disabled = lockedByOther || state.shooting || !usable || state.recording;
}

// 权限类错误与通讯录页同款：工具栏红色小字
function showCameraError(e) {
  const f = friendlyError(e);
  if (f === t('camera_perm_tip') || f === t('err_permission')) { state.permDenied = true; state.permKnown = true; }
  renderNotice(f);
}

let permCheckBusy = false;
async function refreshPermTip() {
  if (permCheckBusy) return;
  permCheckBusy = true;
  try {
    const g = await permGranted('camera');
    if (g !== null) { state.permKnown = true; state.permDenied = !g; }
    renderNotice();
  } finally { permCheckBusy = false; }
}

function waitFrame(ms) {
  return new Promise((resolve, reject) => {
    // 帧可能在指令返回前就已到达（设备启动成功后立即推送首帧）
    if (state.gotFrame) { resolve(); return; }
    if (frameTimer) { clearTimeout(frameTimer); frameTimer = null; }
    frameWaiter = resolve;
    frameRejecter = reject;
    frameTimer = setTimeout(() => {
      frameWaiter = null;
      frameRejecter = null;
      frameTimer = null;
      reject(new Error(t('camera_frame_timeout')));
    }, ms);
  });
}

// 相机预览帧经现有浏览器 WS 通道下发（设备 -> 服务端 -> 本页）。
// 帧格式：[0]=4 [1]=flags [2..]=JPEG；浏览器直接用 Blob URL 显示，不再经过 Base64。
let previewUrl = null;
// 清旧预览图：停/重开时撤销上一轮 Blob 并摘 src，旧缓存帧不得
// 冒充新一轮画面，gotFrame 只认新一轮到达的帧。
function clearPreviewImage() {
  if (previewUrl) { URL.revokeObjectURL(previewUrl); previewUrl = null; }
  const img = $('#camPreview');
  if (img) { img.removeAttribute('src'); img.classList.add('d-none'); }
  const empty = $('#camEmpty');
  if (empty) empty.classList.remove('d-none');
}
// 清本页预览缓存（停/启动失败/同步停/切设备）：观看者登记、代次、
// 旧图与等帧状态一并清，不留残留让下次开启误判已接管/已出帧；
// shareGen 清零后下轮轮询按后端真实代次重新同步。leftPreviewShare
// 由调用方按语义设置（主动停/失败后防自动重接管，同步停后不挡）。
function clearCameraLocalCache() {
  previewJoined = false; previewEpoch++;
  previewJoinRetryAt = 0;
  shareGen = 0;
  state.gotFrame = false;
  clearPreviewImage();
}
function onCameraFrame(u8) {
  if (!u8 || u8.byteLength < 3 || u8[0] !== 4) return;
  // 帧 fanout 给全部相机页：本页已停/未接管时不显示（另一端重开的
  // 画面由 share state 同步接管后才显示，按钮与画面状态一致）。
  if (!state.preview && !previewJoined) return;
  state.gotFrame = true;
  if (frameWaiter) {
    const r = frameWaiter;
    frameWaiter = null;
    frameRejecter = null;
    if (frameTimer) { clearTimeout(frameTimer); frameTimer = null; }
    r();
  }
  const img = $('#camPreview');
  if (!img) return;
  const blob = new Blob([u8.subarray(2)], { type: 'image/jpeg' });
  const url = URL.createObjectURL(blob);
  const old = previewUrl;
  previewUrl = url;
  img.onload = () => { if (old) URL.revokeObjectURL(old); };
  img.src = url;
  img.classList.remove('d-none');
  $('#camEmpty').classList.add('d-none');
}

const sock = createSocket({
  page: 'camera',
  onMessage(m) {
    if (m instanceof ArrayBuffer) onCameraFrame(new Uint8Array(m));
  },
});

window.addEventListener('beforeunload', () => { if (previewUrl) URL.revokeObjectURL(previewUrl); });

function updateButtons() {
  $('#camPreviewBtn').textContent = t(state.preview ? 'camera_preview_off' : 'camera_preview_on');
  $('#camPreviewBtn').classList.toggle('btn-outline-primary', !state.preview);
  $('#camPreviewBtn').classList.toggle('btn-outline-secondary', state.preview);
  $('#camRec').textContent = t(state.recording ? 'camera_record_stop' : 'camera_record_start');
  $('#camRec').classList.toggle('btn-danger', !state.recording);
  $('#camRec').classList.toggle('btn-outline-danger', state.recording);
  renderNotice();
}

const lockedByOther = () => (state.shooting && !state.mineShooting) || (state.recording && !state.mineRecording);
const shootingByOther = () => state.shooting && !state.mineShooting;

async function togglePreview() {
  // 录像中其他浏览器也可关预览全停（服务端先保存录像），只挡拍照中
  if (camBusy || shootingByOther() || state.shooting) return;
  const gen = camDeviceGen;
  const devId = devState.currentId;
  if (state.preview) previewStopping = true; // 先挡住新续租，再等在途加入/续租落地
  // 接管加入/续租在途时先等它落地再开关，避免 on 后到把已真停的预览重启
  if (previewJoinPromise) { try { await previewJoinPromise; } catch (_) {} }
  if (previewRenewPromise) { try { await previewRenewPromise; } catch (_) {} }
  // 等待期间切了设备：这次点击是针对旧设备的开关，不得落到新设备上
  // （尤其旧设备点停止、切后 state.preview 已清，会误变成开启新设备）。
  if (camStale(gen, devId)) return; // previewStopping 已由切设备复位，不动新设备的值
  if (camBusy) { previewStopping = false; return; }
  camBusy = true; camOpSeq++;
  const btn = $('#camPreviewBtn');
  btn.disabled = true;
  try {
    const on = !state.preview;
    if (!on) {
      previewStopping = true;
      try { await postData('/api/camera/preview', { on: false, fps: 4, viewerId, deviceId: devId }); }
      finally { if (!camStale(gen, devId)) previewStopping = false; }
      // 停止在途切设备：off 已按旧 deviceId 发出，旧收尾不得清新设备
      // 已接管的预览/置 leftPreviewShare 挡接管/藏新设备画面。
      if (camStale(gen, devId)) return;
      const wasRecording = state.recording;
      state.preview = false;
      state.recording = false; state.mineRecording = false; // 任一停全停：录像已随停预览保存停止
      clearCameraLocalCache();
      leftPreviewShare = true; // 本页已真停，不自动重接管；全停同步清位后下一路可接管
      msg(wasRecording ? t('camera_record_ok') : '');
      if (wasRecording) loadMedia();
    } else {
      msg(t('camera_starting'));
      state.gotFrame = false;
      clearPreviewImage();
      // 先登记观看者再发开启：设备首帧在指令返回前就回传，未登记时
      // onCameraFrame 会把首帧丢弃；若后续帧迟迟不来就一直等帧超时。
      previewJoined = true; leftPreviewShare = false;
      const started = await postData('/api/camera/preview', { on: true, fps: 4, facing: facing(), viewerId, deviceId: devId });
      if (started && typeof started.gen === 'number') shareGen = started.gen;
      if (camStale(gen, devId)) return; // 启动在途切设备：旧预览靠租约过期，不装到新设备
      state.recording = false; // 最新开启指令已先停录像（录像中重启预览时）
      previewJoined = true; leftPreviewShare = false;
      // 首次使用会在设备上弹出相机授权，等待时间要覆盖授权 + 相机启动首帧
      await waitFrame(45000);
      if (camStale(gen, devId)) {
        // 等待期间已切设备：旧设备预览靠租约过期，本页只清本地不发 off 真停别人
        previewJoined = false; previewEpoch++;
        $('#camPreview').classList.add('d-none');
        $('#camEmpty').classList.remove('d-none');
        return;
      }
      state.preview = true;
      state.permDenied = false; state.permKnown = true;
      msg(t('camera_previewing'));
      renderNotice();
    }
    updateButtons();
  } catch (e) {
    if (camStale(gen, devId)) return; // 旧设备失败/超时不覆盖新设备状态与提示
    if (!state.preview) {
      // 启动失败或等帧超时：清本地缓存并 leaveOnly 退本页观看者，
      // 不发 off 真停误停其他浏览器；本页是最后一个观看者时后端
      // 立即清 preview 缓存，下次点开启真下发 start 触发设备，
      // 不再 join 幽灵缓存等刷新页面才恢复。
      clearCameraLocalCache();
      leftPreviewShare = true;
      try { await postData('/api/camera/preview', { on: false, leaveOnly: true, viewerId, deviceId: devId }); } catch (_) {}
    }
    showCameraError(e);
    updateButtons();
  } finally {
    if (!camStale(gen, devId)) previewStopping = false;
    camBusy = false;
    updateButtons(); // 按当前（可能是新设备已接管的）状态重绘，不写旧状态
    setTimeout(() => { void pollShareState(); }, 0); // 操作后立即按后端真实状态清残留缓存
  }
}

async function shoot() {
  if (lockedByOther()) return;
  if (state.recording) { msg(t('camera_need_stop_record')); return; }
  if (!state.preview) { msg(t('camera_need_preview')); return; }
  if (camBusy) return;
  camBusy = true; camOpSeq++;
  const gen = camDeviceGen;
  const devId = devState.currentId;
  const btn = $('#camShot');
  btn.disabled = true;
  state.shooting = true; state.mineShooting = true;
  msg(t('camera_capturing'));
  try {
    const d = await postData('/api/camera/photo', { deviceId: devId, viewerId });
    if (camStale(gen, devId)) { if (d && d.id) loadMedia(); return; }
    // 设备拍照后会保留相机并自动恢复预览，这里保持预览状态即可
    msg(t('camera_ok'));
    if (d && d.id) await loadMedia();
  } catch (e) {
    if (!camStale(gen, devId)) showCameraError(e);
  } finally {
    state.shooting = false; state.mineShooting = false;
    camBusy = false;
    updateButtons();
  }
}

async function toggleRecord() {
  // 录像中任一端可停（A 开录像 B 也能停，停止同步全部）；
  // 未录像时开始仍受拍照中锁定挡。
  if (camBusy || state.shooting || (lockedByOther() && !state.recording)) return;
  camBusy = true; camOpSeq++;
  const gen = camDeviceGen;
  const devId = devState.currentId;
  const btn = $('#camRec');
  btn.disabled = true;
  try {
    if (!state.recording) {
      if (!state.preview) { msg(t('camera_need_preview')); return; }
      await postData('/api/camera/record', { action: 'start', deviceId: devId, viewerId });
      if (camStale(gen, devId)) return; // 在途切设备：不把旧设备录像态装到新设备
      state.recording = true; state.mineRecording = true;
      // 录像期间保持预览状态与画面可见，不隐藏预览图
      msg(t('camera_recording'));
    } else {
      msg(t('loading'));
      state.gotFrame = false;
      const d = await postData('/api/camera/record', { action: 'stop', deviceId: devId, viewerId });
      // 停止在途切设备：旧收尾不得清新设备已接管的录像态/覆盖提示；
      // 媒体列表是全局的，仍刷新让新录像出现。
      if (camStale(gen, devId)) { if (d && d.id) loadMedia(); return; }
      state.recording = false; state.mineRecording = false;
      msg(t('camera_record_ok'));
      if (d && d.id) await loadMedia();
      if (camStale(gen, devId)) return;
      // 设备停止录像后自动恢复预览，等一帧确认画面回来
      if (state.preview) waitFrame(15000).catch(() => {});
    }
    updateButtons();
  } catch (e) {
    if (!camStale(gen, devId)) showCameraError(e);
  } finally {
    camBusy = false;
    updateButtons();
  }
}

// ---------- 多浏览器共享：接管已开预览/录像，同步另一端开停 ----------
// 帧已由服务端 fanout 给全部相机页，接管只同步按钮/facing 并登记观看者，
// 不重启设备相机；任一端主动停止=真停，share state preview=false 时本页
// 必须同步停播放/按钮回未开启（leftPreviewShare 只挡接管、不挡同步停）。
// 本页操作中（camBusy）或轮询在途时本页又操作（camOpSeq 变化）都丢弃本轮
// 结果，下轮再同步，避免覆盖本页正在操作的状态。
function joinPreview(facingVal) {
  if (previewJoined || previewJoinPromise || Date.now() < previewJoinRetryAt) return;
  const epoch = previewEpoch;
  // joinOnly+gen：只加入当前这一路，另一端已停/已换路时服务端 409，
  // 迟到接管不复活预览；失败等 share state 轮询同步最新状态再决定。
  previewJoinPromise = postData('/api/camera/preview', { on: true, joinOnly: true, gen: shareGen, fps: 4, facing: facingVal, viewerId, deviceId: shareDeviceId || devState.currentId })
    .then(d => { if (d && typeof d.gen === 'number') shareGen = d.gen; if (epoch === previewEpoch && state.preview) previewJoined = true; })
    .catch(() => { previewJoinRetryAt = Date.now() + 2000; })
    .finally(() => { previewJoinPromise = null; });
}

// 观看者租约续租：预览中每 15 秒发同朝向 preview on join（服务端 TTL 45 秒），
// 已在预览同朝向只续租不重启相机；失败静默不打断预览、不刷消息，下轮再续。
// 切设备后 shareDeviceId 与当前设备不符（轮询同步前）不续，免得 on 到新设备。
function renewPreview() {
  // previewJoined 在启动等首帧期间已置位（state.preview 尚未 true），也要续租，
  // 否则等帧接近 45 秒时租约先过期被兜底停掉。
  if (!previewJoined || leftPreviewShare || previewStopping || previewRenewPromise) return;
  if (!shareDeviceId || shareDeviceId !== devState.currentId) return;
  previewRenewPromise = postData('/api/camera/preview', { on: true, joinOnly: true, gen: shareGen, fps: 4, facing: facing(), viewerId, deviceId: shareDeviceId })
    .then(d => { if (d && typeof d.gen === 'number') shareGen = d.gen; })
    .catch(() => { previewJoined = false; previewJoinRetryAt = 0; }) // 已停/已换路：轮询同步停或接管新一路，不复活
    .finally(() => { previewRenewPromise = null; });
}
setInterval(renewPreview, 15000);

function applyCameraShare(cam, deviceChanged = false) {
  if (!cam) return;
  const preview = !!cam.preview;
  const recording = !!cam.recording;
  // 代次变化=新一路预览（停后重开/切朝向）：清本页已停标记与旧
  // 观看者登记，按最新状态重新接管，不被 leftPreviewShare 永久挡住。
  if (typeof cam.gen === 'number' && cam.gen !== shareGen) {
    shareGen = cam.gen;
    leftPreviewShare = false;
    previewJoined = false; previewEpoch++;
    previewJoinRetryAt = 0;
  }
  if (!preview) leftPreviewShare = false;
  // 拍照状态同步：任一端拍照全部显示拍照中；成功计数递增同步
  // 成功提示并刷新媒体（首次同步只建基线，不误报历史拍照）。
  const shooting = !!cam.shooting;
  const shootingChanged = shooting !== state.shooting;
  state.shooting = shooting;
  if (shootingChanged && shooting) msg(t('camera_capturing'));
  if (typeof cam.photoSeq === 'number') {
    if (lastPhotoSeq !== null && cam.photoSeq > lastPhotoSeq && !deviceChanged) {
      msg(t('camera_ok'));
      loadMedia();
    }
    lastPhotoSeq = cam.photoSeq;
  }
  if (typeof cam.photoFailSeq === 'number') {
    if (lastPhotoFailSeq !== null && cam.photoFailSeq > lastPhotoFailSeq && !deviceChanged) {
      showCameraError(new Error(cam.photoError || 'camera photo failed'));
    }
    lastPhotoFailSeq = cam.photoFailSeq;
  }
  if (typeof cam.mineShooting === 'boolean') state.mineShooting = cam.mineShooting;
  if (typeof cam.mineRecording === 'boolean') state.mineRecording = cam.mineRecording;
  if (!recording) state.mineRecording = false;
  if (!shooting) state.mineShooting = false;
  // facing 只在预览/录像进行中同步：未开启时不覆盖用户预选的前/后置
  if ((preview || recording) && (cam.facing === 'front' || cam.facing === 'back')) {
    const sel = $('#camFacing');
    if (sel && sel.value !== cam.facing) sel.value = cam.facing;
  }
  let changed = shootingChanged; // 拍照完成释放按钮同步重绘
  let recStopped = false;
  if (recording !== state.recording) {
    state.recording = recording;
    changed = true;
    if (!recording) recStopped = true;
  }
  if (preview && !state.preview && !leftPreviewShare) {
    state.preview = true;
    changed = true;
    msg(t(recording ? 'camera_recording' : 'camera_previewing'));
  } else if (!preview && (state.preview || previewJoined)) {
    const wasPreview = state.preview;
    state.preview = false;
    clearCameraLocalCache(); // 同步停清旧图/登记缓存，旧帧不冒充下一路
    if (typeof cam.gen === 'number') shareGen = cam.gen;
    if (wasPreview) {
      changed = true;
      if (!recStopped) msg('');
    }
  }
  if (preview && state.preview) {
    // 预览已在跑即相机权限已授予；登记观看者租约供续租/过期兜底判断
    state.permKnown = true; state.permDenied = false;
    joinPreview((cam.facing === 'front' || cam.facing === 'back') ? cam.facing : facing());
  }
  if (recording && changed && state.preview) msg(t('camera_recording'));
  if (recStopped && !deviceChanged) {
    msg(t('camera_record_ok'));
    loadMedia();
  }
  if (changed) updateButtons();
  else renderNotice();
}

let sharePollBusy = false;
async function pollShareState() {
  if (sharePollBusy || camBusy) return;
  sharePollBusy = true;
  const seq = camOpSeq;
  const devId = devState.currentId;
  try {
    const r = await api('/api/share/state?viewerId=' + encodeURIComponent(viewerId));
    const j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) return;
    const d = j.data || j; // 兼容 {ok,data:{...}} 与扁平 {ok,camera,...} 两种结构
    if (camBusy || seq !== camOpSeq || devId !== devState.currentId) return;
    if (d && d.deviceId && d.deviceId !== devId) return; // 同会话他标签切设备：旧响应不串状态
    const deviceChanged = devId !== shareDeviceId;
    if (deviceChanged) {
      shareDeviceId = devId;
      leftPreviewShare = false;
      previewJoined = false; previewEpoch++;
    }
    applyCameraShare(d && d.camera, deviceChanged);
  } catch (_) {
    // 服务端未就绪/离线：静默保留本页状态，下轮再试，不刷错误消息
  } finally { sharePollBusy = false; }
}

function tile(it, idx) {
  const col = document.createElement('div');
  col.className = 'col-6 col-md-4 col-lg-3 col-xl-2';
  const box = document.createElement('div');
  box.className = 'cam-media-tile';
  box.title = it.name || '';
  if (it.kind === 'photo') {
    const img = document.createElement('img');
    img.loading = 'lazy';
    img.src = '/api/media/file/' + encodeURIComponent(it.id);
    img.alt = it.name || '';
    box.appendChild(img);
  } else {
    // 视频缩略图：<video preload=metadata> + #t=0.1 让浏览器取首帧
    // 渲染（服务端 ServeContent 支持 Range，只拉元数据与首帧附近
    // 数据，不整文件下载）；解不了的编码首帧为空，仍有徽标+▶ 兜底。
    const v = document.createElement('video');
    v.preload = 'metadata';
    v.muted = true;
    v.playsInline = true;
    v.src = '/api/media/file/' + encodeURIComponent(it.id) + '#t=0.1';
    const badge = document.createElement('span');
    badge.className = 'badge text-bg-dark cam-badge';
    badge.textContent = t('gallery_video');
    const play = document.createElement('span');
    play.className = 'display-6 cam-play';
    play.textContent = '▶';
    box.append(v, badge, play);
  }
  const time = document.createElement('div');
  time.className = 'cam-media-time';
  const devLabel = it.deviceName || (it.deviceId && it.deviceId !== 'unknown' ? it.deviceId.slice(0, 8) : t('media_device_unknown'));
  time.textContent = devLabel + ' · ' + fmtTime(it.createdAt ? new Date(it.createdAt).getTime() : 0) + ' · ' + fmtSize(it.size);
  box.appendChild(time);

  const acts = document.createElement('div');
  acts.className = 'cam-acts';
  const dl = document.createElement('button');
  dl.className = 'btn btn-sm btn-dark';
  dl.type = 'button';
  dl.textContent = t('download');
  dl.onclick = e => { e.stopPropagation(); downloadMedia(it); };
  acts.appendChild(dl);
  box.appendChild(acts);

  const del = document.createElement('button');
  del.className = 'btn btn-sm btn-outline-danger cam-del';
  del.type = 'button';
  del.textContent = '×';
  del.title = t('camera_delete');
  del.onclick = e => { e.stopPropagation(); removeMedia(it); };
  box.appendChild(del);

  const chk = makeCheck(camSelected.has(it.id), on => { on ? camSelected.add(it.id) : camSelected.delete(it.id); syncCamBatch(); });
  chk.classList.add('bb-check');
  box.appendChild(chk);
  const no = document.createElement('span');
  no.className = 'badge text-bg-dark bb-no';
  no.textContent = String(idx + 1);
  box.appendChild(no);
  box.onclick = () => openMedia('/api/media/file/' + encodeURIComponent(it.id), it.kind === 'video' ? 'video' : 'image', it.name);
  col.appendChild(box);
  col._refs = { box, time, dl, del, chk, no };
  return col;
}

// 瓦片按 id 复用：renderMedia（搜索/全选/语言/条数/拍照录像完成/5 秒
// 签名变化）不再全量重建 img/video 元素，避免全部缩略图重新解码、
// 视频重新拉元数据首帧。复用时只更新文案/勾选/序号/事件绑定的新项。
const camTileCache = new Map();
function updateTile(col, it, idx) {
  const r = col._refs;
  r.box.title = it.name || '';
  const devLabel = it.deviceName || (it.deviceId && it.deviceId !== 'unknown' ? it.deviceId.slice(0, 8) : t('media_device_unknown'));
  r.time.textContent = devLabel + ' · ' + fmtTime(it.createdAt ? new Date(it.createdAt).getTime() : 0) + ' · ' + fmtSize(it.size);
  r.dl.textContent = t('download');
  r.dl.onclick = e => { e.stopPropagation(); downloadMedia(it); };
  r.del.title = t('camera_delete');
  r.del.onclick = e => { e.stopPropagation(); removeMedia(it); };
  r.chk.checked = camSelected.has(it.id);
  r.chk.onchange = () => { r.chk.checked ? camSelected.add(it.id) : camSelected.delete(it.id); syncCamBatch(); };
  r.no.textContent = String(idx + 1);
  const badge = r.box.querySelector('.cam-badge');
  if (badge) badge.textContent = t('gallery_video');
  r.box.onclick = () => openMedia('/api/media/file/' + encodeURIComponent(it.id), it.kind === 'video' ? 'video' : 'image', it.name);
  return col;
}

// 下载已保存媒体：流式读计数，消息位实时显示已下/总量与自适应速度。
async function downloadMedia(it) {
  const name = it.name || 'media';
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
  if (!confirm(t('camera_delete_confirm'))) return;
  try {
    await postData('/api/media/delete', { id: it.id });
    await loadMedia();
  } catch (e) {
    msg(friendlyError(e));
  }
}

function renderMedia() {
  const grid = $('#camMediaGrid');
  if (!grid) return;
  const rows = camRows();
  $('#camMediaEmpty').classList.toggle('d-none', rows.length > 0);
  // 清掉已删除项的瓦片缓存（搜索过滤掉的仍在 items 里，保留复用）
  const alive = new Set(state.items.map(x => x.id));
  for (const id of [...camTileCache.keys()]) if (!alive.has(id)) camTileCache.delete(id);
  const keep = new Set();
  rows.forEach((it, idx) => {
    let col = camTileCache.get(it.id);
    if (col) updateTile(col, it, idx);
    else { col = tile(it, idx); camTileCache.set(it.id, col); }
    keep.add(col);
    // 已在正确位置不动（移动 video 节点可能重拉元数据），位置不对才插入
    if (grid.children[idx] !== col) grid.insertBefore(col, grid.children[idx] || null);
  });
  for (const col of [...grid.children]) if (!keep.has(col)) col.remove();
  $('#camCount').textContent = String(rows.length);
  syncCamBatch();
}

async function loadMedia() {
  try {
    // /api/media 直接返回 {items:[...]}（不是 {ok,data} 包装），不能用 getData（它会取 .data，列表恒为空）
    const r = await api('/api/media?source=camera');
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const d = await r.json().catch(() => ({}));
    state.items = (d && d.items) || [];
    renderMedia();
  } catch (e) {
    state.items = [];
    renderMedia();
    msg(friendlyError(e));
  }
}

$('#camPreviewBtn').onclick = togglePreview;
$('#camFacing').onchange = async () => {
  if (!state.preview || state.recording || state.shooting || lockedByOther() || camBusy) return;
  const gen = camDeviceGen;
  const devId = devState.currentId;
  previewStopping = true; // 先挡住新续租，再等在途加入/续租落地
  if (previewJoinPromise) { try { await previewJoinPromise; } catch (_) {} }
  if (previewRenewPromise) { try { await previewRenewPromise; } catch (_) {} }
  if (camStale(gen, devId)) return; // 等待期间切设备：不把朝向重启发到新设备（previewStopping 已由切设备复位）
  if (!state.preview || state.recording || camBusy) { previewStopping = false; return; }
  camBusy = true; camOpSeq++;
  msg(t('camera_starting'));
  state.gotFrame = false;
  clearPreviewImage();
  previewStopping = true; // 切朝向期间不发续租 on，避免与朝向重启交叉
  try {
    const started = await postData('/api/camera/preview', { on: true, fps: 4, facing: facing(), viewerId, deviceId: devId });
    if (started && typeof started.gen === 'number') shareGen = started.gen;
    if (camStale(gen, devId)) return;
    previewJoined = true;
    await waitFrame(45000);
    if (!camStale(gen, devId)) msg(t('camera_previewing'));
  } catch (e) {
    if (camStale(gen, devId)) return; // 旧设备切朝向失败不关新设备已接管预览
    state.preview = false;
    clearCameraLocalCache();
    leftPreviewShare = true;
    try { await postData('/api/camera/preview', { on: false, leaveOnly: true, viewerId, deviceId: devId }); } catch (_) {}
    showCameraError(e);
  } finally {
    if (!camStale(gen, devId)) previewStopping = false;
    camBusy = false;
  }
  updateButtons();
};
$('#camShot').onclick = shoot;
bindEnterSearch($('#camSearch'), v => { camQuery = v.toLowerCase(); renderMedia(); });
['input','change'].forEach(ev => $('#camLimit').addEventListener(ev, renderMedia));
$('#camSelectAll').onchange = e => { camRows().forEach(x => e.target.checked ? camSelected.add(x.id) : camSelected.delete(x.id)); renderMedia(); };
$('#camBatchDel').onclick = async () => {
  const sel = state.items.filter(x => camSelected.has(x.id));
  const r = await batchDelete(sel, it => postData('/api/media/delete', { id: it.id }));
  if (!r) return;
  camSelected.clear();
  await loadMedia();
  msg(batchResultText(r));
};
$('#camRec').onclick = toggleRecord;
onLangChange(() => { updateButtons(); renderMedia(); renderNotice(); });
onDevicesChange(() => { renderNotice(); refreshPermTip(); });
onDeviceChange(() => {
  // 切设备只本地停播放/清状态，不发 off：off 是真停，会误停旧设备上其他
  // 浏览器正在看的预览；唯一观看者也靠租约过期/服务端兜底。新设备预览/
  // 录像状态由 share/state 轮询接管同步（shareDeviceId 轮询时更新，
  // 此前续租因设备不符被挡，不会 on 到新设备）。
  // 代次递增作废旧设备在途停止/启动收尾；等首帧的等待立即拒绝释放
  // camBusy，不让新设备操作被旧设备 45 秒等帧堵住（拒绝走代次守卫）。
  camDeviceGen++;
  previewStopping = false;
  if (frameRejecter) {
    const reject = frameRejecter;
    frameWaiter = null; frameRejecter = null;
    if (frameTimer) { clearTimeout(frameTimer); frameTimer = null; }
    reject(new Error(t('camera_frame_timeout')));
  }
  state.preview = false;
  state.recording = false;
  state.shooting = false; state.mineShooting = false; state.mineRecording = false;
  shareGen = 0; lastPhotoSeq = null; lastPhotoFailSeq = null;
  state.gotFrame = false;
  state.permKnown = false; state.permDenied = false;
  clearCameraLocalCache();
  leftPreviewShare = false;
  updateButtons();
});
window.addEventListener('beforeunload', () => {
  // 关页不发 off：主动点停止才真停，离开靠观看者租约过期兜底，不误停别人
  sock.close();
});

  await initI18n();
updateButtons();
  await fetchDevices();
renderNotice();
refreshPermTip();
pollShareState();
setInterval(pollShareState, 2000);
// 标签页冻结回前台：立即续预览观看者租约（冻结期间可能已过期被
// 清，预览还在跑则 joinOnly 重新登记，已停则续租失败清本地登记）
// 并立即刷新共享状态同步另一端开停/拍照/录像，不等 2 秒轮询；
// WS 探活重连由 createSocket 统一处理。
onWake(() => { renewPreview(); void pollShareState(); });
  await loadMedia();
// 已保存媒体实时自动刷新：文件夹有变动时卡片自动更新（5 秒轮询，签名不变不重绘）
setInterval(async () => {
  if (document.hidden) return;
  try {
    const r = await api('/api/media?source=camera');
    if (!r.ok) return;
    const d = await r.json().catch(() => ({}));
    const items = (d && d.items) || [];
    const sig = items.map(i => i.id + ':' + (i.size || 0)).join(',');
    if (sig !== state.items.map(i => i.id + ':' + (i.size || 0)).join(',')) {
      state.items = items;
      renderMedia();
    }
  } catch (_) {}
}, 5000);
})();
