import { useMemo, useState, type FC } from 'react';
import { useRequest } from 'ahooks';
import { Alert, AutoComplete, Select } from 'antd';
import { ChevronDown, Plug } from '@carbon/icons-react';
import type { Source } from '@/apis/core-api/source-stream';
import { sameRuntimeInt64 } from '@/apis/core-api/runtime-int64';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import ComButton from '@/components/com-button';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { isOdbc, isOdbcWriter } from './odbc';
import { resolveProtocolAdapter } from './protocol-adapters';
import SourcePicker from './SourcePicker';
import SourceCreateDialog from './SourceCreateDialog';
import {
  mqttDynamicSourceIssue,
  mqttPublishTopicIssue,
  workflowSource,
  type WorkflowAction,
  type WorkflowTrace,
} from './program-workflow';
import WorkflowValueEditor, { type WorkflowFieldTest } from './WorkflowValueEditor';
import { outputAt } from './workflow-data';
import styles from './workflow.module.scss';

type DeviceWriteAction = Extract<WorkflowAction, { kind: 'device-write' }>;

function defaultOperationForSource(source: Source): DeviceWriteAction['operation'] {
  if (source.protocol === 'mqtt') return 'publish';
  const adapter = resolveProtocolAdapter(source);
  if (adapter.capabilities.writebackTransport === 'modbus-range') return 'write-values';
  return 'write';
}

const WorkflowDeviceWriteEditor: FC<{
  action: DeviceWriteAction;
  readOnly?: boolean;
  steps: { value: string; label: string }[];
  results: WorkflowTrace[];
  fieldTest: WorkflowFieldTest;
  onChange: (patch: Partial<DeviceWriteAction>) => void;
}> = ({ action, readOnly = false, steps, results, fieldTest, onChange }) => {
  const t = useTranslate();
  const sourceStreamApi = useSourceStreamApi();
  const [dialog, setDialog] = useState<'pick' | 'create'>();
  const id = action.source?.id;
  const { data, refresh } = useRequest(() => (id ? sourceStreamApi.source(id) : Promise.resolve(undefined)), {
    refreshDeps: [id, sourceStreamApi],
  });
  const source = sameRuntimeInt64(data?.id, id) ? data : undefined;

  const discover = useRequest(
    async () => {
      if (!source) return;
      await sourceStreamApi.discover(source.id, source.revision);
      refresh();
    },
    { manual: true }
  );

  const mqtt = action.operation === 'publish';
  const odbc = source && isOdbcWriter(source.document);
  const topic = action.topic;
  const fixedTopic = action.source?.resource.replace(/^mqtt:/, '') ?? '';
  const topicTrace = topic && results.find((step) => step.id === topic.step);
  const sampleTopic = topic && topicTrace ? outputAt(topicTrace.output, topic.path) : undefined;
  const topicIssue =
    (action.source && (!topic || topicTrace)
      ? mqttPublishTopicIssue(topic ? sampleTopic : fixedTopic, action.source.builtin)
      : undefined) ?? (topic && source ? mqttDynamicSourceIssue(source, sampleTopic) : undefined);
  const canDiscover = mqtt && source && !source.builtin && !readOnly;
  const candidates = useMemo(
    () => (source ? resolveProtocolAdapter(source).listWritableCandidates(source) : []),
    [source]
  );
  const selectSource = (selected: Source) => {
    const operation = mqtt ? 'publish' : defaultOperationForSource(selected);
    const targets = resolveProtocolAdapter(selected).listWritableCandidates(selected);
    const firstRef = operation !== 'publish' || targets.length === 1 ? (targets[0]?.resourceRef ?? '') : '';
    const resource = topic ? '' : action.source?.id === String(selected.id) ? action.source.resource : firstRef;
    onChange({
      source: workflowSource(selected, resource),
      operation,
    });
    setDialog(undefined);
  };
  const payloadLabel = t(mqtt ? 'Workflow.mqttPayload' : 'Workflow.deviceWritePayload');

  return (
    <div className={styles['form-stack']}>
      <div className={styles.field}>
        <span>{t(mqtt ? 'MqttBroker' : 'SourceStream.source')}</span>
        <ComButton
          className={styles['source-choice']}
          disabled={readOnly}
          icon={<Plug size={16} />}
          onClick={() => setDialog('pick')}
        >
          <span className={styles['source-name']}>{action.source?.name || t('Workflow.selectSource')}</span>
          <ChevronDown size={16} />
        </ComButton>
      </div>

      {!mqtt && !odbc && (
        <label className={styles.field}>
          <span>{t('Workflow.deviceWriteOperation')}</span>
          <Select
            disabled={readOnly}
            value={action.operation}
            onChange={(operation) => onChange({ operation })}
            options={[
              { value: 'write', label: t('Workflow.deviceOp.write') },
              { value: 'write-values', label: t('Workflow.deviceOp.writeValues') },
            ]}
          />
        </label>
      )}
      <div className={styles.field}>
        <div className={styles['field-heading']}>
          <span>{t(mqtt ? 'Workflow.mqttPublishTopic' : 'Workflow.deviceWriteTarget')}</span>
          {canDiscover && !topic && (
            <ComButton
              type="link"
              size="small"
              auth={ButtonPermission['uns.sourceManage']}
              loading={discover.loading}
              onClick={discover.run}
            >
              {t('SourceStream.discover')}
            </ComButton>
          )}
        </div>
        {mqtt ? (
          <>
            <WorkflowValueEditor
              label={t('Workflow.mqttPublishTopic')}
              disabled={readOnly || !action.source}
              value={topic ?? { kind: 'text', value: fixedTopic }}
              steps={steps}
              results={results}
              fieldTest={fieldTest}
              invalid={!!topicIssue}
              allowJSON={false}
              placeholder="factory/line/telemetry"
              suggestions={candidates.map((c) => ({ value: c.resourceRef.replace(/^mqtt:/, ''), label: c.label }))}
              onChange={(value) => {
                if (!action.source || value.kind === 'json') return;
                onChange({
                  topic: value.kind === 'field' ? value : undefined,
                  source: {
                    ...action.source,
                    resource: value.kind === 'text' && value.value ? 'mqtt:' + value.value : '',
                  },
                });
              }}
            />
            {topic && topicIssue && <Alert type="warning" showIcon message={t(`Workflow.issue.${topicIssue}`)} />}
          </>
        ) : odbc ? (
          <Select
            aria-label={t('Workflow.deviceWriteTarget')}
            disabled={readOnly}
            value={action.source?.resource || undefined}
            options={candidates.map((c) => ({ value: c.resourceRef, label: c.resourceRef + ' · ' + c.detail }))}
            onChange={(resource) =>
              action.source && onChange({ source: { ...action.source, resource }, operation: 'write' })
            }
          />
        ) : (
          <AutoComplete
            aria-label={t('Workflow.deviceWriteTarget')}
            disabled={readOnly || !action.source}
            value={action.source?.resource ?? ''}
            options={candidates.map((c) => ({ value: c.resourceRef, label: c.label }))}
            placeholder="opcua:ns=2;s=Tank.Setpoint / modbus:hr0"
            onChange={(value) => action.source && onChange({ source: { ...action.source, resource: value } })}
          />
        )}
      </div>

      {mqtt &&
        !topic &&
        !!source?.document.mqtt?.topicFilters?.length &&
        !!action.source?.resource &&
        !candidates.some((item) => item.resourceRef === action.source?.resource) && (
          <Alert type="info" message={t('Workflow.mqttDiscoverTopic')} />
        )}

      <div className={styles.field}>
        <span>{payloadLabel}</span>
        {odbc && action.source?.resource && (
          <code>{JSON.stringify(candidates.find((c) => c.resourceRef === action.source?.resource)?.defaultValue)}</code>
        )}
        <WorkflowValueEditor
          label={payloadLabel}
          value={action.payload}
          disabled={readOnly}
          steps={steps}
          results={results}
          fieldTest={fieldTest}
          onChange={(value) => onChange({ payload: value })}
        />
      </div>

      {dialog === 'pick' && (
        <SourcePicker
          mqttBroker={mqtt}
          onCreate={mqtt ? () => setDialog('create') : undefined}
          disabledReason={
            mqtt
              ? (item) =>
                  item.protocol !== 'mqtt' || item.document.role === 'server' ? t('Workflow.mqttClientOnly') : undefined
              : (item) => (isOdbc(item.document) && !isOdbcWriter(item.document) ? t('Fieldbus.readOnly') : undefined)
          }
          currentId={id}
          onClose={() => setDialog(undefined)}
          onSelect={selectSource}
        />
      )}
      {dialog === 'create' && (
        <SourceCreateDialog open mqttClient onClose={() => setDialog('pick')} onCreated={selectSource} />
      )}
    </div>
  );
};

export default WorkflowDeviceWriteEditor;
