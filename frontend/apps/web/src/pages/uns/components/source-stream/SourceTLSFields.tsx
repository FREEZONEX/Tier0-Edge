import { ChevronDown, ChevronRight } from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
import { Alert, Button, Collapse, Input, Select, Space, Tag, Upload } from 'antd';
import { Upload as UploadIcon } from '@carbon/icons-react';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import {
  supportsTLSCredentials,
  tlsCredentialFields,
  tlsCredentialIssue,
  type SourceCredentialsDraft,
} from './source-credentials';
import styles from './index.module.scss';
import ProtocolFieldHelp from './ProtocolFieldHelp';

export default function SourceTLSFields({
  document,
  onDocumentChange,
  canManageCredentials,
  value,
  savedValues,
  onChange,
  disabled,
  onReadingChange,
}: {
  document: SourceDocument;
  onDocumentChange?: (document: SourceDocument) => void;
  canManageCredentials: boolean;
  value: SourceCredentialsDraft;
  savedValues?: SourceCredentialsDraft['tls'];
  onChange: (value: SourceCredentialsDraft) => void;
  disabled: boolean;
  onReadingChange: (reading: boolean) => void;
}) {
  const t = useTranslate();
  const [error, setError] = useState(false);
  const [reading, setReading] = useState(false);
  const latest = useRef(value);
  const active = useRef(false);
  const secure = supportsTLSCredentials(document);
  const target = `${document.protocol}:${document.role}:${document.endpoint}:${secure}`;
  const currentTarget = useRef(target);
  useEffect(() => {
    latest.current = value;
    currentTarget.current = target;
  }, [value, target]);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
      onReadingChange(false);
    };
  }, [onReadingChange]);
  const { sql, http, opcua } = document;
  const sqlMode = sql && !sql.query && !sql.wms && !document.endpoint.startsWith('odbc://');
  const issue = tlsCredentialIssue(document, value);
  if (issue === 'validation.tlsTransport')
    return (
      <Alert
        type="error"
        showIcon
        message={t('SourceStream.validation.tlsTransport')}
        action={
          !tlsCredentialFields.some((field) => savedValues?.[field]) && (
            <Button disabled={disabled || reading} onClick={() => onChange({ ...value, tls: undefined })}>
              {t('common.delete')}
            </Button>
          )
        }
      />
    );
  if (!secure && !sqlMode) return null;
  const publicTrust = http?.caCertificate || sql?.caCertificate || opcua?.serverCertificate;
  const editPublicTrust = publicTrust || (!canManageCredentials && (http || sql || opcua));
  return (
    <Collapse
      expandIcon={({ isActive }) => (
        <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
      )}
      ghost
      className={styles['config-advanced']}
      items={[
        {
          key: 'tls',
          label: sqlMode ? 'TLS' : t('SourceStream.tls.certificates'),
          children: (
            <div className={styles.section}>
              {sqlMode && (
                <Select
                  suffixIcon={<ChevronDown size={16} aria-hidden />}
                  aria-label="TLS"
                  value={sql.tlsMode || 'verify-full'}
                  disabled={!onDocumentChange || reading}
                  options={[
                    { value: 'verify-full', label: t('SourceStream.sql.verifyTls') },
                    {
                      value: 'disable',
                      label: t('SourceStream.sql.disableTls'),
                      disabled:
                        !!publicTrust || !!document.extensions?.tls || Object.values(value.tls ?? {}).some(Boolean),
                    },
                  ]}
                  onChange={(tlsMode) => onDocumentChange?.({ ...document, sql: { ...sql, tlsMode } })}
                />
              )}
              {error && <Alert type="error" showIcon message={t('SourceStream.tls.invalidFile')} />}
              {issue && <Alert type="warning" showIcon message={t('SourceStream.' + issue)} />}
              {secure && editPublicTrust && (
                <label className={styles.field}>
                  {opcua || document.mqtt ? (
                    <ProtocolFieldHelp
                      label={t(opcua ? 'SourceStream.serverCertificate' : 'SourceStream.caCertificate')}
                      hint={t('SourceStream.fieldHelp.tls.caCertificatePem')}
                    />
                  ) : (
                    <span>{t('SourceStream.caCertificate')}</span>
                  )}
                  <Input.TextArea
                    value={publicTrust || ''}
                    rows={3}
                    readOnly={!onDocumentChange}
                    onChange={(event) => {
                      const pem = event.target.value;
                      if (http) onDocumentChange?.({ ...document, http: { ...http, caCertificate: pem } });
                      else if (sql) onDocumentChange?.({ ...document, sql: { ...sql, caCertificate: pem } });
                      else if (opcua) onDocumentChange?.({ ...document, opcua: { ...opcua, serverCertificate: pem } });
                    }}
                  />
                </label>
              )}
              {secure &&
                tlsCredentialFields
                  .filter((field) => field !== 'caCertificatePem' || !editPublicTrust)
                  .map((field) => (
                    <Space key={field} wrap>
                      {opcua || document.mqtt ? (
                        <ProtocolFieldHelp
                          label={t(`SourceStream.tls.${field}`)}
                          hint={t(`SourceStream.fieldHelp.tls.${field}`)}
                        />
                      ) : (
                        <span>{t(`SourceStream.tls.${field}`)}</span>
                      )}
                      <Upload
                        accept=".pem,.crt,.cer,.key"
                        disabled={disabled || reading}
                        showUploadList={false}
                        beforeUpload={async (file) => {
                          setReading(true);
                          onReadingChange(true);
                          setError(false);
                          try {
                            if (file.size > 65536) throw new Error('certificate size');
                            const pem = await file.text();
                            const block =
                              field === 'clientPrivateKeyPem'
                                ? /-----BEGIN (?:RSA |EC )?PRIVATE KEY-----/
                                : /-----BEGIN CERTIFICATE-----/;
                            if (!block.test(pem)) throw new Error('certificate encoding');
                            if (active.current && currentTarget.current === target)
                              onChange({ ...latest.current, tls: { ...latest.current.tls, [field]: pem } });
                          } catch {
                            if (active.current && currentTarget.current === target) setError(true);
                          } finally {
                            if (active.current) setReading(false);
                            if (active.current) onReadingChange(false);
                          }
                          return Upload.LIST_IGNORE;
                        }}
                      >
                        <Button
                          icon={<UploadIcon size={16} />}
                          disabled={disabled || reading}
                          aria-label={t(`SourceStream.tls.${field}`)}
                        >
                          {t('common.upload')}
                        </Button>
                      </Upload>
                      {value.tls?.[field] && (
                        <>
                          <Tag>
                            {t(
                              value.tls[field] === savedValues?.[field]
                                ? 'SourceStream.saved'
                                : 'SourceStream.tls.selected'
                            )}
                          </Tag>
                          {!savedValues?.[field] && (
                            <Button
                              type="text"
                              disabled={disabled || reading}
                              onClick={() => onChange({ ...value, tls: { ...value.tls, [field]: undefined } })}
                            >
                              {t('common.delete')}
                            </Button>
                          )}
                        </>
                      )}
                    </Space>
                  ))}
            </div>
          ),
        },
      ]}
    />
  );
}
