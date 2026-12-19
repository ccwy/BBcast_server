// 设备能力接口封装：统一处理鉴权、错误提示与 {ok,data,reason} 结构。
import { api } from './auth.js';
import { t } from './i18n.js';

async function read(r) {
  let j = null;
  try { j = await r.json(); } catch (_) {}
  if (!r.ok) throw new Error((j && j.reason) || ('HTTP ' + r.status));
  if (!j || j.ok === false) throw new Error((j && j.reason) || 'device error');
  return j.data || {};
}

// 把设备/服务端返回的原始错误翻译成用户能看懂的提示：
// 未授权、设备离线、无设备、超时、网络异常各给一条明确说明，而不是直接抛 Permission Denial。
// 设备端权限原因 -> 各页统一的提示文案（通讯录页同款：工具栏红色小字，见各页 *Msg）。
// 设备回中文标签或原因码都映射到多语言键，不再原样透传中文/原因码（如 no_record_audio）。
const PERM_TIP_BY_LABEL = {
  '通讯录': 'contacts_perm_tip', '通讯录写入': 'contacts_perm_tip',
  '短信': 'sms_perm_tip', '短信读取': 'sms_perm_tip', '短信发送': 'sms_perm_tip',
  '通话记录': 'calls_perm_tip', '通话记录写入': 'calls_perm_tip',
  '相册': 'gallery_perm_tip', '所有文件访问权限': 'files_perm_tip',
  '麦克风': 'rec_perm_tip', '录音': 'rec_perm_tip',
  '相机': 'camera_perm_tip', '定位': 'loc_perm_tip', '安装应用': 'install_perm_tip',
};
// 服务端/客户端返回的中文（或英文原因码）错误 -> 多语言键。服务端 writeErr 与
// 客户端指令异常目前回的是中文原文，英文界面直接透传会露中文；这里按语义分组
// 映射，顺序敏感（具体的在前）。未命中的原文仍透传，保留诊断信息。
const REASON_MAP = [
  [/尝试过于频繁|入网尝试过于频繁/, 'err_srv_too_frequent'],
  [/用户名或密码错误/, 'err_srv_bad_credentials'],
  [/登录失败/, 'err_srv_login_failed'],
  [/系统已初始化/, 'err_srv_initialized'],
  [/用户名 3-64 位/, 'err_srv_user_pass_len'],
  [/用户名至少 3 位/, 'err_srv_username_len'],
  [/用户名已存在/, 'err_srv_username_taken'],
  [/新密码 1-256 位/, 'err_srv_new_password_len'],
  [/用户名或密码过长/, 'err_srv_user_pass_len'],
  [/账号不存在/, 'err_srv_account_missing'],
  [/当前密码不正确/, 'err_srv_current_password'],
  [/生成密码失败/, 'err_srv_password_gen_failed'],
  [/设备已被吊销/, 'err_srv_device_revoked'],
  [/设备数量已达上限/, 'err_srv_device_limit'],
  [/服务端证书已更换/, 'err_srv_cert_changed'],
  [/生成入网码失败|缺少公钥|公钥无效|创建设备失败/, 'err_srv_enroll_failed'],
  [/证书年限/, 'err_srv_cert_years'],
  [/生成自签证书失败/, 'err_srv_cert_gen_failed'],
  [/上传解析失败|上传文件过多|上传文件为空|上传文件过大/, 'err_srv_cert_upload_failed'],
  [/缺少(证书|私钥)文件/, 'err_srv_cert_missing_file'],
  [/无过渡链/, 'err_srv_cert_no_chain'],
  [/证书不存在|证书记录不存在|没有待更换证书/, 'err_srv_not_found'],
  [/证书已过期|证书尚未生效|该证书已过期|该证书尚未生效/, 'err_srv_cert_expired'],
  [/证书与私钥不配对|公钥不一致|私钥无法识别|私钥被口令加密|私钥类型|没有可识别的私钥|没有可识别的证书|证书无法识别|PEM 中无/, 'err_srv_cert_mismatch'],
  [/证书名称已存在|证书名称不合法|请换一个名称|不能含控制字符|须为1-64字/, 'err_srv_name_invalid'],
  [/使用中的证书不能删除|该证书正在使用中|与当前证书相同|无需更换|证书是 CA|ExtKeyUsage|KeyUsage|签名算法过弱|RSA .*不合规|ECDSA 曲线不支持|证书链过长|证书记录已达上限|证书目录|服务端私钥不可用|删除.*证书.*失败|保存已删除记录标记失败/, 'err_srv_cert_invalid'],
  [/证书指纹不合法|which 不合法|请求体不合法/, 'err_srv_cert_invalid'],
  [/标题和内容不能都为空/, 'err_srv_notify_empty'],
  [/标题或内容过长/, 'err_srv_notify_long'],
  [/弹窗和通知栏至少选一个/, 'err_srv_notify_mode'],
  [/待发通知过多/, 'err_srv_notify_pending_full'],
  [/通知记录不存在/, 'err_srv_not_found'],
  [/管道已禁用/, 'err_srv_pipeline_disabled'],
  [/请填写客户端 APK 下载地址/, 'err_srv_apk_url_missing'],
  [/已有客户端下载任务/, 'err_srv_upload_busy'],
  [/下载地址|只支持 http|重定向|解析下载域名|解析 GitHub|查询 GitHub|下载域名 .* 无 .* 地址/, 'err_srv_download_invalid'],
  [/下载内容不是|下载内容过小|下载不完整|校验和不匹配|ZIP 结构损坏|校验安装包失败|解压下载响应失败|响应不是 GitHub/, 'err_srv_apk_invalid'],
  [/已成功下载 .* 其余失败/, 'err_srv_download_failed'],
  [/没有可下载的|没有 \.apk|没有可下载|APK 资产过多/, 'err_srv_apk_missing'],
  [/下载失败|分段下载|下载停滞/, 'err_srv_download_failed'],
  [/设备长时间未响应/, 'err_srv_push_no_response'],
  [/保存安装包失败|创建临时安装包失败|写入安装包失败|读取临时安装包失败|安装包不存在|pm install|未安装目标版本|sha256 不一致|校验失败/, 'err_srv_install_failed'],
  [/该设备已在服务端录音/, 'err_srv_recording_busy'],
  [/当前没有服务端录音/, 'err_srv_no_recording'],
  [/录音启动失败|麦克风启动失败/, 'err_srv_rec_start_failed'],
  [/轨迹记录中/, 'err_srv_track_recording'],
  [/轨迹不存在|轨迹不属于|当前没有正在记录的轨迹/, 'err_srv_track_missing'],
  [/上传任务过多/, 'err_srv_upload_busy'],
  [/分片过大/, 'err_srv_chunk_large'],
  [/任务不存在或已过期/, 'err_srv_not_found'],
  [/升级包.*不存在|升级包目录.*没有/, 'err_srv_apk_missing'],
  [/打开升级包失败|保存升级包失败|登记制品失败|创建推送记录失败/, 'err_srv_save_failed'],
  [/保存分片失败|保存文件失败|登记文件失败|保存失败/, 'err_srv_save_failed'],
  [/删除设备失败/, 'err_srv_delete_failed'],
  [/修改失败/, 'err_srv_modify_failed'],
  [/创建失败/, 'err_srv_create_failed'],
  [/设备名无效|名称过长|名称不能为空|配置项名称/, 'err_srv_name_invalid'],
  [/文件无效|文件名无效|路径或文件名无效|号码或内容无效|姓名或号码无效|联系人信息无效|缺少有效的|设备 ID 无效|key 过长|通知 ID 过长|缺少通知 ID|请求无效/, 'err_srv_invalid_request'],
  // 客户端指令异常（中文原文）
  [/设备没有前置摄像头/, 'err_dev_no_front_camera'],
  [/设备没有后置摄像头/, 'err_dev_no_back_camera'],
  [/设备没有可用相机|设备不支持 Camera2|设备不支持录像配置/, 'err_dev_no_camera'],
  [/正在录像/, 'err_dev_camera_busy'],
  [/正在拍照/, 'camera_capturing'],
  [/预览已关闭/, 'camera_preview_off'],
  [/请先开启预览/, 'err_dev_camera_no_preview'],
  [/相机|拍照|录像失败|预览暂无|当前没有进行中的录像/, 'err_dev_camera_failed'],
  [/定位服务未开启/, 'err_dev_location_off'],
  [/不支持定位服务|定位启动失败/, 'err_dev_location_failed'],
  [/虚拟屏需要 Android 10/, 'err_dev_virtual_sdk'],
  [/虚拟屏需要先.*ADB/, 'err_dev_virtual_adb'],
  [/虚拟屏/, 'err_dev_virtual_failed'],
  [/开启屏幕共享|屏幕采集不可用|截屏需要|截屏失败|截图/, 'err_dev_screen_auth'],
  [/无障碍服务已断开/, 'err_dev_screen_auth'],
  [/文件不存在|目标目录不存在|图片不存在/, 'err_dev_file_missing'],
  [/文件过大/, 'err_dev_file_too_large'],
  [/未找到该联系人/, 'err_dev_contact_missing'],
  [/应用不存在|应用未安装/, 'err_dev_app_missing'],
  [/没有可启动的入口/, 'err_dev_app_no_entry'],
  [/短信服务不可用|短信内容为空/, 'err_dev_sms_unavailable'],
  [/不允许删除/, 'err_dev_path_forbidden'],
  [/不允许粘贴到外部存储之外|不允许复制\/移动外部存储之外/, 'err_dev_path_forbidden'],
  [/不能把文件夹粘贴到它自己里面/, 'err_dev_into_itself'],
  [/不允许复制\/移动符号链接/, 'err_dev_symlink'],
  [/已在目标目录/, 'err_dev_same_dir'],
  [/同名文件已存在/, 'err_dev_file_exists'],
  [/复制失败|复制不完整|创建目录失败|无法读取目录/, 'err_dev_copy_failed'],
  [/移动失败/, 'err_dev_move_failed'],
  [/重命名失败|同名文件已存在|无法重命名/, 'err_dev_rename_failed'],
  [/删除失败|未删除任何内容/, 'err_dev_delete_failed'],
  [/上传任务已失效|上传租约续期失败|未下发上传任务/, 'err_dev_upload_expired'],
  [/拒绝了已配对的 ADB 密钥/, 'err_dev_adb_repair'],
  [/无线 ADB|无线调试|无线 shell|ADB 配对|SPAKE2/, 'err_dev_adb_failed'],
  [/浏览器不支持 WebRTC/, 'err_rtc_unsupported'],
  [/WebRTC 连接超时/, 'err_rtc_timeout'],
  [/通道关闭/, 'err_rtc_channel_closed'],
  [/未回 answer/, 'err_rtc_no_answer'],
  [/RTC 未就绪/, 'err_rtc_not_ready'],
  [/设备 RTC .*失败|RTC error/, 'err_rtc_failed'],
  [/APK 资产过多/, 'err_srv_apk_missing'],
  [/TURN 启动失败/, 'err_rtc_failed'],
  [/getMediaProjection|无法读取截屏缓冲/, 'err_dev_screen_auth'],
  [/上传媒体失败|申请上传租约失败|服务端上传进度/, 'err_srv_save_failed'],
  [/解析到内网/, 'err_srv_download_invalid'],
  [/关闭系统应用/, 'err_permission'],
  [/关闭失败|关闭应用需要/, 'err_unknown'],
  [/写入临时文件失败|创建临时文件失败|创建升级包目录失败|读取升级包目录失败/, 'err_srv_save_failed'],
  [/写入失败|写入联系人失败|创建联系人失败/, 'err_srv_save_failed'],
  [/包名无效|非法包名|缺少包名/, 'err_srv_invalid_request'],
  [/只收到 .* 字节/, 'err_srv_install_failed'],
  [/图片尺寸不合法|无法读取视频缩略图/, 'err_dev_camera_failed'],
  [/已取消/, 'err_unknown'],
  [/录像时间过短/, 'err_dev_camera_failed'],
  [/文件读取提前结束/, 'err_dev_file_missing'],
  [/未知错误/, 'err_unknown'],
  [/ADB 私钥不是/, 'err_dev_adb_failed'],
  [/系统应用无法卸载/, 'err_permission'],
  [/缺少.*(文件|号码|路径|ID|联系人)/, 'err_srv_invalid_request'],
  [/设备返回错误/, 'err_unknown'],
  [/音频帧长度异常|音频引擎握手|音频握手类型/, 'err_srv_rec_start_failed'],
  // 英文原因码（中文界面同样翻译）
  [/^(method not allowed|bad json|missing id|offset mismatch)$/, 'err_srv_invalid_request'],
  [/^(track not found)$/, 'err_srv_track_missing'],
  [/^(device error|failed|unknown op.*|unsupported permission.*)$/, 'err_unknown'],
  [/^(empty_recording|empty_pcm)$/, 'err_srv_rec_start_failed'],
  [/^(upload_failed)$/, 'err_srv_save_failed'],
  [/^(virtual_start_failed)$/, 'err_dev_virtual_failed'],
  [/^adb_wireless_/, 'err_dev_adb_failed'],
  [/^(turn credentials failed)$/, 'err_rtc_failed'],
  [/^(owner only)$/, 'err_srv_owner_only'],
  [/^(invalid server address)$/, 'err_srv_addr_invalid'],
  [/^(cross-site request (rejected|forbidden)|cross-origin request rejected|cross-tenant access|unauthorized|device auth required|bad key|bad signature|signature expired|op not allowed)$/, 'err_permission'],
  [/^(device offline)$/, 'err_device_offline'],
  [/^(not found|page not found|login not found|setup not found|unknown artifact|unknown push|no artifact|artifact not found|artifact file missing|file missing)$/, 'err_srv_not_found'],
  [/^(nothing to update|bad request|missing path|invalid package|bad kind|bad action|bad host|bad offset|offset required|bad timestamp|bad fetch id|bad upload id|lease action required|no files)$/, 'err_srv_invalid_request'],
  [/^(name required)$/, 'err_srv_name_invalid'],
  [/^(upload metadata mismatch|upload already started|upload not started|task already has chunks|upload id mismatch|device\/task mismatch|upload owner mismatch|upload target mismatch)$/, 'err_srv_upload_busy'],
  [/^(task expired, restart upload|upload state lost, restart upload)$/, 'err_dev_upload_expired'],
  [/^(read body failed|read upload failed|save failed|open failed|write failed|open part failed|no artifact to retry)$/, 'err_srv_save_failed'],
  [/^(recording unavailable)$/, 'err_srv_no_recording'],
];
export function friendlyError(e) {
  const s = String((e && e.message) || e || '');
  if (s === 'no_record_audio' || s === 'no_permission') return t(s === 'no_record_audio' ? 'rec_perm_tip' : 'err_permission');
  if (s === 'mic_silent') return t('audio_err_mic_silent');
  const label = (s.match(/设备未授予「([^」]+)」/) || [])[1];
  if (label && PERM_TIP_BY_LABEL[label]) return t(PERM_TIP_BY_LABEL[label]);
  if (/设备未授予相机权限|未允许使用摄像头/.test(s)) return t('camera_perm_tip');
  for (const [re, key] of REASON_MAP) if (re.test(s)) return t(key);
  if (/notallowederror|permission denied by browser/i.test(s)) return t('rec_browser_mic_perm');
  if (/permission denied|permission denial|requires android\.permission|securityexception|not granted|未授予|没有.*权限|权限/i.test(s)) return t('err_permission');
  if (/device offline|设备离线/i.test(s)) return t('err_device_offline');
  if (/no device|unknown device|device not found|暂无设备/i.test(s)) return t('err_no_device');
  if (/timeout|timed out|超时/i.test(s)) return t('err_device_timeout');
  if (/failed to fetch|networkerror|network error/i.test(s)) return t('err_network');
  return s || t('err_unknown');
}

/** 当前设备某权限是否已授予（读设备上报 state.perms）：true/false，未上报/离线返回 null 不误报。 */
export async function permGranted(id) {
  try {
    const r = await api('/api/state?scope=perms');
    if (!r.ok) return null;
    const j = await r.json().catch(() => ({}));
    if (j.offline || !Array.isArray(j.perms)) return null;
    const p = j.perms.find(x => x.id === id);
    return p ? !!p.granted : null;
  } catch (_) { return null; }
}

/** 多个权限任一已授予即 true（如相册在低版本安卓合并为 storage）；都未上报返回 null。 */
export async function permGrantedAny(ids) {
  try {
    const r = await api('/api/state?scope=perms');
    if (!r.ok) return null;
    const j = await r.json().catch(() => ({}));
    if (j.offline || !Array.isArray(j.perms)) return null;
    const found = ids.map(id => j.perms.find(x => x.id === id)).filter(Boolean);
    if (!found.length) return null;
    return found.some(p => !!p.granted);
  } catch (_) { return null; }
}

export async function getData(url, params) {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== null && v !== '') q.set(k, v);
  }
  const s = q.toString();
  return read(await api(url + (s ? '?' + s : '')));
}

export async function postData(url, body, signal) {
  return read(await api(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
    signal,
  }));
}

export async function postFormData(url, formData) {
  return read(await api(url, { method: 'POST', body: formData }));
}
