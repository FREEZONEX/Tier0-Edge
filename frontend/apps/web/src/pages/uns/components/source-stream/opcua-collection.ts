import { hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import type { RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { isEqual } from 'lodash-es';
import type { NativeResource, ProgramDocument } from '@/apis/core-api/source-stream';
import type { MetaDocument, MetaSchema, UnsMetadata } from '@/apis/core-api/uns-metadata';
import {
  activeMappingGroups,
  folderDestinationKey,
  pointGroupKey,
  pointDestinationKey,
  SINGLE_TABLE_KEY,
} from './opcua-table-groups.ts';
import { MAX_STREAM_SCRIPT_BYTES } from './program-limits.ts';
import { packAcquisition, unpackAcquisition } from './opcua-saved-points.ts';
import { influxScript, validInfluxDestination, type InfluxTarget } from './influx-write.ts';
import { readPointOutput, pointOutputIssue, type PointOutput } from './point-output.ts';
import type { TableDrafts } from './opcua-table-plan.ts';

export type OpcuaFolderPathItem = { id: string; name: string; namespaceUri: string };
export type Point = {
  ref: string;
  key: string;
  type: string;
  legacyType?: string;
  dataType?: string;
  name?: string;
  alias?: string;
  unit?: string;
  path?: OpcuaFolderPathItem[];
};
export type AcquisitionForm = {
  pointOutput?: PointOutput;
  structureNotifications?: boolean;
  recipients?: { userIds: string[]; groupIds: string[] };
  sourceId: RuntimeInt64;
  revision: RuntimeInt64;
  root: string;
  rootPath?: OpcuaFolderPathItem[];
  namespaceUri: string;
  mode: 'manual' | 'rule';
  method?: 'poll' | 'subscribe';
  recursive?: boolean;
  policy: 'auto' | 'confirm';
  points: Point[];
  prefix: string;
  scanSeconds: number;
  samplingMs: number;
  target: string;
  influx?: InfluxTarget;
  mapping?: {
    depth: number;
    targets: Record<string, string>;
    drafts?: TableDrafts;
    parentId?: string;
    single?: boolean;
    /** Stable point identity -> destination slot when overriding the selected level. */
    routes?: Record<string, string>;
    folderRoutes?: Record<string, string>;
  };
  field: string;
  type: string;
  sample: string;
  storage?: 'pointTable' | 'recordTable';
};
export const initialAcquisition: AcquisitionForm = {
  sourceId: 0,
  revision: 0,
  root: 'i=85',
  namespaceUri: 'http://opcfoundation.org/UA/',
  mode: 'manual',
  policy: 'auto',
  points: [],
  prefix: '',
  scanSeconds: 60,
  samplingMs: 1000,
  target: '',
  field: '',
  type: '',
  sample: '',
};

// UA built-in DataType NodeIds are defined in namespace zero.
export const scalarNames: Record<string, string> = {
  'i=1': 'Boolean',
  'i=2': 'SByte',
  'i=3': 'Byte',
  'i=4': 'Int16',
  'i=5': 'UInt16',
  'i=6': 'Int32',
  'i=7': 'UInt32',
  'i=8': 'Int64',
  'i=10': 'Float',
  'i=11': 'Double',
  'i=12': 'String',
  'i=13': 'DateTime',
};

export type DescribedPoint = Point & { schema?: MetaSchema };

export function pointOf(resource: NativeResource): DescribedPoint | undefined {
  const m = resource.metadata;
  if (!m || !resource.models.includes('publish') || typeof m.nodeId !== 'string' || typeof m.namespaceUri !== 'string')
    return;
  const id = String(m.dataType ?? '').replace(/^ns=0;/, '');
  const legacyType = !id || typeof m.valueRank !== 'number' ? undefined : legacyWatchType(id, m.valueRank);
  const unit = (m.engineeringUnit as { symbol?: unknown } | undefined)?.symbol;
  const point = {
    ...(typeof unit === 'string' && unit.trim() ? { unit: unit.trim() } : {}),
    ref: resource.id,
    key: JSON.stringify([m.namespaceUri, m.nodeId.replace(/^ns=\d+;/, '')]),
    name: resource.name,
    legacyType,
  };
  if (m.selectionOnly === true) return { ...point, type: 'unresolved' };
  const dataType = scalarNames[id] || id;
  const schema = m.sampleSchema as MetaSchema | undefined;
  if (schema?.type === 'object' && schema.properties) {
    const fields = Object.keys(schema.properties);
    const type =
      m.sampleKind !== 'structure' && fields.length === 1 && fields[0] === 'value'
        ? schema.properties.value.type
        : 'object';
    return { ...point, type, schema, dataType };
  }
  if (m.sampleSchemaStatus === 'unsupported' || id === 'i=8') return { ...point, type: 'unsupported', dataType };
  // Older Source snapshots only include the built-in DataType NodeId and ValueRank.
  return { ...point, type: legacyType ?? 'unsupported', dataType };
}

function legacyWatchType(id: string, rank: number) {
  if (rank !== -1) return 'unsupported';
  if (/^i=[2-8]$/.test(id)) return 'integer';
  if (/^i=1[01]$/.test(id)) return 'number';
  if (id === 'i=1') return 'boolean';
  if (id === 'i=12') return 'string';
  return 'unsupported';
}
function storageType(type: string) {
  if (!Object.hasOwn(scalarNames, type)) return type;
  return type === 'i=13' ? 'string' : legacyWatchType(type, -1);
}

export function compatible(type: string, target: string) {
  const resolved = storageType(type);
  return resolved === target || (resolved === 'integer' && target === 'number');
}

export function discoveryTypes(form: AcquisitionForm) {
  const types = Object.keys(scalarNames);
  if (!form.target || form.storage === 'recordTable') types.unshift('declared');
  return types;
}

export function matchesPointType(form: AcquisitionForm, point: Point) {
  // Before choosing a destination, the wizard previews the default per-Record table.
  const legacyWatch = form.mode === 'rule' && !!form.target && form.storage !== 'recordTable';
  // Saved selections from older versions have only the resolved type until browsed again.
  const type = legacyWatch ? (point.legacyType ?? point.type) : point.type;
  if (form.mode === 'rule' && Object.hasOwn(scalarNames, form.type)) {
    return point.dataType === scalarNames[form.type] && point.type === storageType(form.type);
  }
  return type !== 'unsupported' && (!form.type || form.type === 'declared' || compatible(type, form.type));
}

const valueFields = {
  numberValue: { type: 'number' },
  booleanValue: { type: 'boolean' },
  textValue: { type: 'string' },
};
export const pointTableSchemas: { recordSchema: MetaSchema; sampleSchema: MetaSchema } = {
  recordSchema: {
    type: 'object',
    properties: {
      name: { type: 'string' },
      nodeId: { type: 'string' },
      namespaceUri: { type: 'string' },
      unit: { type: 'string' },
    },
  },
  sampleSchema: { type: 'object', properties: valueFields },
};

export const recordTableSchemas = {
  sampleSchemaMode: 'record' as const,
  recordSchema: {
    type: 'object',
    required: ['sampleSchema'],
    properties: {
      name: { type: 'string' },
      nodeId: { type: 'string' },
      namespaceUri: { type: 'string' },
      dataType: { type: 'string' },
      valueRank: { type: 'integer' },
      unit: { type: 'string' },
      sampleSchema: { type: 'object' },
    },
  },
  sampleSchema: { type: 'object' },
};

const historicalRecordFields = { current: { type: 'object' }, quality: { type: 'string' } };

export function isRecordTable(data: MetaDocument) {
  if (data.sampleSchemaMode !== 'record' || data.recordSchema?.type !== 'object') return false;
  const fields = recordTableSchemas.recordSchema.properties;
  return (
    (data.recordSchema.required ?? []).every((key) => Object.prototype.hasOwnProperty.call(fields, key)) &&
    Object.entries(fields).every(([key, field]) => {
      const actual = data.recordSchema?.properties?.[key];
      return isEqual(actual, field);
    }) &&
    Object.entries(historicalRecordFields).every(([key, field]) => {
      const actual = data.recordSchema?.properties?.[key];
      return actual === undefined || isEqual(actual, field);
    })
  );
}

export function isPointTable(data: MetaDocument) {
  const historicalCurrent = data.recordSchema?.properties?.current;
  if (historicalCurrent && !isEqual(historicalCurrent, { type: 'object', properties: valueFields })) return false;
  return (['recordSchema', 'sampleSchema'] as const).every((key) => {
    const schema = data[key];
    return (
      schema?.type === 'object' &&
      !schema.required?.length &&
      Object.entries(pointTableSchemas[key].properties ?? {}).every(([name, field]) =>
        isEqual(schema.properties?.[name], field)
      )
    );
  });
}

export function writableFields(schema?: MetaSchema) {
  return Object.entries(schema?.properties ?? {}).filter(
    ([key, field]) =>
      ['number', 'integer', 'boolean', 'string'].includes(field.type) &&
      (schema?.required ?? []).every((name) => name === key)
  );
}

export function targetConfigured(form: AcquisitionForm, table?: UnsMetadata) {
  if (!table || table.mountId) return false;
  if (table.data.sampleSchemaMode === 'record') return form.storage === 'recordTable' && isRecordTable(table.data);
  if (form.storage === 'recordTable') return false;
  if (form.storage === 'pointTable') return isPointTable(table.data);
  const fields = writableFields(form.sample ? table.data.sampleSchema : table.data.recordSchema);
  const selected = form.sample || form.field;
  return fields.some(
    ([key, field]) =>
      key === selected &&
      (form.mode === 'manual' && !form.sample ? form.type === field.type : compatible(form.type, field.type))
  );
}

function pointNamespaceUris(points: Point[]): Record<string, string> | undefined {
  const uris: Record<string, string> = {};
  for (const point of points) {
    const ref = /^opcua:(?:ns=(\d+);)?([isgb]=[\s\S]+)$/.exec(point.ref);
    if (!ref) return;
    const [, index = '0', id] = ref;
    try {
      const [uri, identifier] = JSON.parse(point.key);
      if (!uri || typeof uri !== 'string' || id !== identifier || (uris[index] && uris[index] !== uri)) return;
      uris[index] = uri;
    } catch {
      return;
    }
  }
  return uris;
}

export function outputDiscoveryType(form: AcquisitionForm) {
  return form.mode === 'rule' && form.policy === 'auto' ? storageType(form.type) || 'declared' : undefined;
}

export function opcuaOutputPoints(form: AcquisitionForm) {
  return form.points.map((p) => ({
    key: p.key,
    label: p.alias || p.name || p.ref,
    address: p.ref,
    group: p.path?.map((f) => f.name).join(' / '),
    type: p.type === 'unresolved' ? 'unknown' : p.type,
    unit: p.unit,
  }));
}

export function acquisitionReady(form: AcquisitionForm, allowPlannedTables = false) {
  if (form.pointOutput && pointOutputIssue(form.pointOutput, opcuaOutputPoints(form), outputDiscoveryType(form)))
    return false;
  const { mapping } = form;
  const influx = form.influx;
  const targetReady = influx
    ? form.mode === 'manual' &&
      hasRuntimeID(influx.sourceId) &&
      hasRuntimeID(influx.revision) &&
      validInfluxDestination(influx) &&
      !!influx.measurement?.trim() &&
      !/[\r\n]/.test(influx.measurement) &&
      !influx.measurement.trim().startsWith('#') &&
      !influx.measurement.trim().endsWith('\\') &&
      form.points.every((p) => ['number', 'integer', 'boolean', 'string'].includes(p.type))
    : mapping
      ? (form.mode === 'manual' ||
          (form.points.length > 0 && (mapping.single || form.points.every((point) => point.path?.length)))) &&
        form.storage === 'recordTable' &&
        Number.isInteger(mapping.depth) &&
        mapping.depth >= 0 &&
        activeMappingGroups(form).every(({ key }) => {
          return !!mapping.targets[key]?.trim() || (allowPlannedTables && !!mapping.drafts?.[key]?.name.trim());
        })
      : !!form.target;
  return (
    hasRuntimeID(form.sourceId) &&
    hasRuntimeID(form.revision) &&
    targetReady &&
    (influx ||
      !form.structureNotifications ||
      !!(form.recipients?.userIds.length || form.recipients?.groupIds.length)) &&
    (influx ||
      (form.storage
        ? form.mode === 'manual' ||
          ['number', 'integer', 'boolean', 'string'].includes(storageType(form.type)) ||
          (form.storage === 'recordTable' && form.type === 'declared')
        : !!(form.field || form.sample) && !!form.type)) &&
    Number.isInteger(form.samplingMs) &&
    form.samplingMs >= 100 &&
    form.samplingMs <= 60000 &&
    (form.mode === 'rule'
      ? !!form.root &&
        !!form.namespaceUri &&
        Number.isInteger(form.scanSeconds) &&
        form.scanSeconds >= 1 &&
        form.scanSeconds <= 86400
      : form.points.length > 0 && !!pointNamespaceUris(form.points)) &&
    ((form.mode === 'manual' && form.storage === 'recordTable') ||
      form.points.every((point) => point.type !== 'unsupported')) &&
    (form.storage !== 'pointTable' ||
      form.points.every((p) => ['number', 'integer', 'boolean', 'string'].includes(p.type))) &&
    ((form.storage && form.mode === 'manual') ||
      (form.storage === 'recordTable' && form.type === 'declared') ||
      (form.mode === 'rule' && form.policy === 'auto') ||
      form.points.every((point) => matchesPointType(form, point)))
  );
}

type PointOptions = Record<string, { name?: string; output?: number }>;

function mappedTargets(
  form: AcquisitionForm,
  mapping: NonNullable<AcquisitionForm['mapping']>,
  options?: PointOptions
) {
  const targets = new Map<string, number>();
  const routes: Record<string, number> = {};
  const folderRoutes: Record<string, number> = {};
  const rule = form.mode === 'rule';
  const outputIndex = (slot: string) => {
    const target = mapping.targets[slot];
    if (!target?.trim()) return;
    if (!targets.has(target)) targets.set(target, targets.size);
    return targets.get(target)!;
  };
  for (const point of form.points) {
    if (!rule || mapping.routes?.[point.key]) {
      const index = outputIndex(pointDestinationKey(point, mapping));
      if (index !== undefined) {
        if (options) (options[point.key] ??= {}).output = index;
        routes[point.key] = index;
      }
    }
    if (rule && point.path?.length) {
      const index = outputIndex(folderDestinationKey(point, mapping));
      if (index !== undefined) folderRoutes[pointGroupKey(point, mapping.depth)] = index;
    }
  }
  return { outputs: [...targets.keys()], routes, folderRoutes };
}

function mappedOutputs(targets: ReturnType<typeof mappedTargets>, rule: boolean, external: boolean) {
  const { outputs, routes, folderRoutes } = targets;
  const uses = outputs.map((collectionId) => 'api.uns.use(' + JSON.stringify({ collectionId, access: 'write' }) + ')');
  return [
    '  const outputs = [' + uses.join(', ') + '];',
    ...(external ? [] : ['  const routes = ' + JSON.stringify(routes) + ';']),
    ...(rule ? ['  const folderRoutes = ' + JSON.stringify(folderRoutes) + ';'] : []),
  ];
}

function mappedOutputSelection(
  form: AcquisitionForm,
  mapping: NonNullable<AcquisitionForm['mapping']>,
  external: boolean
) {
  const route = external ? 'context.opcuaPoint?.output' : 'routes[key]';
  if (form.mode === 'manual') return ['    const output = outputs[' + route + '];', '    if (!output) return;'];

  // The driver knows the subtree it scans. The editor knows the ancestors above its root.
  const ancestors = (form.rootPath ?? [])
    .slice(0, -1)
    .map(({ id, namespaceUri }) => [namespaceUri, id.replace(/^ns=\d+;/, '')]);
  return [
    '    let index = ' + route + ';',
    '    if (index === undefined) {',
    '      if (!Array.isArray(point.folderPath) || !point.folderPath.length) return;',
    '      const path = ' +
      JSON.stringify(ancestors) +
      '.concat(point.folderPath.map(f => [f.namespaceUri, f.id.replace(/^ns=\\d+;/, "")]));',
    '      if (path.length > 1 && path[0][0] === ' +
      JSON.stringify(initialAcquisition.namespaceUri) +
      ' && path[0][1] === "i=85") path.shift();',
    '      index = folderRoutes[JSON.stringify(path.slice(0, ' + (mapping.depth + 1) + '))];',
    '    }',
    '    const output = outputs[index];',
    '    if (!output) return;',
  ];
}

export function acquisitionProgram(doc: ProgramDocument, form: AcquisitionForm, compact = false): ProgramDocument {
  return buildAcquisitionProgram(doc, form, false, false, compact);
}

// Historical collectors are reconstructed only for exact comparison when reopening guided drafts.
function buildAcquisitionProgram(
  doc: ProgramDocument,
  form: AcquisitionForm,
  historical: boolean,
  explicitRefs = false,
  forceOptions = false
): ProgramDocument {
  const rule = form.mode === 'rule';
  const mapping = form.storage === 'recordTable' ? form.mapping : undefined;
  const routed = mapping && (!mapping.single || Object.keys(mapping.routes ?? {}).length > 0);
  const target = mapping?.single ? mapping.targets[SINGLE_TABLE_KEY] || '' : form.target;
  const resources = rule ? ['opcua:' + form.root] : form.points.map((p) => p.ref).sort();
  const acquisition = {
    samplingIntervalMs: form.samplingMs,
    ...(form.method && { method: form.method }),
    ...(!rule && { pointIdentity: true, namespaceUris: pointNamespaceUris(form.points) ?? {} }),
    ...(form.storage === 'recordTable' && { pointSchema: true }),
    ...(rule
      ? {
          discovery: {
            ...(form.recursive && { recursive: true }),
            root: form.root,
            namespaceUri: form.namespaceUri,
            prefix: form.prefix,
            intervalMs: form.scanSeconds * 1000,
            valueType: form.type,
            autoInclude: form.policy === 'auto',
            approved: form.policy === 'auto' ? null : form.points.map((p) => p.key).sort(),
          },
        }
      : {}),
  };
  const input = {
    alias: 'points',
    sourceId: String(form.sourceId),
    configRevision: form.revision,
    resources,
    acquisition,
  };
  const { pointOutput, ...settings } = form;
  const extensions: NonNullable<ProgramDocument['extensions']> = {
    ...(doc.extensions as Record<string, unknown>),
    opcuaCollection: packAcquisition(settings, resources, acquisition.discovery?.approved),
    ...(pointOutput && { pointOutput }),
  };
  if (!pointOutput) delete extensions.pointOutput;
  delete (extensions as Record<string, unknown>).opcuaPointOptions;
  // Keep the established folder collector template for ordinary automatic discovery.
  const external = !explicitRefs && (!rule || form.policy === 'confirm' || forceOptions);
  const options: PointOptions = {};
  if (external && !form.influx) {
    for (const p of form.points) {
      const name =
        form.storage === 'pointTable' ? p.alias || p.name : form.storage === 'recordTable' ? p.alias : undefined;
      if (name) options[p.key] = { name };
    }
  }
  const targets = routed ? mappedTargets(form, mapping, external ? options : undefined) : undefined;
  delete extensions.structureNotifications;
  if (form.structureNotifications && !form.influx) {
    extensions.structureNotifications = {
      ...form.recipients,
      entryId: 'collect',
      sourceId: String(form.sourceId),
      ...(targets
        ? {
            ...targets,
            depth: mapping!.depth + 1,
            ancestors: (form.rootPath ?? []).slice(0, -1).map((f) => [f.namespaceUri, f.id.replace(/^ns=\d+;/, '')]),
            omitRoot: [initialAcquisition.namespaceUri, 'i=85'],
          }
        : { target }),
    };
  }
  if (form.influx) {
    const sink = form.influx;
    return {
      ...doc,
      extensions,
      script: influxScript(sink, form.sourceId, rule || explicitRefs ? resources : undefined),
      sources: [input, { alias: 'influx', sourceId: String(sink.sourceId), configRevision: sink.revision }],
    };
  }
  const quote = JSON.stringify;
  const fieldType = storageType(form.type);
  const guard =
    fieldType === 'integer'
      ? 'Number.isSafeInteger(value)'
      : fieldType === 'number'
        ? 'Number.isFinite(value)'
        : 'typeof value === ' + quote(fieldType);
  const script = [
    'module.exports = function (api) {',
    '  const source = api.sources.use("points");',
    ...(targets
      ? mappedOutputs(targets, rule, external)
      : ['  const output = api.uns.use(' + quote({ collectionId: target, access: 'write' }) + ');']),
    ...(!external && form.storage === 'pointTable'
      ? [
          '  const names = ' +
            quote(
              Object.fromEntries(form.points.filter((p) => p.alias || p.name).map((p) => [p.key, p.alias || p.name]))
            ) +
            ';',
        ]
      : []),
    ...(!external && form.storage === 'recordTable'
      ? [
          '  const aliases = ' +
            quote(Object.fromEntries(form.points.filter((p) => p.alias).map((p) => [p.key, p.alias]))) +
            ';',
        ]
      : []),
    '  api.stream.onMessage({id: "collect", source: source' +
      (rule || explicitRefs ? ', resourceRefs: ' + quote(resources) : '') +
      '}, async function (context) {',
    '    const point = context.input;',
    ...(form.storage === 'recordTable' ? [] : ['    const value = point.value;']),
    ...(form.storage === 'pointTable'
      ? [
          '    if (!point.recordId) return;',
          '    const field = Number.isFinite(value) ? "numberValue" : typeof value === "boolean" ? "booleanValue" : typeof value === "string" ? "textValue" : null;',
          '    if (point.good && !field) return;',
          ...(!external
            ? ['    const key = JSON.stringify([point.namespaceUri, point.nodeId.replace(/^ns=\\d+;/, "")]);']
            : []),
          '    const sample = point.good ? {[field]: value} : {};',
          '    const record = {name: ' +
            (external ? 'context.opcuaPoint?.name || point.name' : 'names[key]') +
            ' || point.nodeId, nodeId: point.nodeId, namespaceUri: point.namespaceUri, unit: point.engineeringUnit?.symbol || ""' +
            (historical ? ', current: sample' : '') +
            '};',
          '    await output.write({recordId: point.recordId, mode: "upsert", ' +
            (historical ? '' : 'unset: ["current"], ') +
            'record, sample, time: point.sampleTime, quality: point.statusCode || (point.good ? "Good" : "Bad")});',
        ]
      : form.storage === 'recordTable'
        ? [
            '    if (!point.recordId || !point.sampleSchema) return;',
            '    const good = !!point.good && !!point.sample;',
            '    if (point.good && !point.sample) return;',
            '    const sample = good ? point.sample : {};',
            '    const quality = point.statusCode || (good ? "Good" : "Bad");',
            ...(!external
              ? ['    const key = JSON.stringify([point.namespaceUri, point.nodeId.replace(/^ns=\\d+;/, "")]);']
              : []),
            ...(routed ? mappedOutputSelection(form, mapping, external) : []),
            '    const record = {name: ' +
              (external ? 'context.opcuaPoint?.name' : 'aliases[key]') +
              ' || point.name || point.nodeId, nodeId: point.nodeId, namespaceUri: point.namespaceUri, dataType: point.dataType, valueRank: point.valueRank, unit: point.engineeringUnit?.symbol || "", ' +
              (historical ? 'current: sample, quality, ' : '') +
              'sampleSchema: point.sampleSchema};',
            '    await output.write({recordId: point.recordId, mode: "upsert", ' +
              (historical ? '' : 'unset: ["current","quality"], ') +
              'record, sample, time: point.sampleTime, quality});',
          ]
        : [
            '    if (!point.good || !point.recordId || !(' + guard + ')) return;',
            form.sample && !historical
              ? '    const record = {};'
              : '    const record = {[' + quote(form.field) + ']: value};',
            '    await output.write({recordId: point.recordId, mode: "upsert", record: record' +
              (form.sample
                ? ', sample: {[' + quote(form.sample) + ']: value}, time: point.sampleTime, quality: "Good"'
                : '') +
              '});',
          ]),
    '  });',
    '};',
  ].join('\n');
  if (!explicitRefs && !external && new TextEncoder().encode(script).length > MAX_STREAM_SCRIPT_BYTES)
    return buildAcquisitionProgram(doc, form, historical, false, true);
  return {
    ...doc,
    script,
    sources: [input],
    extensions: Object.keys(options).length
      ? { ...extensions, opcuaPointOptions: { sourceId: String(form.sourceId), points: options } }
      : extensions,
  };
}

// Recognize the exact previously generated point collector when reopening its draft.
function legacyPointTableScript(script: string) {
  return script
    .replace('if (!point.recordId) return;', 'if (!point.good || !point.recordId) return;')
    .replace('if (point.good && !field) return;', 'if (!field) return;')
    .replace('const sample = point.good ? {[field]: value} : {};', 'const sample = {[field]: value};')
    .replace('quality: point.statusCode || (point.good ? "Good" : "Bad")', 'quality: "Good"');
}

function legacyRecordTableScript(script: string) {
  return script
    .replace(
      [
        '    if (!point.recordId || !point.sampleSchema) return;',
        '    const good = !!point.good && !!point.sample;',
        '    if (point.good && !point.sample) return;',
        '    const sample = good ? point.sample : {};',
        '    const quality = point.statusCode || (good ? "Good" : "Bad");',
      ].join('\n'),
      '    if (!point.good || !point.recordId || !point.sample || !point.sampleSchema) return;'
    )
    .replace(
      'current: sample, quality, sampleSchema: point.sampleSchema',
      'current: point.sample, sampleSchema: point.sampleSchema'
    )
    .replace(
      'await output.write({recordId: point.recordId, mode: "upsert", record, sample, time: point.sampleTime, quality});',
      'await output.write({recordId: point.recordId, mode: "upsert", record, sample: point.sample, time: point.sampleTime, quality: point.statusCode});'
    );
}

export function savedAcquisition(doc?: ProgramDocument): AcquisitionForm | undefined {
  const saved = unpackAcquisition(doc);
  if (!doc || !saved || !Array.isArray(saved.points)) return;
  try {
    const form = { ...saved, ...readPointOutput(doc) };
    const compiled = acquisitionProgram(doc, form);
    // 已保存的手动草稿可能只声明原始 NodeId；重新编辑时补上稳定命名空间。
    const acquisition = compiled.sources?.[0]?.acquisition;
    if (acquisition && !('namespaceUris' in (doc.sources?.[0]?.acquisition ?? {}))) delete acquisition.namespaceUris;
    if (!isEqual(doc.sources, compiled.sources)) return;
    if (
      doc.script === compiled.script ||
      (form.storage === 'pointTable' && doc.script === legacyPointTableScript(compiled.script))
    ) {
      const opts = (d: ProgramDocument) => (d.extensions as Record<string, unknown> | undefined)?.opcuaPointOptions;
      return isEqual(opts(doc), opts(compiled)) ? form : undefined;
    }
    for (const explicitRefs of [false, true]) {
      if (explicitRefs) {
        const fixed = buildAcquisitionProgram(doc, form, false, true).script;
        if (doc.script === fixed || (form.storage === 'pointTable' && doc.script === legacyPointTableScript(fixed)))
          return form;
      }
      const historical = buildAcquisitionProgram(doc, form, true, explicitRefs).script;
      if (
        doc.script === historical ||
        (form.storage === 'pointTable' && doc.script === legacyPointTableScript(historical)) ||
        (form.storage === 'recordTable' && doc.script === legacyRecordTableScript(historical))
      )
        return form;
    }
  } catch {
    return;
  }
}
