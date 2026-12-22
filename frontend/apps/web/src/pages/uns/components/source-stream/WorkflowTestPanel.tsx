import TagPreview from './TagPreview';
import { useLayoutEffect, useMemo, useRef, useState } from 'react';
import { Alert, Collapse, Input, Tabs, Segmented } from 'antd';
import { ButtonPermission } from '@/common-types/button-permission';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { type ProgramDocument, type Source } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import HelpTooltip from '@/components/help-tooltip';
import ComButton from '@/components/com-button';
import WorkflowEventSample from './WorkflowEventSample';
import {
  adsSampleMismatch,
  collectorSourceSamples,
  collectorTestInput,
  mqttTriggerSample,
  sampleTrigger,
  sampleResource,
  tagSamplePlaceholder,
  workflowTestOutput,
  type WorkflowTestOutput,
} from './workflow-test-input';
import { pointNodeId } from './opcua-points';
import { displayValue } from './workflow-data';
import WorkflowOpcuaSample from './WorkflowOpcuaSample';
import WorkflowDataView from './WorkflowDataView';
import WorkflowWritePreview from './WorkflowWritePreview';
import { sourceRequestErrorMessage } from './configuration-error';
import { parseStepTestFailure } from './workflow-diagnostics';
import { testUsesTriggerInput, workflowTestCalls } from './workflow-connections';
import {
  withWorkflow,
  workflowIssues,
  workflowThrough,
  workflowTagSampleRef,
  type ProgramWorkflow,
} from './program-workflow';
import streamStyles from './index.module.scss';
import styles from './workflow.module.scss';

export default function WorkflowTestPanel({
  document,
  workflow,
  selected,
  triggerSource,
  onResult,
  input,
  resource,
  responses,
  onInput,
  onResponse,
  result,
  collectionNames,
  schemaForTarget,
}: {
  document: ProgramDocument;
  workflow: ProgramWorkflow;
  selected: string;
  triggerSource?: Source;
  onResult: (output: WorkflowTestOutput) => void;
  input: string;
  responses: Record<string, string>;
  resource?: string;
  onInput: (input: string, resource?: string) => void;
  onResponse: (key: string, value: string) => void;
  result: WorkflowTestOutput;
  collectionNames: Record<string, string>;
  schemaForTarget: Parameters<typeof workflowIssues>[2];
}) {
  const t = useTranslate();
  const sourceStreamApi = useSourceStreamApi();
  const [runningSnapshot, setRunning] = useState('');
  const [live, setLive] = useState(true);
  const epoch = useRef(0);
  const prefix = workflowThrough(workflow, selected);
  const calls = [...new Map(workflowTestCalls(prefix).map((call) => [call.key, call])).entries()];
  const scriptConnections = prefix.actions.some((step) => step.kind === 'script') && !!prefix.connections?.length;
  const canFetch = calls.length > 0 && !scriptConnections && calls.every(([, step]) => step.safeFetch);
  const fetch = live && canFetch;
  const trigger = useMemo(() => sampleTrigger(document, workflow.trigger), [document, workflow.trigger]);
  const mqtt =
    triggerSource?.protocol === 'mqtt' &&
    triggerSource.document.role !== 'server' &&
    !triggerSource.document.mqtt?.payloadFormat &&
    !triggerSource.document.mqtt?.deviceIdentity &&
    trigger.source?.resource.startsWith('mqtt:')
      ? triggerSource
      : undefined;
  const [listening, setListening] = useState(false);
  const [missing, setMissing] = useState(false);
  const collector = prefix.trigger.collector;
  const tags = trigger.tags;
  const usesTriggerInput = !!collector || !!tags || !!trigger.opcua || testUsesTriggerInput(prefix);
  const triggerInput = usesTriggerInput ? input : '{}';
  const ref = sampleResource(trigger, resource);
  const snapshot = JSON.stringify([document, selected, triggerInput, resource, responses, fetch]);
  const current = useRef(snapshot);
  useLayoutEffect(() => {
    current.current = snapshot;
    return () => {
      current.current = '';
    };
  }, [snapshot]);
  const listen = async () => {
    if (!mqtt || !trigger.source) return;
    setListening(true);
    setMissing(false);
    try {
      const filter = ref ?? trigger.source.resource;
      const { list } = await sourceStreamApi.discover(mqtt.id, mqtt.revision, filter);
      if (current.current !== snapshot) return;
      const sample = mqttTriggerSample(filter, list ?? []);
      setMissing(!sample);
      if (sample) onInput(sample.input, 'mqtt:' + sample.topic);
    } catch {
      // 请求层展示错误，保留用户输入的测试数据。
    } finally {
      setListening(false);
    }
  };
  const activeFailure = result.failure?.stepId === selected ? result.failure : undefined;
  const running = runningSnapshot === snapshot;
  const samples = fetch ? [] : calls;
  const sourceSamples: Record<string, Record<string, unknown>> = {};
  const errors = new Map<string, string>();
  let data: unknown;
  let validInput = true;
  try {
    data = JSON.parse(triggerInput);
  } catch {
    validInput = false;
  }
  for (const [key, step] of samples) {
    const raw = responses[key]?.trim();
    if (!raw && step.optional) continue;
    if (!raw) {
      errors.set(key, '');
      continue;
    }
    try {
      const sample = JSON.parse(raw);
      if (
        step.operation === 'request' &&
        (!sample || typeof sample !== 'object' || !Number.isInteger(sample.status) || !('data' in sample))
      ) {
        errors.set(key, t('Workflow.httpResponseHint'));
        continue;
      }
      const source = step.source!;
      sourceSamples[source.id] ??= {};
      sourceSamples[source.id][step.operation === 'request' ? 'request' : source.resource] = sample;
    } catch {
      errors.set(key, t('SourceStream.invalidJson'));
    }
  }
  const nodeIds = trigger.opcua?.discovery ? undefined : trigger.opcua?.nodeIds;
  const inputNode = data && typeof data === 'object' && 'nodeId' in data ? data.nodeId : undefined;
  const nodeId =
    typeof inputNode === 'string'
      ? nodeIds?.find((id) => pointNodeId(id) === pointNodeId(inputNode))
      : (inputNode ?? (nodeIds?.length === 1 ? nodeIds[0] : undefined));
  const tagRef = tags && workflowTagSampleRef(tags, data);
  const mismatch = tags && adsSampleMismatch(tags, data);
  const validNode = tags ? !!tagRef && !mismatch : !nodeIds || (typeof nodeId === 'string' && nodeIds.includes(nodeId));
  const payload =
    validInput && validNode && !errors.size && (trigger.kind !== 'source-event' || ref || collector || tags || nodeIds)
      ? {
          data,
          sourceSamples,
          ...(ref && { event: { resourceRef: ref } }),
          ...(tagRef && { event: { resourceRef: tagRef } }),
          ...(nodeIds && { event: { resourceRef: 'opcua:' + nodeId } }),
          ...(collector === 'opcua' && !nodeIds && { event: { resourceRef: document.sources?.[0]?.resources?.[0] } }),
          previewWrites: !!collector || prefix.actions.some((step) => step.kind === 'write'),
        }
      : undefined;
  const issues = workflowIssues(prefix, false, schemaForTarget);
  const selectedResult = result.traces.find((step) => step.id === selected);
  const selectedAction = prefix.actions.find((action) => action.id === selected);
  const writeErrors = selectedResult?.failed;
  const hasWritePreview = result.targets?.some((target) => target.preview);
  const run = async () => {
    if (!payload || issues.length) return;
    const requestEpoch = ++epoch.current;
    const requestSnapshot = snapshot;
    setRunning(snapshot);
    onResult({ traces: [] });
    try {
      const program = withWorkflow(document, prefix, true);
      const request = {
        ...payload,
        sourceSamples: program.sources ? collectorSourceSamples(program, sourceSamples) : sourceSamples,
      };
      if (collector) {
        request.data = await collectorTestInput(
          program,
          prefix.trigger,
          data,
          typeof nodeId === 'string' ? nodeId : undefined
        );
        if (epoch.current !== requestEpoch || current.current !== requestSnapshot) return;
        if (!request.data) {
          const failed = { stepId: 'trigger', message: t('Workflow.opcuaSampleNode') };
          onResult({ traces: [], failure: failed });
          return;
        }
      }
      await sourceStreamApi.validate(program, 0);
      if (epoch.current !== requestEpoch || current.current !== requestSnapshot) return;
      const value = await sourceStreamApi.test(
        program,
        request,
        0,
        fetch ? 'fetch' : 'input',
        collector ? 'collect' : 'trigger'
      );
      if (epoch.current !== requestEpoch || current.current !== requestSnapshot) return;
      onResult(workflowTestOutput(prefix, value, t));
    } catch (error) {
      if (epoch.current === requestEpoch && current.current === requestSnapshot) {
        const parsed = parseStepTestFailure(sourceRequestErrorMessage(error, t), selected);
        onResult({ traces: [], failure: parsed });
      }
    } finally {
      if (epoch.current === requestEpoch) setRunning('');
    }
  };
  const triggerEditor = (
    <label className={styles.field}>
      <span>{t('Workflow.triggerData')}</span>
      <Input.TextArea
        aria-label={t('Workflow.triggerData')}
        placeholder={tags ? tagSamplePlaceholder(tags) : undefined}
        aria-invalid={!!input && (!validInput || !validNode)}
        status={!input || (validInput && validNode) ? undefined : 'error'}
        value={input}
        autoSize={{ minRows: 3, maxRows: 6 }}
        onChange={(event) => {
          setMissing(false);
          onInput(event.target.value, resource);
        }}
      />
      {!!input && !validInput && <span role="alert">{t('SourceStream.invalidJson')}</span>}
      {validInput && !validNode && (
        <span role="alert">
          {mismatch
            ? t('Workflow.sampleTypeError', {
                tag: mismatch.tagCode,
                type: mismatch.adsType,
                expected: t('Acquisition.type.' + mismatch.dataType),
              })
            : t(tags ? 'Workflow.tagSample' : 'Workflow.opcuaSampleNode')}
        </span>
      )}
    </label>
  );
  return (
    <div className={styles['test-panel']}>
      <div className={styles['test-toolbar']}>
        <div className={styles['inline-row']}>
          {canFetch ? (
            <Segmented
              value={fetch ? 'live' : 'sample'}
              onChange={(mode) => {
                setLive(mode === 'live');
                onResult({ traces: [] });
              }}
              options={[
                { value: 'live', label: t('Ingest.liveRead') },
                { value: 'sample', label: t('Workflow.testData') },
              ]}
            />
          ) : (
            <span>{t(tags ? 'Workflow.sampleOnly' : 'Workflow.testData')}</span>
          )}
          <HelpTooltip
            title={t(
              fetch ? 'Ingest.liveReadHint' : scriptConnections ? 'Workflow.scriptTestSources' : 'Workflow.dryRunHint'
            )}
          />
        </div>
        <ComButton
          auth={fetch ? ButtonPermission['uns.streamExecute'] : undefined}
          className={styles['primary-button']}
          loading={running}
          disabled={listening || !payload || !!issues.length}
          onClick={run}
        >
          {t(fetch ? 'Ingest.fetchPreview' : selectedResult ? 'Workflow.retestStep' : 'Workflow.testThrough')}
        </ComButton>
      </div>
      {activeFailure && (
        <Alert
          type="error"
          showIcon
          message={t('SourceStream.testFailed')}
          description={
            activeFailure.message && <pre className={streamStyles['run-detail-host-pre']}>{activeFailure.message}</pre>
          }
        />
      )}
      {(selectedResult || result.traces.some((step) => step.stopped) || result.failure) && (
        <>
          {!activeFailure && (
            <Alert
              type={writeErrors ? 'error' : selectedResult && !selectedResult.stopped ? 'success' : 'warning'}
              showIcon
              message={t(
                writeErrors
                  ? 'Output.batchBlocked'
                  : !selectedResult
                    ? 'Workflow.notReached'
                    : selectedResult.stopped
                      ? 'Workflow.filtered'
                      : selectedAction?.kind === 'device-write' && selectedAction.operation === 'publish'
                        ? 'Workflow.previewPublish'
                        : 'Workflow.testPassed'
              )}
            />
          )}
          {selectedResult && (
            <Tabs
              key={selectedResult.id}
              defaultActiveKey={selectedAction?.kind === 'device-write' && selectedAction.topic ? 'in' : 'out'}
              items={[
                {
                  key: 'in',
                  label: t('Workflow.dataIn'),
                  children: <WorkflowDataView value={selectedResult.input} />,
                },
                {
                  key: 'out',
                  label: t('Workflow.dataOut'),
                  children: <WorkflowDataView value={selectedResult.output} />,
                },
              ]}
            />
          )}
          {hasWritePreview && (collector || !selectedResult || selectedAction?.kind === 'write') && (
            <WorkflowWritePreview targets={result.targets!} collectionNames={collectionNames} />
          )}
          {!!result.targets?.length && !result.targets.some((target) => target.preview) && (
            <Collapse
              items={[
                {
                  key: 'writes',
                  label: t('Workflow.pendingWrites'),
                  children: <pre className={styles['json-result']}>{JSON.stringify(result.targets, null, 2)}</pre>,
                },
              ]}
            />
          )}
        </>
      )}
      {samples.map(([key, step]) => (
        <label className={styles.field} key={key}>
          <span>
            {t('Workflow.sourceResponse')} · {step.source!.name}
            {step.operation !== 'request' && ' · ' + step.source!.resource}
          </span>
          <Input.TextArea
            aria-label={`${t('Workflow.sourceResponse')} ${step.source!.name}`}
            value={responses[key] ?? ''}
            status={errors.get(key) ? 'error' : undefined}
            aria-invalid={!!errors.get(key)}
            autoSize={{ minRows: 3, maxRows: 6 }}
            placeholder={step.operation === 'request' ? '{ "status": 200, "data": {} }' : t('Workflow.responseHint')}
            onChange={(event) => onResponse(key, event.target.value)}
          />
          {errors.get(key) && <span role="alert">{errors.get(key)}</span>}
        </label>
      ))}
      {mqtt && (
        <div className={styles['inline-row']}>
          <ComButton
            auth={ButtonPermission['uns.sourceManage']}
            loading={listening}
            disabled={running}
            onClick={listen}
          >
            {t('Workflow.listenSample')}
          </ComButton>
          {missing && <span role="status">{t('Workflow.noMqttSample')}</span>}
        </div>
      )}
      <WorkflowEventSample
        trigger={trigger}
        resource={resource}
        disabled={!!running}
        onChange={(next) => {
          setMissing(false);
          onInput(input, next);
        }}
      />
      {tags && <TagPreview data={data} spec={tags} onSample={(text) => onInput(text)} />}
      {trigger.opcua && !trigger.opcua.discovery && trigger.source && (
        <WorkflowOpcuaSample
          key={JSON.stringify([trigger.source, trigger.opcua])}
          trigger={trigger}
          includeSchema={collector === 'opcua'}
          input={input}
          onInput={onInput}
        />
      )}
      {trigger.opcua && validNode && data && typeof data === 'object' && 'value' in data ? (
        <div className={styles['form-stack']}>
          <strong>{displayValue(inputNode)}</strong>
          <span>
            {t('UnsMeta.currentValue')} · {displayValue(data.value)}
          </span>
          <span>
            {['statusCode', 'sourceTimestamp']
              .map((key) => (data as Record<string, unknown>)[key])
              .filter((value) => value != null)
              .map(displayValue)
              .join(' · ')}
          </span>
        </div>
      ) : null}
      {usesTriggerInput &&
        (nodeIds && !tags ? (
          <Collapse
            size="small"
            items={[{ key: 'sample', label: t('Workflow.customSample'), children: triggerEditor }]}
          />
        ) : (
          triggerEditor
        ))}
    </div>
  );
}
