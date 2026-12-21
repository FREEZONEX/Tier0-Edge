import { Code, DataConnected, DataStructured, Filter, Lightning, Plug, Save, Send } from '@carbon/icons-react';
import type { useTranslate } from '@/hooks';
import type { AuthoringStep } from './AuthoringSteps';
import { workflowActionTitleKey, type ProgramWorkflow, type WorkflowAction } from './program-workflow';
import { enabledTags } from './tag-table-acquisition';
import type { CollectorKind } from './workflow-collector';

export const workflowIcons = {
  script: <Code />,
  source: <Plug />,
  filter: <Filter />,
  map: <DataStructured />,
  write: <Save />,
  'device-write': <Send />,
};

export function workflowSteps(
  workflow: ProgramWorkflow,
  t: ReturnType<typeof useTranslate>,
  {
    collector,
    subscription,
    protocol,
    targetName,
  }: {
    collector?: { kind: CollectorKind; points: number; automatic: boolean; targets: string[] };
    subscription?: number;
    protocol?: string;
    targetName: (ref: string) => string | undefined;
  }
) {
  const { trigger } = workflow;
  const { tags, opcua } = trigger;
  const subscribed = trigger.kind === 'source-event';
  const triggerSource = trigger.ingress?.source ?? (subscribed ? trigger.source : undefined);
  const pointTrigger =
    tags || collector?.kind === 'tags'
      ? 'Writeback.intent.collect'
      : opcua || collector
        ? 'Acquisition.collection'
        : undefined;
  const pointCount = collector?.automatic
    ? t('Acquisition.ruleMatched')
    : t('Acquisition.selectedPoints', { count: collector?.points ?? 0 });
  const triggerTitle = pointTrigger
    ? t(pointTrigger)
    : trigger.ingress
      ? t('Workflow.httpRequest')
      : subscribed && protocol
        ? t('Workflow.protocolTrigger', { protocol })
        : t(`Workflow.runMode.${trigger.kind}`);
  const actionTitle = (item: WorkflowAction) => t(workflowActionTitleKey(item));
  const resolveStepTitle = (stepId: string) => {
    if (stepId === 'trigger') return triggerTitle;
    const found = workflow.actions.find((item) => item.id === stepId);
    return found ? actionTitle(found) : stepId;
  };
  const points = tags ? enabledTags(tags).map((tag) => tag.tagCode) : (opcua?.nodeIds ?? []);
  const triggerSummary =
    trigger.kind === 'interval'
      ? t('Workflow.everySeconds', { seconds: trigger.intervalMs / 1000 })
      : trigger.kind === 'uns-event'
        ? trigger.topics?.map((ref) => targetName(ref) ?? ref).join(', ')
        : triggerSource?.name;
  const triggerDetail = trigger.ingress
    ? `${trigger.ingress.method} ${trigger.ingress.path}`
    : opcua?.discovery
      ? [
          opcua.discovery.root,
          opcua.discovery.prefix && opcua.discovery.prefix + '*',
          t('Workflow.everySeconds', { seconds: opcua.discovery.intervalMs / 1000 }),
        ]
          .filter(Boolean)
          .join(' · ')
      : triggerSource?.additionalResources?.length
        ? t(triggerSource.resource.startsWith('mqtt:') ? 'Workflow.selectedTopics' : 'Workflow.selectedResources', {
            count: triggerSource.additionalResources.length + 1,
          })
        : subscription !== undefined && triggerSource
          ? triggerSource.resource.slice(5) + ' · ' + t('Workflow.knownMatches', { count: subscription })
          : triggerSource?.resource.replace(/^mqtt:/, '');

  const items: AuthoringStep[] = [
    {
      key: 'trigger',
      group: 'input',
      groupLabel: t('Workflow.trigger'),
      icon: pointTrigger ? <DataConnected /> : <Lightning />,
      title: triggerTitle,
      summary: triggerSummary,
      detail: collector
        ? pointCount
        : points.length > 1
          ? t('Acquisition.selectedPoints', { count: points.length })
          : (points[0] ?? triggerDetail),
    },
  ];
  if (collector) {
    items.push({
      key: 'mapping',
      group: 'output',
      groupLabel: t('SourceStream.output'),
      icon: <Save />,
      title: t('Acquisition.destination'),
      summary: collector.automatic
        ? pointCount
        : t('Acquisition.planCounts', { tables: collector.targets.length, points: collector.points }),
      detail: collector.targets.join(' · '),
    });
  }
  workflow.actions.forEach((item) => {
    const group =
      item.kind === 'source' ? 'input' : item.kind === 'write' || item.kind === 'device-write' ? 'output' : 'transform';
    const source = item.kind === 'source' || item.kind === 'device-write' ? item.source : undefined;
    const writeCollectionName = item.kind === 'write' ? (targetName(item.target) ?? item.target) : undefined;
    const scriptSourceLabel =
      item.kind === 'script' && item.input.kind === 'field'
        ? `← ${resolveStepTitle(item.input.step)}${item.input.path ? `.${item.input.path}` : ''}`
        : undefined;
    const cardSummary =
      source?.name ||
      (item.kind === 'write' && writeCollectionName
        ? [writeCollectionName, t(`Output.mode.${item.mode || 'replace'}`)].join(' · ')
        : undefined) ||
      scriptSourceLabel;
    const cardDetail =
      item.kind === 'source' && item.operation === 'request'
        ? `${item.method} ${item.path || '/'}`
        : item.kind === 'script'
          ? item.code
              .split('\n')
              .map((line) => line.trim())
              .find(Boolean)
          : item.kind === 'map'
            ? item.fields
                .map((row) => row.key)
                .filter(Boolean)
                .join(', ')
            : item.kind === 'filter'
              ? t(`Workflow.operator.${item.operator}`)
              : item.kind === 'device-write' && item.topic
                ? `← ${resolveStepTitle(item.topic.step)}${item.topic.path ? '.' + item.topic.path : ''}`
                : source?.resource.replace(/^mqtt:/, '');
    items.push({
      key: 'action/' + item.id,
      group,
      groupLabel: t(`SourceStream.${group}`),
      icon: workflowIcons[item.kind],
      title: actionTitle(item),
      summary: cardSummary,
      detail: cardDetail,
    });
  });

  return { items, resolveStepTitle, pointCount, triggerSource };
}
