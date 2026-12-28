import { Add, TrashCan } from '@carbon/icons-react';
import { useEffect, useState } from 'react';
import { Alert, Button, Input, Select } from 'antd';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import SourceValidatedField from './SourceValidatedField';
import { isOdbcWriter, odbcSql, odbcTargets, validOdbcEndpoint, validOdbcTargets, type OdbcTarget } from './odbc';

export default function OdbcSourceFields({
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
  const [writing, setWriting] = useState(() => isOdbcWriter(document));
  const [queries, setQueries] = useState(() => Object.entries(document.sql?.queries ?? {}));
  const [targets, setTargets] = useState(() => odbcTargets(document.sql));

  const update = (write: boolean, reads = queries, writes = targets) => {
    setWriting(write);
    setQueries(reads);
    setTargets(writes);
    change({ sql: odbcSql(document.sql ?? {}, write ? writes : undefined, reads) });
  };
  const updateTarget = (index: number, patch: Partial<OdbcTarget>) =>
    update(
      true,
      queries,
      targets.map((row, i) => (i === index ? { ...row, ...patch } : row))
    );
  const invalidDsn = !validOdbcEndpoint(document.endpoint);
  const validQueries =
    queries.length <= 64 &&
    new Set(queries.map(([name]) => name)).size === queries.length &&
    queries.every(
      ([name, sql]) =>
        !!name &&
        new TextEncoder().encode(name).length <= 128 &&
        !/\s|:\/\//.test(name) &&
        /^\s*SELECT\b/i.test(sql) &&
        new TextEncoder().encode(sql).length <= 32768
    );
  const issue = writing
    ? !validOdbcTargets(targets) && 'validation.odbcTargets'
    : !validQueries && 'validation.odbcQueries';
  useEffect(
    () => onIssueChange((invalidDsn && 'validation.odbcDsn') || issue || undefined),
    [invalidDsn, issue, onIssueChange]
  );
  const remove = (index: number) =>
    !readOnly && (
      <Button
        type="text"
        icon={<TrashCan size={16} />}
        aria-label={t('common.delete')}
        onClick={() =>
          writing
            ? update(
                true,
                queries,
                targets.filter((_, i) => i !== index)
              )
            : update(
                false,
                queries.filter((_, i) => i !== index)
              )
        }
      />
    );
  return (
    <>
      <SourceValidatedField
        label={<ProtocolFieldHelp label={t('SourceStream.odbc.dsn')} hint={t('SourceStream.odbc.dsnHint')} />}
        required={!readOnly}
        error={showValidation && invalidDsn ? t('SourceStream.validation.odbcDsn') : undefined}
        control={
          <Input
            value={document.endpoint.slice(7)}
            readOnly={readOnly}
            autoComplete="off"
            onChange={(e) => change({ endpoint: 'odbc://' + e.target.value })}
          />
        }
      />
      <SourceValidatedField
        label={<ProtocolFieldHelp label={t('SourceStream.odbc.access')} hint={t('SourceStream.odbc.accessHint')} />}
        control={
          <Select
            aria-label={t('SourceStream.odbc.access')}
            disabled={readOnly}
            value={writing ? 'write' : 'read'}
            options={['read', 'write'].map((value) => ({ value, label: t('Workflow.connectionOperation.' + value) }))}
            onChange={(v) => update(v === 'write')}
          />
        }
      />
      <div className={styles.repeatFields}>
        <div className={styles.repeatFieldsHeading}>
          {writing ? (
            t('SourceStream.odbc.targets')
          ) : (
            <ProtocolFieldHelp label={t('SourceStream.odbc.queries')} hint={t('SourceStream.odbc.queryHint')} />
          )}
        </div>
        <div className={styles.configGroupList}>
          {writing
            ? targets.map((row, i) => (
                <div className={styles.section} key={i}>
                  <div className={styles.row}>
                    <Select
                      aria-label={t('SourceStream.odbc.operation')}
                      value={row.kind}
                      disabled={readOnly}
                      options={['insert', 'update', 'call'].map((value) => ({ value, label: value.toUpperCase() }))}
                      onChange={(kind) => updateTarget(i, { kind })}
                    />
                    {remove(i)}
                  </div>
                  <div className={styles.editor}>
                    {(
                      [
                        ['name', 'sql.name'],
                        ['object', row.kind === 'call' ? 'odbc.procedure' : 'sql.table'],
                        ['fields', row.kind === 'call' ? 'odbc.parameters' : 'sql.columns'],
                        ['keys', 'odbc.keys'],
                      ] as const
                    ).map(([field, key]) => {
                      if (field === 'keys' && row.kind !== 'update') return null;
                      return (
                        <SourceValidatedField
                          key={field}
                          label={t('SourceStream.' + key)}
                          required={!readOnly && !(field === 'fields' && row.kind === 'call')}
                          control={
                            <Input
                              value={row[field]}
                              readOnly={readOnly}
                              onChange={(e) => updateTarget(i, { [field]: e.target.value })}
                            />
                          }
                        />
                      );
                    })}
                  </div>
                </div>
              ))
            : queries.map(([name, statement], i) => (
                <div className={styles.section} key={i}>
                  <div className={styles.row}>
                    <SourceValidatedField
                      label={t('SourceStream.sql.queryName')}
                      required={!readOnly}
                      control={
                        <Input
                          value={name}
                          readOnly={readOnly}
                          onChange={(e) =>
                            update(
                              false,
                              queries.map((pair, j) => (i === j ? [e.target.value, statement] : pair))
                            )
                          }
                        />
                      }
                    />
                    {remove(i)}
                  </div>
                  <Input.TextArea
                    aria-label="SQL"
                    autoSize={{ minRows: 2, maxRows: 8 }}
                    placeholder="SELECT …"
                    value={statement}
                    readOnly={readOnly}
                    onChange={(e) =>
                      update(
                        false,
                        queries.map((pair, j) => (i === j ? [name, e.target.value] : pair))
                      )
                    }
                  />
                </div>
              ))}
          {!readOnly && (
            <Button
              className={styles.formAddButton}
              icon={<Add size={16} aria-hidden />}
              disabled={(writing ? targets.length : queries.length) >= 64}
              onClick={() =>
                writing
                  ? update(true, queries, [...targets, { kind: 'insert', name: '', object: '', fields: '', keys: '' }])
                  : update(false, [...queries, ['', '']])
              }
            >
              {t(writing ? 'SourceStream.odbc.addTarget' : 'SourceStream.sql.addQuery')}
            </Button>
          )}
        </div>
        {issue && showValidation && <Alert type="error" message={t('SourceStream.' + issue)} />}
      </div>
    </>
  );
}
