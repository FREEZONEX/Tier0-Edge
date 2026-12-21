import type { ProgramDocument } from '@/apis/core-api/source-stream';
import { isEqual } from 'lodash-es';
import { savedWriteback, writebackProgram } from './writeback-program.ts';
import { savedAcquisition, type AcquisitionForm } from './opcua-collection.ts';
import { collectionWorkflow, type WorkflowTrigger } from './program-workflow.ts';
import { activeMappingGroups } from './opcua-table-groups.ts';
import { supportsTagOutput } from './point-output.ts';
import { enabledTags, formatTagAddress, savedTagTable, type TagTableSpec } from './tag-table-acquisition.ts';
import { collectorAcquisition, collectorTags } from './workflow-collector.ts';
import { documentedWorkflow } from './stream-readme.ts';

// 快捷向导只在预览中投影成步骤。不要据此切换编辑器、重写文档或保存新的 Workflow。
export function programPreview(document: ProgramDocument) {
  const workflow = documentedWorkflow(document);
  if (workflow) {
    const { trigger } = workflow;
    const form = trigger.collector === 'opcua' ? collectorAcquisition(document) : undefined;
    const tags = trigger.collector === 'tags' ? collectorTags(document) : trigger.tags;
    return { kind: 'workflow' as const, workflow, points: workflowPoints(trigger, form, tags) };
  }
  const binding = document.sources?.[0];
  if (!binding) return;
  try {
    const form = savedAcquisition(document);
    const tags = !form ? savedTagTable(document) : undefined;
    if (form || tags) {
      const flow = collectionWorkflow(binding, form ? 'opcua' : 'tags', binding.sourceId);
      return { kind: 'collection' as const, workflow: flow, points: workflowPoints(flow.trigger, form, tags) };
    }
    const writeback = savedWriteback(document);
    if (writeback) {
      const compiled = writebackProgram(document, writeback);
      if (compiled.script === document.script && isEqual(compiled.sources, document.sources))
        return { kind: 'writeback' as const, writeback };
    }
  } catch {
    // Older or edited templates may no longer compile. Show their original script.
    return;
  }
}

export type ProgramPreview = NonNullable<ReturnType<typeof programPreview>>;

function workflowPoints(trigger: WorkflowTrigger, form?: AcquisitionForm, tags?: TagTableSpec) {
  const rows = tags && enabledTags(tags);
  const targets = new Map<string, number>();
  const add = (id: string | undefined, count: number) => {
    if (id) targets.set(id, (targets.get(id) ?? 0) + count);
  };
  if (form?.mapping) {
    for (const group of activeMappingGroups(form)) add(form.mapping.targets[group.key], group.points.length);
  } else if (form) add(form.target, form.points.length);
  else if (trigger.collector === 'tags') {
    for (const tag of rows ?? []) add(tag.targetCollectionId || tags?.targetCollectionId, 1);
  }
  const { opcua } = trigger;
  const source = trigger.kind === 'source-event' ? trigger.source : undefined;
  const refs =
    form?.points.map((point) => point.ref) ??
    rows?.map((tag) => [tag.tagCode, tags && formatTagAddress(tags.protocol, tag)].filter(Boolean).join(' · ')) ??
    opcua?.nodeIds ??
    (source?.resource ? [source.resource, ...(source.additionalResources ?? [])] : []);
  return {
    targets,
    refs,
    form,
    tags,
    influx: form?.influx?.name,
    automatic: form?.mode === 'rule' && form.policy === 'auto',
    method: form
      ? (form.method ?? (form.mode === 'rule' ? 'poll' : 'subscribe'))
      : tags?.protocol === 'ads'
        ? (tags.adsMethod ?? 'poll')
        : opcua?.method,
    interval: form?.samplingMs ?? opcua?.samplingIntervalMs ?? tags?.pollIntervalMs,
    supportsOutput: !!form || !!opcua || !!(tags && supportsTagOutput(tags.protocol)),
    output: form?.pointOutput ?? opcua?.pointOutput ?? tags?.pointOutput,
    discovery:
      form?.mode === 'rule'
        ? {
            path: form.rootPath?.map((item) => item.name).join(' / ') || form.root,
            policy: form.policy,
            prefix: form.prefix,
            type: form.type,
            seconds: form.scanSeconds,
            recursive: form.recursive,
          }
        : opcua?.discovery && {
            path: opcua.discovery.root,
            prefix: opcua.discovery.prefix,
            seconds: opcua.discovery.intervalMs / 1000,
            recursive: opcua.discovery.recursive,
          },
  };
}
