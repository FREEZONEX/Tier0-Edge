import { cloneElement, useId, type ReactElement, type ReactNode } from 'react';
import styles from './index.module.scss';

type ControlProps = {
  status?: 'error' | 'warning';
  'aria-required'?: boolean;
  'aria-invalid'?: boolean;
  'aria-describedby'?: string;
};

export default function SourceValidatedField({
  label,
  control,
  required,
  error,
  wide,
}: {
  label: ReactNode;
  control: ReactElement<ControlProps>;
  required?: boolean;
  error?: string;
  wide?: boolean;
}) {
  const errorId = useId();
  const className = [styles.field, wide && styles['full-width'], error && styles.invalidField]
    .filter(Boolean)
    .join(' ');
  return (
    <label className={className}>
      <span className={styles.fieldCaption}>
        {label}
        {required && (
          <span className={styles.requiredMark} aria-hidden="true">
            *
          </span>
        )}
      </span>
      {cloneElement(control, {
        status: error ? 'error' : control.props.status,
        'aria-required': required || undefined,
        'aria-invalid': error ? true : undefined,
        'aria-describedby':
          [control.props['aria-describedby'], error && errorId].filter(Boolean).join(' ') || undefined,
      })}
      {error && (
        <span className={styles.fieldError} id={errorId}>
          {error}
        </span>
      )}
    </label>
  );
}
