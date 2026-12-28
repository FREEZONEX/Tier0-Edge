import { isOdbcWriter } from './odbc.ts';
import type { ProgramDocument, Source } from '@/apis/core-api/source-stream';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';
import {
  validSQLStatement,
  validWorkflowInterval,
  workflowIssues,
  type ProgramWorkflow,
  type WorkflowAction,
} from './program-workflow.ts';
import { identityFields, isRecord, recordFields, recordLists } from './workflow-records.ts';
import { influxDestination } from './source-types.ts';

type ReadAction = Extract<WorkflowAction, { kind: 'source' }>;
type WriteAction = Extract<WorkflowAction, { kind: 'write' }>;

export interface PlannedCollectionTable {
  name: string;
  parentId: string;
  recordSchema?: MetaSchema;
}

export type ColumnSchemaType = 'string' | 'integer' | 'number' | 'boolean' | 'object' | 'array' | 'any';

export interface ColumnMappingRow {
  sourcePath: string;
  targetKey: string;
  type: ColumnSchemaType;
  sampleValue: unknown;
  included: boolean;
  nested?: boolean;
}

export interface DetectedFieldInfo {
  key: string;
  inferredType: string;
  sampleValue: unknown;
  isIdentityCandidate: boolean;
  nested?: boolean;
}

export interface DetectedCollectionMapping {
  mode: 'list' | 'single';
  recordPath: string;
  identityPath?: string;
  recordCount: number;
  fields: string[];
  fieldInfos: DetectedFieldInfo[];
  nestedFieldInfos: DetectedFieldInfo[];
  records: Record<string, unknown>[];
  candidatePaths: { path: string; count: number }[];
  candidateIdentities: string[];
}

export function collectionReadAction(workflow: ProgramWorkflow): ReadAction | undefined {
  return workflow.actions.find((action): action is ReadAction => action.kind === 'source');
}

export function collectionWriteAction(workflow: ProgramWorkflow): WriteAction | undefined {
  return workflow.actions.find((action): action is WriteAction => action.kind === 'write');
}

/**
 * Matches backend live-fetch guardrails in `backend/internal/domain/sourcestream/program_v2_host.go`:
 * - HTTP Client / OAuth2 `request` with GET or HEAD
 * - Edge SQL `sql:*` on MySQL/PostgreSQL or a read-only ODBC source (`previewSQL`)
 * - Vendor API `vendor:*` read operations
 */
export function canLiveFetchCollection(source: Source, workflow: ProgramWorkflow): boolean {
  const read = collectionReadAction(workflow);
  if (!read || !read.source) return false;
  if (read.operation === 'request') {
    return ['GET', 'HEAD'].includes(read.method);
  }
  if (read.operation === 'read') {
    const ref = read.source.resource ?? '';
    if (ref.startsWith('vendor:')) return true;
    if (ref.startsWith('sql:') && source.protocol === 'edge-sql') {
      return (
        !isOdbcWriter(source.document) && /^(mysql|postgresql|postgres|odbc):/i.test(source.document.endpoint ?? '')
      );
    }
  }
  return false;
}

export function withCollectionTarget(workflow: ProgramWorkflow, collectionId: string): ProgramWorkflow {
  const output = collectionWriteAction(workflow);
  if (!output) return workflow;
  const target = collectionId ? `collection:${collectionId}` : '';
  return {
    ...workflow,
    actions: workflow.actions.map((item) => (item.id === output.id ? { ...output, target } : item)),
  };
}

export function collectionStepReady(
  document: ProgramDocument,
  workflow: ProgramWorkflow,
  step: number,
  hasPlannedTable = false
): boolean {
  if (!document.name.trim()) return false;
  const read = collectionReadAction(workflow);
  const { trigger } = workflow;

  if (step === 0) {
    if (trigger.kind === 'interval' && !validWorkflowInterval(trigger.intervalMs)) return false;
    if (trigger.ingress) {
      return Boolean(trigger.ingress.path?.trim().startsWith('/'));
    }
    if (trigger.kind === 'source-event') {
      return Boolean(trigger.source?.id && trigger.source?.resource?.trim());
    }
    if (read) {
      if (!read.source?.id) return false;
      if (read.operation === 'request') {
        if (!read.path?.trim()) return false;
        if (read.input?.kind === 'json') {
          try {
            JSON.parse(read.input.value);
          } catch {
            return false;
          }
        }
        return true;
      }
      return (
        Boolean(read.source.resource?.trim()) &&
        (read.source.statement === undefined || validSQLStatement(read.source.statement))
      );
    }
    return true;
  }

  const candidateWorkflow = hasPlannedTable ? withCollectionTarget(workflow, 'planned-uns-table') : workflow;
  return workflowIssues(candidateWorkflow).length === 0;
}

const UNSAFE_SEGMENTS = new Set(['__proto__', 'prototype', 'constructor']);

export function readDotPath(record: unknown, path: string): unknown {
  if (!path) return record;
  let current: unknown = record;
  for (const segment of path.split('.')) {
    if (!segment || UNSAFE_SEGMENTS.has(segment) || current === null || typeof current !== 'object') {
      return undefined;
    }
    if (!Object.prototype.hasOwnProperty.call(current, segment)) return undefined;
    current = (current as Record<string, unknown>)[segment];
  }
  return current;
}

export function normalizeColumnType(raw: string): ColumnSchemaType {
  switch (raw) {
    case 'string':
    case 'integer':
    case 'number':
    case 'boolean':
    case 'object':
    case 'array':
      return raw;
    default:
      return 'any';
  }
}

function inferPathType(records: Record<string, unknown>[], path: string): string {
  const types = new Set<string>();
  for (const row of records) {
    const v = readDotPath(row, path);
    if (v === null || v === undefined) continue;
    if (Array.isArray(v)) types.add('array');
    else if (typeof v === 'number') types.add(Number.isInteger(v) ? 'integer' : 'number');
    else types.add(typeof v);
  }
  if (types.size === 0) return 'any';
  if (types.size === 1) return [...types][0];
  if (types.size === 2 && types.has('integer') && types.has('number')) return 'number';
  return 'mixed';
}

function buildFieldInfos(records: Record<string, unknown>[], identities: string[]): DetectedFieldInfo[] {
  const idSet = new Set(identities);
  return recordFields(records).map((key) => {
    const sampleRow = records.find((row) => row[key] !== undefined && row[key] !== null) ?? records[0];
    return {
      key,
      inferredType: inferPathType(records, key),
      sampleValue: sampleRow?.[key],
      isIdentityCandidate: idSet.has(key),
    };
  });
}

function buildNestedFieldInfos(records: Record<string, unknown>[], maxDepth = 4): DetectedFieldInfo[] {
  const seen = new Set<string>();
  const paths: string[] = [];
  const walk = (obj: Record<string, unknown>, prefix: string, depth: number) => {
    if (depth > maxDepth) return;
    for (const key of Object.keys(obj)) {
      if (!key || key.includes('.') || UNSAFE_SEGMENTS.has(key)) continue;
      const full = prefix ? `${prefix}.${key}` : key;
      const val = obj[key];
      if (isRecord(val)) {
        walk(val, full, depth + 1);
      } else if (depth >= 1 && !seen.has(full)) {
        seen.add(full);
        paths.push(full);
      }
    }
  };
  for (const row of records.slice(0, 10)) {
    walk(row, '', 0);
  }
  return paths.slice(0, 64).map((path) => {
    const sampleRow = records.find((row) => readDotPath(row, path) !== undefined && readDotPath(row, path) !== null);
    const sampleValue = sampleRow ? readDotPath(sampleRow, path) : undefined;
    const allScalarUnique =
      records.length > 0 &&
      records.every((row) => {
        const v = readDotPath(row, path);
        return (typeof v === 'string' && !!v.trim()) || (typeof v === 'number' && Number.isSafeInteger(v));
      }) &&
      new Set(records.map((row) => String(readDotPath(row, path)))).size === records.length;
    return {
      key: path,
      inferredType: inferPathType(records, path),
      sampleValue,
      isIdentityCandidate: allScalarUnique,
      nested: true,
    };
  });
}

export function detectCollectionMapping(
  sampleOutput: unknown,
  preferredPath?: string
): DetectedCollectionMapping | undefined {
  if (sampleOutput === null || sampleOutput === undefined) return undefined;
  const lists = recordLists(sampleOutput);
  if (lists.length > 0) {
    const primary =
      (preferredPath !== undefined ? lists.find((item) => item.path === preferredPath) : undefined) ??
      lists.find((item) => item.records.length > 0) ??
      lists[0];
    const identities = identityFields(primary.records);
    const fields = recordFields(primary.records);
    const nestedFieldInfos = buildNestedFieldInfos(primary.records);
    return {
      mode: 'list',
      recordPath: primary.path,
      identityPath: identities[0],
      recordCount: primary.records.length,
      fields,
      fieldInfos: buildFieldInfos(primary.records, identities),
      nestedFieldInfos,
      records: primary.records,
      candidatePaths: lists.map((item) => ({ path: item.path, count: item.records.length })),
      candidateIdentities: [
        ...identities,
        ...nestedFieldInfos.filter((item) => item.isIdentityCandidate).map((item) => item.key),
      ],
    };
  }
  if (isRecord(sampleOutput)) {
    const records = [sampleOutput];
    const identities = identityFields(records);
    const fields = recordFields(records);
    const nestedFieldInfos = buildNestedFieldInfos(records);
    return {
      mode: 'single',
      recordPath: '',
      identityPath: identities[0],
      recordCount: 1,
      fields,
      fieldInfos: buildFieldInfos(records, identities),
      nestedFieldInfos,
      records,
      candidatePaths: [],
      candidateIdentities: [
        ...identities,
        ...nestedFieldInfos.filter((item) => item.isIdentityCandidate).map((item) => item.key),
      ],
    };
  }
  return undefined;
}

export function applyDetectedMapping(workflow: ProgramWorkflow, detected: DetectedCollectionMapping): ProgramWorkflow {
  const read = collectionReadAction(workflow);
  const output = collectionWriteAction(workflow);
  if (!output) return workflow;
  const outputFrom = read?.id ?? workflow.trigger.id;

  const nextOutput: WriteAction =
    detected.mode === 'list'
      ? {
          ...output,
          fields: undefined,
          each: {
            records: { kind: 'field', step: outputFrom, path: detected.recordPath },
            identityPath: detected.identityPath ?? output.each?.identityPath ?? 'id',
            fields: undefined,
            fieldMap: undefined,
          },
        }
      : {
          ...output,
          each: undefined,
          fields: undefined,
          record: { kind: 'field', step: outputFrom, path: detected.recordPath },
          recordId: detected.identityPath
            ? { kind: 'field', step: outputFrom, path: detected.identityPath }
            : output.recordId,
        };

  return {
    ...workflow,
    actions: workflow.actions.map((item) => (item.id === output.id ? nextOutput : item)),
  };
}

export function suggestTargetColumnName(sourcePath: string, existingKeys: Iterable<string> = []): string {
  const base = sourcePath
    .split('.')
    .filter(Boolean)
    .join('_')
    .replace(/[^A-Za-z0-9_:-]/g, '_')
    .replace(/^[^A-Za-z0-9]+/, '');
  const fallback = base || 'field';
  const taken = new Set(existingKeys);
  if (!taken.has(fallback)) return fallback;
  let index = 2;
  while (taken.has(`${fallback}_${index}`)) index += 1;
  return `${fallback}_${index}`;
}

export function buildColumnMappings(
  detected: DetectedCollectionMapping | undefined,
  output: WriteAction | undefined
): ColumnMappingRow[] {
  if (!detected) return [];
  const topMap = new Map(detected.fieldInfos.map((info) => [info.key, info]));
  const nestedMap = new Map(detected.nestedFieldInfos.map((info) => [info.key, info]));

  if (output?.each?.fieldMap?.length) {
    const activeByPath = new Map(output.each.fieldMap.map((col) => [col.path, col.key]));
    const rows: ColumnMappingRow[] = [];
    for (const col of output.each.fieldMap) {
      const info = topMap.get(col.path) ?? nestedMap.get(col.path);
      rows.push({
        sourcePath: col.path,
        targetKey: col.key,
        type: normalizeColumnType(info?.inferredType ?? inferPathType(detected.records, col.path)),
        sampleValue: info?.sampleValue ?? readDotPath(detected.records[0], col.path),
        included: true,
        nested: col.path.includes('.'),
      });
    }
    for (const info of detected.fieldInfos) {
      if (!activeByPath.has(info.key)) {
        rows.push({
          sourcePath: info.key,
          targetKey: info.key,
          type: normalizeColumnType(info.inferredType),
          sampleValue: info.sampleValue,
          included: false,
        });
      }
    }
    return rows;
  }

  if (output?.each?.fields?.length) {
    const includedSet = new Set(output.each.fields);
    return detected.fieldInfos.map((info) => ({
      sourcePath: info.key,
      targetKey: info.key,
      type: normalizeColumnType(info.inferredType),
      sampleValue: info.sampleValue,
      included: includedSet.has(info.key),
    }));
  }

  if (!output?.each && output?.fields?.length) {
    const prefix = detected.recordPath ? `${detected.recordPath}.` : '';
    const stripPrefix = (path: string) => (prefix && path.startsWith(prefix) ? path.slice(prefix.length) : path);
    const activePaths = new Set<string>();
    const rows: ColumnMappingRow[] = [];
    for (const field of output.fields) {
      if (field.value.kind !== 'field') continue;
      const sourcePath = stripPrefix(field.value.path);
      activePaths.add(sourcePath);
      const info = topMap.get(sourcePath) ?? nestedMap.get(sourcePath);
      rows.push({
        sourcePath,
        targetKey: field.key,
        type: normalizeColumnType(info?.inferredType ?? inferPathType(detected.records, sourcePath)),
        sampleValue: info?.sampleValue ?? readDotPath(detected.records[0], sourcePath),
        included: true,
        nested: sourcePath.includes('.'),
      });
    }
    for (const info of detected.fieldInfos) {
      if (!activePaths.has(info.key)) {
        rows.push({
          sourcePath: info.key,
          targetKey: info.key,
          type: normalizeColumnType(info.inferredType),
          sampleValue: info.sampleValue,
          included: false,
        });
      }
    }
    return rows;
  }

  return detected.fieldInfos.map((info) => ({
    sourcePath: info.key,
    targetKey: info.key,
    type: normalizeColumnType(info.inferredType),
    sampleValue: info.sampleValue,
    included: true,
  }));
}

export function applyColumnMappings(
  workflow: ProgramWorkflow,
  detected: DetectedCollectionMapping | undefined,
  rows: ColumnMappingRow[]
): ProgramWorkflow {
  const read = collectionReadAction(workflow);
  const output = collectionWriteAction(workflow);
  if (!output) return workflow;
  const outputFrom = read?.id ?? workflow.trigger.id;
  const included = rows.filter((row) => row.included && row.targetKey.trim());
  const topFields = detected?.fields ?? [];
  const isIdentityAllTop =
    included.length === topFields.length &&
    included.every((row, idx) => row.sourcePath === topFields[idx] && row.targetKey === row.sourcePath);
  const hasRenameOrNested = included.some((row) => row.targetKey !== row.sourcePath || row.sourcePath.includes('.'));

  let nextOutput: WriteAction;
  if (output.each) {
    if (isIdentityAllTop) {
      nextOutput = {
        ...output,
        fields: undefined,
        each: { ...output.each, fields: undefined, fieldMap: undefined },
      };
    } else if (hasRenameOrNested) {
      nextOutput = {
        ...output,
        fields: undefined,
        each: {
          ...output.each,
          fields: undefined,
          fieldMap: included.map((row) => ({ key: row.targetKey.trim(), path: row.sourcePath })),
        },
      };
    } else {
      nextOutput = {
        ...output,
        fields: undefined,
        each: {
          ...output.each,
          fields: included.map((row) => row.sourcePath),
          fieldMap: undefined,
        },
      };
    }
  } else {
    if (isIdentityAllTop) {
      nextOutput = { ...output, fields: undefined };
    } else {
      const basePath = output.record.kind === 'field' ? output.record.path : (detected?.recordPath ?? '');
      nextOutput = {
        ...output,
        fields: included.map((row) => ({
          key: row.targetKey.trim(),
          value: {
            kind: 'field' as const,
            step: outputFrom,
            path: [basePath, row.sourcePath].filter(Boolean).join('.'),
          },
        })),
      };
    }
  }

  return {
    ...workflow,
    actions: workflow.actions.map((item) => (item.id === output.id ? nextOutput : item)),
  };
}

export function buildPlannedSchemaFromMappings(rows: ColumnMappingRow[]): MetaSchema | undefined {
  const included = rows.filter(
    (row) => row.included && /^[A-Za-z0-9][A-Za-z0-9_:-]{0,127}$/.test(row.targetKey.trim())
  );
  if (!included.length) return undefined;
  const properties: Record<string, MetaSchema> = {};
  for (const row of included.slice(0, 128)) {
    const key = row.targetKey.trim();
    if (row.type === 'integer') {
      properties[key] = { type: 'number', format: 'int32' };
    } else if (row.type === 'any') {
      continue;
    } else {
      properties[key] = { type: row.type };
    }
  }
  return {
    type: 'object',
    properties,
    additionalProperties: true,
  };
}

export function missingRequiredTargetColumns(rows: ColumnMappingRow[], existingSchema?: MetaSchema): string[] {
  const required = existingSchema?.required ?? [];
  if (!required.length) return [];
  const mappedKeys = new Set(rows.filter((row) => row.included).map((row) => row.targetKey.trim()));
  return required.filter((key) => !mappedKeys.has(key));
}

export function buildWritePreview(
  sampleRecord: Record<string, unknown> | undefined,
  rows: ColumnMappingRow[],
  identityPath: string
): { recordId: string; missingIdentity: boolean; record: Record<string, unknown> } | undefined {
  if (!sampleRecord) return undefined;
  const rawId = identityPath ? readDotPath(sampleRecord, identityPath) : undefined;
  const validId =
    (typeof rawId === 'string' && rawId.trim().length > 0) ||
    (typeof rawId === 'number' && Number.isSafeInteger(rawId));
  const record: Record<string, unknown> = {};
  for (const row of rows) {
    if (!row.included || !row.targetKey.trim()) continue;
    const value = readDotPath(sampleRecord, row.sourcePath);
    if (value !== undefined) {
      record[row.targetKey.trim()] = value;
    }
  }
  return {
    recordId: validId ? String(rawId) : '',
    missingIdentity: !validId,
    record,
  };
}

export function webhookPreviewUrl(source: Source, requestPath: string): string {
  const normalizedPath = requestPath.startsWith('/') ? requestPath : `/${requestPath}`;
  const base = source.httpServer?.url?.replace(/\/+$/, '');
  return base ? `${base}${normalizedPath}` : normalizedPath;
}

export function webhookCurlExample(source: Source, method: string, requestPath: string): string {
  const url = webhookPreviewUrl(source, requestPath);
  const safeUrl = url.startsWith('http') ? url : `http://<host>${url}`;
  return `curl -X ${method} "${safeUrl}" \\\n  -H "Content-Type: application/json" \\\n  -d '{"id":"evt-001","device":"line-1","value":42.5}'`;
}

export function readInfluxQueryText(source: Source, read?: ReadAction): string {
  const influx = influxDestination(source.document);
  if (!influx || !read) return '';
  if ('bucket' in influx) {
    if (read.input?.kind === 'json') {
      try {
        const parsed = JSON.parse(read.input.value);
        if (typeof parsed?.query === 'string') return parsed.query;
      } catch {
        return read.input.value;
      }
    }
    return `from(bucket: "${influx.bucket}") |> range(start: -1h) |> limit(n: 20)`;
  }
  const qParam = read.query?.find((pair) => pair.key === 'q');
  return qParam?.value ?? 'SELECT * FROM /.*/ LIMIT 20';
}

export function updateInfluxQueryAction(source: Source, read: ReadAction, queryText: string): ReadAction {
  const influx = influxDestination(source.document);
  if (!influx) return read;
  if ('bucket' in influx) {
    const otherQuery = (read.query ?? []).filter((pair) => pair.key !== 'org');
    return {
      ...read,
      method: 'POST',
      path: read.path || '/api/v2/query',
      query: [{ key: 'org', value: influx.org }, ...otherQuery],
      input: { kind: 'json', value: JSON.stringify({ query: queryText }) },
    };
  }
  const otherQuery = (read.query ?? []).filter((pair) => pair.key !== 'db' && pair.key !== 'q');
  return {
    ...read,
    method: 'GET',
    path: read.path || '/query',
    query: [{ key: 'db', value: influx.database }, { key: 'q', value: queryText }, ...otherQuery],
  };
}

export function defaultSamplePayload(source: Source): string {
  const influx = influxDestination(source.document);
  if (influx) {
    return JSON.stringify(
      {
        items: [
          { time: '2026-11-26T14:00:00Z', machine: 'CNC-01', temperature: 64.2, pressure: 4.8 },
          { time: '2026-11-26T14:01:00Z', machine: 'CNC-02', temperature: 61.9, pressure: 4.6 },
        ],
      },
      null,
      2
    );
  }
  if (source.protocol === 'usb-hid') {
    return JSON.stringify({ text: 'SN-2026-0001', receivedAt: 1730000000000 }, null, 2);
  }
  if (source.protocol === 'http-api' && source.document.role === 'server') {
    return JSON.stringify({ id: 'evt-001', device: 'line-1', status: 'ok', value: 42.5 }, null, 2);
  }
  if (source.protocol === 'opcua' && source.document.role === 'server') {
    return JSON.stringify({ id: 'line_setpoint', value: 75.5, status: 'Good', timestamp: 1730000000000 }, null, 2);
  }
  if (source.protocol === 'open-protocol') {
    return JSON.stringify(
      {
        items: [
          {
            tighteningId: '10001',
            torque: 12.4,
            angle: 45.2,
            tighteningStatus: 'OK',
          },
          {
            tighteningId: '10002',
            torque: 12.6,
            angle: 44.8,
            tighteningStatus: 'OK',
          },
        ],
      },
      null,
      2
    );
  }
  if (source.protocol === 'file-read') {
    return JSON.stringify(
      {
        items: [
          {
            businessKey: 'row-001',
            batchNo: 'B-202611',
            quantity: 100,
            result: 'PASS',
          },
          {
            businessKey: 'row-002',
            batchNo: 'B-202612',
            quantity: 98,
            result: 'PASS',
          },
        ],
      },
      null,
      2
    );
  }
  if (source.protocol === 'edge-sql') {
    return JSON.stringify(
      {
        items: [
          { id: 1001, orderNo: 'WO-1001', line: 'Line1', qty: 50, status: 'running' },
          { id: 1002, orderNo: 'WO-1002', line: 'Line2', qty: 80, status: 'queued' },
        ],
      },
      null,
      2
    );
  }
  return JSON.stringify(
    {
      items: [
        { id: 'item-1', name: 'Line 1 Sensor', value: 42.5, status: 'online' },
        { id: 'item-2', name: 'Line 2 Sensor', value: 38.1, status: 'online' },
      ],
    },
    null,
    2
  );
}
