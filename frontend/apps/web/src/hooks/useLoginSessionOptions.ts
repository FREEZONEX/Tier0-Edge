import useTranslate from './useTranslate';

export const useLoginSessionOptions = (scope: 'account' | 'system') => {
  const t = useTranslate();
  return [
    ...(scope === 'account' ? [{ value: '', label: t('common.followSystem') }] : []),
    { value: '12h', label: t('settings.session12Hours') },
    { value: '1d', label: t('settings.session1Day') },
    { value: '7d', label: t('settings.session7Days') },
    { value: '30d', label: t('settings.session30Days') },
    { value: 'permanent', label: t('settings.sessionPermanent') },
  ];
};
