import { useEffect, useImperativeHandle, useMemo, useState, type Ref } from 'react';
import { Alert, Collapse, ConfigProvider, Dropdown, Input, Select, Tabs } from 'antd';
import {
  Add,
  Close,
  ChevronDown,
  ErrorFilled,
  WarningAltFilled,
  OverflowMenuHorizontal,
  Send,
} from '@carbon/icons-react';
import { v4 as uuid } from 'uuid';
import { type Source } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import TagTableAcquisitionEditor from './TagTableAcquisitionEditor';
import { workflowIcons, workflowSteps } from './workflow-steps';
import WorkflowOpcuaTrigger from './WorkflowOpcuaTrigger';
import { sourceTypeLabelKey } from './source-types';
import AuthoringSteps, { type AuthoringStep } from './AuthoringSteps';
import WorkflowSourceSetup from './WorkflowSourceSetup';
import WorkflowOutputSetup from './WorkflowOutputSetup';
import WorkflowOutputEditor from './WorkflowOutputEditor';
import WorkflowDeviceWriteEditor from './WorkflowDeviceWriteEditor';
import useWorkflowMetadata, { outputCollection } from './use-workflow-metadata';
import WorkflowValueEditor from './WorkflowValueEditor';
import { topicMatcher } from './workflow-topics';
import WorkflowTestPanel from './WorkflowTestPanel';
import { matchingTestOutput, type WorkflowTestRun } from './workflow-test-input';
import WorkflowDataView from './WorkflowDataView';
import WorkflowRunSettings from './WorkflowRunSettings';
import WorkflowScriptEditor from './WorkflowScriptEditor';
import WorkflowConnections from './WorkflowConnections';
import { actionKinds } from './WorkflowActionPicker';
import { previousWorkflowInput, referencedFunctionPaths, workflowInputs, workflowStages } from './workflow-data';
import { isDownstreamBlockedByTrace, summarizeTraceOutput } from './workflow-diagnostics';
import { readProgramDocument } from './program-document';
import {
  newWorkflowAction,
  outputPaths,
  previousValue,
  readWorkflow,
  restoreLocalBrokerPublish,
  withWorkflow,
  workflowActionTitleKey,
  workflowIssues,
  workflowJSON,
  requestAllowsBody,
  type ProgramWorkflow,
  type WorkflowAction,
  type WorkflowValue,
} from './program-workflow';
import { bindingValue, isRecord, recordLists } from './workflow-records';
import WorkflowPagination from './WorkflowPagination';
import WorkflowRequestOptions from './WorkflowRequestOptions';
import type { CollectorKind } from './workflow-collector';
import type { PointOutput } from './point-output';
import { PointOutputSummary } from './PointOutputEditor';
import outputStyles from './point-output.module.scss';
import styles from './workflow.module.scss';
import canvasStyles from './authoring-steps.module.scss';

const noop = () => undefined;

export type WorkflowTestHandle = {
  apply: (run: WorkflowTestRun) => void;
  edit: (stepId: string) => void;
};

export default function ProgramWorkflowEditor({
  value,
  onChange,
  readOnly = false,
  metadata,
  collector,
  onEditCollector,
  onTestSample,
  testRef,
}: {
  testRef?: Ref<WorkflowTestHandle>;
  collector?: {
    kind: CollectorKind;
    points: number;
    automatic: boolean;
    pending: boolean;
    targets: string[];
    output?: PointOutput;
  };
  onTestSample?: (sample: { source: string; data: string }) => void;
  onEditCollector: (step: 0 | 1) => void;
  metadata: ReturnType<typeof useWorkflowMetadata>;
  value: string;
  onChange: (value: string) => void;
  readOnly?: boolean;
}) {
  const t = useTranslate();
  const sourceStreamApi = useSourceStreamApi();
  const sourceAllowed = hasPermission(ButtonPermission['uns.sources']);
  const document = useMemo(() => readProgramDocument(value), [value]);
  const storedWorkflow = useMemo(() => readWorkflow(document), [document]);
  const [localBroker, setLocalBroker] = useState<{ id: string; api: typeof sourceStreamApi }>();
  const workflow =
    storedWorkflow && localBroker?.api === sourceStreamApi && !readOnly
      ? restoreLocalBrokerPublish(storedWorkflow, localBroker.id)
      : storedWorkflow;
  useEffect(() => {
    if (document && workflow && workflow !== storedWorkflow) {
      onChange(JSON.stringify(withWorkflow(document, workflow), null, workflow.trigger.collector ? undefined : 2));
    }
  }, [document, onChange, storedWorkflow, workflow]);
  const [selectedStep, setStep] = useState(0);
  const [removed, setRemoved] = useState<{ action: WorkflowAction; position: number }>();
  const [panelOpen, setPanelOpen] = useState(false);
  const opcua = workflow?.trigger.opcua;
  const tags = workflow?.trigger.tags;
  const pointTrigger = !!(tags || opcua || collector);
  const firstAction = collector ? 2 : 1;
  const step = Math.min(selectedStep, firstAction + (workflow?.actions.length ?? 0) - 1);
  const index = step - firstAction;
  const mappingSelected = !!collector && step === 1;
  const action = workflow?.actions[index];
  const [connectionsOpen, setConnectionsOpen] = useState(false);
  const [panelView, setPanelView] = useState<'configure' | 'test'>('configure');
  const fieldTestScope = useMemo(() => ({ value, sourceStreamApi }), [value, sourceStreamApi]);
  const [testRun, setTestRun] = useState<WorkflowTestRun>();
  const [flowRunId, setFlowRunId] = useState(0);
  const [sources, setSources] = useState<Record<string, Source>>({});
  const [testSample, setTestSample] = useState<{ source: string; data: string; resource?: string }>();
  const sampleSource = useMemo(() => workflowJSON(workflow?.trigger), [workflow?.trigger]);
  const eventSource = workflow?.trigger.kind === 'source-event' ? workflow.trigger.source : undefined;
  const inventory = eventSource && sources[eventSource.id]?.resources;
  const subscription = useMemo(() => {
    if (
      !inventory ||
      !eventSource?.resource.startsWith('mqtt:') ||
      eventSource.additionalResources?.length ||
      !/[+#]/.test(eventSource.resource)
    )
      return;
    const matches = topicMatcher(eventSource.resource.slice(5));
    return inventory.filter(
      (item) => item.id.startsWith('mqtt:') && item.models?.includes('publish') && matches(item.id.slice(5))
    ).length;
  }, [inventory, eventSource]);
  const testInput = testSample?.source === sampleSource ? testSample.data : pointTrigger ? '' : '{}';
  const testResource = testSample?.source === sampleSource ? testSample.resource : undefined;
  const setTestInput = (data: string, resource?: string) => {
    setTestSample({ source: sampleSource, data, resource });
    if (tags) onTestSample?.({ source: sampleSource, data });
  };
  const [testResponses, setTestResponses] = useState<Record<string, string>>({});

  const referencedSourceIds = useMemo(() => {
    if (!workflow) return '';
    const ids = new Set<string>();
    if (workflow.trigger.source?.id && /^\d+$/.test(workflow.trigger.source.id)) ids.add(workflow.trigger.source.id);
    if (workflow.trigger.ingress?.source.id && /^\d+$/.test(workflow.trigger.ingress.source.id)) {
      ids.add(workflow.trigger.ingress.source.id);
    }
    for (const item of workflow.actions) {
      if ((item.kind === 'source' || item.kind === 'device-write') && item.source?.id && /^\d+$/.test(item.source.id)) {
        ids.add(item.source.id);
      }
    }
    return [...ids].sort().join(',');
  }, [workflow]);

  useEffect(() => {
    if (!sourceAllowed || !referencedSourceIds) return;
    let alive = true;
    const ids = referencedSourceIds.split(',');
    Promise.allSettled(ids.map((id) => sourceStreamApi.source(Number(id)))).then((settled) => {
      if (!alive) return;
      for (const item of settled) {
        if (item.status === 'fulfilled' && item.value.builtin === 'local-mqtt-broker')
          setLocalBroker({ id: String(item.value.id), api: sourceStreamApi });
      }
      setSources((prev) => {
        const next = { ...prev };
        for (const item of settled) {
          if (item.status === 'fulfilled') next[String(item.value.id)] = item.value;
        }
        return next;
      });
    });
    return () => {
      alive = false;
    };
  }, [referencedSourceIds, sourceAllowed, sourceStreamApi]);

  const testOutput = matchingTestOutput(testRun, workflow, testInput, testResource);
  const { traces: results, failure: activeTestFailure } = testOutput;
  const resolveStepIndex = (stepId: string) => {
    const actionPos = workflow?.actions.findIndex((item) => item.id === stepId) ?? -1;
    return actionPos >= 0 ? actionPos + firstAction : 0;
  };
  useImperativeHandle(testRef, () => ({
    apply(run) {
      if (!workflow || workflowJSON(run.workflow) !== workflowJSON(workflow)) return;
      setTestInput(run.input, run.resource);
      setTestRun(run);
      // Discard in-flight step requests even when the same sample was tested again.
      setFlowRunId((id) => id + 1);
    },
    edit(id) {
      setStep(resolveStepIndex(id));
      setPanelView('configure');
      setPanelOpen(true);
    },
  }));
  const handleSourceLoaded = (loaded: Source) => setSources((prev) => ({ ...prev, [loaded.id]: loaded }));
  const update = (next: ProgramWorkflow) => {
    if (!document || readOnly) return;
    setPanelView('configure');
    onChange(JSON.stringify(withWorkflow(document, next), null, next.trigger.collector ? undefined : 2));
  };
  if (!document || !workflow) return null;
  const trigger = workflow.trigger;
  const subscribed = trigger.kind === 'source-event';
  const triggerSource = trigger.ingress?.source ?? (subscribed ? trigger.source : undefined);
  const loadedSource = triggerSource && sources[triggerSource.id];
  const triggerSelected = step === 0;
  const selectedId = action?.id ?? 'trigger';
  const stages = workflowStages(workflow, selectedId, metadata.schemaForTarget);
  const collection = action?.kind === 'write' ? outputCollection(action.target, metadata.items) : undefined;
  const outputValue =
    action?.kind === 'write' ? bindingValue(action.each?.records || action.record, results) : undefined;
  const tagRecord =
    !!tags &&
    action?.kind === 'write' &&
    !action.each &&
    action.record.kind === 'field' &&
    action.record.step === 'trigger' &&
    !action.record.path;
  const outputRecords =
    Array.isArray(outputValue) && outputValue.every(isRecord)
      ? outputValue
      : isRecord(outputValue)
        ? [outputValue]
        : undefined;
  const outputUnavailable = action?.kind === 'write' && (metadata.loading || metadata.failed || !collection);
  const renderTestPanel = (stepId: string, onPassed?: () => void) => (
    <WorkflowTestPanel
      key={flowRunId}
      schemaForTarget={metadata.schemaForTarget}
      document={document}
      workflow={workflow}
      selected={stepId}
      triggerSource={stepId === 'trigger' && subscribed && !pointTrigger ? loadedSource : undefined}
      result={testOutput}
      onResult={(output) => {
        setTestRun({ ...output, workflow, input: testInput, resource: testResource });
        const { traces } = output;
        if (
          !output.failure &&
          traces.some((trace) => trace.id === stepId && !trace.stopped && !trace.failed) &&
          !traces.some((trace) => trace.failed)
        )
          onPassed?.();
      }}
      collectionNames={Object.fromEntries(metadata.items.map((item) => [item.id, item.data.name]))}
      input={testInput}
      resource={testResource}
      responses={testResponses}
      onInput={setTestInput}
      onResponse={(key, response) => {
        setTestRun(undefined);
        setTestResponses({ ...testResponses, [key]: response });
      }}
    />
  );
  const fieldTest = { scope: fieldTestScope, render: renderTestPanel };
  const { items, resolveStepTitle } = workflowSteps(workflow, t, {
    editor: true,
    collector,
    subscription,
    protocol: loadedSource && t(sourceTypeLabelKey(loadedSource.document)),
    targetName: (ref) =>
      ref.startsWith('topic:')
        ? metadata.items.find((item) => item.kind === 'topic' && 'topic:' + item.id === ref)?.data.name
        : outputCollection(ref, metadata.items)?.data.name,
  });
  const { title: triggerTitle, summary: triggerSummary } = items[0];
  const actionTitle = (item: WorkflowAction) => t(workflowActionTitleKey(item));
  const functionPaths = referencedFunctionPaths(workflow.actions);
  const stepOptions = [
    {
      value: 'trigger',
      label: triggerTitle,
      paths:
        tags || collector?.kind === 'tags'
          ? ['recordId', 'value', 'quality', 'statusCode', 'sampleTime', 'reason']
          : opcua || collector
            ? [
                'value',
                'nodeId',
                'statusCode',
                'sourceTimestamp',
                'recordId',
                'sampleTime',
                ...(opcua?.pointOutput || collector?.output ? ['quality', 'reason'] : []),
              ]
            : undefined,
    },
    ...workflow.actions.slice(0, Math.max(0, index)).map((item, pos) => ({
      value: item.id,
      paths:
        item.kind === 'map'
          ? outputPaths(Object.fromEntries(item.fields.filter((field) => field.key).map((field) => [field.key, null])))
          : functionPaths.get(item.id),
      referenced: functionPaths.has(item.id),
      label: `${pos + firstAction + 1}. ${actionTitle(item)}`,
    })),
  ];
  const patchAction = (patch: Partial<WorkflowAction>) =>
    update({
      ...workflow,
      actions: workflow.actions.map((item) =>
        item.id === selectedId ? ({ ...item, ...patch } as WorkflowAction) : item
      ),
    });
  const add = (kind: WorkflowAction['kind'] | 'mqtt', position: number) => {
    const id = `step-${uuid()}`;
    const previous = previousWorkflowInput(workflow.actions, position, kind);
    const next = newWorkflowAction(kind, id, previous);
    const list = recordLists(results.find((trace) => trace.id === previous)?.output)[0];
    if (next.kind === 'write' && list) {
      next.each = { records: { kind: 'field', step: previous, path: list.path }, identityPath: '' };
    }
    update({
      ...workflow,
      actions: [...workflow.actions.slice(0, position), next, ...workflow.actions.slice(position)],
    });
    setStep(position + firstAction);
    setPanelOpen(true);
  };
  const field = (label: string, binding: WorkflowValue, change: (next: WorkflowValue) => void) => (
    <div className={styles.field}>
      <span>{label}</span>
      <WorkflowValueEditor
        label={label}
        value={binding}
        onChange={change}
        steps={stepOptions}
        results={results}
        fieldTest={fieldTest}
      />
    </div>
  );
  const setup = (
    <div className={styles['form-stack']}>
      {(triggerSelected && subscribed && !pointTrigger) || action?.kind === 'source' ? (
        <WorkflowSourceSetup
          key={selectedId}
          stepId={selectedId}
          event={triggerSelected}
          value={triggerSelected ? trigger.source : action?.kind === 'source' ? action.source : undefined}
          operation={action?.kind === 'source' ? action.operation : undefined}
          connections={workflow.connections}
          onSourceLoaded={handleSourceLoaded}
          onChange={(source, operation) => {
            if (triggerSelected) update({ ...workflow, trigger: { ...trigger, source } });
            else if (action?.kind === 'source') {
              patchAction({
                source,
                operation: operation ?? action.operation,
                ...(source.resource === 'openprotocol:results' && !action.input
                  ? { input: { kind: 'json', value: '{"limit":1}' } }
                  : {}),
              });
            }
          }}
        />
      ) : null}
      {action?.kind === 'write' && (
        <WorkflowOutputSetup
          target={action.target}
          metadata={metadata}
          records={outputRecords}
          tagRecord={tagRecord}
          onChange={(target, created) => {
            const nextCollection = created ?? outputCollection(target, metadata.items);
            const hasSchemaProps =
              Object.keys(
                (action.mode === 'sample' ? nextCollection?.data.sampleSchema : nextCollection?.data.recordSchema)
                  ?.properties || {}
              ).length > 0;
            const shouldUseColumnMode =
              !!target &&
              !(created && tagRecord) &&
              !action.each &&
              action.fields === undefined &&
              (!action.target || hasSchemaProps);
            patchAction({ target, ...(shouldUseColumnMode ? { fields: [] } : {}) });
          }}
        />
      )}
      {action?.kind !== 'device-write' &&
        stages.setupIssues.map((issue) => (
          <Alert key={issue.code} type="warning" showIcon message={t(`Workflow.issue.${issue.code}`)} />
        ))}
    </div>
  );

  const ownIssueCodes = [...new Set(stages.issues.filter((issue) => issue.step === selectedId).map((i) => i.code))];
  const upstreamIssues = stages.issues.filter((issue) => issue.step !== selectedId);
  const firstUpstream = upstreamIssues[0];
  const upstreamBlockIndex = firstUpstream ? resolveStepIndex(firstUpstream.step) : -1;

  const inputSteps = new Set(action && workflowInputs(action).map((input) => input.step));
  const upstream = stepOptions.flatMap(({ value, label }) => {
    const trace = inputSteps.has(value) && results.find((item) => item.id === value);
    return trace
      ? [
          {
            key: value,
            label: `${t('Workflow.upstreamPreview')} · ${label}`,
            children: <WorkflowDataView value={trace.output} />,
          },
        ]
      : [];
  });

  const configure = (
    <div className={styles['form-stack']}>
      {action?.kind !== 'write' && upstream.length > 0 && (
        <Collapse ghost size="small" className={styles['upstream-preview']} items={upstream} />
      )}
      {!action ? null : action.kind === 'source' ? (
        <>
          {action.operation === 'request' && (
            <>
              <div className={styles['request-line']}>
                <label className={styles.field}>
                  <span>{t('Workflow.method')}</span>
                  <Select
                    aria-label={t('Workflow.method')}
                    value={action.method}
                    onChange={(method) => patchAction({ method })}
                    options={['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].map((method) => ({
                      value: method,
                    }))}
                  />
                </label>
                <label className={styles.field}>
                  <span>{t('Workflow.requestPath')}</span>
                  <Input
                    aria-label={t('Workflow.requestPath')}
                    value={action.path}
                    placeholder="/api/v1/items"
                    onChange={(event) => patchAction({ path: event.target.value })}
                  />
                </label>
              </div>
              <label className={styles.field}>
                <span>{t('SourceStream.output')}</span>
                <Select
                  aria-label={t('SourceStream.output')}
                  value={action.responseBodyOnly ? 'data' : 'response'}
                  options={[
                    { value: 'response', label: t('response') + ' (status, headers, data)' },
                    { value: 'data', label: t('uns.payload') + ' (data)' },
                  ]}
                  onChange={(value) => patchAction({ responseBodyOnly: value === 'data' || undefined })}
                />
              </label>
              <div className={styles['request-options']}>
                <WorkflowRequestOptions action={action} onChange={patchAction} />
                <WorkflowPagination
                  value={action.pagination}
                  method={action.method}
                  onChange={(pagination) => patchAction({ pagination })}
                />
              </div>
            </>
          )}
          {action.input ? (
            <>
              {field(
                t(action.operation === 'request' ? 'Workflow.requestBody' : 'Workflow.readOptions'),
                action.input,
                (input) => patchAction({ input })
              )}
              <ComButton onClick={() => patchAction({ input: undefined })}>{t('Workflow.removeInput')}</ComButton>
            </>
          ) : action.operation !== 'request' || requestAllowsBody(action.method) ? (
            <ComButton icon={<Add />} onClick={() => patchAction({ input: { kind: 'json', value: '{}' } })}>
              {t(action.operation === 'request' ? 'Workflow.addBody' : 'Workflow.addOptions')}
            </ComButton>
          ) : null}
        </>
      ) : action.kind === 'map' ? (
        <>
          {action.fields.map((item, fieldIndex) => (
            <div className={styles['mapping-field']} key={fieldIndex}>
              <div className={styles['inline-row']}>
                <Input
                  aria-label={`${t('Workflow.outputField')} ${fieldIndex + 1}`}
                  placeholder={t('Workflow.outputField')}
                  value={item.key}
                  onChange={(event) =>
                    patchAction({
                      fields: action.fields.map((row, rowIndex) =>
                        rowIndex === fieldIndex ? { ...row, key: event.target.value } : row
                      ),
                    })
                  }
                />
                <ComButton
                  type="text"
                  aria-label={t('Workflow.removeField')}
                  icon={<Close />}
                  onClick={() =>
                    patchAction({ fields: action.fields.filter((_, rowIndex) => rowIndex !== fieldIndex) })
                  }
                />
              </div>
              <WorkflowValueEditor
                label={item.key || `${t('Workflow.outputField')} ${fieldIndex + 1}`}
                value={item.value}
                steps={stepOptions}
                results={results}
                fieldTest={fieldTest}
                onChange={(value) =>
                  patchAction({
                    fields: action.fields.map((row, rowIndex) => (rowIndex === fieldIndex ? { ...row, value } : row)),
                  })
                }
              />
            </div>
          ))}
          <ComButton
            icon={<Add />}
            onClick={() =>
              patchAction({
                fields: [
                  ...action.fields,
                  { key: '', value: previousValue(stepOptions[stepOptions.length - 1].value) },
                ],
              })
            }
          >
            {t('Workflow.addField')}
          </ComButton>
        </>
      ) : action.kind === 'script' ? (
        <>
          {field(t('Workflow.scriptInput'), action.input, (input) => patchAction({ input }))}
          <WorkflowScriptEditor
            code={action.code}
            readOnly={readOnly}
            onChange={(code) => patchAction({ code })}
            connections={workflow.connections}
            onConnections={() => setConnectionsOpen(true)}
          />
        </>
      ) : action.kind === 'filter' ? (
        <>
          {field(t('Workflow.leftValue'), action.left, (left) => patchAction({ left }))}
          <Select
            aria-label={t('Workflow.condition')}
            value={action.operator}
            onChange={(operator) => patchAction({ operator })}
            options={['exists', 'eq', 'ne', 'gt', 'lt'].map((operator) => ({
              value: operator,
              label: t(`Workflow.operator.${operator}`),
            }))}
          />
          {action.operator !== 'exists' &&
            field(t('Workflow.rightValue'), action.right, (right) => patchAction({ right }))}
        </>
      ) : action.kind === 'device-write' ? (
        <WorkflowDeviceWriteEditor
          key={action.id}
          action={action}
          readOnly={readOnly}
          steps={stepOptions}
          results={results}
          fieldTest={fieldTest}
          onChange={patchAction}
        />
      ) : (
        <WorkflowOutputEditor
          tagOutput={!!tags}
          key={action.id}
          action={action}
          collection={collection}
          items={metadata.items}
          onSaved={metadata.saved}
          onChange={patchAction}
          steps={stepOptions}
          results={results}
          fieldTest={fieldTest}
        />
      )}
      {ownIssueCodes
        .filter(
          (code) =>
            !(
              action?.kind === 'write' &&
              !action.each &&
              ['recordId', 'recordIdFormat', 'fieldType', 'missingRequiredFields'].includes(code)
            )
        )
        .map((code) => (
          <Alert key={code} type="warning" showIcon message={t(`Workflow.issue.${code}`)} />
        ))}
      {firstUpstream && upstreamBlockIndex >= 0 && (
        <Alert
          type="warning"
          showIcon
          message={t(
            'Workflow.blockedByStep',
            {
              step: upstreamBlockIndex + 1,
              reason: t(`Workflow.issue.${firstUpstream.code}`),
            },
            'Blocked by Step {step}: {reason}'
          )}
          action={
            <ComButton
              size="small"
              onClick={() => {
                setStep(upstreamBlockIndex);
                setPanelView('configure');
              }}
            >
              {t('Workflow.jumpToStep', {}, 'Go to step')}
            </ComButton>
          }
        />
      )}
    </div>
  );
  const canTest = !collector?.pending && !stages.issues.length;
  const insertAfter = (position: number) =>
    !readOnly && (
      <Dropdown
        trigger={['click']}
        menu={{
          items: [
            ...actionKinds.map((kind) => ({
              key: kind,
              icon: workflowIcons[kind],
              label: t(kind === 'script' ? 'Workflow.function' : `Workflow.kind.${kind}`),
            })),
            { key: 'mqtt', icon: <Send />, label: t('Workflow.deviceOp.publish') },
          ],
          onClick: ({ key }) => add(key as WorkflowAction['kind'] | 'mqtt', position),
        }}
      >
        <ComButton
          size="small"
          icon={<Add size={14} />}
          className={canvasStyles.insert}
          aria-label={t('Workflow.addAction')}
          title={t('Workflow.addAction')}
        >
          {position === workflow.actions.length ? t('Workflow.addAction') : undefined}
        </ComButton>
      </Dropdown>
    );
  const undoDelete = () => {
    if (!removed || readOnly) return;
    const actions = [...workflow.actions];
    actions.splice(removed.position, 0, removed.action);
    update({ ...workflow, actions });
    setStep(firstAction + removed.position);
    setRemoved(undefined);
  };
  const actionTools = (position: number) =>
    !readOnly && (
      <Dropdown
        trigger={['click']}
        menu={{
          items: [
            { key: 'up', label: t('Workflow.moveUp'), disabled: position === 0 },
            { key: 'down', label: t('Workflow.moveDown'), disabled: position === workflow.actions.length - 1 },
            { key: 'delete', label: t('Workflow.deleteStep'), danger: true },
          ],
          onClick: ({ key }) => {
            const actions = [...workflow.actions];
            if (key === 'delete') {
              setRemoved({ action: actions[position], position });
              actions.splice(position, 1);
              setStep(firstAction + position - 1);
            } else {
              const to = position + (key === 'up' ? -1 : 1);
              [actions[position], actions[to]] = [actions[to], actions[position]];
              setStep(firstAction + to);
            }
            update({ ...workflow, actions });
          },
        }}
      >
        <ComButton
          type="text"
          size="small"
          icon={<OverflowMenuHorizontal size={16} />}
          aria-label={t('common.more')}
          title={t('common.more')}
        />
      </Dropdown>
    );
  const issues = workflowIssues(workflow, true, metadata.schemaForTarget);
  const traceStepIds = ['trigger', ...workflow.actions.map((item) => item.id)];

  const formatOutputBadge = (output: unknown) => {
    const summary = summarizeTraceOutput(output);
    if (!summary) return t('Workflow.testPassed');
    if (summary.kind === 'items') return t('Workflow.outputItems', { count: summary.count }, '{count} items');
    if (summary.kind === 'fields') return t('Workflow.outputFields', { count: summary.count }, '{count} fields');
    return summary.text;
  };

  const resolveNodeStatus = (
    id: string,
    sourceId?: string
  ): Pick<AuthoringStep, 'state' | 'statusBadge' | 'statusNote'> => {
    const stepIssue = issues.find((item) => item.step === id && item.code !== 'action');
    const result = results.find((item) => item.id === id);
    const failedHere = activeTestFailure?.stepId === id || result?.failed;
    const sourceUnhealthy = sourceId && sources[sourceId]?.health === 'unhealthy';
    const skipped = isDownstreamBlockedByTrace(traceStepIds, id, results, activeTestFailure);

    if (stepIssue) {
      return {
        state: 'incomplete',
        statusBadge: t('Workflow.needsSetup'),
        statusNote: t('Workflow.issue.' + stepIssue.code),
      };
    }
    if (failedHere) {
      return {
        state: 'failed',
        statusBadge: t('SourceStream.status.failed'),
        statusNote: activeTestFailure?.stepId === id ? activeTestFailure.message : t('SourceStream.testFailed'),
      };
    }
    if (sourceUnhealthy) return { state: 'warning', statusBadge: t('SourceStream.execution.source-unhealthy') };
    if (result?.stopped) return { state: 'stopped', statusBadge: t('Workflow.filtered') };
    if (result)
      return { state: 'passed', statusBadge: formatOutputBadge(result.output), statusNote: t('Workflow.testPassed') };
    if (skipped) return { state: 'skipped', statusBadge: t('Workflow.stepSkipped', {}, 'Skipped') };
    return { state: 'idle' };
  };

  Object.assign(items[0], resolveNodeStatus('trigger', triggerSource?.id));
  items[firstAction - 1].after = insertAfter(0);
  workflow.actions.forEach((item, position) => {
    const source = item.kind === 'source' || item.kind === 'device-write' ? item.source : undefined;
    Object.assign(items[firstAction + position], resolveNodeStatus(item.id, source?.id), {
      tools: actionTools(position),
      after: insertAfter(position + 1),
    });
  });

  const diagEntries: {
    key: string;
    stepIndex: number;
    stepTitle: string;
    message: string;
    view: 'configure' | 'test';
  }[] = [];
  if (activeTestFailure) {
    const targetId = activeTestFailure.stepId || selectedId;
    diagEntries.push({
      key: `test-fail:${targetId}`,
      stepIndex: resolveStepIndex(targetId),
      stepTitle: resolveStepTitle(targetId),
      message: activeTestFailure.message || t('SourceStream.testFailed'),
      view: 'test',
    });
  }
  const seenIssueSteps = new Set<string>();
  for (const issue of issues) {
    const targetIndex = resolveStepIndex(issue.step);
    const dedupeKey = `${targetIndex}`;
    if (seenIssueSteps.has(dedupeKey)) continue;
    seenIssueSteps.add(dedupeKey);
    diagEntries.push({
      key: `issue:${issue.step}:${issue.code}`,
      stepIndex: targetIndex,
      stepTitle: resolveStepTitle(issue.step),
      message: t(`Workflow.issue.${issue.code}`),
      view: 'configure',
    });
  }

  const renderDiagnostics = (revealCurrent: () => void) =>
    diagEntries.length > 0 ? (
      <Dropdown
        trigger={['click']}
        menu={{
          style: { maxHeight: '60vh', overflowY: 'auto' },
          items: diagEntries.map((entry) => ({
            key: entry.key,
            label: (
              <span className={canvasStyles['diag-entry']}>
                <strong>
                  {String(entry.stepIndex + 1).padStart(2, '0')} · {entry.stepTitle}
                </strong>
                {entry.message}
              </span>
            ),
            onClick: () => {
              if (entry.stepIndex === step) revealCurrent();
              setStep(entry.stepIndex);
              setPanelOpen(true);
              setPanelView(entry.view);
            },
          })),
        }}
      >
        <ComButton
          size="small"
          className={canvasStyles.diagnostics}
          icon={
            activeTestFailure ? (
              <ErrorFilled className={canvasStyles.error} />
            ) : (
              <WarningAltFilled className={canvasStyles.warning} />
            )
          }
        >
          <span role="status">{t('Workflow.issuesCount', { count: diagEntries.length }, '{count} to fix')}</span>
          <ChevronDown size={14} aria-hidden />
        </ComButton>
      </Dropdown>
    ) : undefined;

  return (
    <div className={canvasStyles.editor}>
      <AuthoringSteps
        items={items}
        current={step}
        panelOpen={panelOpen}
        onClose={() => setPanelOpen(false)}
        onChange={(next) => {
          if (next !== step) setPanelView('configure');
          setStep(next);
          setPanelOpen(true);
        }}
        renderDiagnostics={(revealCurrent) => (
          <>
            {removed && !readOnly && (
              <ComButton size="small" type="text" title={actionTitle(removed.action)} onClick={undoDelete}>
                {t('Workflow.undoDelete')}
              </ComButton>
            )}
            {renderDiagnostics(revealCurrent)}
          </>
        )}
      >
        <Tabs
          className={styles['inspector-tabs']}
          activeKey={canTest && panelView === 'test' ? 'test' : 'configure'}
          onChange={(key) => setPanelView(key === 'test' ? 'test' : 'configure')}
          items={[
            {
              key: 'configure',
              label: t('Workflow.configure'),
              children: (
                <ConfigProvider componentDisabled={readOnly}>
                  <fieldset className={styles['panel-fields']} disabled={readOnly}>
                    <div className={styles['inspector-form']}>
                      {collector && (triggerSelected || mappingSelected) && (
                        <div className={outputStyles.output}>
                          {mappingSelected ? (
                            collector.targets.map((name, i) => <div key={i}>{name}</div>)
                          ) : (
                            <>
                              <strong>{triggerSummary}</strong>
                              <strong>{t('PointOutput.title')}</strong>
                              <PointOutputSummary
                                output={collector.output}
                                count={collector.points}
                                automatic={collector.automatic}
                              />
                            </>
                          )}
                          <button
                            type="button"
                            className={outputStyles.action}
                            onClick={() => onEditCollector(mappingSelected ? 1 : 0)}
                          >
                            {t(mappingSelected ? 'Workflow.editMapping' : 'Workflow.editAcquisition')}
                          </button>
                        </div>
                      )}
                      {triggerSelected &&
                        !collector &&
                        (tags ? (
                          <TagTableAcquisitionEditor
                            onSample={(text) => {
                              setTestInput(text);
                              setPanelView('test');
                            }}
                            triggerOnly
                            spec={tags}
                            hideNameField
                            name={document.name}
                            step={0}
                            setStep={noop}
                            onName={noop}
                            onStepReady={noop}
                            disabled={readOnly}
                            onChange={(tags) => update({ ...workflow, trigger: { ...workflow.trigger, tags } })}
                          />
                        ) : opcua ? (
                          <WorkflowOpcuaTrigger
                            trigger={workflow.trigger}
                            readOnly={readOnly}
                            onChange={(trigger) => update({ ...workflow, trigger })}
                          />
                        ) : (
                          <WorkflowRunSettings
                            value={workflow.trigger}
                            readOnly={readOnly}
                            onChange={(trigger) => update({ ...workflow, trigger })}
                          />
                        ))}
                      {(!collector || action) && setup}
                      {action &&
                        (action.kind === 'device-write' || (!stages.setupIssues.length && !outputUnavailable)) &&
                        configure}
                    </div>
                  </fieldset>
                </ConfigProvider>
              ),
            },
            {
              key: 'test',
              label: t('Workflow.test'),
              disabled: !canTest,
              children: canTest && (
                <ConfigProvider componentDisabled={readOnly}>
                  <fieldset className={styles['panel-fields']} disabled={readOnly}>
                    {renderTestPanel(selectedId)}
                  </fieldset>
                </ConfigProvider>
              ),
            },
          ]}
        />
      </AuthoringSteps>
      {connectionsOpen && (
        <WorkflowConnections
          workflow={workflow}
          readOnly={readOnly}
          onChange={(connections) => update({ ...workflow, connections })}
          onClose={() => setConnectionsOpen(false)}
        />
      )}
    </div>
  );
}
