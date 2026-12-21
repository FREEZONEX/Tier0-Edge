export const I18nEnum = {
  EnUS: 'en-US',
  ZhCN: 'zh-CN',
  JaJP: 'ja-JP',
  KoKR: 'ko-KR',
  ThTH: 'th-TH',
  RuRU: 'ru-RU',
} as const;
export type I18nEnum = (typeof I18nEnum)[keyof typeof I18nEnum];

export const defaultLanguage = I18nEnum.EnUS;
export const languageOptions = [
  { id: 2, value: I18nEnum.EnUS, label: 'English' },
  { id: 1, value: I18nEnum.ZhCN, label: '简体中文' },
  { id: 3, value: I18nEnum.JaJP, label: '日本語' },
  { id: 4, value: I18nEnum.KoKR, label: '한국어' },
  { id: 5, value: I18nEnum.ThTH, label: 'ไทย' },
  { id: 6, value: I18nEnum.RuRU, label: 'Русский' },
];

export function normalizeSupportedLanguage(value: unknown) {
  if (typeof value !== 'string') return;
  const language = value.trim().toLowerCase().split(/[-_]/)[0];
  return languageOptions.find(({ value }) => value.split('-')[0] === language)?.value;
}

export function resolveLanguage(...preferences: unknown[]) {
  return preferences.map(normalizeSupportedLanguage).find(Boolean) || defaultLanguage;
}
