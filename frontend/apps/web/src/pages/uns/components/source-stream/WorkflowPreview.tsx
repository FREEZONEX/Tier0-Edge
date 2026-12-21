import { useState, type ReactNode } from 'react';
import type { ProgramManifest } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import AuthoringSteps from './AuthoringSteps';
import { PointOutputSummary } from './PointOutputEditor';
import ResourceRefs from './ResourceRefs';
import { scalarNames } from './opcua-collection';
import { usesGeneratedRecordId, type WorkflowValue } from './program-workflow';
import type { ProgramPreview } from './program-preview';
import { workflowSteps } from './workflow-steps';
import styles from './stream-readme.module.scss';

type Target = ProgramManifest['topics'][number];

// A version is a snapshot. Only the current stream can supply live navigation and display names.
export default function WorkflowPreview({
  preview,
  timeoutMs,
  sourceName,
  showSource,
  showTarget,
  targetName,
}: {
  preview: Exclude<ProgramPreview, { kind: 'writeback' }>;
  timeoutMs: number;
  sourceName: (id: string) => string;
  showSource: (id: string, label: string) => ReactNode;
  showTarget: (target: Target) => ReactNode;
  targetName: (target: Target) => string | undefined;
}) {
  const t = useTranslate();
  const [selected, setSelected] = useState(0);
  const { workflow, points } = preview;
  const { trigger } = workflow;
  const target = (ref: string) =>
    ref.startsWith('collection:')
      ? { collectionId: ref.slice('collection:'.length) }
      : { topicId: ref.replace(/^topic:/, '') };
  const collector = trigger.collector && {
    kind: trigger.collector,
    automatic: points.automatic,
    points: points.refs.length,
    targets: points.influx
      ? [points.influx]
      : [...points.targets.keys()].map((id) => targetName({ collectionId: id }) ?? id),
  };
  const { items, resolveStepTitle, triggerSource } = workflowSteps(workflow, t, {
    collector,
    targetName: (ref) => targetName(target(ref)),
  });
  if (preview.kind === 'collection' && trigger.source) items[0].summary = sourceName(trigger.source.id);
  const current = Math.min(selected, items.length - 1);
  const step = items[current];
  const action = workflow.actions[current - (collector ? 2 : 1)];
  const source =
    current === 0
      ? triggerSource
      : action?.kind === 'source' || action?.kind === 'device-write'
        ? action.source
        : undefined;
  const row = (label: string, value: ReactNode) => (
    <div className={styles.property}>
      <span>{label}</span>
      <div>{value}</div>
    </div>
  );
  const binding = (value: WorkflowValue) =>
    value.kind === 'field' ? (
      [resolveStepTitle(value.step), value.path || t('Workflow.entireOutput')].join(' / ')
    ) : (
      <code>{value.value}</code>
    );

  return (
    <AuthoringSteps items={items} current={current} onChange={setSelected}>
      <div className={styles.properties}>
        {source &&
          row(
            t('SourceStream.source'),
            showSource(source.id, current === 0 ? items[0].summary || source.name : source.name)
          )}
        {current === 0 && (
          <>
            {row(
              t('Workflow.runMode'),
              points.method
                ? t('Acquisition.' + points.method)
                : trigger.ingress
                  ? step.detail
                  : trigger.kind === 'interval'
                    ? step.summary
                    : t('Workflow.runMode.' + trigger.kind)
            )}
            {points.interval != null &&
              row(
                t(points.method === 'subscribe' ? 'Acquisition.sampling' : 'Acquisition.pollInterval'),
                points.interval + ' ms'
              )}
            {points.discovery &&
              row(
                t('Acquisition.scheduled'),
                <>
                  <div>
                    {t(
                      points.discovery.recursive ? 'Acquisition.recursiveScope' : 'Acquisition.discoveryScope',
                      points.discovery
                    )}
                  </div>
                  {points.discovery.policy && (
                    <div>{t(points.automatic ? 'Acquisition.autoAdd' : 'Acquisition.onlyApproved')}</div>
                  )}
                  {points.discovery.prefix && (
                    <div>
                      {t('Acquisition.prefix')} {points.discovery.prefix}
                    </div>
                  )}
                  {points.discovery.type && (
                    <div>{scalarNames[points.discovery.type] ?? t('Acquisition.type.' + points.discovery.type)}</div>
                  )}
                </>
              )}
            {trigger.kind === 'uns-event' && row(t('SourceStream.topics'), step.summary)}
            {source?.qos != null && row(t('SourceStream.qos'), source.qos)}
            {points.refs.length > 0 && (
              <div className={styles.line}>
                <ResourceRefs label={t('SourceStream.nativeResources')} refs={points.refs} />
              </div>
            )}
            {(points.supportsOutput || points.output) &&
              row(
                t('PointOutput.title'),
                <PointOutputSummary output={points.output} count={points.refs.length} automatic={points.automatic} />
              )}
            {!!timeoutMs && row(t('StreamReadme.timeout'), t('StreamReadme.seconds', { seconds: timeoutMs / 1000 }))}
          </>
        )}
        {step.key === 'mapping' && (
          <>
            {points.influx && row(t('Acquisition.destination'), points.influx)}
            {[...points.targets].map(([id, count]) => (
              <div key={id} className={styles.line}>
                <span>{showTarget({ collectionId: id })}</span>
                <div>
                  {points.automatic ? t('Acquisition.ruleMatched') : t('Acquisition.selectedPoints', { count })}
                </div>
              </div>
            ))}
          </>
        )}
        {action?.kind === 'script' && (
          <>
            {row(t('Workflow.scriptInput'), binding(action.input))}
            {workflow.connections?.map((connection) => (
              <div key={connection.alias}>{row(connection.alias, showSource(connection.id, connection.name))}</div>
            ))}
            {row(t('SourceStream.code'), <pre>{action.code}</pre>)}
          </>
        )}
        {action?.kind === 'device-write' && (
          <>
            {action.operation === 'publish'
              ? row(t('Workflow.mqttPublishTopic'), action.topic ? binding(action.topic) : step.detail)
              : row(t('Workflow.deviceWriteTarget'), source?.resource)}
            {row(
              t(action.operation === 'publish' ? 'Workflow.mqttPayload' : 'Workflow.deviceWritePayload'),
              binding(action.payload)
            )}
          </>
        )}
        {action?.kind === 'source' && (
          <>
            {row(
              t(action.operation === 'request' ? 'Workflow.requestPath' : 'SourceStream.nativeResource'),
              source?.statement || step.detail
            )}
            {action.query?.length
              ? row(t('Ingest.query'), action.query.map(({ key, value }) => key + '=' + value).join('&'))
              : null}
            {action.input &&
              row(
                t(action.operation === 'request' ? 'Workflow.requestBody' : 'Workflow.readOptions'),
                binding(action.input)
              )}
          </>
        )}
        {action?.kind === 'filter' && (
          <>
            {row(t('Workflow.leftValue'), binding(action.left))}
            {row(t('Workflow.condition'), step.detail)}
            {action.operator !== 'exists' && row(t('Workflow.rightValue'), binding(action.right))}
          </>
        )}
        {(action?.kind === 'map' || action?.kind === 'write') &&
          action.fields?.map((field, i) => <div key={i}>{row(field.key, binding(field.value))}</div>)}
        {action?.kind === 'write' && (
          <>
            {row(t('Acquisition.destination'), showTarget(target(action.target)))}
            {row(t('Output.writeMode'), t('Output.mode.' + (action.mode ?? 'replace')))}
            {action.each ? (
              row(t('Workflow.record'), binding(action.each.records))
            ) : (
              <>
                {!usesGeneratedRecordId(action) && row(t('Output.recordIdentity'), binding(action.recordId))}
                {!action.fields &&
                  row(t(action.mode === 'sample' ? 'Workflow.sample' : 'Workflow.record'), binding(action.record))}
              </>
            )}
            {action.sample && row(t('Workflow.sample'), binding(action.sample))}
            {action.time && row(t('Workflow.time'), binding(action.time))}
            {action.quality && row(t('Workflow.quality'), binding(action.quality))}
          </>
        )}
      </div>
    </AuthoringSteps>
  );
}
