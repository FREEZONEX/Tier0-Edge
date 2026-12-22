import { Add, TrashCan } from '@carbon/icons-react';
import { Button, Checkbox, Input, Select } from 'antd';
import type { NativeAppEnvironment } from '@/apis/core-api/native-app';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import styles from './NativeAppInstaller.module.scss';

interface NativeAppEnvironmentFieldsProps {
  value: NativeAppEnvironment[];
  disabled: boolean;
  runtimeOnly?: boolean;
  onChange: (value: NativeAppEnvironment[]) => void;
}

export default function NativeAppEnvironmentFields({
  value,
  disabled,
  runtimeOnly = false,
  onChange,
}: NativeAppEnvironmentFieldsProps) {
  const t = useTranslate();
  const visible = value
    .map((variable, index) => ({ variable, index }))
    .filter(({ variable }) => !runtimeOnly || variable.scope === 'runtime' || variable.scope === 'both');

  const update = (index: number, patch: Partial<NativeAppEnvironment>) => {
    onChange(value.map((item, position) => (position === index ? { ...item, ...patch } : item)));
  };

  const remove = (index: number) => onChange(value.filter((_, position) => position !== index));

  return (
    <section className={styles.section}>
      <div className={styles['section-heading']}>
        <h4>{t('nativeApp.environment')}</h4>
        <HelpTooltip title={t(runtimeOnly ? 'nativeApp.runtimeEnvironmentHint' : 'nativeApp.environmentHint')} />
      </div>
      {visible.map(({ variable, index }) => (
        <div className={styles['environment-row']} key={`${variable.key}-${variable.scope}-${index}`}>
          <Input
            aria-label={t('nativeApp.variableName')}
            placeholder={t('nativeApp.variableName')}
            value={variable.key}
            disabled={disabled}
            onChange={(event) => update(index, { key: event.target.value })}
          />
          <Select
            aria-label={t('nativeApp.variableScope')}
            value={variable.scope}
            disabled={disabled || runtimeOnly}
            onChange={(scope) => update(index, { scope })}
            options={(['both', 'build', 'runtime'] as const).map((scope) => ({
              value: scope,
              label: t(`nativeApp.scope.${scope}`),
            }))}
          />
          {variable.secret ? (
            <Input.Password
              aria-label={t('nativeApp.variableValue')}
              placeholder={t(
                variable.configured && variable.value === undefined
                  ? 'nativeApp.secretRetained'
                  : 'nativeApp.variableValue'
              )}
              autoComplete="new-password"
              value={variable.value ?? ''}
              disabled={disabled}
              onChange={(event) => update(index, { value: event.target.value })}
            />
          ) : (
            <Input
              aria-label={t('nativeApp.variableValue')}
              placeholder={t('nativeApp.variableValue')}
              value={variable.value ?? ''}
              disabled={disabled}
              onChange={(event) => update(index, { value: event.target.value })}
            />
          )}
          <Checkbox
            checked={variable.secret}
            disabled={disabled || (runtimeOnly && variable.configured && variable.secret)}
            onChange={(event) => update(index, { secret: event.target.checked })}
          >
            {t('nativeApp.secret')}
          </Checkbox>
          <Button
            type="text"
            aria-label={t('common.delete')}
            icon={<TrashCan size={16} />}
            disabled={disabled}
            onClick={() => remove(index)}
          />
        </div>
      ))}
      <Button
        className={styles['add-field']}
        icon={<Add size={16} />}
        disabled={disabled}
        onClick={() => onChange([...value, { key: '', value: '', scope: 'runtime', secret: false }])}
      >
        {t('nativeApp.addVariable')}
      </Button>
    </section>
  );
}
