import { Alert, Checkbox, Input, InputNumber, Radio } from 'antd';
import { useTranslate } from '@/hooks';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';
import tcpStyles from './tcp-fields.module.scss';

type Options = NonNullable<SourceDocument['tcp']>;

export default function TCPFields({
  value,
  server,
  readOnly,
  onChange,
}: {
  value: Options;
  server?: boolean;
  readOnly?: boolean;
  onChange: (value: Options) => void;
}) {
  const t = useTranslate();
  const modes = ['chunk', 'delimiter', 'fixed'] as const;
  return (
    <div className={`${styles['full-width']} ${tcpStyles['tcp-settings']}`}>
      {server && <div className={tcpStyles['port-hint']}>{t('TCP.serverPortInfo')}</div>}
      <Alert type="warning" showIcon message={t('TCP.transportInfo')} />
      <section className={tcpStyles.section}>
        <div className={tcpStyles.heading}>{t('TCP.framing')}</div>
        <Radio.Group
          className={tcpStyles.modes}
          value={value.framing}
          disabled={readOnly}
          aria-label={t('TCP.framing')}
          onChange={(event) => {
            const framing = event.target.value as Options['framing'];
            onChange({
              framing,
              maxFrameBytes: value.maxFrameBytes,
              idleTimeoutMs: value.idleTimeoutMs,
              ...(framing === 'delimiter' ? { delimiterHex: '0a' } : {}),
              ...(framing === 'fixed' ? { fixedSize: 1 } : {}),
            });
          }}
        >
          {modes.map((mode) => (
            <Radio key={mode} value={mode} className={tcpStyles.mode}>
              <span className={tcpStyles['mode-title']}>{t(`TCP.${mode}`)}</span>
              <span className={tcpStyles['mode-description']}>{t(`TCP.${mode}Description`)}</span>
            </Radio>
          ))}
        </Radio.Group>
        {value.framing === 'chunk' && <Alert type="warning" showIcon message={t('TCP.chunkWarning')} />}
        {value.framing === 'delimiter' && (
          <div className={tcpStyles.details}>
            <label className={styles.field}>
              <span>{t('TCP.delimiterHex')}</span>
              <Input
                aria-label={t('TCP.delimiterHex')}
                readOnly={readOnly}
                value={value.delimiterHex ?? ''}
                onChange={(event) => onChange({ ...value, delimiterHex: event.target.value })}
              />
              <span className={tcpStyles.hint}>{t('TCP.delimiterExample')}</span>
            </label>
            <Checkbox
              disabled={readOnly}
              checked={value.includeDelimiter}
              onChange={(event) => onChange({ ...value, includeDelimiter: event.target.checked })}
            >
              {t('TCP.includeDelimiter')}
            </Checkbox>
          </div>
        )}
        {value.framing === 'fixed' && (
          <div className={tcpStyles.details}>
            <label className={styles.field}>
              <span>{t('TCP.fixedSize')}</span>
              <InputNumber
                aria-label={t('TCP.fixedSize')}
                disabled={readOnly}
                min={1}
                max={value.maxFrameBytes}
                precision={0}
                value={value.fixedSize}
                onChange={(fixedSize) => fixedSize !== null && onChange({ ...value, fixedSize })}
              />
              <span className={tcpStyles.hint}>{t('TCP.fixedExample')}</span>
            </label>
          </div>
        )}
      </section>
      <section className={tcpStyles.section}>
        <div className={tcpStyles.heading}>{t('TCP.runtimeSettings')}</div>
        <div className={tcpStyles['runtime-grid']}>
          <label className={styles.field}>
            <span>{t('TCP.idleTimeout')}</span>
            <InputNumber
              aria-label={t('TCP.idleTimeout')}
              disabled={readOnly}
              min={0}
              max={3600000}
              precision={0}
              value={value.idleTimeoutMs ?? 0}
              onChange={(idleTimeoutMs) => idleTimeoutMs !== null && onChange({ ...value, idleTimeoutMs })}
            />
          </label>
          <label className={styles.field}>
            <span>{t('TCP.maxFrameBytes')}</span>
            <InputNumber
              aria-label={t('TCP.maxFrameBytes')}
              disabled={readOnly}
              min={1}
              max={65536}
              precision={0}
              value={value.maxFrameBytes}
              onChange={(maxFrameBytes) => maxFrameBytes !== null && onChange({ ...value, maxFrameBytes })}
            />
          </label>
        </div>
      </section>
    </div>
  );
}
