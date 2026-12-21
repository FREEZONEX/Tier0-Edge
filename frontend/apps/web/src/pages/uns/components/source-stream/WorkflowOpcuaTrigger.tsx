import { useEffect, useState } from 'react';
import { Alert, Checkbox, Input, InputNumber, Segmented, Select } from 'antd';
import { useLatest, useRequest } from 'ahooks';
import { ChevronDown, Plug } from '@carbon/icons-react';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import SourcePicker from './SourcePicker';
import PointOutputEditor from './PointOutputEditor';
import WorkflowOpcuaPointPicker from './WorkflowOpcuaPointPicker';
import { isOpcuaClient } from './workflow-initial';
import { describePoints } from './opcua-points';
import { initialAcquisition, pointOf } from './opcua-collection';
import {
  pendingWorkflowType,
  workflowOpcuaOutputPoints,
  workflowSource,
  type WorkflowTrigger,
} from './program-workflow';
import styles from './workflow.module.scss';

type Props = {
  trigger: WorkflowTrigger;
  readOnly: boolean;
  onChange: (value: WorkflowTrigger) => void;
};

export default function WorkflowOpcuaTrigger({ trigger, readOnly, onChange }: Props) {
  const t = useTranslate();
  const api = useSourceStreamApi();
  const [picker, setPicker] = useState(false);
  const id = trigger.source?.id;
  const { data, error, refresh } = useRequest(() => (id ? api.source(Number(id)) : Promise.resolve(undefined)), {
    refreshDeps: [api, id],
  });
  const source = data && String(data.id) === id ? data : undefined;
  const opcua = trigger.opcua!;
  const patch = (next: Partial<typeof opcua>) => onChange({ ...trigger, opcua: { ...opcua, ...next } });
  const { discovery } = opcua;
  const [previous, setPrevious] = useState<typeof opcua>();
  const points = workflowOpcuaOutputPoints(opcua);
  const pending = points
    .filter((point) => pendingWorkflowType(point, opcua.pointOutput))
    .map(({ key, label }) => [key, 'opcua:' + label]);
  const pendingTypes = JSON.stringify(pending);
  const [resolvedCount, setResolvedCount] = useState(0);
  const latest = useLatest({ opcua, patch });
  const [retry, setRetry] = useState(0);
  const [failed, setFailed] = useState('');
  useEffect(() => {
    if (!source || readOnly || pendingTypes === '[]') return;
    let cancelled = false;
    setResolvedCount(0);
    const requested: [string, string][] = JSON.parse(pendingTypes);
    describePoints(
      requested.map(([, ref]) => ref),
      (batch) => api.discover(source.id, source.revision, '', batch),
      () => cancelled,
      setResolvedCount
    )
      .then((rows) => {
        if (cancelled || !latest.current) return;
        const known = new Map(
          rows
            .map(pointOf)
            .filter((point) => !!point)
            .map((point) => [point.key, point])
        );
        const descriptions = { ...latest.current.opcua.descriptions };
        for (const [key] of requested) {
          const point = known.get(key);
          descriptions[key] = {
            type: point && point.type !== 'unresolved' ? point.type : 'unsupported',
            ...(point?.unit && { unit: point.unit }),
          };
        }
        latest.current.patch({ descriptions });
      })
      .catch(() => {
        if (!cancelled) setFailed(pendingTypes);
      });
    return () => {
      cancelled = true;
    };
  }, [source, api, readOnly, pendingTypes, latest, retry]);
  return (
    <div className={styles['form-stack']}>
      <div className={styles.field}>
        <span>{t('SourceStream.source')}</span>
        <ComButton
          className={styles['source-choice']}
          disabled={readOnly}
          icon={<Plug size={16} />}
          onClick={() => setPicker(true)}
        >
          <span className={styles['source-name']}>{trigger.source?.name || t('SourceStream.chooseSource')}</span>
          <ChevronDown size={16} />
        </ComButton>
      </div>
      {picker && (
        <SourcePicker
          currentId={Number(id)}
          onClose={() => setPicker(false)}
          disabledReason={(item) => (isOpcuaClient(item) ? undefined : t('Acquisition.clientOnly'))}
          onSelect={(item) => {
            if (id !== String(item.id) || trigger.source?.configRevision !== item.configRevision) {
              setPrevious(undefined);
              onChange({
                ...trigger,
                source: workflowSource(item),
                opcua: {
                  ...opcua,
                  nodeIds: [],
                  discovery: undefined,
                  pointOutput: undefined,
                  descriptions: undefined,
                  namespaceUris: {},
                  samplingIntervalMs: item.document.opcua?.samplingIntervalMs ?? opcua.samplingIntervalMs,
                },
              });
            }
            setPicker(false);
          }}
        />
      )}
      {error && (
        <Alert
          type="error"
          message={t('SourceStream.loadFailed')}
          action={<ComButton onClick={refresh}>{t('SourceStream.refresh')}</ComButton>}
        />
      )}
      {source && (
        <>
          <div className={styles.field}>
            <span>{t('Acquisition.mode')}</span>
            {!source.document.opcua?.nodeIds?.length && (
              <Segmented
                block
                disabled={readOnly}
                options={[
                  { value: 'manual', label: t('Workflow.fixedPoints') },
                  { value: 'rule', label: t('Acquisition.rule') },
                ]}
                value={discovery ? 'rule' : 'manual'}
                onChange={(mode) => {
                  setPrevious(opcua);
                  onChange({
                    ...trigger,
                    opcua: {
                      ...(previous ?? {
                        nodeIds: [],
                        ...(mode === 'rule' && {
                          discovery: {
                            root: '',
                            namespaceUri: '',
                            prefix: '',
                            intervalMs: initialAcquisition.scanSeconds * 1000,
                            recursive: true,
                          },
                        }),
                      }),
                      method: opcua.method,
                      samplingIntervalMs: opcua.samplingIntervalMs,
                    },
                  });
                }}
              />
            )}
            <WorkflowOpcuaPointPicker
              key={`${source.id}:${source.revision}:${!!discovery}`}
              discovery={discovery}
              onFolder={({ id, namespaceUri }) =>
                discovery && patch({ discovery: { ...discovery, root: id, namespaceUri } })
              }
              source={source}
              selection={opcua}
              readOnly={readOnly}
              onChange={patch}
            />
          </div>
          {discovery && (
            <>
              <Checkbox
                disabled={readOnly}
                checked={discovery.recursive}
                onChange={(e) => patch({ discovery: { ...discovery, recursive: e.target.checked } })}
              >
                {t('Acquisition.subfolders')}
              </Checkbox>
              <div className={styles['acquisition-timing']}>
                <label className={styles.field}>
                  <span>{t('Acquisition.prefix')}</span>
                  <Input
                    aria-label={t('Acquisition.prefix')}
                    value={discovery.prefix}
                    disabled={readOnly}
                    onChange={(e) => patch({ discovery: { ...discovery, prefix: e.target.value } })}
                  />
                </label>
                <label className={styles.field}>
                  <span>{t('Acquisition.scan')}</span>
                  <InputNumber
                    aria-label={t('Acquisition.scan')}
                    min={1}
                    max={86400}
                    precision={0}
                    disabled={readOnly}
                    value={discovery.intervalMs / 1000}
                    onChange={(n) => patch({ discovery: { ...discovery, intervalMs: (n ?? 0) * 1000 } })}
                  />
                </label>
              </div>
            </>
          )}
          <div className={styles['acquisition-timing']}>
            <label className={styles.field}>
              <span>{t('Acquisition.method')}</span>
              <Select
                aria-label={t('Acquisition.method')}
                value={opcua.method}
                disabled={readOnly}
                options={(['subscribe', 'poll'] as const).map((value) => ({ value, label: t('Acquisition.' + value) }))}
                onChange={(method) => patch({ method })}
              />
            </label>
            <label className={styles.field}>
              <span>{t(opcua.method === 'poll' ? 'Acquisition.pollInterval' : 'Acquisition.sampling')}</span>
              <InputNumber
                aria-label={t(opcua.method === 'poll' ? 'Acquisition.pollInterval' : 'Acquisition.sampling')}
                value={opcua.samplingIntervalMs}
                min={100}
                max={60000}
                precision={0}
                disabled={readOnly}
                onChange={(ms) => patch({ samplingIntervalMs: ms ?? 0 })}
              />
            </label>
          </div>
          <PointOutputEditor
            resolving={
              pending.length && failed !== pendingTypes ? { done: resolvedCount, total: pending.length } : undefined
            }
            value={opcua.pointOutput}
            points={points}
            discoveryType={discovery ? 'declared' : undefined}
            disabled={readOnly}
            onChange={(pointOutput) => patch({ pointOutput })}
          />
          {failed === pendingTypes && (
            <div role="alert">
              {t('SourceStream.loadFailed')}
              <ComButton
                onClick={() => {
                  setFailed('');
                  setRetry((count) => count + 1);
                }}
              >
                {t('UnsMeta.retry')}
              </ComButton>
            </div>
          )}
        </>
      )}
    </div>
  );
}
