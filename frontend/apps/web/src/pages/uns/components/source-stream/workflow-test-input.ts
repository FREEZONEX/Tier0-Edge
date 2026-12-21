import type { NativeResource, ProgramDocument } from '@/apis/core-api/source-stream';
import { topicMatcher } from './workflow-topics.ts';
import { eventResources, mqttPublishTopicIssue } from './program-workflow.ts';
import { opcuaRecordId } from '../metadata/connections/flow-tag-values.ts';
import { collectorAcquisition, collectorTags } from './workflow-collector.ts';
import type { WorkflowTrigger } from './program-workflow.ts';

// A Source can discover multiple filters in one scan. Only use data from the chosen subscription.
export function mqttTriggerSample(resource: string, items: NativeResource[]) {
  const matches = topicMatcher(resource.slice('mqtt:'.length));
  for (const item of items) {
    const raw = item.metadata?.samplePayload;
    if (!item.id.startsWith('mqtt:') || !item.metadata?.observed || typeof raw !== 'string') continue;
    const topic = item.id.slice('mqtt:'.length);
    if (!matches(topic)) continue;
    // Discovery limits the payload to 4096 bytes. Do not feed a partial message into a test.
    if (new TextEncoder().encode(raw).length >= 4096) continue;
    try {
      return { topic, input: JSON.stringify(JSON.parse(raw), null, 2) };
    } catch {
      return { topic, input: JSON.stringify(raw) };
    }
  }
}

// A wildcard subscription is not itself a valid event identity.
export function sampleResource(trigger: WorkflowTrigger, chosen?: string) {
  if (trigger.kind !== 'source-event' || !trigger.source || trigger.tags || trigger.collector) return;
  if (trigger.opcua) return trigger.opcua.discovery ? 'opcua:' + trigger.opcua.discovery.root : undefined;
  const refs = eventResources(trigger.source);
  const ref = chosen ?? refs[0];
  if (!ref?.startsWith('mqtt:')) return refs.includes(ref) ? ref : undefined;
  const topic = ref.slice(5);
  if (mqttPublishTopicIssue(topic)) return;
  return refs.some((item) => item === ref || (/[+#]/.test(item) && topicMatcher(item.slice(5))(topic)))
    ? ref
    : undefined;
}

// The sample picker expects a regular trigger. Never copy its projected points back into the Workflow.
export function sampleTrigger(document: ProgramDocument, trigger: WorkflowTrigger): WorkflowTrigger {
  if (trigger.collector === 'tags') return { ...trigger, collector: undefined, tags: collectorTags(document) };
  if (trigger.collector !== 'opcua') return trigger;
  const form = collectorAcquisition(document);
  if (form?.mode !== 'manual') return trigger;
  return {
    ...trigger,
    collector: undefined,
    opcua: {
      nodeIds: form.points.map((point) => point.ref.slice('opcua:'.length)),
      namespaceUris: document.sources?.[0]?.acquisition?.namespaceUris as Record<string, string>,
      method: form.method ?? 'subscribe',
      samplingIntervalMs: form.samplingMs,
    },
  };
}

// The runtime adds the alias to the lookup key only when a Source has multiple bindings.
export function collectorSourceSamples(document: ProgramDocument, samples: Record<string, Record<string, unknown>>) {
  const result: typeof samples = {};
  for (const [id, sample] of Object.entries(samples)) {
    const bindings = document.sources?.filter((binding) => binding.sourceId === id) ?? [];
    if (bindings.length < 2) result[id] = sample;
    else {
      for (const { alias, resources } of bindings) {
        if (!alias.startsWith('action') && !alias.startsWith('connection')) continue;
        result[id + ':' + alias] = Object.fromEntries(
          Object.entries(sample).filter(([key]) => key === 'request' || resources?.includes(key))
        );
      }
    }
  }
  return result;
}

// A single read lacks the identity and timestamp normally supplied by the watch.
// Preserve an explicit event and fill only the missing fields for write previews.
export async function collectorTestInput(
  document: ProgramDocument,
  trigger: WorkflowTrigger,
  input: unknown,
  node?: string
) {
  if (!trigger.collector) return input;
  if (!input || typeof input !== 'object' || Array.isArray(input)) return;
  const point = input as Record<string, unknown>;
  const good =
    point.good ?? (point.quality ? point.quality === 'good' : String(point.statusCode ?? 'Good').startsWith('Good'));
  const data = {
    ...point,
    good,
    statusCode: point.statusCode ?? (good ? 'Good' : 'Bad'),
    quality: point.quality ?? (good ? 'good' : 'bad'),
    sampleTime: point.sampleTime ?? (typeof point.sourceTimestamp === 'number' ? point.sourceTimestamp : Date.now()),
  };
  if (trigger.collector === 'tags') return data;
  const form = collectorAcquisition(document);
  const nodeId = typeof point.nodeId === 'string' ? point.nodeId : node;
  if (!nodeId || !form) return;
  const selected = form.points.find((p) => p.ref === 'opcua:' + nodeId);
  const namespaceUri = point.namespaceUri ?? (selected && JSON.parse(selected.key)[0]);
  const key = JSON.stringify([namespaceUri, nodeId.replace(/^ns=\d+;/, '')]);
  const recordId = point.recordId ?? (await opcuaRecordId(Number(form.sourceId), key));
  if (!recordId || !namespaceUri) return;
  const type = selected?.type && selected.type !== 'unresolved' ? selected.type : typeof point.value;
  const scalar = ['integer', 'number', 'boolean', 'string'].includes(type);
  const typed = form.storage === 'recordTable';
  if (typed && !point.sampleSchema && !scalar) return;
  return {
    ...data,
    ...(point.name == null && selected?.name && { name: selected.name }),
    recordId,
    nodeId,
    namespaceUri,
    ...(typed && {
      sampleSchema: point.sampleSchema ?? { type: 'object', properties: { value: { type } } },
      sample: point.sample ?? (good ? { value: point.value } : {}),
    }),
  };
}
