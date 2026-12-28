import { useEffect, useState, type FC } from 'react';
import { Input, InputNumber, Select, Switch } from 'antd';
import { useTranslate } from '@/hooks';
import type { WritebackTarget } from './writeback-program';
import styles from './writeback.module.scss';

const WritebackValueField: FC<{
  target: WritebackTarget;
  value: unknown;
  disabled?: boolean;
  onChange: (value: unknown) => void;
}> = ({ target, value, disabled = false, onChange }) => {
  const t = useTranslate();
  const [jsonText, setJsonText] = useState(() =>
    typeof value === 'string' ? value : JSON.stringify(value ?? {}, null, 2)
  );
  const [jsonError, setJsonError] = useState(false);

  useEffect(() => {
    if (target.valueKind !== 'json' || (jsonError && value === undefined)) return;
    try {
      const parsed = JSON.parse(jsonText);
      if (JSON.stringify(parsed) === JSON.stringify(value)) return;
    } catch {
      /* Sync from external update. */
    }
    setJsonText(typeof value === 'string' ? value : JSON.stringify(value ?? {}, null, 2));
    setJsonError(false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value, target.valueKind]);

  if (target.allowedValues && target.allowedValues.length > 0) {
    return (
      <Select
        disabled={disabled}
        value={value as string | number | boolean}
        style={{ width: '100%' }}
        onChange={(next) => onChange(next)}
        options={target.allowedValues.map((item) => ({
          value: item as string | number,
          label: String(item),
        }))}
      />
    );
  }

  switch (target.valueKind) {
    case 'boolean':
      return (
        <div className={styles['bool-field']}>
          <Switch disabled={disabled} checked={Boolean(value)} onChange={(checked) => onChange(checked)} />
          <span className={styles['bool-label']}>{value ? 'true' : 'false'}</span>
        </div>
      );
    case 'integer':
      return (
        <InputNumber
          disabled={disabled}
          precision={0}
          style={{ width: '100%' }}
          min={target.min}
          max={target.max}
          addonAfter={target.unit || undefined}
          value={typeof value === 'number' ? value : null}
          onChange={(next) => onChange(next === null ? undefined : next)}
        />
      );
    case 'number':
      return (
        <InputNumber
          disabled={disabled}
          style={{ width: '100%' }}
          min={target.min}
          max={target.max}
          addonAfter={target.unit || undefined}
          value={typeof value === 'number' ? value : null}
          onChange={(next) => onChange(next === null ? undefined : next)}
        />
      );
    case 'string':
      return (
        <Input
          disabled={disabled}
          value={typeof value === 'string' ? value : ''}
          onChange={(event) => onChange(event.target.value)}
        />
      );
    case 'uint16-array': {
      const length = Math.max(1, target.quantity ?? (Array.isArray(value) ? value.length : 1));
      const arr = Array.from({ length }, (_, idx) =>
        Array.isArray(value) && typeof value[idx] === 'number' ? (value[idx] as number) : 0
      );
      return (
        <div className={styles['array-grid']}>
          {arr.map((item, idx) => (
            <label key={idx} className={styles['array-cell']}>
              <span className={styles['array-index']}>[{idx}]</span>
              <InputNumber
                disabled={disabled}
                precision={0}
                min={target.min ?? 0}
                max={target.max ?? 65535}
                value={item}
                onChange={(next) => {
                  const copy = [...arr];
                  copy[idx] = typeof next === 'number' ? next : 0;
                  onChange(copy);
                }}
              />
            </label>
          ))}
        </div>
      );
    }
    case 'boolean-array': {
      const length = Math.max(1, target.quantity ?? (Array.isArray(value) ? value.length : 1));
      const arr = Array.from({ length }, (_, idx) => Boolean(Array.isArray(value) ? value[idx] : false));
      return (
        <div className={styles['array-grid']}>
          {arr.map((item, idx) => (
            <label key={idx} className={styles['array-cell']}>
              <span className={styles['array-index']}>[{idx}]</span>
              <Switch
                disabled={disabled}
                checked={item}
                onChange={(checked) => {
                  const copy = [...arr];
                  copy[idx] = checked;
                  onChange(copy);
                }}
              />
            </label>
          ))}
        </div>
      );
    }
    case 'json':
    default:
      return (
        <div className={styles['json-field']}>
          <Input.TextArea
            disabled={disabled}
            autoSize={{ minRows: 2, maxRows: 6 }}
            value={jsonText}
            status={jsonError ? 'error' : undefined}
            onChange={(event) => {
              const text = event.target.value;
              setJsonText(text);
              try {
                const parsed = JSON.parse(text);
                setJsonError(false);
                onChange(parsed);
              } catch {
                setJsonError(true);
                if (target.resourceRef.startsWith('sql-')) onChange(undefined);
              }
            }}
          />
          {jsonError && <span className={styles['field-error']}>{t('SourceStream.invalidJson')}</span>}
        </div>
      );
  }
};

export default WritebackValueField;
