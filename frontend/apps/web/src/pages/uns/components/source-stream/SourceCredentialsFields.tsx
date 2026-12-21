import { ChevronDown, ChevronRight, Plus, Trash2 } from 'lucide-react';
import { type FC } from 'react';
import { Alert, Button, Collapse, Input, Select, Space, Tag } from 'antd';
import SourceValidatedField from './SourceValidatedField';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';
import type { InfluxDestination } from './influx-write';
import {
  credentialDraftEntered,
  snmpCredentialFields,
  snmpCredentialIssue,
  tlsCredentialFields,
  type SourceCredentialsDraft,
} from './source-credentials';

export { EMPTY_SOURCE_CREDENTIALS, type SourceCredentialsDraft } from './source-credentials';

const SourceCredentialsFields: FC<{
  value: SourceCredentialsDraft;
  onChange: (value: SourceCredentialsDraft) => void;
  canManage: boolean;
  retry?: boolean;
  existing?: boolean;
  disabled?: boolean;
  allowBearer?: boolean;
  allowMQTTCertificates?: boolean;
  allowAnonymous?: boolean;
  allowNamedSecrets?: boolean;
  existingKeys?: string[];
  serverBearer?: boolean;
  fixedKind?: boolean;
  influx?: InfluxDestination;
  snmp?: boolean;
  protocol?: 'mqtt' | 'opcua';
  fileKinds?: string[];
  vendorKeys?: string[];
  missingKeys?: string[];
  credentialAnyOf?: string[];
  allowOAuth?: boolean;
  requireOAuthSecret?: boolean;
  showValidation?: boolean;
}> = ({
  value,
  onChange,
  canManage,
  retry = false,
  existing = false,
  disabled = false,
  allowBearer = false,
  allowMQTTCertificates = false,
  allowAnonymous = true,
  allowNamedSecrets = false,
  existingKeys = [],
  serverBearer = false,
  fixedKind = false,
  influx,
  snmp = false,
  protocol,
  fileKinds,
  vendorKeys,
  missingKeys,
  credentialAnyOf,
  allowOAuth = false,
  requireOAuthSecret = true,
  showValidation = false,
}) => {
  const t = useTranslate();
  const credentialsRequired = canManage && (!existing || credentialDraftEntered(value));
  const missingUsername = showValidation && credentialsRequired && !value.username.trim();
  const missingSecret = showValidation && credentialsRequired && !value.secret;
  const fields = snmp ? snmpCredentialFields : value.kind === 'custom' ? vendorKeys : undefined;
  if (fileKinds?.length === 0) return null;
  if (fields?.length) {
    const alternativesHint = credentialAnyOf?.length
      ? t('SourceStream.credentialAlternatives', {
          fields: credentialAnyOf.map((key) => t(`SourceStream.vendorField.${key}`, undefined, key)).join(' / '),
        })
      : undefined;
    const missingAlternative =
      showValidation && credentialsRequired && credentialAnyOf?.find((key) => missingKeys?.includes(key));
    return (
      <div className={`${styles.editor} ${styles['full-width']}`}>
        {alternativesHint && !missingAlternative && <span className={styles['full-width']}>{alternativesHint}</span>}
        {fields.map((field) => {
          const Field = snmp && field === 'username' ? Input : Input.Password;
          const fieldValue = value.namedSecrets?.find((item) => item.name === field)?.value ?? '';
          const fieldIssue = snmp ? snmpCredentialIssue(field, fieldValue) : undefined;
          const alternative = credentialAnyOf?.includes(field);
          const caption = snmp
            ? t(`SourceStream.snmp.${field}`)
            : t(`SourceStream.vendorField.${field}`, undefined, field);
          const error = fieldIssue
            ? t('SourceStream.' + fieldIssue)
            : field === missingAlternative
              ? alternativesHint
              : !alternative && missingKeys?.includes(field)
                ? t('SourceStream.missingVendorCredential', { fields: caption })
                : undefined;
          return (
            <SourceValidatedField
              key={field}
              required={credentialsRequired && !alternative}
              error={showValidation && credentialsRequired ? error : undefined}
              label={
                snmp ? <ProtocolFieldHelp label={caption} hint={t(`SourceStream.fieldHelp.snmp.${field}`)} /> : caption
              }
              control={
                <Field
                  aria-label={caption}
                  autoComplete={field === 'username' ? 'off' : 'new-password'}
                  disabled={disabled || !canManage}
                  placeholder={existing ? t('SourceStream.keepCredentials') : undefined}
                  value={fieldValue}
                  onChange={(event) => {
                    const next = [
                      ...(value.namedSecrets ?? []).filter((item) => item.name !== field),
                      { name: field, value: event.target.value },
                    ];
                    onChange({ ...value, kind: 'custom', namedSecrets: next.filter((item) => item.value) });
                  }}
                />
              }
            />
          );
        })}
        {existing && canManage && !!value.namedSecrets?.length && (
          <Alert
            className={styles['full-width']}
            type="info"
            showIcon
            message={t(snmp ? 'SourceStream.snmp.replaceCredentials' : 'SourceStream.replaceSecretsHint')}
          />
        )}
      </div>
    );
  }
  const influxToken = influx && 'bucket' in influx;
  const namedKeys = existingKeys.filter(
    (key) => !tlsCredentialFields.some((field) => field === key) && !(serverBearer && key === 'token')
  );
  const showNamedSecrets =
    allowNamedSecrets &&
    !influxToken &&
    ((!serverBearer && value.kind === 'custom') || namedKeys.length > 0 || Boolean(value.namedSecrets?.length));
  return (
    <div className={styles['full-width']}>
      <div className={styles.editor}>
        {!serverBearer && !influxToken && (value.kind !== 'oauth2' || allowOAuth) && (
          <label className={`${styles.field} ${styles['full-width']}`}>
            <ProtocolFieldHelp
              label={t('SourceStream.authentication')}
              hint={t(
                !canManage
                  ? 'SourceStream.credentialPermission'
                  : protocol
                    ? `SourceStream.fieldHelp.auth.${protocol}`
                    : 'SourceStream.credentialHint'
              )}
            />
            <Select
              aria-label={t('SourceStream.authentication')}
              suffixIcon={<ChevronDown size={16} aria-hidden />}
              value={value.kind}
              disabled={disabled || !canManage || retry || fixedKind}
              options={[
                { value: 'none', label: t('SourceStream.authNone'), disabled: existing || !allowAnonymous },
                { value: 'basic', label: t('SourceStream.authBasic') },
                ...(allowBearer || fileKinds?.includes('bearer')
                  ? [{ value: 'bearer', label: t('SourceStream.authBearer') }]
                  : []),
                ...(fileKinds?.includes('custom')
                  ? [{ value: 'custom', label: t('SourceStream.file.sshPrivateKey') }]
                  : []),
                ...(allowMQTTCertificates || (protocol === 'mqtt' && value.kind === 'custom')
                  ? [{ value: 'custom', label: t('SourceStream.tls.certificates'), disabled: !allowMQTTCertificates }]
                  : []),
                ...(allowNamedSecrets || allowOAuth ? [{ value: 'custom', label: t('SourceStream.authCustom') }] : []),
                ...(allowOAuth ? [{ value: 'oauth2', label: t('SourceStream.authOAuth') }] : []),
              ]}
              onChange={(kind) => onChange({ ...value, kind, username: '', secret: '', namedSecrets: undefined })}
            />
          </label>
        )}
        {value.kind === 'oauth2' ? (
          requireOAuthSecret && (
            <SourceValidatedField
              label={t('SourceStream.oauth.clientSecret')}
              required={credentialsRequired}
              error={missingSecret ? t('SourceStream.validation.secretMissing') : undefined}
              control={
                <Input.Password
                  autoComplete="new-password"
                  value={value.secret}
                  disabled={disabled || !canManage}
                  placeholder={existing ? t('SourceStream.keepCredentials') : undefined}
                  onChange={(e) => onChange({ ...value, secret: e.target.value })}
                />
              }
            />
          )
        ) : (
          <>
            {(influxToken || value.kind === 'bearer') && (
              <SourceValidatedField
                label={t(influxToken ? 'SourceStream.influxToken' : 'SourceStream.authBearer')}
                required={credentialsRequired}
                error={missingSecret ? t('SourceStream.validation.secretMissing') : undefined}
                control={
                  <Input.Password
                    autoComplete="new-password"
                    value={value.secret}
                    disabled={disabled || !canManage}
                    placeholder={existing ? t('SourceStream.keepCredentials') : undefined}
                    onChange={(e) => onChange({ ...value, secret: e.target.value })}
                  />
                }
              />
            )}
            {showNamedSecrets && value.kind === 'custom' && (
              <ProtocolFieldHelp
                label={t('SourceStream.authentication')}
                hint={t('SourceStream.authCustomHint')}
                showLabel={false}
              />
            )}
            {(value.kind === 'basic' || (value.kind === 'custom' && fileKinds?.includes('custom'))) && (
              <>
                <SourceValidatedField
                  label={
                    protocol ? (
                      <ProtocolFieldHelp
                        label={t('SourceStream.username')}
                        hint={t('SourceStream.fieldHelp.username')}
                      />
                    ) : (
                      t('SourceStream.username')
                    )
                  }
                  required={credentialsRequired}
                  error={missingUsername ? t('SourceStream.validation.usernameMissing') : undefined}
                  control={
                    <Input
                      autoComplete="off"
                      placeholder={existing ? t('SourceStream.keepCredentials') : undefined}
                      value={value.username}
                      disabled={disabled || !canManage}
                      onChange={(event) => onChange({ ...value, username: event.target.value })}
                    />
                  }
                />
                <SourceValidatedField
                  label={
                    protocol && value.kind === 'basic' ? (
                      <ProtocolFieldHelp label={t('SourceStream.secret')} hint={t('SourceStream.fieldHelp.password')} />
                    ) : (
                      t(value.kind === 'custom' ? 'SourceStream.file.sshPrivateKey' : 'SourceStream.secret')
                    )
                  }
                  required={credentialsRequired}
                  error={missingSecret ? t('SourceStream.validation.secretMissing') : undefined}
                  control={
                    value.kind === 'custom' ? (
                      <Input.TextArea
                        className={styles['private-key']}
                        spellCheck={false}
                        autoComplete="off"
                        value={value.secret}
                        disabled={disabled || !canManage}
                        onChange={(event) => onChange({ ...value, secret: event.target.value })}
                      />
                    ) : (
                      <Input.Password
                        autoComplete="new-password"
                        placeholder={existing ? t('SourceStream.keepCredentials') : undefined}
                        value={value.secret}
                        disabled={disabled || !canManage}
                        onChange={(event) => onChange({ ...value, secret: event.target.value })}
                      />
                    )
                  }
                />
              </>
            )}
          </>
        )}
      </div>
      {showNamedSecrets && (
        <Collapse
          expandIcon={({ isActive }) => (
            <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
          )}
          key={value.kind === 'custom' ? 'custom-secrets' : 'other-secrets'}
          defaultActiveKey={value.kind === 'custom' ? ['secrets'] : []}
          ghost
          className={styles['config-advanced']}
          items={[
            {
              key: 'secrets',
              label: (
                <Space>
                  {t('SourceStream.namedSecrets')}
                  <ProtocolFieldHelp
                    label={t('SourceStream.namedSecrets')}
                    hint={t('SourceStream.namedSecretsHint')}
                    showLabel={false}
                  />
                </Space>
              ),
              children: (
                <div className={styles.section}>
                  {namedKeys.length > 0 && (
                    <Space wrap>
                      <span>{t('SourceStream.savedSecretNames')}</span>
                      {namedKeys.map((name) => (
                        <Tag key={name}>{name}</Tag>
                      ))}
                    </Space>
                  )}
                  {(namedKeys.length > 0 || Boolean(value.namedSecrets?.length)) && existing && (
                    <Alert type="warning" showIcon message={t('SourceStream.replaceSecretsHint')} />
                  )}
                  <div className={styles.configGroupList}>
                    {(value.namedSecrets ?? []).map((item, index) => (
                      <div key={index} className={styles.httpHeaderRow}>
                        <Input
                          aria-label={t('SourceStream.secretName')}
                          placeholder={t('SourceStream.secretName')}
                          value={item.name}
                          disabled={disabled || !canManage}
                          onChange={(e) =>
                            onChange({
                              ...value,
                              namedSecrets: value.namedSecrets?.map((row, i) =>
                                i === index ? { ...row, name: e.target.value } : row
                              ),
                            })
                          }
                        />
                        <Input.Password
                          aria-label={t('SourceStream.secret')}
                          autoComplete="new-password"
                          value={item.value}
                          disabled={disabled || !canManage}
                          onChange={(e) =>
                            onChange({
                              ...value,
                              namedSecrets: value.namedSecrets?.map((row, i) =>
                                i === index ? { ...row, value: e.target.value } : row
                              ),
                            })
                          }
                        />
                        <Button
                          icon={<Trash2 size={16} aria-hidden />}
                          aria-label={t('common.delete')}
                          disabled={disabled || !canManage}
                          onClick={() =>
                            onChange({ ...value, namedSecrets: value.namedSecrets?.filter((_, i) => i !== index) })
                          }
                        />
                      </div>
                    ))}
                    <Button
                      className={styles.formAddButton}
                      icon={<Plus size={16} aria-hidden />}
                      disabled={disabled || !canManage}
                      onClick={() =>
                        onChange({ ...value, namedSecrets: [...(value.namedSecrets ?? []), { name: '', value: '' }] })
                      }
                    >
                      {t('SourceStream.addNamedSecret')}
                    </Button>
                  </div>
                </div>
              ),
            },
          ]}
        />
      )}
    </div>
  );
};

export default SourceCredentialsFields;
