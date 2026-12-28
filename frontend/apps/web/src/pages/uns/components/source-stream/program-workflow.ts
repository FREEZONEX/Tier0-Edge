import { hasRuntimeID, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import type { ProgramDocument, Source } from '@/apis/core-api/source-stream';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';
import { isOdbcWriter } from './odbc.ts';
import { CAMERA_EVENTS } from './program-document.ts';
import { appendCollectorActions, collectorProgram } from './workflow-collector.ts';
import { MAX_SOURCE_RESOURCES, MAX_STREAM_SCRIPT_BYTES } from './program-limits.ts';

import {
  numericPolicy,
  pointOutputIssue,
  readPointOutput,
  supportsTagOutput,
  type OutputPoint,
  type PointOutput,
} from './point-output.ts';
import {
  compileTagTableAcquisition,
  effectiveTagResourceRef,
  enabledTags,
  tagPointOutput,
  tagTriggerIssue,
  uniqueTagResources,
  type TagTableSpec,
} from './tag-table-acquisition.ts';

// 与 backend/internal/streamexec/program.go 的执行上限一致；表单按整秒配置。
export const WORKFLOW_LIMITS = {
  sourceCalls: 64,
  records: 1000,
  minIntervalMs: 1000,
  maxIntervalMs: 86400000,
} as const;
export const validWorkflowInterval = (value: number) =>
  Number.isSafeInteger(value) && value >= WORKFLOW_LIMITS.minIntervalMs && value <= WORKFLOW_LIMITS.maxIntervalMs;
export const requestAllowsBody = (method: string) => !['GET', 'HEAD'].includes(method);

export type WorkflowValue = { kind: 'text' | 'json'; value: string } | { kind: 'field'; step: string; path: string };
export type WorkflowSource = {
  id: string;
  name: string;
  resource: string;
  additionalResources?: string[];
  builtin?: Source['builtin'];
  configRevision?: RuntimeInt64;
  statement?: string;
  qos?: number;
  previewSQL?: boolean;
};
export type WorkflowConnection = WorkflowSource & {
  alias: string;
  mode: 'request' | 'read' | 'write' | 'invoke' | 'publish' | 'source-event';
};
export const validConnectionAlias = (alias: string) =>
  /^[a-zA-Z][a-zA-Z0-9_]*$/.test(alias) && !['__proto__', 'prototype', 'constructor'].includes(alias);
export const workflowSource = (source: Source, resource = ''): WorkflowSource => ({
  id: String(source.id),
  name: source.name,
  configRevision: source.configRevision,
  resource:
    resource || (source.protocol === 'rtsp' ? CAMERA_EVENTS : source.protocol === 'usb-hid' ? 'usb-hid:text' : ''),
  ...(source.builtin && { builtin: source.builtin }),
  ...(source.protocol === 'edge-sql' &&
  resource.startsWith('sql:') &&
  !isOdbcWriter(source.document) &&
  /^(mysql|postgresql|odbc):/.test(source.document.endpoint ?? '')
    ? { previewSQL: true }
    : {}),
  ...(source.protocol === 'mqtt' ? { qos: source.document.mqtt?.qos ?? 0 } : {}),
});
export type WorkflowTrigger = {
  id: 'trigger';
  kind: 'request' | 'interval' | 'source-event' | 'uns-event';
  topics?: string[];
  collector?: 'opcua' | 'tags';
  tags?: TagTableSpec;
  opcua?: {
    pointOutput?: PointOutput;
    descriptions?: Record<string, { type: string; unit?: string }>;
    nodeIds: string[];
    discovery?: { root: string; namespaceUri: string; prefix: string; intervalMs: number; recursive: boolean };
    namespaceUris?: Record<string, string>;
    method: 'subscribe' | 'poll';
    samplingIntervalMs: number;
  };
  intervalMs: number;
  ingress?: { source: WorkflowSource; method: string; path: string };
  source?: WorkflowSource;
};
export function workflowOpcuaOutputPoints(opcua: NonNullable<WorkflowTrigger['opcua']>): OutputPoint[] {
  return opcua.nodeIds.map((id) => {
    const index = /^ns=(\d+);/.exec(id)?.[1] ?? '0';
    const key = JSON.stringify([opcua.namespaceUris?.[index], id.replace(/^ns=\d+;/, '')]);
    return { key, label: id, type: 'unresolved', ...opcua.descriptions?.[key] };
  });
}

export function pendingWorkflowType(point: OutputPoint, output?: PointOutput) {
  return point.type === 'unresolved' && numericPolicy(output?.overrides?.[point.key] ?? output?.policy);
}

export function workflowTagSampleRef(spec: TagTableSpec, sample: unknown) {
  if (!object(sample) || !Object.hasOwn(sample, 'value')) return;
  const row = enabledTags(spec).find((tag) => tag.tagCode === sample.recordId);
  return row && effectiveTagResourceRef(spec.protocol, row);
}

type ActionBase = { id: string };
export type WorkflowAction =
  | (ActionBase & {
      kind: 'source';
      source?: WorkflowSource;
      operation: 'request' | 'read';
      method: string;
      path: string;
      query?: { key: string; value: string }[];
      headers?: { key: string; value: string }[];
      responseBodyOnly?: boolean;
      input?: WorkflowValue;
      pagination?: {
        mode: 'cursor' | 'page';
        itemsPath: string;
        nextPath: string;
        parameter: string;
        sizeParameter: string;
        maxPages: number;
        pageSize: number;
        startPage: number;
      };
    })
  | (ActionBase & { kind: 'map'; fields: { key: string; value: WorkflowValue }[] })
  | (ActionBase & { kind: 'script'; input: WorkflowValue; code: string })
  | (ActionBase & {
      kind: 'filter';
      left: WorkflowValue;
      operator: 'eq' | 'ne' | 'exists' | 'gt' | 'lt';
      right: WorkflowValue;
    })
  | (ActionBase & {
      kind: 'write';
      mode?: 'create' | 'upsert' | 'update' | 'replace' | 'sample';
      unset?: string[];
      target: string;
      recordId: WorkflowValue;
      record: WorkflowValue;
      fields?: { key: string; value: WorkflowValue }[];
      each?: {
        records: WorkflowValue;
        identityPath: string;
        fields?: string[];
        fieldMap?: { key: string; path: string }[];
      };
      sample?: WorkflowValue;
      time?: WorkflowValue;
      quality?: WorkflowValue;
    })
  | (ActionBase & {
      kind: 'device-write';
      source?: WorkflowSource;
      operation: 'write' | 'write-values' | 'publish';
      topic?: Extract<WorkflowValue, { kind: 'field' }>;
      payload: WorkflowValue;
    });
export interface ProgramWorkflow {
  version: 1;
  trigger: WorkflowTrigger;
  actions: WorkflowAction[];
  connections?: WorkflowConnection[];
}

export function workflowActionTitleKey(action: WorkflowAction) {
  if (action.kind === 'device-write' && action.operation === 'publish') return 'Workflow.deviceOp.publish';
  if (action.kind === 'script') return 'Workflow.function';
  if (action.kind === 'source' && action.operation === 'request') return 'Workflow.httpRequest';
  return `Workflow.kind.${action.kind}`;
}

export type WorkflowIssue = { step: string; code: string };
export type WorkflowTrace = { id: string; input: unknown; output: unknown; stopped?: boolean; failed?: boolean };

const mqttPublishResource = 'mqtt-publish';
// The executor limits the resolved resource, including its "mqtt:" prefix, to 2048 UTF-8 bytes.
const maxMqttTopicBytes = 2048 - 'mqtt:'.length;
export function mqttPublishTopicIssue(
  topic: unknown,
  builtin?: WorkflowSource['builtin']
): 'mqttTopicValue' | 'mqttPublishTopic' | 'localBrokerPublishTopic' | undefined {
  if (typeof topic !== 'string') return 'mqttTopicValue';
  if (!topic.trim() || /[+#\0]/.test(topic) || new TextEncoder().encode(topic).length > maxMqttTopicBytes)
    return 'mqttPublishTopic';
  if (
    builtin === 'local-mqtt-broker' &&
    (topic.startsWith('$') || topic === 'fleet/v1' || topic.startsWith('fleet/v1/'))
  )
    return 'localBrokerPublishTopic';
}

export function mqttDynamicSourceIssue(source: Source, sample?: unknown) {
  const mqtt = source.document.mqtt;
  if (source.protocol !== 'mqtt' || source.document.role === 'server' || !mqtt || mqtt.payloadFormat === 'sparkplug-b')
    return 'mqttDynamicSource';
  if (source.builtin === 'local-mqtt-broker') return;
  if (mqtt.publishTopics?.length) {
    if (typeof sample === 'string' && !mqtt.publishTopics.includes(sample)) return 'mqttPublishTopicNotDeclared';
  } else if (mqtt.deviceIdentity || mqtt.topicFilters?.length || Object.keys(mqtt.subscriptions ?? {}).length) {
    return 'mqttPublishTopicsRequired';
  }
}

// Earlier editors saved this read-only adapter's fallback scalar operation when selecting the built-in broker.
export function restoreLocalBrokerPublish(workflow: ProgramWorkflow, brokerId: string): ProgramWorkflow {
  let changed = false;
  const actions = workflow.actions.map((step): WorkflowAction => {
    if (step.kind !== 'device-write' || step.source?.id !== brokerId) return step;
    const ref = step.source.resource;
    const resource = ref && !ref.startsWith('mqtt:') ? 'mqtt:' + ref : ref;
    if (step.operation === 'publish' && step.source.builtin === 'local-mqtt-broker' && ref === resource) return step;
    changed = true;
    return { ...step, operation: 'publish', source: { ...step.source, builtin: 'local-mqtt-broker', resource } };
  });
  return changed ? { ...workflow, actions } : workflow;
}

const extensionKey = 'tier0Workflow';
const unsafe = new Set(['__proto__', 'prototype', 'constructor']);
const targetPattern = /^(topic|collection):(?!tier0\.system\.stream\.)(?!\d+$)[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/;
export const validWorkflowTarget = (target: string) =>
  targetPattern.test(target) && !target.endsWith(':00000000-0000-0000-0000-000000000000');
const object = (value: unknown): value is Record<string, unknown> =>
  typeof value === 'object' && value !== null && !Array.isArray(value);
const bindingShape = (value: unknown): value is WorkflowValue =>
  object(value) &&
  (value.kind === 'field'
    ? typeof value.step === 'string' && typeof value.path === 'string'
    : ['text', 'json'].includes(String(value.kind)) && typeof value.value === 'string');
const sourceShape = (value: unknown) =>
  value === undefined ||
  (object(value) &&
    ['id', 'name', 'resource'].every((key) => typeof value[key] === 'string') &&
    (value.additionalResources === undefined ||
      (Array.isArray(value.additionalResources) &&
        value.additionalResources.every((ref) => typeof ref === 'string'))) &&
    (value.statement === undefined || typeof value.statement === 'string') &&
    (value.qos === undefined || typeof value.qos === 'number'));

// JSONB may reorder object keys. The executable artifact must survive persistence unchanged.
export function workflowJSON(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(workflowJSON).join(',')}]`;
  if (object(value))
    return `{${Object.keys(value)
      .sort()
      .filter((key) => value[key] !== undefined)
      .map((key) => `${JSON.stringify(key)}:${workflowJSON(value[key])}`)
      .join(',')}}`;
  return JSON.stringify(value) ?? 'null';
}

function pointOutputShape(value: unknown) {
  return (
    value === undefined ||
    (object(value) &&
      object(value.policy) &&
      (value.overrides === undefined || (object(value.overrides) && Object.values(value.overrides).every(object))))
  );
}

function workflowShape(value: unknown): value is ProgramWorkflow {
  if (!object(value) || value.version !== 1 || !object(value.trigger) || !Array.isArray(value.actions)) return false;
  if (
    value.connections !== undefined &&
    (!Array.isArray(value.connections) ||
      !value.connections.every(
        (connection) =>
          object(connection) &&
          sourceShape(connection) &&
          typeof connection.alias === 'string' &&
          ['request', 'read', 'write', 'invoke', 'publish', 'source-event'].includes(String(connection.mode))
      ))
  )
    return false;
  const trigger = value.trigger;
  if (
    trigger.id !== 'trigger' ||
    !['request', 'interval', 'source-event', 'uns-event'].includes(String(trigger.kind)) ||
    (trigger.topics !== undefined &&
      (!Array.isArray(trigger.topics) || !trigger.topics.every((ref) => typeof ref === 'string'))) ||
    typeof trigger.intervalMs !== 'number' ||
    (trigger.ingress !== undefined &&
      (!object(trigger.ingress) ||
        !trigger.ingress.source ||
        !sourceShape(trigger.ingress.source) ||
        typeof trigger.ingress.method !== 'string' ||
        typeof trigger.ingress.path !== 'string')) ||
    (trigger.collector !== undefined &&
      ((trigger.collector !== 'opcua' && trigger.collector !== 'tags') ||
        trigger.kind !== 'source-event' ||
        !trigger.source ||
        trigger.ingress !== undefined ||
        trigger.opcua !== undefined ||
        trigger.tags !== undefined)) ||
    (trigger.tags !== undefined &&
      (trigger.kind !== 'source-event' ||
        trigger.opcua !== undefined ||
        !object(trigger.tags) ||
        trigger.tags.version !== 1 ||
        !supportsTagOutput(trigger.tags.protocol as Source['protocol']) ||
        !Array.isArray(trigger.tags.tags) ||
        !trigger.tags.tags.every(
          (tag) =>
            object(tag) &&
            ['id', 'name', 'tagCode', 'dataType', 'resourceRef'].every((key) => typeof tag[key] === 'string')
        ))) ||
    (trigger.opcua !== undefined &&
      (!object(trigger.opcua) ||
        (trigger.opcua.descriptions !== undefined &&
          (!object(trigger.opcua.descriptions) ||
            !Object.values(trigger.opcua.descriptions).every(
              (item) =>
                object(item) &&
                typeof item.type === 'string' &&
                (item.unit === undefined || typeof item.unit === 'string')
            ))) ||
        (trigger.opcua.discovery !== undefined &&
          (!object(trigger.opcua.discovery) ||
            typeof trigger.opcua.discovery.root !== 'string' ||
            typeof trigger.opcua.discovery.namespaceUri !== 'string' ||
            typeof trigger.opcua.discovery.prefix !== 'string' ||
            typeof trigger.opcua.discovery.intervalMs !== 'number' ||
            typeof trigger.opcua.discovery.recursive !== 'boolean')) ||
        !Array.isArray(trigger.opcua.nodeIds) ||
        !trigger.opcua.nodeIds.every((id) => typeof id === 'string') ||
        typeof trigger.opcua.samplingIntervalMs !== 'number' ||
        !['subscribe', 'poll'].includes(String(trigger.opcua.method)) ||
        (trigger.opcua.namespaceUris !== undefined &&
          (!object(trigger.opcua.namespaceUris) ||
            !Object.values(trigger.opcua.namespaceUris).every((uri) => typeof uri === 'string'))))) ||
    !sourceShape(trigger.source)
  )
    return false;
  return value.actions.every((step) => {
    if (!object(step) || typeof step.id !== 'string') return false;
    switch (step.kind) {
      case 'source':
        return (
          sourceShape(step.source) &&
          ['read', 'request'].includes(String(step.operation)) &&
          (step.responseBodyOnly === undefined || typeof step.responseBodyOnly === 'boolean') &&
          typeof step.method === 'string' &&
          typeof step.path === 'string' &&
          [step.query, step.headers].every(
            (pairs) =>
              pairs === undefined ||
              (Array.isArray(pairs) &&
                pairs.every((pair) => object(pair) && typeof pair.key === 'string' && typeof pair.value === 'string'))
          ) &&
          (step.pagination === undefined ||
            (object(step.pagination) &&
              ['cursor', 'page'].includes(String(step.pagination.mode)) &&
              ['itemsPath', 'nextPath', 'parameter', 'sizeParameter'].every(
                (key) => typeof (step.pagination as Record<string, unknown>)[key] === 'string'
              ) &&
              ['maxPages', 'pageSize', 'startPage'].every(
                (key) => typeof (step.pagination as Record<string, unknown>)[key] === 'number'
              ))) &&
          (step.input === undefined || bindingShape(step.input))
        );
      case 'map':
        return (
          Array.isArray(step.fields) &&
          step.fields.every((field) => object(field) && typeof field.key === 'string' && bindingShape(field.value))
        );
      case 'filter':
        return (
          bindingShape(step.left) &&
          bindingShape(step.right) &&
          ['eq', 'ne', 'exists', 'gt', 'lt'].includes(String(step.operator))
        );
      case 'script':
        return bindingShape(step.input) && typeof step.code === 'string';
      case 'write':
        return (
          (step.mode === undefined ||
            ['create', 'upsert', 'update', 'replace', 'sample'].includes(String(step.mode))) &&
          (step.unset === undefined ||
            (Array.isArray(step.unset) && step.unset.every((key) => typeof key === 'string'))) &&
          typeof step.target === 'string' &&
          bindingShape(step.recordId) &&
          bindingShape(step.record) &&
          (step.each === undefined ||
            (object(step.each) &&
              bindingShape(step.each.records) &&
              typeof step.each.identityPath === 'string' &&
              (step.each.fields === undefined ||
                (Array.isArray(step.each.fields) && step.each.fields.every((key) => typeof key === 'string'))) &&
              (step.each.fieldMap === undefined ||
                (Array.isArray(step.each.fieldMap) &&
                  step.each.fieldMap.every(
                    (col) => object(col) && typeof col.key === 'string' && typeof col.path === 'string'
                  ))))) &&
          (step.fields === undefined ||
            (Array.isArray(step.fields) &&
              step.fields.every(
                (field) => object(field) && typeof field.key === 'string' && bindingShape(field.value)
              ))) &&
          ['sample', 'time', 'quality'].every((key) => step[key] === undefined || bindingShape(step[key]))
        );
      case 'device-write':
        return (
          sourceShape(step.source) &&
          ['write', 'write-values', 'publish'].includes(String(step.operation)) &&
          (step.topic === undefined ||
            (step.operation === 'publish' && bindingShape(step.topic) && step.topic.kind === 'field')) &&
          bindingShape(step.payload)
        );
      default:
        return false;
    }
  });
}

export const validSQLStatement = (statement: string) =>
  !!statement.trim() &&
  !statement.includes(String.fromCharCode(0)) &&
  new TextEncoder().encode(statement).length <= 32768;

function literalValue(value: WorkflowValue): unknown {
  if (value.kind === 'text') return value.value;
  if (value.kind === 'json') {
    try {
      return JSON.parse(value.value);
    } catch {
      return undefined;
    }
  }
}

export function literalFieldTypeMismatch(value: WorkflowValue, fieldSchema?: Pick<MetaSchema, 'type'>): boolean {
  if (!fieldSchema || (value.kind === 'text' && value.value === '')) return false;
  const literal = literalValue(value);
  if (literal === undefined) return false;
  switch (fieldSchema.type) {
    case 'integer':
      return !Number.isInteger(literal);
    case 'number':
      return !Number.isFinite(literal);
    case 'object':
      return !object(literal);
    case 'array':
      return !Array.isArray(literal);
    case 'null':
      return literal !== null;
    case 'string':
    case 'boolean':
      return typeof literal !== fieldSchema.type;
    default:
      return false;
  }
}

// Dynamic identities are resolved against the event. Validate only known literals here.
export function recordIdIssue(value: WorkflowValue): 'recordId' | 'recordIdFormat' | 'json' | undefined {
  if (value.kind === 'field') return;
  const id = literalValue(value);
  if (id === undefined) return 'json';
  if (typeof id === 'string' && !id.trim()) return 'recordId';
  // Mirrors unsref.ValidMetadataID after the executor converts safe integer keys to strings.
  if (
    (typeof id !== 'string' && !Number.isSafeInteger(id)) ||
    !/^(?!tier0\.system\.stream\.)[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/.test(String(id))
  )
    return 'recordIdFormat';
}

export function usesGeneratedRecordId(step: Extract<WorkflowAction, { kind: 'write' }>): boolean {
  return (
    step.mode === 'create' &&
    (step.each ? step.each.identityPath === '' : step.recordId.kind === 'text' && step.recordId.value === '')
  );
}

export function workflowIssues(
  workflow: ProgramWorkflow,
  requireAction = true,
  schemaForTarget?: (target: string, sample: boolean) => MetaSchema | undefined
): WorkflowIssue[] {
  const issues: WorkflowIssue[] = [];
  const issue = (step: string, code: string) => {
    if (!issues.some((current) => current.step === step && current.code === code)) issues.push({ step, code });
  };
  const known = new Set(['trigger']);
  const revisions = new Map<string, string>();
  const checkSource = (id: string, source?: WorkflowSource, resource = true) => {
    if (workflow.trigger.collector && source) {
      const revision = String(source.configRevision);
      if (!hasRuntimeID(source.configRevision) || (revisions.has(source.id) && revisions.get(source.id) !== revision))
        issue(id, 'source');
      revisions.set(source.id, revision);
    }
    if (!source || !/^\d+$/.test(source.id)) issue(id, 'source');
    else if (
      resource &&
      (!source.resource.trim() || (source.statement !== undefined && !validSQLStatement(source.statement)))
    )
      issue(id, 'resource');
  };
  const checkValue = (id: string, value: WorkflowValue) => {
    if (value.kind === 'field') {
      if (!known.has(value.step)) issue(id, 'reference');
      if (value.path && value.path.split('.').some((key) => !key || unsafe.has(key))) issue(id, 'path');
    } else if (value.kind === 'json') {
      try {
        JSON.parse(value.value);
      } catch {
        issue(id, 'json');
      }
    }
  };
  const aliases = new Set<string>();
  for (const connection of workflow.connections ?? []) {
    if (!validConnectionAlias(connection.alias) || aliases.has(connection.alias))
      issue('connections', 'connectionAlias');
    aliases.add(connection.alias);
    checkSource('connections', connection, connection.mode !== 'request');
  }
  const trigger = workflow.trigger;
  if (
    trigger.kind === 'uns-event' &&
    (!trigger.topics?.length || trigger.topics.some((ref) => !ref.startsWith('topic:') || !validWorkflowTarget(ref)))
  )
    issue('trigger', 'resource');
  if (trigger.ingress) {
    checkSource('trigger', trigger.ingress.source, false);
    if (
      trigger.kind !== 'request' ||
      !['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].includes(trigger.ingress.method) ||
      !/^\/(?!\/)[^?#\s]*$/.test(trigger.ingress.path)
    )
      issue('trigger', 'request');
  }
  if (trigger.kind === 'interval' && !validWorkflowInterval(trigger.intervalMs)) issue('trigger', 'interval');
  if (trigger.kind === 'source-event') {
    checkSource('trigger', trigger.source, !trigger.opcua && !trigger.tags && !trigger.collector);
    if (trigger.tags) {
      if (
        String(trigger.tags.sourceId) !== trigger.source?.id ||
        String(trigger.tags.revision) !== String(trigger.source?.configRevision)
      )
        issue('trigger', 'source');
      if (tagTriggerIssue(trigger.tags)) issue('trigger', 'tagPoints');
    }
    if (trigger.source?.additionalResources) {
      const refs = eventResources(trigger.source);
      if (refs.some((ref) => !ref.trim()) || new Set(refs).size !== refs.length) issue('trigger', 'resource');
      if (refs.length > MAX_SOURCE_RESOURCES) issue('trigger', 'resourceLimit');
    }
    if (trigger.opcua) {
      const { nodeIds, namespaceUris = {}, samplingIntervalMs, discovery } = trigger.opcua;
      const namespaces = new Set<string>();
      const valid = nodeIds.every((id) => {
        const match = /^(?:ns=(0|[1-9]\d*);)?[isgb]=[\s\S]+$/.exec(id);
        if (!match) return false;
        const index = match[1] ?? '0';
        namespaces.add(index);
        return !!namespaceUris[index]?.trim();
      });
      if (discovery) {
        if (
          nodeIds.length ||
          !discovery.root ||
          !discovery.namespaceUri.trim() ||
          [...discovery.prefix].length > 128 ||
          !Number.isSafeInteger(discovery.intervalMs) ||
          discovery.intervalMs < 1000 ||
          discovery.intervalMs > 86400000
        )
          issue('trigger', 'discovery');
      } else if (
        !nodeIds.length ||
        new Set(nodeIds).size !== nodeIds.length ||
        !valid ||
        namespaces.size !== Object.keys(namespaceUris).length
      )
        issue('trigger', 'opcuaPoints');
      if (!Number.isSafeInteger(samplingIntervalMs) || samplingIntervalMs < 100 || samplingIntervalMs > 60000)
        issue('trigger', 'opcuaSampling');
      const { pointOutput } = trigger.opcua;
      const points = workflowOpcuaOutputPoints(trigger.opcua);
      if (
        pointOutputIssue(pointOutput, points, discovery ? 'declared' : undefined) ||
        (requireAction && points.some((point) => pendingWorkflowType(point, pointOutput)))
      )
        issue('trigger', 'pointOutput');
    }
    if (trigger.source?.qos !== undefined && ![0, 1, 2].includes(trigger.source.qos)) issue('trigger', 'qos');
  }
  if (requireAction && !trigger.collector && !workflow.actions.length) issue('trigger', 'action');
  let sourceCalls = 0;
  for (const step of workflow.actions) {
    if (!/^[a-zA-Z][\w-]*$/.test(step.id) || known.has(step.id) || unsafe.has(step.id)) issue(step.id, 'id');
    if (step.kind === 'source') {
      sourceCalls += step.pagination?.maxPages ?? 1;
      if (sourceCalls > WORKFLOW_LIMITS.sourceCalls) issue(step.id, 'callLimit');
      checkSource(step.id, step.source, step.operation === 'read');
      if (
        step.operation === 'request' &&
        (!/^\/(?!\/)/.test(step.path) ||
          /[?#]/.test(step.path) ||
          !['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].includes(step.method))
      )
        issue(step.id, 'request');
      for (const [kind, pairs] of [
        ['query', step.query],
        ['headers', step.headers],
      ] as const) {
        const keys = pairs?.map((pair) => (kind === 'headers' ? pair.key.toLowerCase() : pair.key)) ?? [];
        if (
          keys.length > 64 ||
          new Set(keys).size !== keys.length ||
          pairs?.some((pair) => !pair.key.trim() || unsafe.has(pair.key) || /[\r\n\0]/.test(pair.key + pair.value))
        )
          issue(step.id, 'requestOptions');
      }
      if (step.operation === 'request' && step.input && !requestAllowsBody(step.method)) issue(step.id, 'body');
      if (step.input) checkValue(step.id, step.input);
      if (step.pagination) {
        const p = step.pagination;
        const pathOK = (path: string) => !path || path.split('.').every((key) => key && !unsafe.has(key));
        if (
          step.operation !== 'request' ||
          step.method !== 'GET' ||
          !pathOK(p.itemsPath) ||
          !p.parameter.trim() ||
          !Number.isSafeInteger(p.maxPages) ||
          p.maxPages < 1 ||
          p.maxPages > WORKFLOW_LIMITS.sourceCalls ||
          !Number.isSafeInteger(p.pageSize) ||
          p.pageSize < 1 ||
          p.pageSize > WORKFLOW_LIMITS.records ||
          p.parameter === p.sizeParameter ||
          (p.mode === 'cursor'
            ? !p.nextPath || !pathOK(p.nextPath)
            : !p.sizeParameter.trim() || !Number.isSafeInteger(p.startPage) || p.startPage < 0)
        )
          issue(step.id, 'pagination');
      }
    } else if (step.kind === 'map') {
      const keys = new Set<string>();
      if (!step.fields.length) issue(step.id, 'fields');
      for (const field of step.fields) {
        if (!field.key.trim() || unsafe.has(field.key) || keys.has(field.key)) issue(step.id, 'fields');
        keys.add(field.key);
        checkValue(step.id, field.value);
      }
    } else if (step.kind === 'filter') {
      checkValue(step.id, step.left);
      if (step.operator !== 'exists') checkValue(step.id, step.right);
    } else if (step.kind === 'script') {
      checkValue(step.id, step.input);
      if (!step.code.trim()) issue(step.id, 'script');
    } else if (step.kind === 'write') {
      if (step.mode !== undefined && !['create', 'upsert', 'update', 'replace', 'sample'].includes(step.mode))
        issue(step.id, 'writeMode');
      if (
        step.unset?.length &&
        (!['upsert', 'update'].includes(step.mode || '') ||
          step.unset.length > 128 ||
          new Set(step.unset).size !== step.unset.length ||
          step.unset.some((key) => !key.trim() || unsafe.has(key)))
      )
        issue(step.id, 'fields');
      if (!validWorkflowTarget(step.target)) issue(step.id, 'target');
      if (step.each) {
        checkValue(step.id, step.each.records);
        if (
          !usesGeneratedRecordId(step) &&
          (!step.each.identityPath || step.each.identityPath.split('.').some((key) => !key || unsafe.has(key)))
        )
          issue(step.id, 'recordId');
        if (
          step.each.fields &&
          (!step.each.fields.length ||
            new Set(step.each.fields).size !== step.each.fields.length ||
            step.each.fields.some((key) => !key || unsafe.has(key)))
        )
          issue(step.id, 'fields');
        if (
          step.each.fieldMap &&
          (!step.each.fieldMap.length ||
            new Set(step.each.fieldMap.map((col) => col.key)).size !== step.each.fieldMap.length ||
            step.each.fieldMap.some(
              (col) =>
                !col.key.trim() ||
                unsafe.has(col.key) ||
                !col.path.trim() ||
                col.path.split('.').some((seg) => !seg || unsafe.has(seg))
            ))
        )
          issue(step.id, 'fields');
      } else if (!usesGeneratedRecordId(step)) {
        if (step.recordId.kind === 'field') checkValue(step.id, step.recordId);
        else {
          const code = recordIdIssue(step.recordId);
          if (code) issue(step.id, code);
        }
      }
      if (!step.each && step.fields !== undefined) {
        const schema = schemaForTarget?.(step.target, step.mode === 'sample');
        const keys = new Set<string>();
        if (!step.fields.length) issue(step.id, 'writeFields');
        for (const field of step.fields) {
          if (!field.key.trim() || unsafe.has(field.key) || keys.has(field.key)) issue(step.id, 'fields');
          keys.add(field.key);
          checkValue(step.id, field.value);
          if (literalFieldTypeMismatch(field.value, schema?.properties?.[field.key])) issue(step.id, 'fieldType');
        }
        if (
          step.fields.length &&
          step.mode !== 'upsert' &&
          step.mode !== 'update' &&
          schema?.required?.some((key) => !keys.has(key))
        )
          issue(step.id, 'missingRequiredFields');
      } else if (!step.each) checkValue(step.id, step.record);
      for (const value of [step.sample, step.time, step.quality]) if (value) checkValue(step.id, value);
    } else if (step.kind === 'device-write') {
      sourceCalls += 1;
      if (sourceCalls > WORKFLOW_LIMITS.sourceCalls) issue(step.id, 'callLimit');
      checkSource(step.id, step.source, step.operation !== 'publish');
      if (step.operation === 'publish' && step.topic) {
        checkValue(step.id, step.topic);
      } else if (step.operation === 'publish' && step.source) {
        const ref = step.source.resource;
        const code = mqttPublishTopicIssue(ref.startsWith('mqtt:') ? ref.slice(5) : '', step.source.builtin);
        if (code) issue(step.id, code);
      }
      checkValue(step.id, step.payload);
    }
    known.add(step.id);
  }
  return issues;
}

export function newWorkflow(): ProgramWorkflow {
  return { version: 1, trigger: { id: 'trigger', kind: 'request', intervalMs: 60000 }, actions: [] };
}

export function collectionWorkflow(
  binding: NonNullable<ProgramDocument['sources']>[number],
  collector: NonNullable<WorkflowTrigger['collector']>,
  name: string
): ProgramWorkflow {
  const flow = newWorkflow();
  flow.trigger = {
    ...flow.trigger,
    kind: 'source-event',
    collector,
    source: { id: binding.sourceId, configRevision: binding.configRevision, name, resource: '' },
  };
  return flow;
}

export const previousValue = (step: string): WorkflowValue => ({ kind: 'field', step, path: '' });
export function newWorkflowAction(kind: WorkflowAction['kind'] | 'mqtt', id: string, previous: string): WorkflowAction {
  const input = previousValue(previous);
  switch (kind) {
    case 'source':
      return { id, kind, operation: 'request', method: 'GET', path: '/' };
    case 'map':
      return { id, kind, fields: [{ key: '', value: input }] };
    case 'script':
      return { id, kind, input, code: 'return input;' };
    case 'filter':
      return { id, kind, left: input, operator: 'exists', right: { kind: 'text', value: '' } };
    case 'write':
      return {
        id,
        kind,
        mode: 'create',
        target: '',
        recordId: { kind: 'text', value: '' },
        record: input,
      };
    case 'device-write':
      return { id, kind, operation: 'write', payload: input };
    case 'mqtt':
      return { id, kind: 'device-write', operation: 'publish', payload: input };
  }
}

// 表单值保持序列化数据；只有显式添加的脚本步骤会编译为函数，并在后端执行。
const handlerRuntime = (
  hasScripts: boolean,
  hasBodyOutput: boolean,
  generatedIds: [string, number][],
  hasBoundTopic: boolean,
  hasSqlWrite: boolean,
  previewFailure: boolean
) => `async function(context) {
    const outputs = Object.create(null);
    const trace = [];
    outputs.trigger = context.input;
    if (context.dryRun) trace.push({id: 'trigger', input: context.input, output: context.input});
    const equal = function(left, right) {
      if (left === right) return true;
      if (left === null || right === null || typeof left !== 'object' || typeof right !== 'object') return false;
      if (Array.isArray(left) !== Array.isArray(right)) return false;
      const keys = Object.keys(left);
      return keys.length === Object.keys(right).length && keys.every(function(key) {
        return Object.prototype.hasOwnProperty.call(right, key) && equal(left[key], right[key]);
      });
    };
    const get = function(value, optional) {
      if (value.kind === 'text') return value.value;
      if (value.kind === 'json') return JSON.parse(value.value);
      let data = outputs[value.step];
      for (const key of value.path ? value.path.split('.') : []) {
        if (['__proto__', 'prototype', 'constructor'].indexOf(key) !== -1) throw new Error('Unsafe field path');
        if (data === null || data === undefined || !Object.prototype.hasOwnProperty.call(Object(data), key)) {
          if (optional) return undefined;
          throw new Error('Missing field: ' + value.step + '.' + value.path);
        }
        data = data[key];
      }
      if (data === undefined && !optional) throw new Error('Missing step output: ' + value.step);
      return data;
    };
    let last = context.input;
    const at = function(value, path) {
      for (const key of path ? path.split('.') : []) {
        if (['__proto__', 'prototype', 'constructor'].indexOf(key) !== -1 || value === null || typeof value !== 'object' || !Object.prototype.hasOwnProperty.call(value, key)) return undefined;
        value = value[key];
      }
      return value;
    };
    ${
      generatedIds.length
        ? `const generatedOrdinals = new Map(${workflowJSON(generatedIds)});
    const writeRecordId = function(step, row, rowIndex) {
      const ordinal = generatedOrdinals.get(step.id);
      if (ordinal === undefined) return step.each ? at(row, step.each.identityPath) : get(step.recordId);
      const runId = context.runId || (context.dryRun === true && 'preview');
      if (typeof runId !== 'string' || !runId) throw new Error('Missing execution ID for record creation');
      return 'flow-' + runId + '-' + ordinal + '-' + rowIndex;
    };
    `
        : ''
    }for (const step of workflow.actions) {
      let input = last;
      let output;
      let stopped = false;
      try {
        if (step.kind === 'source') {
          const source = sources[step.source.id];
          input = step.input ? get(step.input) : undefined;
          const query = Object.create(null);
          for (const pair of step.query || []) query[pair.key] = pair.value;
          const headers = Object.create(null);
          for (const pair of step.headers || []) headers[pair.key] = pair.value;
          if (step.pagination) {
            const p = step.pagination;
            if (p.sizeParameter) query[p.sizeParameter] = String(p.pageSize);
            if (p.mode === 'page') query[p.parameter] = String(p.startPage);
          }
          output = step.operation === 'request'
            ? await source.request(Object.assign({method: step.method, path: step.path, query: query, headers: headers}, step.input ? {json: input} : {}))
            : await source.read(step.source.resource, input);
          if (step.operation === 'request' && (!output || !Number.isInteger(output.status) || output.status < 200 || output.status >= 300)) throw new Error('HTTP request failed: ' + (output && output.status));
          if (step.pagination) {
            const p = step.pagination;
            const first = output;
            const records = [];
            const cursors = new Set();
            let completed = false;
            for (let page = 0; page < p.maxPages; page++) {
              const items = at(output.data, p.itemsPath);
              if (!Array.isArray(items)) throw new Error('Pagination path must select a list');
              records.push(...items);
              if (records.length > ${WORKFLOW_LIMITS.records}) throw new Error('Record limit exceeded');
              const next = p.mode === 'cursor' ? at(output.data, p.nextPath) : p.startPage + page + 1;
              if (p.mode === 'cursor' ? next === null || next === '' : items.length < p.pageSize) { completed = true; break; }
              if (p.mode === 'cursor' && (next === undefined || (typeof next !== 'string' && typeof next !== 'number'))) throw new Error('Missing or invalid next-page cursor');
              if (cursors.has(String(next))) throw new Error('Repeated pagination cursor');
              cursors.add(String(next));
              if (page + 1 === p.maxPages) break;
              output = await source.request({method: 'GET', path: step.path, headers: headers, query: Object.assign({}, query, {[p.parameter]: String(next)})});
              if (!output || !Number.isInteger(output.status) || output.status < 200 || output.status >= 300) throw new Error('HTTP request failed: ' + (output && output.status));
            }
            if (!completed) throw new Error('Pagination incomplete: page limit reached');
            output = JSON.parse(JSON.stringify(first));
            if (!p.itemsPath) output.data = records;
            else {
              const keys = p.itemsPath.split('.');
              let parent = output.data;
              for (let i = 0; i < keys.length - 1; i++) parent = parent[keys[i]];
              parent[keys[keys.length - 1]] = records;
            }
          }${hasBodyOutput ? "\n          if (step.operation === 'request' && step.responseBodyOnly) output = output.data;" : ''}
        } ${
          hasScripts
            ? `else if (step.kind === 'script') {
          input = JSON.parse(JSON.stringify(get(step.input)));
          output = await scripts[step.id](JSON.parse(JSON.stringify(input)));
          if (output === undefined) throw new Error('Script must return a JSON value');
          output = JSON.parse(JSON.stringify(output));
        } `
            : ''
        }else if (step.kind === 'map') {
          output = Object.create(null);
          for (const field of step.fields) output[field.key] = get(field.value);
          input = output;
        } else if (step.kind === 'filter') {
          const left = get(step.left, step.operator === 'exists');
          const right = step.operator === 'exists' ? undefined : get(step.right);
          input = {left: left === undefined ? null : left, right: right === undefined ? null : right};
          if ((step.operator === 'gt' || step.operator === 'lt') && (typeof left !== 'number' || typeof right !== 'number'))
            throw new Error('Numeric comparison requires numbers');
          const pass = step.operator === 'exists' ? left !== undefined && left !== null
            : step.operator === 'eq' ? equal(left, right)
            : step.operator === 'ne' ? !equal(left, right)
            : step.operator === 'gt' ? left > right : left < right;
          stopped = !pass;
          output = last;
        } else if (step.kind === 'write') {
          if (step.each) {
            const rows = get(step.each.records);
            if (!Array.isArray(rows) || rows.length > ${WORKFLOW_LIMITS.records}) throw new Error('Expected a record list within the execution limit');
            const ids = new Set();
            const writes = rows.map(function(row${generatedIds.length ? ', rowIndex' : ''}) {
              if (!row || typeof row !== 'object' || Array.isArray(row)) throw new Error('Each record must be an object');
              const id = ${generatedIds.length ? 'writeRecordId(step, row, rowIndex)' : 'at(row, step.each.identityPath)'};
              if ((typeof id !== 'string' && (typeof id !== 'number' || !Number.isSafeInteger(id))) || !String(id).trim()) throw new Error('Missing or invalid record identity');
              if (ids.has(String(id))) throw new Error('Duplicate record identity: ' + String(id));
              ids.add(String(id));
              const record = step.each.fieldMap || step.each.fields ? Object.create(null) : row;
              if (step.each.fieldMap) for (const col of step.each.fieldMap) {
                const value = at(row, col.path);
                if (value !== undefined) record[col.key] = value;
              } else if (step.each.fields) for (const key of step.each.fields) {
                if (Object.prototype.hasOwnProperty.call(row, key)) record[key] = row[key];
              }
              for (const key of step.unset || []) if (Object.prototype.hasOwnProperty.call(record, key)) throw new Error('Cannot set and remove the same field: ' + key);
              if (step.mode === 'sample') return {recordId: String(id), sample: record};
              return {recordId: String(id), record: record, ...(step.mode ? {mode: step.mode} : {}), ...(step.unset && step.unset.length ? {unset: step.unset} : {})};
            });
            for (const write of writes) await targets[step.target].write(write);
            input = rows;
            output = {count: writes.length, records: writes};
          } else {
          const record = step.fields ? Object.create(null) : get(step.record);
          if (step.fields) for (const field of step.fields) record[field.key] = get(field.value);
          const identity = ${generatedIds.length ? 'writeRecordId(step, undefined, 0)' : 'get(step.recordId)'};
          if ((typeof identity !== 'string' && (typeof identity !== 'number' || !Number.isSafeInteger(identity))) || !String(identity).trim()) throw new Error('Missing or invalid record identity');
          if (!record || typeof record !== 'object' || Array.isArray(record)) throw new Error((step.mode === 'sample' ? 'sample' : 'record') + ' must be an object');
          if (step.mode === 'sample') {
            input = {recordId: String(identity), sample: record};
          } else {
            input = {recordId: String(identity), record: record, ...(step.mode ? {mode: step.mode} : {}), ...(step.unset && step.unset.length ? {unset: step.unset} : {})};
            for (const key of step.unset || []) if (Object.prototype.hasOwnProperty.call(record, key)) throw new Error('Cannot set and remove the same field: ' + key);
            if (step.sample) input.sample = get(step.sample);
          }
          for (const key of ['time', 'quality']) if (step[key]) input[key] = get(step[key]);
          await targets[step.target].write(input);
          output = input;
          }
        } else if (step.kind === 'device-write') {
          const source = sources[step.source.id];
          input = get(step.payload);
          ${
            hasBoundTopic
              ? `if (step.operation === 'publish' && step.topic) {
            const topic = get(step.topic);
            if (typeof topic !== 'string' || !topic.trim() || /[+#\\x00]/.test(topic) || encodeURIComponent(topic).replace(/%[0-9A-F]{2}/g, 'x').length > ${maxMqttTopicBytes})
              throw new Error('Expected a nonempty, exact MQTT publish topic');
            if (step.source.builtin === 'local-mqtt-broker' && (topic.startsWith('$') || topic === 'fleet/v1' || topic.startsWith('fleet/v1/')))
              throw new Error('Reserved local broker topic');
            input = {topic: topic, payload: input};
            output = await source.publish('${mqttPublishResource}', input);
          } else `
              : ''
          }if (step.operation === 'publish') output = await source.publish(step.source.resource, input);
          else if (step.operation === 'write-values') output = await source.write(step.source.resource, { values: input });
          ${hasSqlWrite ? 'else if (step.source.resource.startsWith("sql-")) output = await source.write(step.source.resource, input);\n          ' : ''}else output = await source.write(step.source.resource, { value: input });
        }
      } catch (error) { ${previewFailure ? 'if (context.dryRun) return {steps: trace, failure: {step: step.id, message: String(error && error.message || error).slice(0, 512)}}; ' : ''}throw new Error('Step ' + step.id + ': ' + error.message); }
      outputs[step.id] = output;
      if (context.dryRun) trace.push({id: step.id, input: input === undefined ? null : input, output: output, stopped: stopped});
      if (stopped) return context.dryRun ? {steps: trace, stoppedAt: step.id, result: null} : null;
      last = output;
    }
    return context.dryRun ? {steps: trace, result: last} : last;
  }`;

const workflowHeader = '// Tier0 workflow v1. Edit in Steps; modifying this script switches to custom code.';
const incompleteWorkflow =
  'module.exports = function(api) { api.stream.onRequest({id:"trigger"}, function() { throw new Error("Incomplete workflow"); }); };';

export function compileWorkflow(workflow: ProgramWorkflow, previewFailure = false, document?: ProgramDocument): string {
  if (workflow.trigger.collector)
    return (document && composeCollector(document, workflow, previewFailure)?.script) || incompleteWorkflow;
  return workflowProgram(workflow, previewFailure).script;
}

export function eventResources(source: WorkflowSource) {
  return source.resource ? [source.resource, ...(source.additionalResources ?? [])] : [];
}

function tagCreateScript(workflow: ProgramWorkflow) {
  const { source, tags, kind } = workflow.trigger;
  const [step] = workflow.actions;
  if (
    kind !== 'source-event' ||
    !source ||
    !tags ||
    !supportsTagOutput(tags.protocol) ||
    workflow.actions.length !== 1 ||
    step.kind !== 'write' ||
    !step.target.startsWith('collection:') ||
    !usesGeneratedRecordId(step) ||
    step.fields ||
    step.each ||
    step.sample ||
    step.quality ||
    step.time ||
    step.unset?.length ||
    step.record.kind !== 'field' ||
    step.record.step !== 'trigger' ||
    step.record.path !== ''
  )
    return;
  return `${workflowHeader}
module.exports = function(api) {
  const action = ${JSON.stringify(step.id)};
  const pointRefs = ${JSON.stringify(uniqueTagResources(tags))};
  const source = api.sources.use({id: ${JSON.stringify(source.id)}, resources: pointRefs});
  const target = api.uns.use(${JSON.stringify({ collectionId: step.target.slice('collection:'.length), access: 'write' })});
  api.stream.onMessage({id: "trigger", source, resourceRefs: pointRefs}, async context => {
    const record = context.input;
    const id = context.runId || (context.dryRun === true && 'preview');
    if (typeof id !== 'string' || !id) throw new Error('Missing execution ID for record creation');
    if (!record || typeof record !== 'object' || Array.isArray(record)) throw new Error('record must be an object');
    const row = {recordId: 'flow-' + id + '-0-0', record, mode: 'create'};
    await target.write(row);
    return context.dryRun ? {steps: [{id: 'trigger', input: record, output: record}, {id: action, input: row, output: row, stopped: false}], result: row} : row;
  });
};`;
}

function workflowProgram(
  workflow: ProgramWorkflow,
  previewFailure: boolean,
  legacy = false
): Pick<ProgramDocument, 'script' | 'sources'> {
  if (workflowIssues(workflow, false).length) return { script: incompleteWorkflow };
  const { opcua, tags, source } = workflow.trigger;
  if (!previewFailure && !legacy) {
    const script = tagCreateScript(workflow);
    if (script) return { script };
  }
  if (!opcua?.discovery) {
    const script = buildWorkflowScript(workflow, previewFailure, false);
    if (
      (!tags && !opcua && !source?.additionalResources) ||
      new TextEncoder().encode(script).length <= MAX_STREAM_SCRIPT_BYTES
    )
      return { script };
    const compact = buildWorkflowScript(workflow, previewFailure, true);
    if (!opcua || new TextEncoder().encode(compact).length <= MAX_STREAM_SCRIPT_BYTES) return { script: compact };
  }
  // Keep the event scope separate from action grants, even when both use the same Source.
  const sources: NonNullable<ProgramDocument['sources']> = [
    {
      alias: 'points',
      sourceId: source!.id,
      configRevision: source!.configRevision!,
      resources: workflowResourceRefs(workflow).pointRefs,
      acquisition: opcuaAcquisition(opcua),
    },
  ];
  return { script: buildWorkflowScript(workflow, previewFailure, true, undefined, sources), sources };
}

function opcuaAcquisition(opcua: NonNullable<WorkflowTrigger['opcua']>) {
  return {
    method: opcua.method,
    samplingIntervalMs: opcua.samplingIntervalMs,
    ...(opcua.discovery
      ? {
          pointSchema: true,
          discovery: { ...opcua.discovery, autoInclude: true, valueType: 'declared', approved: null },
        }
      : { pointIdentity: true, namespaceUris: opcua.namespaceUris ?? {} }),
  };
}

export function workflowResourceRefs(workflow: ProgramWorkflow, includeTrigger = true) {
  const sourceRefs = new Map<string, Set<string>>();
  const registerSource = (source: WorkflowSource, resource: boolean, refs = [source.resource]) => {
    if (!sourceRefs.has(source.id)) sourceRefs.set(source.id, new Set());
    if (resource) refs.forEach((ref) => sourceRefs.get(source.id)!.add(ref));
  };
  const pointRefs = workflow.trigger.tags
    ? uniqueTagResources(workflow.trigger.tags)
    : workflow.trigger.opcua?.discovery
      ? ['opcua:' + workflow.trigger.opcua.discovery.root]
      : (workflow.trigger.opcua?.nodeIds.map((id) => 'opcua:' + id) ??
        (workflow.trigger.source?.additionalResources ? eventResources(workflow.trigger.source) : undefined));
  if (
    includeTrigger &&
    workflow.trigger.kind === 'source-event' &&
    workflow.trigger.source &&
    !workflow.trigger.collector
  )
    registerSource(workflow.trigger.source, true, pointRefs);
  if (workflow.trigger.ingress) registerSource(workflow.trigger.ingress.source, false);
  workflow.actions.forEach((step) => {
    if (step.kind === 'source' && step.source) registerSource(step.source, step.operation === 'read');
    if (step.kind === 'device-write' && step.source)
      registerSource(step.source, true, step.topic ? [mqttPublishResource] : undefined);
  });
  return { sourceRefs, pointRefs };
}

type CollectorSetup = { base: ProgramDocument; sources: NonNullable<ProgramDocument['sources']> };

// Each script connection has its own grants. Action aliases share only the resources
// used by actions on that Source, even if the collector uses the same Source too.
function collectorBinding(
  setup: Pick<CollectorSetup, 'sources'>,
  alias: string,
  sources: WorkflowSource[],
  resources: string[]
) {
  const source = sources[0];
  const queries = Object.fromEntries(
    sources.flatMap((item) => (item.statement === undefined ? [] : [[item.resource.slice(4), item.statement]]))
  );
  setup.sources.push({
    alias,
    sourceId: source.id,
    configRevision: source.configRevision!,
    ...(resources.length && { resources }),
    ...(Object.keys(queries).length && { acquisition: { queries } }),
  });
  return JSON.stringify(alias);
}

function composeCollector(
  document: ProgramDocument,
  workflow: ProgramWorkflow,
  previewFailure: boolean,
  compact = false
): ProgramDocument | undefined {
  const { collector, source } = workflow.trigger;
  if (!collector || !source) return;
  const base = collectorProgram(document, collector, compact);
  const first = base?.sources?.[0];
  if (!base || !first || first.sourceId !== source.id || String(first.configRevision) !== String(source.configRevision))
    return;
  const setup = { base, sources: [...(base.sources ?? [])] };
  const script = workflowIssues(workflow, false).length
    ? incompleteWorkflow
    : buildWorkflowScript(workflow, previewFailure, true, setup);
  // The original collector may fit by itself but exceed the limit after adding actions.
  if (!compact && new TextEncoder().encode(script).length > MAX_STREAM_SCRIPT_BYTES)
    return composeCollector(document, workflow, previewFailure, true);
  const result: ProgramDocument = {
    ...base,
    script,
    sources: setup.sources,
    extensions: { ...base.extensions, [extensionKey]: workflow },
  };
  delete result.sourceBindings;
  return result;
}

function buildWorkflowScript(
  workflow: ProgramWorkflow,
  previewFailure: boolean,
  compact: boolean,
  collector?: CollectorSetup,
  external?: ProgramDocument['sources']
): string {
  // Without downstream steps the original collector already performs the entire job.
  if (collector && !previewFailure && !workflow.actions.length && !workflow.connections?.length)
    return collector.base.script;
  const [only] = workflow.actions;
  if (
    collector &&
    !previewFailure &&
    workflow.trigger.collector === 'opcua' &&
    collector.sources.length === 1 &&
    workflow.actions.length === 1 &&
    !workflow.connections?.length &&
    only.kind === 'device-write' &&
    only.operation === 'publish' &&
    !only.topic &&
    only.source?.resource.startsWith('mqtt:') &&
    only.payload.kind === 'field' &&
    only.payload.step === 'trigger' &&
    only.payload.path === ''
  ) {
    const resource = only.source.resource;
    collectorBinding(collector, 'action1', [only.source], [resource]);
    return appendCollectorActions(
      collector.base,
      '  const mqtt = api.sources.use("action1");',
      '',
      '    await mqtt.publish(' + JSON.stringify(resource) + ', point);'
    );
  }
  const bindings = collector ?? (external && { sources: external });
  const { sourceRefs, pointRefs } = workflowResourceRefs(workflow, !external);
  // The wire format requires a policy even when the editor leaves a tag table at its default.
  const executable =
    workflow.trigger.tags && !workflow.trigger.tags.pointOutput
      ? workflowWithOutput(workflow, { policy: { mode: 'every' } })
      : workflow;
  // Large point tables stay in the document extensions. At runtime only the actions and resource grants are used.
  const lines = [
    ...(!collector ? [workflowHeader, 'module.exports = function(api) {'] : []),
    `  const workflow = ${workflowJSON(compact ? { actions: workflow.actions } : executable)};`,
    '  const sources = Object.create(null);',
    '  const targets = Object.create(null);',
  ];
  const scriptSteps = workflow.actions.filter((step) => step.kind === 'script');
  if (scriptSteps.length) {
    lines.push('  const scripts = Object.create(null);');
    for (const step of scriptSteps) {
      lines.push(`  scripts[${JSON.stringify(step.id)}] = async function(input) {\n${step.code}\n  };`);
    }
  }
  let actionIndex = 0;
  sourceRefs.forEach((resources, id) => {
    if (bindings) {
      const sources = workflow.actions.flatMap((step) =>
        'source' in step && step.source?.id === id ? [step.source] : []
      );
      const alias = collectorBinding(bindings, 'action' + ++actionIndex, sources, [...resources]);
      lines.push(`  sources[${JSON.stringify(id)}] = api.sources.use(${alias});`);
      return;
    }
    if (compact && pointRefs && id === workflow.trigger.source?.id) {
      // The trigger's unique refs were registered first. A read action may grant more resources
      // on this Source, but those extra grants must never become message subscriptions.
      const extra = [...resources].slice(pointRefs.length);
      lines.push(
        `  const pointRefs = ${JSON.stringify(pointRefs)};`,
        `  sources[${JSON.stringify(id)}] = api.sources.use({id: ${JSON.stringify(id)}, resources: pointRefs${extra.length ? '.concat(' + JSON.stringify(extra) + ')' : ''}});`
      );
      return;
    }
    lines.push(
      `  sources[${JSON.stringify(id)}] = api.sources.use(${JSON.stringify({ id, resources: [...resources] })});`
    );
  });
  if (workflow.connections?.length) {
    lines.push('  const connections = Object.create(null);');
    for (const [index, connection] of workflow.connections.entries()) {
      // 每个引用单独声明资源，不能复用其他步骤合并后的资源范围。
      const resources = connection.mode === 'request' ? [] : [connection.resource];
      const handle = bindings
        ? collectorBinding(bindings, 'connection' + (index + 1), [connection], resources)
        : JSON.stringify({ id: connection.id, resources });
      lines.push(`  connections[${JSON.stringify(connection.alias)}] = api.sources.use(${handle});`);
    }
    lines.push('  Object.freeze(connections);');
  }
  const targets = new Set(workflow.actions.flatMap((step) => (step.kind === 'write' ? [step.target] : [])));
  targets.forEach((ref) => {
    const [kind, ...parts] = ref.split(':');
    const id = parts.join(':');
    lines.push(
      `  targets[${JSON.stringify(ref)}] = api.uns.use(${JSON.stringify({ [`${kind}Id`]: id, access: 'write' })});`
    );
  });
  const trigger = workflow.trigger;
  const eventTopics =
    trigger.kind === 'uns-event'
      ? (trigger.topics ?? []).map((ref, index) => {
          const handle = 'eventTopic' + index;
          lines.push(
            `  const ${handle} = api.uns.use(${JSON.stringify({ topicId: ref.slice(6), space: 'metadata', access: 'read' })});`
          );
          return handle;
        })
      : [];
  const registration = external
    ? 'api.stream.onMessage({id: "trigger", source: api.sources.use("points")}, '
    : trigger.kind === 'uns-event'
      ? `api.stream.onEvent({id:"trigger", topics:[${eventTopics.join(',')}]}, `
      : trigger.kind === 'interval'
        ? `api.stream.onTimer(${JSON.stringify({ id: 'trigger', intervalMs: trigger.intervalMs })}, `
        : trigger.kind === 'source-event'
          ? `api.stream.onMessage({id: "trigger", source: sources[${JSON.stringify(trigger.source!.id)}], resourceRefs: ${compact ? 'pointRefs' : JSON.stringify(pointRefs ?? [trigger.source!.resource])}${trigger.opcua || trigger.tags || trigger.source?.resource === CAMERA_EVENTS ? '' : ', qos: ' + JSON.stringify(trigger.source!.qos ?? 0)}}, `
          : trigger.ingress
            ? `api.stream.onRequest({id:"trigger", source:sources[${JSON.stringify(trigger.ingress.source.id)}], method:${JSON.stringify(trigger.ingress.method)}, path:${JSON.stringify(trigger.ingress.path)}}, `
            : 'api.stream.onRequest({id: "trigger"}, ';
  const handler = handlerRuntime(
    scriptSteps.length > 0,
    workflow.actions.some((step) => step.kind === 'source' && step.operation === 'request' && step.responseBodyOnly),
    workflow.actions.flatMap((step, index) =>
      step.kind === 'write' && usesGeneratedRecordId(step) ? [[step.id, index] as [string, number]] : []
    ),
    workflow.actions.some((step) => step.kind === 'device-write' && !!step.topic),
    workflow.actions.some((step) => step.kind === 'device-write' && step.source?.resource.startsWith('sql-')),
    previewFailure
  );
  if (collector) return appendCollectorActions(collector.base, lines.join('\n'), handler);
  const callback = trigger.ingress
    ? `async function(context) { const result = await (${handler})(Object.assign({}, context, {input: context.request?.body ?? context.input})); return context.dryRun ? result : {status: 200, body: result}; }`
    : handler;
  lines.push(`  ${registration}${callback});`, '};');
  return lines.join('\n');
}

// Keep one authoritative output policy for both the runtime and the visual editor.
function workflowWithOutput(workflow: ProgramWorkflow, pointOutput?: PointOutput): ProgramWorkflow {
  const { trigger } = workflow;
  if (trigger.tags) return { ...workflow, trigger: { ...trigger, tags: { ...trigger.tags, pointOutput } } };
  if (trigger.opcua) return { ...workflow, trigger: { ...trigger, opcua: { ...trigger.opcua, pointOutput } } };
  return workflow;
}

export function withWorkflow(
  document: ProgramDocument,
  workflow: ProgramWorkflow,
  previewFailure = false
): ProgramDocument {
  if (workflow.trigger.collector) {
    const composed = composeCollector(document, workflow, previewFailure);
    if (!composed) throw new Error('Invalid workflow collector');
    return composed;
  }
  const sources = [
    workflow.trigger.kind === 'source-event' ? workflow.trigger.source : undefined,
    workflow.trigger.ingress?.source,
    ...workflow.actions.flatMap((step) => ('source' in step ? [step.source] : [])),
    ...(workflow.connections ?? []),
  ].filter((source): source is WorkflowSource => !!source);
  let sourceBindings = document.sourceBindings;
  const opcua = workflow.trigger.kind === 'source-event' ? workflow.trigger.opcua : undefined;
  const tags = workflow.trigger.kind === 'source-event' ? workflow.trigger.tags : undefined;
  const previousTrigger = readWorkflow(document)?.trigger;
  const previousPointId = (previousTrigger?.opcua || previousTrigger?.tags) && previousTrigger.source?.id;
  if (opcua || tags || previousPointId || sources.some((source) => source.statement !== undefined)) {
    const byId = new Map<string, NonNullable<ProgramDocument['sourceBindings']>[number]>();
    for (const source of sources) {
      const previous = document.sourceBindings?.find((item) => item.sourceId === source.id);
      const binding = byId.get(source.id) ?? {
        ...(previous?.acquisition && !previous.acquisition.queries && source.id !== previousPointId
          ? { acquisition: previous.acquisition }
          : {}),
        sourceId: source.id,
        configRevision: source.configRevision ?? previous?.configRevision ?? 0,
      };
      if (source.statement !== undefined) {
        const queries = (binding.acquisition?.queries ?? {}) as Record<string, string>;
        binding.acquisition = { queries: { ...queries, [source.resource.slice(4)]: source.statement } };
      }
      if (tags && source === workflow.trigger.source) {
        binding.acquisition = compileTagTableAcquisition(tags);
      }
      if (opcua && source === workflow.trigger.source) {
        binding.acquisition = opcuaAcquisition(opcua);
      }
      byId.set(source.id, binding);
    }
    const bindings = [...byId.values()];
    sourceBindings = bindings.some((binding) => binding.acquisition) ? bindings : undefined;
  } else if (sourceBindings?.some((item) => item.acquisition?.queries)) {
    sourceBindings = document.sourceBindings?.some((binding) => binding.acquisition && !binding.acquisition.queries)
      ? document.sourceBindings.map((binding) =>
          binding.acquisition?.queries
            ? { sourceId: binding.sourceId, configRevision: binding.configRevision }
            : binding
        )
      : undefined;
  }
  const extensions: Record<string, unknown> = {
    ...(object(document.extensions) ? document.extensions : {}),
    [extensionKey]: workflowWithOutput(workflow),
  };
  if (tags) extensions.pointOutput = tagPointOutput(tags);
  else if (opcua?.pointOutput) extensions.pointOutput = opcua.pointOutput;
  else if (previousPointId) delete extensions.pointOutput;
  const program = workflowProgram(workflow, previewFailure);
  const result = { ...document, ...program, extensions };
  if (program.sources) delete result.sourceBindings;
  else {
    if (previousTrigger?.opcua && document.sources?.[0]?.alias === 'points') delete result.sources;
    if (sourceBindings || document.sourceBindings) result.sourceBindings = sourceBindings;
  }
  return result;
}
export function readWorkflow(document?: ProgramDocument): ProgramWorkflow | undefined {
  if (!document || !object(document.extensions)) return;
  const value = document.extensions[extensionKey];
  if (!workflowShape(value)) return;
  if (value.trigger.collector) {
    const first = document.sources?.[0];
    const source = value.trigger.source;
    if (
      !first ||
      !source ||
      source.id !== first.sourceId ||
      String(source.configRevision) !== String(first.configRevision) ||
      document.sourceBindings ||
      !pointOutputShape(document.extensions.pointOutput)
    )
      return;
    return value;
  }
  if (!value.trigger.opcua && !value.trigger.tags) return value;
  if (!pointOutputShape(document.extensions.pointOutput)) return;
  return workflowWithOutput(value, readPointOutput(document).pointOutput);
}

// 只读取可视化步骤中明确声明的单行输出。
export function workflowRecordBindings(document: ProgramDocument) {
  const workflow = readWorkflow(document);
  if (!workflow) return [];
  const { actions, trigger } = workflow;
  return actions.flatMap((write, index) => {
    if (
      write.kind !== 'write' ||
      write.each ||
      !write.target.startsWith('collection:') ||
      recordIdIssue(write.recordId)
    )
      return [];
    const recordId = literalValue(write.recordId);
    if (typeof recordId !== 'string' && typeof recordId !== 'number') return [];
    const field =
      write.fields?.find(({ key }) => key === 'value' || key === 'current') ??
      (write.fields?.length === 1 ? write.fields[0] : undefined);
    const value = field?.value ?? (write.fields ? undefined : write.record);
    if (value?.kind !== 'field') return [];
    const read = actions.slice(0, index).find((action) => action.id === value.step);
    const source =
      read?.kind === 'source' && read.operation === 'read'
        ? read.source
        : value.step === trigger.id &&
            trigger.kind === 'source-event' &&
            !trigger.opcua &&
            !trigger.tags &&
            !trigger.collector
          ? trigger.source
          : undefined;
    if (!source?.resource) return [];
    return [
      {
        sourceId: source.id,
        resourceRef: source.resource,
        collectionId: write.target.slice('collection:'.length),
        recordId: String(recordId),
        recordField: write.mode === 'sample' ? undefined : field?.key,
        sampled: write.mode === 'sample' || !!write.sample,
      },
    ];
  });
}

// 步骤定义是可视化流程的源文件；生成脚本只是执行产物，不用于推测编辑模式。
export function executableWorkflowDocument(document: ProgramDocument): ProgramDocument {
  const workflow = readWorkflow(document);
  return workflow ? withWorkflow(document, workflow) : document;
}

export function withoutWorkflow(document: ProgramDocument): ProgramDocument {
  const extensions = { ...(object(document.extensions) ? document.extensions : {}) };
  delete extensions[extensionKey];
  return { ...document, extensions };
}

// 未完成的流程只有占位脚本，移除步骤定义会丢失配置。
export function workflowCodeDraft(document: ProgramDocument) {
  if (document.script === incompleteWorkflow) return;
  const draft = withoutWorkflow(document);
  if (draft.script.startsWith(workflowHeader + '\n')) draft.script = draft.script.slice(workflowHeader.length + 1);
  return draft;
}

export function matchesWorkflow(document: ProgramDocument, workflow: ProgramWorkflow) {
  if (!workflow.trigger.collector) {
    const expected = workflowProgram(workflow, false);
    return (
      (document.script === expected.script ||
        (!!workflow.trigger.tags && document.script === workflowProgram(workflow, false, true).script)) &&
      (!expected.sources || workflowJSON(expected.sources) === workflowJSON(document.sources))
    );
  }
  const expected = composeCollector(document, workflow, false);
  return (
    !!expected &&
    expected.script === document.script &&
    workflowJSON(expected.extensions?.pointOutput) === workflowJSON(document.extensions?.pointOutput) &&
    workflowJSON(expected.extensions?.opcuaPointOptions) === workflowJSON(document.extensions?.opcuaPointOptions) &&
    workflowJSON(expected.sources) === workflowJSON(document.sources)
  );
}

// 只在用户编辑完整脚本时移除步骤定义，避免旧步骤覆盖用户代码。
export function editedProgramDocument(previous: ProgramDocument, next: ProgramDocument): ProgramDocument {
  if (previous.script === next.script) return next;
  const workflow = readWorkflow(next);
  return workflow && !matchesWorkflow(next, workflow) ? withoutWorkflow(next) : next;
}
export function workflowThrough(workflow: ProgramWorkflow, stepId: string): ProgramWorkflow {
  return {
    ...workflow,
    actions: workflow.actions.slice(
      0,
      stepId === 'trigger' ? 0 : workflow.actions.findIndex((s) => s.id === stepId) + 1
    ),
  };
}

export function outputPaths(value: unknown, prefix = '', depth = 0): string[] {
  if (depth > 5 || value === null || typeof value !== 'object') return [];
  return Object.keys(value)
    .filter((key) => !unsafe.has(key) && !key.includes('.'))
    .slice(0, 50)
    .flatMap((key) => {
      const path = prefix ? `${prefix}.${key}` : key;
      return [path, ...outputPaths((value as Record<string, unknown>)[key], path, depth + 1)];
    })
    .slice(0, 200);
}
