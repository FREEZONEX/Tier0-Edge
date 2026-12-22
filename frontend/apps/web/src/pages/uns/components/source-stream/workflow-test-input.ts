import type { NativeResource, ProgramDocument, StreamTestResult } from '@/apis/core-api/source-stream';
import { topicMatcher } from './workflow-topics.ts';
import { eventResources, mqttPublishTopicIssue, workflowJSON, workflowThrough } from './program-workflow.ts';
import { opcuaRecordId } from '../metadata/connections/flow-tag-values.ts';
import { collectorAcquisition, collectorTags } from './workflow-collector.ts';
import type { ProgramWorkflow, WorkflowTrace, WorkflowTrigger } from './program-workflow.ts';
import type { TagTableSpec } from './tag-table-acquisition.ts';
import { workflowFailureMessage, type StepTestFailure } from './workflow-diagnostics.ts';

export function tagSamplePlaceholder(spec: TagTableSpec) {
  const tag = spec.tags.find((row) => row.enabled);
  const value = tag?.dataType === 'boolean' ? false : tag?.dataType === 'string' ? '0' : 0;
  return JSON.stringify({ recordId: tag?.tagCode, value }, null, 2);
}

// The workflow receives the decoded engineering value. ADS 64-bit integers arrive as strings.
export function adsSampleMismatch(spec: TagTableSpec, sample: unknown) {
  if (
    spec.protocol !== 'ads' ||
    !sample ||
    typeof sample !== 'object' ||
    !('recordId' in sample) ||
    !('value' in sample)
  )
    return;
  const tag = spec.tags.find((row) => row.enabled && row.tagCode === sample.recordId);
  if (!tag) return;
  const { value } = sample;
  if (value === null && 'quality' in sample && sample.quality === 'bad') return;
  const valid =
    tag.dataType === 'integer'
      ? Number.isSafeInteger(value)
      : tag.dataType === 'number'
        ? Number.isFinite(value)
        : typeof value === tag.dataType;
  if (!valid) return tag;
}

export type WorkflowTestOutput = {
  traces: WorkflowTrace[];
  failure?: StepTestFailure;
  targets?: StreamTestResult['targets'];
};

export type WorkflowTestRun = WorkflowTestOutput & {
  workflow: ProgramWorkflow;
  input: string;
  resource?: string;
};

export function workflowTestOutput(
  workflow: ProgramWorkflow,
  result: StreamTestResult,
  t: Parameters<typeof workflowFailureMessage>[2]
): WorkflowTestOutput {
  const data = result.result.data as
    { steps?: WorkflowTrace[]; failure?: { step: string; message: string } } | undefined;
  const failure = data?.failure;
  const blocked = result.targets?.some((target) => target.preview?.status === 'error');
  const writes = new Set(workflow.actions.filter((step) => step.kind === 'write').map((step) => step.id));
  if (workflow.trigger.collector) writes.add('trigger');
  return {
    traces: (data?.steps ?? []).map((step) => (blocked && writes.has(step.id) ? { ...step, failed: true } : step)),
    targets: result.targets,
    failure: failure && {
      stepId: failure.step,
      message: workflowFailureMessage(
        workflow.actions.find((step) => step.id === failure.step),
        failure.message,
        t
      ),
    },
  };
}

// Keep unchanged upstream fields available while editing the next step.
export function matchingTestOutput(
  run: WorkflowTestRun | undefined,
  workflow: ProgramWorkflow | undefined,
  input: string,
  resource?: string
): WorkflowTestOutput {
  if (!run || !workflow || run.input !== input || run.resource !== resource) return { traces: [] };
  if (run.workflow === workflow) return run;
  if (workflowJSON(workflowThrough(run.workflow, 'trigger')) !== workflowJSON(workflowThrough(workflow, 'trigger')))
    return { traces: [] };
  const valid = new Set(['trigger']);
  for (const [index, action] of run.workflow.actions.entries()) {
    if (workflowJSON(action) !== workflowJSON(workflow.actions[index])) break;
    valid.add(action.id);
  }
  if (valid.size === workflow.actions.length + 1 && workflow.actions.length === run.workflow.actions.length) return run;
  return { traces: run.traces.filter((trace) => valid.has(trace.id)) };
}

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
