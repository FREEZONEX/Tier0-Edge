import localZhCN from '@/locale/zh-CN.json';
import localEnUS from '@/locale/en-US.json';
import localJaJP from '@/locale/ja-JP.json';
import localKoKR from '@/locale/ko-KR.json';
import localThTH from '@/locale/th-TH.json';
import localRuRU from '@/locale/ru-RU.json';
import { I18nEnum } from './languages';
import { getSessionHint } from '@/utils/auth-token';
import { LOGIN_URL } from '@/common-types/constans.ts';

export type I18nData = { [x: string]: string };

export const localSources: Record<I18nEnum, I18nData> = {
  'zh-CN': localZhCN,
  'en-US': localEnUS,
  'ja-JP': localJaJP,
  'ko-KR': localKoKR,
  'th-TH': localThTH,
  'ru-RU': localRuRU,
};

const publicI18nPaths = new Set(['/', '/403', '/404', '/share', '/cli-auth', LOGIN_URL, '/license-activation']);

// antd 所有语言包
const antSources: Record<string, () => Promise<any>> = {
  ar_EG: () => import('antd/es/locale/ar_EG'),
  az_AZ: () => import('antd/es/locale/az_AZ'),
  bg_BG: () => import('antd/es/locale/bg_BG'),
  bn_BD: () => import('antd/es/locale/bn_BD'),
  by_BY: () => import('antd/es/locale/by_BY'),
  ca_ES: () => import('antd/es/locale/ca_ES'),
  cs_CZ: () => import('antd/es/locale/cs_CZ'),
  da_DK: () => import('antd/es/locale/da_DK'),
  de_DE: () => import('antd/es/locale/de_DE'),
  el_GR: () => import('antd/es/locale/el_GR'),
  en_GB: () => import('antd/es/locale/en_GB'),
  en_US: () => import('antd/es/locale/en_US'),
  es_ES: () => import('antd/es/locale/es_ES'),
  et_EE: () => import('antd/es/locale/et_EE'),
  fa_IR: () => import('antd/es/locale/fa_IR'),
  fi_FI: () => import('antd/es/locale/fi_FI'),
  fr_BE: () => import('antd/es/locale/fr_BE'),
  fr_CA: () => import('antd/es/locale/fr_CA'),
  fr_FR: () => import('antd/es/locale/fr_FR'),
  ga_IE: () => import('antd/es/locale/ga_IE'),
  gl_ES: () => import('antd/es/locale/gl_ES'),
  he_IL: () => import('antd/es/locale/he_IL'),
  hi_IN: () => import('antd/es/locale/hi_IN'),
  hr_HR: () => import('antd/es/locale/hr_HR'),
  hu_HU: () => import('antd/es/locale/hu_HU'),
  hy_AM: () => import('antd/es/locale/hy_AM'),
  id_ID: () => import('antd/es/locale/id_ID'),
  is_IS: () => import('antd/es/locale/is_IS'),
  it_IT: () => import('antd/es/locale/it_IT'),
  ja_JP: () => import('antd/es/locale/ja_JP'),
  ka_GE: () => import('antd/es/locale/ka_GE'),
  kk_KZ: () => import('antd/es/locale/kk_KZ'),
  km_KH: () => import('antd/es/locale/km_KH'),
  kmr_IQ: () => import('antd/es/locale/kmr_IQ'),
  kn_IN: () => import('antd/es/locale/kn_IN'),
  ko_KR: () => import('antd/es/locale/ko_KR'),
  ku_IQ: () => import('antd/es/locale/ku_IQ'),
  lt_LT: () => import('antd/es/locale/lt_LT'),
  lv_LV: () => import('antd/es/locale/lv_LV'),
  mk_MK: () => import('antd/es/locale/mk_MK'),
  ml_IN: () => import('antd/es/locale/ml_IN'),
  mn_MN: () => import('antd/es/locale/mn_MN'),
  ms_MY: () => import('antd/es/locale/ms_MY'),
  nb_NO: () => import('antd/es/locale/nb_NO'),
  ne_NP: () => import('antd/es/locale/ne_NP'),
  nl_BE: () => import('antd/es/locale/nl_BE'),
  nl_NL: () => import('antd/es/locale/nl_NL'),
  pl_PL: () => import('antd/es/locale/pl_PL'),
  pt_BR: () => import('antd/es/locale/pt_BR'),
  pt_PT: () => import('antd/es/locale/pt_PT'),
  ro_RO: () => import('antd/es/locale/ro_RO'),
  ru_RU: () => import('antd/es/locale/ru_RU'),
  si_LK: () => import('antd/es/locale/si_LK'),
  sk_SK: () => import('antd/es/locale/sk_SK'),
  sl_SI: () => import('antd/es/locale/sl_SI'),
  sr_RS: () => import('antd/es/locale/sr_RS'),
  sv_SE: () => import('antd/es/locale/sv_SE'),
  ta_IN: () => import('antd/es/locale/ta_IN'),
  th_TH: () => import('antd/es/locale/th_TH'),
  tk_TK: () => import('antd/es/locale/tk_TK'),
  tr_TR: () => import('antd/es/locale/tr_TR'),
  uk_UA: () => import('antd/es/locale/uk_UA'),
  ur_PK: () => import('antd/es/locale/ur_PK'),
  ur_UZ: () => import('antd/es/locale/uz_UZ.js'),
  vi_VN: () => import('antd/es/locale/vi_VN'),
  zh_CN: () => import('antd/es/locale/zh_CN'),
  zh_HK: () => import('antd/es/locale/zh_HK'),
  zh_TW: () => import('antd/es/locale/zh_TW'),
};

export const normalizedLangFn = (locale: string) => locale.replace('-', '_');
// 动态加载antd语言包
export const loadAntdLocale = async (locale: string) => {
  const loader = antSources[normalizedLangFn(locale)] || antSources['en_US']; // 默认英语
  const module = await loader();
  return module.default as I18nData; // 返回默认导出
};

// 公共页面只取本地启动词条。远端请求失败时由 store 决定是否可复用同语种缓存。
export const loadMessages = async (lang: I18nEnum, options?: { skipRemoteMessages?: boolean }) => {
  const pathname = window.location.pathname;
  const authenticatedErrorPage = (pathname === '/403' || pathname === '/404') && Boolean(getSessionHint());
  if (options?.skipRemoteMessages || (publicI18nPaths.has(pathname) && !authenticatedErrorPage)) return {};
  try {
    const { getSystemI18Api } = await import('@/apis/core-api/i18n.ts');
    return (await getSystemI18Api(lang))?.messages;
  } catch {
    return undefined;
  }
};
