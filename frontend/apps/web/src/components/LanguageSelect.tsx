import { Flex, Select, Tooltip, type SelectProps } from 'antd';
import aiTranslatedIcon from '@/assets/ai-translated.svg';
import { useTranslate } from '@/hooks';
import { I18nEnum, languageOptions } from '@/utils/languages';

export default function LanguageSelect(props: SelectProps<I18nEnum>) {
  const t = useTranslate();
  return (
    <Select
      aria-label={t('login.language')}
      popupMatchSelectWidth={152}
      {...props}
      options={languageOptions}
      optionRender={({ value, label }) => (
        <Flex align="center" gap={4}>
          {label}
          {value !== I18nEnum.EnUS && value !== I18nEnum.ZhCN && (
            <Tooltip title={t('common.aiTranslated')}>
              <img src={aiTranslatedIcon} alt={t('common.aiTranslated')} width={14} height={14} />
            </Tooltip>
          )}
        </Flex>
      )}
    />
  );
}
