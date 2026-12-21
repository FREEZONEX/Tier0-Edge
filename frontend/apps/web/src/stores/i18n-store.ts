import type { StoreApi } from 'zustand';
import { shallow } from 'zustand/vanilla/shallow';
import { createIntl, createIntlCache, type IntlShape } from 'react-intl';
import { APP_LANG_MESSAGE, APP_LANG } from '@/common-types/constans.ts';
import { type I18nData, localSources, loadMessages, loadAntdLocale } from '@/utils/i18ns';
import { defaultLanguage, I18nEnum, resolveLanguage } from '@/utils/languages';
import { storageOpt } from '@/utils/storage';
import { createWithEqualityFn, type UseBoundStoreWithEqualityFn } from 'zustand/traditional';
import { subscribeWithSelector } from 'zustand/middleware';
import dayjs from 'dayjs';
import 'dayjs/locale/zh-cn';
import 'dayjs/locale/ja';
import 'dayjs/locale/ko';
import 'dayjs/locale/th';
import 'dayjs/locale/ru';

export { defaultLanguage, I18nEnum };

const preferenceKey = 'APP_LANG_PREFERENCE';
export const resolveInitialLanguage = (siteLanguage?: string, accountLanguage?: string) =>
  resolveLanguage(
    storageOpt.getOrigin(preferenceKey),
    accountLanguage,
    ...(navigator.languages?.length ? navigator.languages : [navigator.language]),
    import.meta.env.VITE_LANGUAGE,
    import.meta.env.VITE_OS_LANG,
    import.meta.env.VITE_APP_LANG,
    import.meta.env.REACT_APP_LOCAL_LANG,
    import.meta.env.REACT_APP_OS_LANG,
    siteLanguage
  );

const formatLocalMessage = (template: string, opt?: Record<string, unknown>) => {
  if (!opt) {
    return template;
  }
  return template.replace(/\{(\w+)\}/g, (match, key) => {
    const value = opt[key];
    return value === undefined || value === null ? match : String(value);
  });
};

const getLocalFallbackMessage = (id: string, lang: I18nEnum, opt?: Record<string, unknown>) => {
  const template = localSources[lang][id] || localSources[defaultLanguage][id];
  return template ? formatLocalMessage(template, opt) : undefined;
};

interface LanguageProps {
  hasUsed?: boolean;
  id: number;
  languageCode: string;
  languageName: string;
  languageType: number;
  value: string;
  label: string;
}
const intlCache = createIntlCache();

export type TI18nStore = {
  lang: I18nEnum;
  langMessages: I18nData;
  antMessages: I18nData;
  prefix?: string;
  intl: IntlShape;
  langList: LanguageProps[];
};

type InitI18nOptions = {
  skipRemoteMessages?: boolean;
  explicit?: boolean;
};

const cachedMessages = (lang: I18nEnum) => {
  const cache = storageOpt.get(APP_LANG_MESSAGE);
  return cache?.lang === lang ? cache.messages : undefined;
};

export const useI18nStore: UseBoundStoreWithEqualityFn<StoreApi<TI18nStore>> = createWithEqualityFn(
  subscribeWithSelector(() => {
    const lang = resolveLanguage(
      storageOpt.getOrigin(preferenceKey),
      storageOpt.getOrigin(APP_LANG),
      resolveInitialLanguage()
    );
    const messages = { ...localSources[lang], ...cachedMessages(lang) };
    return {
      lang,
      langMessages: messages,
      antMessages: {},
      intl: createIntl(
        {
          locale: lang,
          messages,
        },
        intlCache
      ),
      langList: [],
    };
  }),
  shallow
);

let requestVersion = 0;

export const initI18n = async (
  language: string = defaultLanguage,
  pluginLang: I18nData = {},
  options?: InitI18nOptions
) => {
  const lang = resolveLanguage(language);
  const version = ++requestVersion;
  if (options?.explicit) storageOpt.setOrigin(preferenceKey, lang);
  const [antMessages, remote] = await Promise.all([loadAntdLocale(lang), loadMessages(lang, options)]);
  if (version !== requestVersion) return;

  const messages = { ...localSources[lang], ...(remote ?? cachedMessages(lang)), ...pluginLang };
  if (remote && Object.keys(remote).length) storageOpt.set(APP_LANG_MESSAGE, { lang, messages });
  dayjs.locale(lang === I18nEnum.ZhCN ? 'zh-cn' : lang.split('-')[0]);
  storageOpt.setOrigin('editor-language', lang);
  // EMQ 和 Chat2DB 仅支持中英文。
  const embeddedLanguage = lang === I18nEnum.ZhCN ? 'zh-cn' : 'en-us';
  storageOpt.setOrigin('language', embeddedLanguage);
  storageOpt.setOrigin('lang', embeddedLanguage);
  storageOpt.setOrigin(APP_LANG, lang);
  document.documentElement.lang = lang;
  useI18nStore.setState({
    langMessages: messages,
    lang,
    antMessages,
    intl: createIntl({ locale: lang, messages }, intlCache),
  });
};

// FIXME: 在react组件中请使用useTranslate这个hooks，其他js文件中使用getIntl
export const getIntl = (id: string, opt?: any, defaultMessage?: string, description?: string | object) => {
  const state = useI18nStore.getState();
  const formatted = state.intl.formatMessage(
    {
      id: id,
      defaultMessage: defaultMessage,
      description: description,
    },
    opt
  );
  if (formatted && formatted !== id) {
    return formatted;
  }
  return getLocalFallbackMessage(id, state.lang, opt) || formatted || defaultMessage || id;
};

/**
 * 合并remote的国际化资源
 * @param messages 要添加的国际化消息对象
 */
export const connectI18nMessage = (messages: I18nData) => {
  const finalMessages: I18nData = {
    ...useI18nStore.getState()?.langMessages,
    ...messages,
  };

  useI18nStore.setState({
    langMessages: finalMessages,
    intl: createIntl(
      {
        locale: useI18nStore.getState()?.lang,
        messages: finalMessages,
      },
      intlCache
    ),
  });
  storageOpt.set(APP_LANG_MESSAGE, { lang: useI18nStore.getState().lang, messages: finalMessages });
};
