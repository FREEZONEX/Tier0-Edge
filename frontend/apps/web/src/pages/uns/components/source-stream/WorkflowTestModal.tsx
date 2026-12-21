import TagPreview from './TagPreview';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Alert, Collapse, Input, Segmented, Space, Tabs, Typography } from 'antd';
import type { ProgramDocument, StreamTestResult } from '@/apis/core-api/source-stream';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { sourceRequestErrorMessage } from './configuration-error';
import {
  withWorkflow,
  workflowActionTitleKey,
  workflowTagSampleRef,
  type ProgramWorkflow,
  type WorkflowTrace,
} from './program-workflow';
import WorkflowEventSample from './WorkflowEventSample';
import { collectorTestInput, sampleTrigger, sampleResource } from './workflow-test-input';
import { pointNodeId } from './opcua-points';
import { readOpcuaSample, readableRef } from './workflow-opcua-sample';
import WorkflowDataView from './WorkflowDataView';
import WorkflowWritePreview from './WorkflowWritePreview';
import { workflowTestCalls } from './workflow-connections';
import { workflowFailureMessage } from './workflow-diagnostics';
import styles from './workflow.module.scss';

type TraceResult = { steps: WorkflowTrace[]; failure?: { step: string; message: string } };

export default function WorkflowTestModal({
  document,
  workflow,
  onClose,
  onAdvanced,
  initialInput,
}: {
  document: ProgramDocument;
  workflow: ProgramWorkflow;
  onClose: () => void;
  onAdvanced: () => void;
  initialInput?: string;
}) {
  const t = useTranslate();
  const { api, readOnly } = useSourceStreamScope();
  const canFetch = !readOnly && hasPermission(ButtonPermission['uns.streamExecute']);
  const trigger = useMemo(() => sampleTrigger(document, workflow.trigger), [document, workflow.trigger]);
  const collector = workflow.trigger.collector;
  const points = trigger.opcua?.discovery ? undefined : trigger.opcua?.nodeIds;
  const canTrigger =
    !!points?.length || trigger.kind === 'interval' || (trigger.kind === 'request' && !trigger.ingress);
  const [mode, setMode] = useState<'trigger' | 'json'>(canTrigger ? 'trigger' : 'json');
  const [input, setInput] = useState(initialInput ?? '');
  const [resource, setResource] = useState<string>();
  const eventRef = sampleResource(trigger, resource);
  const [result, setResult] = useState<StreamTestResult>();
  const [error, setError] = useState('');
  const [running, setRunning] = useState(false);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  function clear() {
    setResult(undefined);
    setError('');
  }
  let data: unknown;
  try {
    data = JSON.parse(input);
  } catch {
    /* Keep incomplete JSON editable. */
  }
  const node =
    data && typeof data === 'object' && 'nodeId' in data && typeof data.nodeId === 'string' ? data.nodeId : undefined;
  const matched = node && points?.find((id) => pointNodeId(id) === pointNodeId(node));
  const invalidJson = mode === 'json' && data === undefined;
  const tagRef = trigger.tags && workflowTagSampleRef(trigger.tags, data);
  const invalidPoint = mode === 'json' && (trigger.tags ? !tagRef : !!points && !matched);
  const invalidTopic = trigger.kind === 'source-event' && !collector && !trigger.tags && !points && !eventRef;
  const calls = workflowTestCalls(workflow);
  const liveRead =
    mode === 'trigger' &&
    canFetch &&
    calls.length > 0 &&
    calls.every((call) => call.safeFetch) &&
    !workflow.connections?.length &&
    !workflow.actions.some((step) => step.kind === 'device-write' || step.kind === 'write');
  const run = async () => {
    clear();
    setRunning(true);
    try {
      let record = data;
      let ref = tagRef ?? (matched ? 'opcua:' + matched : eventRef);
      if (mode === 'trigger') {
        if (points?.length && trigger.source) {
          const source = trigger.source;
          const id = points[0];
          const catalog = await api.resourceCatalog(Number(source.id), source.configRevision!).catch(() => undefined);
          if (!mounted.current) return;
          record = await readOpcuaSample(
            api,
            trigger,
            id,
            readableRef(catalog, id),
            canFetch,
            collector === 'opcua' && hasPermission(ButtonPermission['uns.sources'])
          );
          ref = 'opcua:' + id;
          if (!record) {
            if (mounted.current) setError(t('SourceStream.sourceReadFailed'));
            return;
          }
        } else {
          record = trigger.kind === 'interval' ? { timestamp: Date.now() } : {};
        }
      }
      if (collector) {
        if (collector === 'opcua' && !points) ref = document.sources?.[0]?.resources?.[0];
        record = await collectorTestInput(document, workflow.trigger, record);
        if (!record) {
          setError(t('Workflow.opcuaSampleNode'));
          return;
        }
      }
      if (!mounted.current) return;
      const trace = await api.test(
        withWorkflow(document, workflow, true),
        {
          data: record,
          ...(trigger.kind === 'source-event' && { event: { resourceRef: ref } }),
          previewWrites: !!collector || workflow.actions.some((step) => step.kind === 'write'),
        },
        0,
        liveRead ? 'fetch' : 'input',
        collector ? 'collect' : trigger.id
      );
      if (!mounted.current) return;
      setResult(trace);
      const failure = (trace.result.data as TraceResult | undefined)?.failure;
      if (failure) {
        const action = workflow.actions.find((step) => step.id === failure.step);
        setError(
          [action && t(workflowActionTitleKey(action)), workflowFailureMessage(action, failure.message, t)]
            .filter(Boolean)
            .join(' · ')
        );
      }
      if (mode === 'trigger') setInput(JSON.stringify(record, null, 2));
    } catch (err) {
      if (mounted.current) setError(sourceRequestErrorMessage(err, t, 'SourceStream.testFailed'));
    } finally {
      if (mounted.current) setRunning(false);
    }
  };
  const steps = (result?.result.data as TraceResult | undefined)?.steps ?? [];
  return (
    <ProModal
      open
      size="sm"
      className={styles['test-modal']}
      title={t('Workflow.testFlow')}
      onCancel={onClose}
      footer={
        <Space>
          {calls.length > 0 && (
            <ComButton type="text" disabled={running} onClick={onAdvanced}>
              {t('Workflow.advancedValue')}
            </ComButton>
          )}
          <ComButton
            type="primary"
            disabled={invalidJson || invalidPoint || !!invalidTopic}
            loading={running}
            onClick={run}
          >
            {t('Workflow.testFlow')}
          </ComButton>
        </Space>
      }
    >
      <div className={styles['form-stack']}>
        <Segmented
          disabled={running}
          value={mode}
          onChange={(value) => {
            setMode(value as typeof mode);
            clear();
          }}
          options={[
            { value: 'trigger', label: t('Workflow.directTrigger'), disabled: !canTrigger },
            { value: 'json', label: t('Workflow.inputJson') },
          ]}
        />
        {mode === 'json' && (
          <>
            {trigger.tags && (
              <TagPreview
                data={data}
                spec={trigger.tags}
                onSample={(text) => {
                  setInput(text);
                  clear();
                }}
              />
            )}
            {!canTrigger && !trigger.tags && (
              <Typography.Text type="secondary">
                {t(trigger.tags ? 'Workflow.tagSample' : 'Workflow.eventSampleHint')}
              </Typography.Text>
            )}
            <WorkflowEventSample
              trigger={trigger}
              resource={resource}
              disabled={running}
              onChange={(next) => {
                setResource(next);
                clear();
              }}
            />
            <Input.TextArea
              aria-label={t('Workflow.inputJson')}
              autoSize={{ minRows: 4, maxRows: 10 }}
              value={input}
              disabled={running}
              placeholder={
                trigger.tags
                  ? JSON.stringify(
                      { recordId: trigger.tags.tags.find((tag) => tag.enabled)?.tagCode, value: 0 },
                      null,
                      2
                    )
                  : points
                    ? JSON.stringify({ nodeId: points[0], value: 0 }, null, 2)
                    : '{}'
              }
              onChange={(e) => {
                setInput(e.target.value);
                clear();
              }}
            />
            {input && invalidJson && <Alert type="error" message={t('SourceStream.invalidJson')} />}
            {!invalidJson && invalidPoint && (
              <Alert type="error" message={t(trigger.tags ? 'Workflow.tagSample' : 'Workflow.opcuaSampleNode')} />
            )}
          </>
        )}
        <Typography.Text type="secondary">{t('Workflow.flowPreviewHint')}</Typography.Text>
        {error && <Alert type="error" showIcon message={error} />}
        {!!steps.length && (
          <Collapse
            size="small"
            defaultActiveKey={[steps.at(-1)!.id]}
            items={steps.map((step, index) => {
              const action = workflow.actions.find((item) => item.id === step.id);
              const publish = action?.kind === 'device-write' && action.operation === 'publish';
              const output =
                publish && !action.topic
                  ? { topic: action.source?.resource.replace(/^mqtt:/, ''), payload: step.input }
                  : publish
                    ? step.input
                    : step.output;
              return {
                key: step.id,
                label: index + 1 + ' · ' + t(action ? workflowActionTitleKey(action) : 'Workflow.inputData'),
                children: (
                  <>
                    {step.stopped && <Alert type="info" message={t('Workflow.filtered')} />}
                    {action ? (
                      <Tabs
                        defaultActiveKey="out"
                        items={[
                          { key: 'in', label: t('Workflow.dataIn'), children: <WorkflowDataView value={step.input} /> },
                          {
                            key: 'out',
                            label: t(publish ? 'Workflow.previewPublish' : 'Workflow.dataOut'),
                            children: <WorkflowDataView value={output} />,
                          },
                        ]}
                      />
                    ) : (
                      <WorkflowDataView value={output} />
                    )}
                  </>
                ),
              };
            })}
          />
        )}
        {!!result?.targets?.length && <WorkflowWritePreview targets={result.targets} collectionNames={{}} />}
      </div>
    </ProModal>
  );
}
