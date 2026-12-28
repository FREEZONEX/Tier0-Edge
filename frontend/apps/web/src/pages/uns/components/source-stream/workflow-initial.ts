import type { Source } from '@/apis/core-api/source-stream';
import { initialProgram, sourceInsertionModes } from './program-document.ts';
import { newWorkflow, previousValue, withWorkflow, workflowSource } from './program-workflow.ts';
import { supportsTagOutput } from './point-output.ts';
import { initialTagTableSpec } from './tag-table-acquisition.ts';
import { isOdbcWriter, odbcTargets } from './odbc.ts';
import { influxDestination } from './source-types.ts';

export const isOpcuaClient = (source: Source) => source.protocol === 'opcua' && source.document.role !== 'server';
export const usesResourceCatalog = (source: Source) =>
  source.document.role !== 'server' &&
  (['edge-sql', 'file-read', 'open-protocol', 'modbus-tcp', 'mqtt'].includes(source.protocol) ||
    source.document.sourceType === 'pi-web-api');
export const isWorkflowHTTP = (source: Source) =>
  !source.document.sourceType && ['http-api', 'oauth2'].includes(source.protocol) && source.document.role !== 'server';

export const isTagWorkflowSource = (source: Source) =>
  source.document.role !== 'server' && supportsTagOutput(source.protocol);

export function initialTagWorkflow(source: Source) {
  const workflow = newWorkflow();
  workflow.trigger = {
    ...workflow.trigger,
    kind: 'source-event',
    source: workflowSource(source),
    tags: initialTagTableSpec(source),
  };
  return withWorkflow(initialProgram(), workflow);
}

export function initialOpcuaWorkflow(source: Source) {
  const workflow = newWorkflow();
  workflow.trigger = {
    ...workflow.trigger,
    kind: 'source-event',
    source: workflowSource(source),
    opcua: { nodeIds: [], method: 'subscribe', samplingIntervalMs: source.document.opcua?.samplingIntervalMs ?? 1000 },
  };
  return withWorkflow(initialProgram(), workflow);
}

export function initialCollectionWorkflow(source: Source, target?: string, writeMode: 'create' | 'upsert' = 'upsert') {
  const workflow = newWorkflow();
  if (isOdbcWriter(source.document)) {
    const targets = odbcTargets(source.document.sql);
    const ref = targets.length === 1 ? 'sql-' + targets[0].kind + ':' + targets[0].name : '';
    workflow.actions.push({
      id: 'write-source',
      kind: 'device-write',
      operation: 'write',
      source: workflowSource(source, ref),
      payload: previousValue('trigger'),
    });
    return withWorkflow(initialProgram(), workflow);
  }
  const http = isWorkflowHTTP(source);
  const events =
    !isOpcuaClient(source) &&
    (['mqtt', 'rtsp', 'usb-hid', 'tcp', 'modbus-tcp'].includes(source.protocol) ||
      (source.protocol === 'opcua' &&
        source.document.role === 'server' &&
        source.document.opcua?.serverNodes?.some(
          (node) => node.nodeClass === 'Variable' && node.direction !== 'egress'
        )) ||
      source.resources.some((item) => sourceInsertionModes(source, item.id, item).includes('source-event')));
  const options = source.resources.filter((item) =>
    sourceInsertionModes(source, item.id, item).includes(events ? 'source-event' : 'read')
  );
  const declaredOpcuaNodes =
    source.protocol === 'opcua' && source.document.role === 'server'
      ? (source.document.opcua?.serverNodes ?? []).filter(
          (node) =>
            node.nodeClass === 'Variable' && (events ? node.direction !== 'egress' : node.direction !== 'ingress')
        )
      : [];
  const ref =
    options.find((item) => item.id === target)?.id ??
    (options.length === 1 ? options[0].id : declaredOpcuaNodes.length === 1 ? `opcua:${declaredOpcuaNodes[0].id}` : '');
  const connection = workflowSource(source, ref);
  const influx = influxDestination(source.document);
  if (source.protocol === 'http-api' && source.document.role === 'server') {
    workflow.trigger.ingress = { source: connection, method: 'POST', path: '/ingress' };
  } else if (events) {
    workflow.trigger = { ...workflow.trigger, kind: 'source-event', source: connection };
  } else {
    workflow.trigger.kind = 'interval';
    const influxV2 = influx && 'bucket' in influx;
    workflow.actions.push({
      id: 'read-source',
      kind: 'source',
      source: connection,
      operation: http ? 'request' : 'read',
      method: influxV2 ? 'POST' : 'GET',
      path: influx ? (influxV2 ? '/api/v2/query' : '/query') : '/',
      ...(influx
        ? influxV2
          ? {
              query: [{ key: 'org', value: influx.org }],
              input: {
                kind: 'json',
                value: JSON.stringify({
                  query: `from(bucket: "${influx.bucket}") |> range(start: -1h) |> limit(n: 20)`,
                }),
              } as const,
            }
          : {
              query: [
                { key: 'db', value: influx.database },
                { key: 'q', value: 'SELECT * FROM /.*/ LIMIT 20' },
              ],
            }
        : {}),
      ...(http ? { responseBodyOnly: true } : {}),
      ...(ref === 'openprotocol:results' ? { input: { kind: 'json', value: '{"limit":1}' } as const } : {}),
    });
  }
  if (source.protocol === 'rtsp') {
    // 断流与恢复也通过相机事件上报，默认只将有效帧写表。
    workflow.actions.push({
      id: 'frames-only',
      kind: 'filter',
      left: { kind: 'field', step: 'trigger', path: 'kind' },
      operator: 'eq',
      right: { kind: 'text', value: 'frame' },
    });
  }
  const input = workflow.actions.at(-1)?.id ?? 'trigger';
  const identity = source.protocol === 'rtsp' ? 'frameId' : source.protocol === 'usb-hid' ? 'text' : 'id';
  workflow.actions.push({
    id: 'write-output',
    kind: 'write',
    mode: writeMode,
    target: target && /^(topic|collection):/.test(target) ? target : '',
    recordId: writeMode === 'create' ? { kind: 'text', value: '' } : { kind: 'field', step: input, path: identity },
    record: previousValue(input),
    ...(source.protocol === 'edge-sql' || source.protocol === 'open-protocol' || source.protocol === 'file-read'
      ? {
          each: {
            records: { kind: 'field', step: input, path: 'items' } as const,
            identityPath:
              writeMode === 'create'
                ? ''
                : source.protocol === 'open-protocol'
                  ? 'tighteningId'
                  : source.protocol === 'file-read'
                    ? 'businessKey'
                    : 'id',
          },
        }
      : {}),
  });
  return withWorkflow(initialProgram(), workflow);
}
