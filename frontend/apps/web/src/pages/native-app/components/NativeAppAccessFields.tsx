import { useState } from 'react';
import { Alert, Button, Checkbox, Form, Input, InputNumber, Select, Tag, Typography } from 'antd';
import { Add, ArrowDown, ArrowUp, TrashCan } from '@carbon/icons-react';
import {
  NATIVE_APP_DOMAIN_LIMIT,
  type NativeAppCapabilities,
  type NativeAppConfiguration,
} from '@/apis/core-api/native-app';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import styles from './NativeAppAccessFields.module.scss';

interface NativeAppAccessFieldsProps {
  value: NativeAppConfiguration;
  capabilities?: NativeAppCapabilities;
  disabled: boolean;
  onChange: (value: NativeAppConfiguration) => void;
}

export default function NativeAppAccessFields({ value, capabilities, disabled, onChange }: NativeAppAccessFieldsProps) {
  const t = useTranslate();
  const access = capabilities?.access;
  const modes = access?.enabled ? access.modes : ['path'];
  const [automaticPort, setAutomaticPort] = useState(!value.port);
  const [manualPort, setManualPort] = useState<number | null>(value.port || access?.portRangeStart || null);
  const mode = value.accessMode || 'path';
  const moveDomain = (index: number, destination: number) => {
    const domains = [...value.domains];
    const [domain] = domains.splice(index, 1);
    domains.splice(destination, 0, domain);
    onChange({ ...value, domains });
  };
  return (
    <section className={styles.section}>
      <div className={styles.heading}>
        <h4>{t('nativeApp.accessEntry')}</h4>
        <HelpTooltip title={t('nativeApp.accessEntryHint')} />
      </div>
      <Form.Item label={t('nativeApp.accessMode')} className={styles['mode-field']}>
        <Select
          aria-label={t('nativeApp.accessMode')}
          value={mode}
          disabled={disabled}
          options={(['path', 'port', 'subdomain'] as const).map((item) => ({
            value: item,
            label: t(`nativeApp.accessMode.${item}`),
            disabled: !modes.includes(item),
          }))}
          onChange={(accessMode) =>
            onChange({
              ...value,
              accessMode,
              domains: accessMode === 'subdomain' && !value.domains.length ? [''] : value.domains,
            })
          }
        />
      </Form.Item>
      {mode === 'port' && (
        <div className={styles['port-fields']}>
          {access?.externalHost && (
            <Form.Item label={t('nativeApp.publicHost')}>
              <Input value={access.externalHost} readOnly />
            </Form.Item>
          )}
          <Form.Item label={t('nativeApp.accessPort')}>
            <div className={styles['port-input']}>
              <InputNumber
                aria-label={t('nativeApp.accessPort')}
                value={automaticPort ? null : manualPort}
                placeholder={t('nativeApp.portAutomatic')}
                min={access?.portRangeStart || 1}
                max={access?.portRangeEnd || 65535}
                precision={0}
                disabled={disabled || automaticPort || !modes.includes('port')}
                onChange={(port) => {
                  setManualPort(port);
                  onChange({ ...value, port: port ?? -1 });
                }}
              />
              <Checkbox
                checked={automaticPort}
                disabled={disabled || !modes.includes('port')}
                onChange={(event) => {
                  const automatic = event.target.checked;
                  setAutomaticPort(automatic);
                  onChange({ ...value, port: automatic ? 0 : (manualPort ?? -1) });
                }}
              >
                {t('nativeApp.portAutomatic')}
              </Checkbox>
            </div>
            {access?.portRangeStart && access.portRangeEnd ? (
              <Typography.Text type="secondary">
                {t('nativeApp.portRange', { start: access.portRangeStart, end: access.portRangeEnd })}
              </Typography.Text>
            ) : null}
          </Form.Item>
        </div>
      )}
      {mode === 'subdomain' && (
        <div className={styles.section}>
          <div className={styles.heading}>
            <span>{t('nativeApp.domains')}</span>
            <HelpTooltip title={t('nativeApp.domainsHint')} />
          </div>
          {access?.domainSuffix && (
            <Typography.Text type="secondary">
              {t('nativeApp.domainSuffix', { suffix: access.domainSuffix })}
            </Typography.Text>
          )}
          {value.domains.map((domain, index) => (
            <div className={styles['domain-row']} key={index}>
              <Input
                aria-label={t('nativeApp.domainRow', { row: index + 1 })}
                value={domain}
                disabled={disabled || !modes.includes('subdomain')}
                onChange={(event) =>
                  onChange({
                    ...value,
                    domains: value.domains.map((item, position) => (position === index ? event.target.value : item)),
                  })
                }
              />
              <div className={styles['domain-actions']}>
                {index === 0 && <Tag>{t('nativeApp.primaryEntry')}</Tag>}
                <Button
                  type="text"
                  aria-label={t('nativeApp.domainMoveUp', { row: index + 1 })}
                  icon={<ArrowUp size={16} />}
                  disabled={disabled || index === 0 || !modes.includes('subdomain')}
                  onClick={() => moveDomain(index, index - 1)}
                />
                <Button
                  type="text"
                  aria-label={t('nativeApp.domainMoveDown', { row: index + 1 })}
                  icon={<ArrowDown size={16} />}
                  disabled={disabled || index === value.domains.length - 1 || !modes.includes('subdomain')}
                  onClick={() => moveDomain(index, index + 1)}
                />
                <Button
                  type="text"
                  aria-label={t('nativeApp.domainRemove', { row: index + 1 })}
                  icon={<TrashCan size={16} />}
                  disabled={disabled}
                  onClick={() =>
                    onChange({ ...value, domains: value.domains.filter((_, position) => position !== index) })
                  }
                />
              </div>
            </div>
          ))}
          <Button
            className={styles.add}
            icon={<Add size={16} />}
            disabled={disabled || !modes.includes('subdomain') || value.domains.length >= NATIVE_APP_DOMAIN_LIMIT}
            onClick={() => onChange({ ...value, domains: [...value.domains, ''] })}
          >
            {t('nativeApp.domainAdd')}
          </Button>
        </div>
      )}
      {mode !== 'path' && !modes.includes(mode) && (
        <Alert type="warning" showIcon message={t('nativeApp.accessUnavailable')} />
      )}
    </section>
  );
}
