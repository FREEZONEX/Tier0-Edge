import { useId, type ReactNode } from 'react';
import { alarmSeverities, type AlarmSeverity } from '@/apis/core-api/fleet-alarms';
import { useTranslate } from '@/hooks';
import styles from './FleetAlarms.module.scss';

export default function AlarmOptions<T extends string>({
  label,
  options,
  value,
  disabled,
  onChange,
}: {
  label: string;
  options: { value: T; label: ReactNode }[];
  value: T;
  disabled?: boolean;
  onChange: (value: T) => void;
}) {
  const name = useId();
  return (
    <div role="radiogroup" aria-label={label} className={styles.options}>
      {options.map((option) => (
        <label key={option.value}>
          <input
            type="radio"
            name={name}
            checked={value === option.value}
            disabled={disabled}
            onChange={() => onChange(option.value)}
          />
          <span>{option.label}</span>
        </label>
      ))}
    </div>
  );
}

export function SeverityOptions({
  value,
  disabled,
  onChange,
}: {
  value: AlarmSeverity;
  disabled?: boolean;
  onChange: (severity: AlarmSeverity) => void;
}) {
  const t = useTranslate('fleet.alarm');
  return (
    <AlarmOptions
      label={t('severity')}
      disabled={disabled}
      value={value}
      onChange={onChange}
      options={alarmSeverities.map((level) => ({
        value: level,
        label: (
          <span>
            <i className={styles.severityDot} data-severity={level} />
            {t(level)}
          </span>
        ),
      }))}
    />
  );
}
