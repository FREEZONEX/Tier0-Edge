import { useEffect, useRef, useState } from 'react';
import { Alert, Input } from 'antd';
import { Plus, Trash2 } from 'lucide-react';
import ComButton from '@/components/com-button';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import styles from './index.module.scss';
import { useTranslate } from '@/hooks';

const reserved = new Set([
  'authorization',
  'proxy-authorization',
  'cookie',
  'set-cookie',
  'x-api-key',
  'api-key',
  'apikey',
  'x-auth-token',
  'x-access-token',
  'host',
  'content-length',
  'connection',
  'transfer-encoding',
  'te',
  'trailer',
  'upgrade',
  'proxy-connection',
  'keep-alive',
]);
type Row = { id: number; name: string; value: string };
export default function HTTPHeaders({
  value,
  readOnly,
  onChange,
  onValidityChange,
}: {
  value: Record<string, string>;
  readOnly: boolean;
  onChange: (value: Record<string, string>) => void;
  onValidityChange: (valid: boolean) => void;
}) {
  const t = useTranslate();
  const serial = JSON.stringify(value);
  const published = useRef(serial);
  const nextId = useRef(0);
  const [rows, setRows] = useState<Row[]>(() =>
    Object.entries(value).map(([name, value]) => ({ id: nextId.current++, name, value }))
  );
  const [invalid, setInvalid] = useState(false);
  useEffect(() => {
    if (published.current === serial) return;
    published.current = serial;
    setRows(
      Object.entries(JSON.parse(serial) as Record<string, string>).map(([name, value]) => ({
        id: nextId.current++,
        name,
        value,
      }))
    );
    setInvalid(false);
    onValidityChange(true);
  }, [serial, onValidityChange]);
  useEffect(() => () => onValidityChange(true), [onValidityChange]);
  const change = (next: Row[]) => {
    if (readOnly) return;
    setRows(next);
    const names = next.map((row) => row.name.toLowerCase());
    const bad =
      new Set(names).size !== names.length ||
      next.length > 64 ||
      next.some(
        (row) =>
          !/^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/.test(row.name) ||
          row.name.length > 128 ||
          reserved.has(row.name.toLowerCase()) ||
          !row.value.trim() ||
          new TextEncoder().encode(row.value).length > 4096 ||
          /\p{Cc}/u.test(row.value) ||
          row.value.includes('-----BEGIN')
      );
    setInvalid(bad);
    onValidityChange(!bad);
    if (!bad) {
      const result = Object.fromEntries(next.map((row) => [row.name, row.value]));
      published.current = JSON.stringify(result);
      onChange(result);
    }
  };
  return (
    <div className={styles.httpHeaders}>
      <div className={styles.repeatFieldsHeading}>
        <ProtocolFieldHelp label={t('SourceStream.httpHeaders')} hint={t('SourceStream.httpHeadersHint')} />
      </div>
      <div className={styles.configGroupList}>
        {rows.map((row, index) => (
          <div key={row.id} className={styles.httpHeaderRow}>
            <Input
              aria-label={`${t('SourceStream.parameterName')} ${index + 1}`}
              value={row.name}
              maxLength={128}
              readOnly={readOnly}
              placeholder="Accept"
              onChange={(event) =>
                change(rows.map((item) => (item.id === row.id ? { ...item, name: event.target.value } : item)))
              }
            />
            <Input
              aria-label={`${t('SourceStream.parameterValue')} ${index + 1}`}
              value={row.value}
              maxLength={4096}
              readOnly={readOnly}
              placeholder="application/json"
              onChange={(event) =>
                change(rows.map((item) => (item.id === row.id ? { ...item, value: event.target.value } : item)))
              }
            />
            <ComButton
              icon={<Trash2 size={16} aria-hidden />}
              aria-label={t('common.delete')}
              disabled={readOnly}
              onClick={() => change(rows.filter((item) => item.id !== row.id))}
            />
          </div>
        ))}
        <ComButton
          className={styles.formAddButton}
          icon={<Plus size={16} aria-hidden />}
          disabled={readOnly || rows.length >= 64}
          onClick={() => change([...rows, { id: nextId.current++, name: '', value: '' }])}
        >
          {t('SourceStream.addHttpHeader')}
        </ComButton>
      </div>
      {invalid && <Alert type="error" showIcon message={t('SourceStream.httpHeadersInvalid')} />}
    </div>
  );
}
