import { type FC } from 'react';
import { Alert, App, Checkbox, Input, Space } from 'antd';
import { CheckmarkOutline, Copy, Help } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { copyToClipboard } from '@/utils/common';
import HelpTooltip from '@/components/help-tooltip';
import type { IdentityProvider } from '@/apis/core-api/identity-provider';
import styles from '../index.module.scss';

type Props = {
  provider: IdentityProvider;
  confirmed: boolean;
  onConfirm: (value: boolean) => void;
  tested: 'passed' | 'failed' | null;
  testing: boolean;
  dirty: boolean;
  onTest: () => Promise<void>;
};
const ProviderActivation: FC<Props> = ({ provider, confirmed, onConfirm, tested, testing, dirty, onTest }) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const copy = () =>
    copyToClipboard(provider.redirectUri, (ok) => {
      if (ok) message.success(t('common.copySuccess'));
      else message.error(t('common.copyFail'));
    });
  const help = (name: string, description: string) => (
    <HelpTooltip
      title={t(description)}
      trigger={['hover', 'focus', 'click']}
      icon={
        <button type="button" className={styles['help-button']} aria-label={t(name)}>
          <Help size={16} aria-hidden />
        </button>
      }
    />
  );
  return (
    <div className={styles.activation}>
      {dirty && <Alert type="warning" showIcon message={t('identityProvider.saveFirst')} />}
      <div>
        <div className={styles['callback-label']}>
          <label htmlFor="oidc-callback-uri">{t('identityProvider.callback')}</label>
          {help('identityProvider.registerCallback', 'identityProvider.callbackTask')}
        </div>
        <Space.Compact className={styles['callback-field']}>
          <Input id="oidc-callback-uri" value={provider.redirectUri} readOnly />
          <ComButton icon={<Copy size={16} />} aria-label={t('common.copy')} onClick={copy} />
        </Space.Compact>
        {!provider.enabled && (
          <Checkbox checked={confirmed} onChange={(event) => onConfirm(event.target.checked)}>
            {t('identityProvider.callbackConfirmed')}
          </Checkbox>
        )}
      </div>
      <div className={styles['test-row']}>
        <ComButton onClick={onTest} loading={testing} disabled={dirty}>
          {t('identityProvider.test')}
        </ComButton>
        {help('identityProvider.testHelpLabel', 'identityProvider.testBoundary')}
        <span role="status" className={styles['test-result']}>
          {tested === 'passed' && (
            <>
              <CheckmarkOutline size={16} aria-hidden />
              {t('identityProvider.metadataPassed')}
            </>
          )}
        </span>
      </div>
      {tested === 'failed' && <Alert type="error" showIcon message={t('identityProvider.metadataFailed')} />}
    </div>
  );
};
export default ProviderActivation;
