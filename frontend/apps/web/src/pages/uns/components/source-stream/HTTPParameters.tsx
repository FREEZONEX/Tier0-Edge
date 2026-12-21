import { useEffect, useState, type FC } from 'react';
import { Alert, Button, Input, Segmented } from 'antd';
import { Braces, List, Plus, Trash2 } from 'lucide-react';
import SourceJsonCode from './SourceJsonCode';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useTranslate } from '@/hooks';
import type { JsonObject } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';

const HTTPParameters: FC<{
  value: JsonObject;
  onChange: (value: JsonObject) => void;
  onValidityChange?: (valid: boolean) => void;
  readOnly: boolean;
}> = ({ value, onChange, onValidityChange, readOnly }) => {
  const t = useTranslate();
  const [mode, setMode] = useState('json');
  const serialized = JSON.stringify(value, null, 2);
  const [raw, setRaw] = useState(serialized);
  const [valid, setValid] = useState(true);
  useEffect(() => {
    setRaw(serialized);
    setValid(true);
    onValidityChange?.(true);
  }, [serialized]);
  useEffect(() => () => onValidityChange?.(true), [onValidityChange]);
  const update = (text: string) => {
    setRaw(text);
    try {
      const next: unknown = JSON.parse(text);
      if (!next || typeof next !== 'object' || Array.isArray(next)) throw new Error('object required');
      setValid(true);
      onValidityChange?.(true);
      onChange(next as JsonObject);
    } catch {
      setValid(false);
      onValidityChange?.(false);
    }
  };
  const parameters = Object.entries(value);
  const addParameter = (
    <Button
      className={styles.formAddButton}
      icon={<Plus size={16} aria-hidden />}
      disabled={readOnly}
      onClick={() => {
        let key = 'parameter';
        let index = 1;
        while (key in value) key = `parameter${index++}`;
        onChange({ ...value, [key]: '' });
      }}
    >
      {t('SourceStream.addParameter')}
    </Button>
  );
  return (
    <div className={styles.section}>
      <div className={styles.parameterMode}>
        <Segmented
          aria-label={t('SourceStream.publicParameters')}
          value={mode}
          onChange={(next) => setMode(String(next))}
          options={[
            { value: 'json', label: t('SourceStream.jsonConfig'), icon: <Braces size={14} aria-hidden /> },
            {
              value: 'kv',
              label: t('SourceStream.parameterPairs'),
              icon: <List size={14} aria-hidden />,
              disabled: !valid,
            },
          ]}
        />
        <ProtocolFieldHelp
          label={t('SourceStream.publicParameters')}
          hint={t('SourceStream.parametersHint')}
          showLabel={false}
        />
      </div>
      {!valid && <Alert type="error" showIcon message={t('SourceStream.invalidParameters')} />}
      {mode === 'json' ? (
        <SourceJsonCode value={raw} onChange={update} readOnly={readOnly} />
      ) : (
        <div className={styles.configGroupList}>
          {parameters.map(([key, item]) => (
            <div key={key} className={styles.httpHeaderRow}>
              <Input aria-label={t('SourceStream.parameterName')} value={key} readOnly />
              <Input
                aria-label={t('SourceStream.parameterValue')}
                value={JSON.stringify(item)}
                readOnly={readOnly}
                onChange={(e) => {
                  let next: unknown = e.target.value;
                  try {
                    next = JSON.parse(e.target.value);
                  } catch {
                    /* Plain text is a string parameter. */
                  }
                  onChange({ ...value, [key]: next });
                }}
              />
              <Button
                aria-label={t('common.delete')}
                icon={<Trash2 size={16} aria-hidden />}
                disabled={readOnly}
                onClick={() => {
                  const next = { ...value };
                  delete next[key];
                  onChange(next);
                }}
              />
            </div>
          ))}
          {addParameter}
        </div>
      )}
    </div>
  );
};
export default HTTPParameters;
