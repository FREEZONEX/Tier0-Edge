import { Plus, Trash2 } from 'lucide-react';
import { useEffect, useState } from 'react';
import { Alert, Button, Input, InputNumber } from 'antd';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';
import SourceValidatedField from './SourceValidatedField';

import { sqlDatabases as databases } from './source-types';
type Dialect = keyof typeof databases;
type Address = { dialect: Dialect; host: string; port: number | null; database: string };

function readAddress(endpoint: string): Address {
  const parts = /^(postgres(?:ql)?|mysql|sqlserver|oracle):\/\/(\[[^\]]*\]|[^:/]*)(?::(\d*))?\/(.*)$/.exec(endpoint);
  const dialect = (parts?.[1] === 'postgres' ? 'postgresql' : (parts?.[1] ?? 'postgresql')) as Dialect;
  return {
    dialect,
    host: parts?.[2] ?? '',
    port: parts ? Number(parts[3]) || null : databases[dialect].port,
    database: parts?.[4] ?? '',
  };
}

export default function SqlSourceFields({
  document,
  change,
  readOnly,
  onIssueChange,
  showValidation,
}: {
  document: SourceDocument;
  change: (patch: Partial<SourceDocument>) => void;
  readOnly: boolean;
  onIssueChange: (issue?: string) => void;
  showValidation: boolean;
}) {
  const t = useTranslate();
  const [address, setAddress] = useState(() => readAddress(document.endpoint));
  const [targets, setTargets] = useState(() =>
    Object.entries(document.sql?.insertTargets || {}).map(([name, t]) => ({
      name,
      table: t.table,
      columns: t.columns.join(', '),
    }))
  );
  const updateTargets = (rows: typeof targets) => {
    setTargets(rows);
    const entries = rows.map((r) => [r.name, { table: r.table, columns: r.columns.split(',').map((s) => s.trim()) }]);
    change({ sql: { ...document.sql, insertTargets: entries.length ? Object.fromEntries(entries) : undefined } });
  };
  const identifier = /^[A-Za-z_][A-Za-z0-9_]{0,62}$/;
  const targetValid =
    targets.length <= 64 &&
    new Set(targets.map((r) => r.name)).size === targets.length &&
    targets.every(
      (r) =>
        identifier.test(r.name) &&
        r.table.split('.').length <= 2 &&
        r.table.split('.').every((s) => identifier.test(s)) &&
        r.columns.split(',').length <= 64 &&
        r.columns.split(',').every((s) => identifier.test(s.trim())) &&
        new Set(r.columns.split(',').map((s) => s.trim().toUpperCase())).size === r.columns.split(',').length
    );
  const updateAddress = (next: Address) => {
    setAddress(next);
    const host = next.host.includes(':') && !next.host.startsWith('[') ? '[' + next.host + ']' : next.host;
    change({ endpoint: next.dialect + '://' + host + ':' + (next.port ?? '') + '/' + next.database });
  };
  const hostInvalid = !address.host || /[\s/?#@\\]/.test(address.host);
  const portInvalid = !address.port || address.port < 1 || address.port > 65535;
  const databaseInvalid = !/^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$/.test(address.database);
  const issue =
    (hostInvalid && 'validation.endpointFormat') ||
    (portInvalid && 'validation.endpoint.invalidPort') ||
    (databaseInvalid && 'validation.sqlDatabase') ||
    (!targetValid && 'validation.sqlTargets') ||
    undefined;
  useEffect(() => onIssueChange(issue), [issue, onIssueChange]);
  return (
    <>
      <SourceValidatedField
        label={t('SourceStream.mqttHost')}
        required={!readOnly}
        error={showValidation && hostInvalid ? t('SourceStream.validation.endpointFormat') : undefined}
        control={
          <Input
            value={address.host}
            readOnly={readOnly}
            onChange={(e) => updateAddress({ ...address, host: e.target.value })}
          />
        }
      />
      <SourceValidatedField
        label={t('SourceStream.mqttPort')}
        required={!readOnly}
        error={showValidation && portInvalid ? t('SourceStream.validation.endpoint.invalidPort') : undefined}
        control={
          <InputNumber
            value={address.port}
            disabled={readOnly}
            min={1}
            max={65535}
            precision={0}
            onChange={(port) => updateAddress({ ...address, port })}
          />
        }
      />
      <SourceValidatedField
        label={t('SourceStream.sql.database')}
        required={!readOnly}
        error={showValidation && databaseInvalid ? t('SourceStream.validation.sqlDatabase') : undefined}
        control={
          <Input
            value={address.database}
            readOnly={readOnly}
            onChange={(e) => updateAddress({ ...address, database: e.target.value })}
          />
        }
      />
      <div className={styles.repeatFields}>
        <div className={styles.repeatFieldsHeading}>
          <strong>{t('SourceStream.sql.insertTargets')}</strong>
        </div>
        <div className={styles.configGroupList}>
          {targets.map((row, index) => (
            <div key={index} className={styles.row}>
              {(['name', 'table', 'columns'] as const).map((k) => (
                <label key={k}>
                  {t('SourceStream.sql.' + k)}
                  <Input
                    value={row[k]}
                    readOnly={readOnly}
                    onChange={(e) =>
                      updateTargets(targets.map((r, i) => (i === index ? { ...r, [k]: e.target.value } : r)))
                    }
                  />
                </label>
              ))}
              {!readOnly && (
                <Button
                  icon={<Trash2 size={16} />}
                  aria-label={t('common.delete')}
                  onClick={() => updateTargets(targets.filter((_, i) => i !== index))}
                />
              )}
            </div>
          ))}
          {!readOnly && (
            <Button
              className={styles.formAddButton}
              icon={<Plus size={16} aria-hidden />}
              disabled={targets.length >= 64}
              onClick={() => updateTargets([...targets, { name: '', table: '', columns: '' }])}
            >
              {t('SourceStream.sql.addInsertTarget')}
            </Button>
          )}
        </div>
      </div>
      {address.dialect === 'sqlserver' && (
        <Alert className={styles['full-width']} type="info" showIcon message={t('SourceStream.sql.sqlServerAccess')} />
      )}
    </>
  );
}
