import { sourceCatalogPreset } from './source-catalog-preset.ts';
import { businessSourceProfiles } from './business-source-profiles.ts';
import type { SourceDocument, SourceTypeDefinition } from '@/apis/core-api/source-stream';
import type { InfluxDestination } from './influx-write';
import type { SourceCredentialsDraft } from './source-credentials';

export const vendorSourceTypes = [
  'pi-web-api',
  'plex-mes',
  'wms-rest',
  'sap-odata',
  'yonyou-yonbip',
  'kingdee-jdy',
  'ngp',
  'kingdee-k3cloud',
  'salesforce',
  'teamcenter',
  'hikvision-isapi',
  'dynamics-365',
  'oracle-fusion',
  'netsuite',
  'maintainx',
  'labvantage',
  'aras-innovator',
  'mtconnect',
  ...businessSourceProfiles,
  'amazon-redshift',
  'google-bigquery',
  'amazon-s3',
  'azure-blob',
  'snowflake-sql',
  'influxdb-v1',
  'influxdb-v2',
  'databricks-sql',
] as const;

/** Existing Plant0 connections remain readable without exposing a creation template. */
export function validSourceType(document: SourceDocument): boolean {
  if (document.sourceType === undefined) return true;
  return (
    typeof document.sourceType === 'string' &&
    (vendorSourceTypes.some((id) => id === document.sourceType) || document.sourceType === 'plant0-simctl') &&
    ['http-api', 'oauth2'].includes(document.protocol) &&
    document.role !== 'server'
  );
}

/** OAuth is an HTTP authentication method; preserve the stored protocol for API compatibility. */
export function sourceProtocolId(protocol: string): string {
  return protocol === 'oauth2' ? 'http-api' : protocol;
}

export const sqlDatabases = {
  postgresql: { port: 5432 },
  mysql: { port: 3306 },
  sqlserver: { port: 1433 },
  oracle: { port: 1521 },
  odbc: { port: null },
};
export type DatabaseType = keyof typeof sqlDatabases | 'influxdb';
type DisplayDocument = Pick<SourceDocument, 'protocol' | 'role' | 'sourceType'> &
  Partial<Pick<SourceDocument, 'endpoint' | 'extensions'>>;

export function influxDestination(doc: DisplayDocument): InfluxDestination | undefined {
  if (doc.protocol !== 'http-api' || doc.sourceType || doc.role === 'server') return;
  const { influxdb18, influxdb2 } = doc.extensions ?? {};
  if (influxdb18 && influxdb2) return;
  if (typeof influxdb18?.database === 'string') return { database: influxdb18.database };
  if (typeof influxdb2?.org === 'string' && typeof influxdb2.bucket === 'string')
    return { org: influxdb2.org, bucket: influxdb2.bucket };
}

export function databaseType(doc: DisplayDocument): DatabaseType | undefined {
  if (influxDestination(doc)) return 'influxdb';
  if (doc.protocol !== 'edge-sql') return;
  const scheme = doc.endpoint?.split('://')[0].toLowerCase();
  if (scheme === 'postgres' || scheme === 'postgresql') return 'postgresql';
  if (scheme === 'sqlserver' || scheme === 'mysql' || scheme === 'oracle' || scheme === 'odbc') return scheme;
}

export function sourceTypeLabelKey(document: DisplayDocument): string {
  const database = databaseType(document);
  if (database) return 'SourceStream.catalogName.' + database;
  return sourceProtocolId(document.protocol) === 'http-api'
    ? `SourceStream.catalogName.http-${document.role || 'client'}`
    : `SourceStream.catalogName.${document.protocol}`;
}

// Keep grouping and filters on the transport, but identify the actual integration on each row.
export function sourceIntegrationLabelKey(document: DisplayDocument): string {
  if (document.sourceType && vendorSourceTypes.some((id) => id === document.sourceType))
    return 'SourceStream.vendorName.' + document.sourceType;
  const preset = sourceCatalogPreset(document.protocol, document.extensions?.catalogPreset, document.role);
  if (preset) return 'SourceStream.catalogName.' + preset;
  if (document.protocol === 'tcp' && document.role) return 'SourceStream.catalogName.tcp-' + document.role;
  return sourceTypeLabelKey(document);
}

interface VendorParameterSchema {
  type?: string;
  maxItems?: number;
  items?: { properties?: Record<string, { type?: string }> };
}

export function vendorParameterProperties(profile: SourceTypeDefinition) {
  const schema = profile.configSchema as
    | {
        properties?: {
          http?: { properties?: { parameters?: { properties?: Record<string, VendorParameterSchema> } } };
        };
      }
    | undefined;
  return schema?.properties?.http?.properties?.parameters?.properties ?? {};
}

export function vendorParameterKeys(profile: SourceTypeDefinition): string[] {
  return [
    ...new Set([
      ...(profile.parameterKeys ?? []),
      ...Object.keys(vendorParameterProperties(profile)),
      ...Object.keys(profile.document.http?.parameters ?? {}),
    ]),
  ];
}

/** Keep the visible draft; omit only unused alternatives in a declared OR group. */
export function vendorCredentialDraft(profile: SourceTypeDefinition | undefined, draft: SourceCredentialsDraft) {
  const alternatives = profile?.credentialAnyOf || [];
  if (!alternatives.some((name) => draft.namedSecrets?.some((item) => item.name === name && item.value))) return draft;
  return {
    ...draft,
    namedSecrets: draft.namedSecrets?.filter((item) => !alternatives.includes(item.name) || Boolean(item.value)),
  };
}

/** A vendor can require all declared keys, with one group of alternatives. */
export function missingVendorCredentials(profile: SourceTypeDefinition | undefined, draft: SourceCredentialsDraft) {
  if (draft.kind !== 'custom' || !profile?.credentialKeys?.length) return [];
  const provided = new Set(draft.namedSecrets?.filter((item) => item.value).map((item) => item.name));
  const alternatives = profile.credentialAnyOf ?? [];
  const required = profile.credentialKeys.filter((key) => !alternatives.includes(key) && !provided.has(key));
  if (required.length) return required;
  return alternatives.some((key) => provided.has(key)) ? [] : alternatives;
}
