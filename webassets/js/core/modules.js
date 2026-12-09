// 模块注册表：导航（品牌/tab/面包屑）与后续新增模块都从这里生成
export const MODULES = [
  { id: 'live', path: '/', i18nKey: 'tab_live' },
  { id: 'location', path: '/location', i18nKey: 'tab_location' },
  { id: 'upload', path: '/upload', i18nKey: 'tab_upload' },
  { id: 'devices', path: '/devices', i18nKey: 'tab_devices' },
  { id: 'camera', path: '/camera', i18nKey: 'tab_camera' },
  { id: 'gallery', path: '/gallery', i18nKey: 'tab_gallery' },
  { id: 'sms', path: '/sms', i18nKey: 'tab_sms' },
  { id: 'calls', path: '/calls', i18nKey: 'tab_calls' },
  { id: 'contacts', path: '/contacts', i18nKey: 'tab_contacts' },
  { id: 'files', path: '/files', i18nKey: 'tab_files' },
  { id: 'apps', path: '/apps', i18nKey: 'tab_apps' },
];

export const moduleById = id => MODULES.find(m => m.id === id);
