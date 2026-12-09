// 模块注册表：导航（品牌/tab/面包屑）与后续新增模块都从这里生成
export const MODULES = [
  { id: 'live', path: '/', i18nKey: 'tab_live' },
  { id: 'location', path: '/location', i18nKey: 'tab_location' },
  { id: 'upload', path: '/upload', i18nKey: 'tab_upload' },
  { id: 'devices', path: '/devices', i18nKey: 'tab_devices' },
];

export const moduleById = id => MODULES.find(m => m.id === id);
