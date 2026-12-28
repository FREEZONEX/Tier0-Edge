import type { SourceDocument } from '@/apis/core-api/source-stream';

export const snmpCredentialFields = ['username', 'authPassphrase', 'privPassphrase'] as const;

export function snmpCredentialIssue(field: string, value: string) {
  const length = new TextEncoder().encode(value).length;
  if (field === 'username') {
    if (!length || length > 32 || ['\u0000', '\r', '\n'].some((char) => value.includes(char)))
      return 'validation.snmpUser';
  } else if (length < 8 || length > 255) return 'validation.snmpPassphrase';
}

export const tlsCredentialFields = ['caCertificatePem', 'clientCertificatePem', 'clientPrivateKeyPem'] as const;

export interface SourceCredentialsDraft {
  kind: 'none' | 'basic' | 'bearer' | 'custom' | 'oauth2';
  username: string;
  secret: string;
  namedSecrets?: { name: string; value: string }[];
  tls?: Partial<Record<(typeof tlsCredentialFields)[number], string>>;
}
export const EMPTY_SOURCE_CREDENTIALS: SourceCredentialsDraft = { kind: 'none', username: '', secret: '' };

export function credentialKindForDocument(
  document: SourceDocument,
  fallback: SourceCredentialsDraft['kind'] = 'none'
): SourceCredentialsDraft['kind'] {
  if (document.protocol === 'opcda' || (document.protocol === 'edge-sql' && document.endpoint?.startsWith('odbc://')))
    return 'basic';
  if (document.protocol === 'snmp') return 'custom';
  if (document.http?.oauth) return 'oauth2';
  if (document.http?.authentication)
    return document.http.authentication === 'http' ? 'custom' : document.http.authentication;
  if (document.protocol === 'http-api') return document.role === 'server' ? 'bearer' : 'none';
  return document.credentialRef ? 'basic' : fallback;
}

/** JSON edits can change the connector without going through the template picker. */
export function credentialDraftKeys(document?: SourceDocument, draftKey = '') {
  const scope = JSON.stringify([
    draftKey,
    document?.http ? 'http-api' : document?.protocol,
    document?.role ?? 'client',
    document?.sourceType,
    document?.extensions?.catalogPreset,
  ]);
  const kind =
    document?.protocol === 'file-read'
      ? document.endpoint.split(':', 1)[0]
      : document?.http
        ? document.extensions?.influxdb2
          ? 'influx2-token'
          : credentialKindForDocument(document)
        : undefined;
  return { scope, key: kind ? `${scope}:${kind}` : scope };
}

/** Empty inputs never invent values for the public names returned by the API. */
export function namedSecretValues(draft: SourceCredentialsDraft): Record<string, string> | undefined {
  if ((draft.namedSecrets?.length ?? 0) > 128) return;
  const values: Record<string, string> = Object.create(null);
  for (const item of draft.namedSecrets ?? []) {
    if (
      !item.name.trim() ||
      new TextEncoder().encode(item.name).length > 128 ||
      ['\u0000', '\r', '\n'].some((character) => item.name.includes(character)) ||
      !item.value ||
      new TextEncoder().encode(item.value).length > 65536 ||
      item.name in values
    )
      return;
    values[item.name] = item.value;
  }
  for (const [name, value] of Object.entries(draft.tls ?? {})) {
    if (!value) continue;
    if (name in values || new TextEncoder().encode(value).length > 65536) return;
    values[name] = value;
  }
  if (Boolean(values.clientCertificatePem) !== Boolean(values.clientPrivateKeyPem)) return;
  if (Object.keys(values).length > 128) return;
  return values;
}

export function supportsTLSCredentials(document: SourceDocument) {
  if (document.role === 'server') return false;
  if (document.protocol === 'opcua') return !!document.opcua && document.opcua.securityMode !== 'None';
  if (document.protocol === 'mqtt') return document.endpoint.startsWith('mqtts://');
  if (document.http || document.protocol === 'file-read') return document.endpoint.startsWith('https://');
  if (document.protocol === 'edge-sql') {
    return !document.endpoint?.startsWith('odbc://') && !!document.sql && document.sql.tlsMode !== 'disable';
  }
  return false;
}

export function tlsCredentialIssue(document: SourceDocument, draft: SourceCredentialsDraft) {
  if (Object.values(draft.tls ?? {}).some(Boolean) && !supportsTLSCredentials(document))
    return 'validation.tlsTransport';
  const present = (name: (typeof tlsCredentialFields)[number]) =>
    Boolean(draft.tls?.[name] || draft.namedSecrets?.some((secret) => secret.name === name && secret.value));
  if (present('clientCertificatePem') !== present('clientPrivateKeyPem'))
    return 'validation.credentials.values.clientCertificatePem.pairRequired';
}

export interface SourceCredentialPayload {
  kind: Exclude<SourceCredentialsDraft['kind'], 'none'>;
  username?: string;
  secret?: string;
  values?: Record<string, string>;
}

export function credentialPayload(
  document: SourceDocument,
  draft: SourceCredentialsDraft
): SourceCredentialPayload | undefined {
  const values = namedSecretValues(draft);
  if (!values) return;
  if (document.protocol === 'file-read' && document.endpoint.startsWith('sftp://') && draft.kind === 'custom') {
    if (!draft.username.trim() || !draft.secret.trim() || Object.keys(values).length) return;
    return { kind: 'custom' as const, values: { username: draft.username, privateKey: draft.secret } };
  }
  if (document.protocol === 'snmp') {
    if (
      draft.kind !== 'custom' ||
      Object.keys(values).length !== snmpCredentialFields.length ||
      snmpCredentialFields.some((field) => snmpCredentialIssue(field, values[field] ?? ''))
    )
      return;
    return { kind: 'custom' as const, values };
  }
  if (Object.values(draft.tls ?? {}).some(Boolean) && !supportsTLSCredentials(document)) return;
  if (document.protocol === 'http-api' && document.role === 'server' && !document.http?.anonymous) {
    if (draft.secret && values.token && values.token !== draft.secret) return;
    if (draft.secret) values.token = draft.secret;
    if (!values.token) return;
    return { kind: 'custom' as const, values };
  }
  if (document.extensions?.influxdb2 && document.protocol === 'http-api') {
    if (draft.kind !== 'custom' || !draft.secret.trim()) return;
    return { kind: 'custom' as const, values: { ...values, token: draft.secret } };
  }
  if (draft.kind === 'none') return Object.keys(values).length ? { kind: 'custom' as const, values } : undefined;
  if (draft.kind === 'custom') return Object.keys(values).length ? { kind: 'custom' as const, values } : undefined;
  if (draft.kind === 'basic' && (!draft.username.trim() || !draft.secret)) return;
  if (draft.kind === 'bearer' && !draft.secret) return;
  if (draft.kind === 'oauth2' && document.http?.oauth?.clientAuthentication !== 'none' && !draft.secret) return;
  return {
    kind: draft.kind,
    username: draft.username,
    secret: draft.kind === 'oauth2' && document.http?.oauth?.clientAuthentication === 'none' ? '' : draft.secret,
    ...(Object.keys(values).length ? { values } : {}),
  };
}

export const credentialDraftEntered = (draft: SourceCredentialsDraft) =>
  Boolean(draft.username || draft.secret || draft.namedSecrets?.length || Object.values(draft.tls ?? {}).some(Boolean));
