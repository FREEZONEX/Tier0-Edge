import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import { Alert, Checkbox, Form, Input, InputNumber, Segmented, Select, Spin, Switch } from 'antd';
import { isEqual } from 'lodash-es';
import { useLatest, useRequest } from 'ahooks';
import { describePoints } from './opcua-points';
import RecipientSelector, { recipientSubjects, selectedRecipients } from '@/components/notification-recipients';
import ComButton from '@/components/com-button';
import HelpTooltip from '@/components/help-tooltip';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { sameRuntimeInt64 } from '@/apis/core-api/runtime-int64';
import type { Source } from '@/apis/core-api/source-stream';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { ButtonPermission } from '@/common-types/button-permission';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';
import { MAX_PROGRAM_TIMEOUT_MS } from './program-document';
import { influxDestination } from './source-types';
import { validInfluxDestination } from './influx-write';
import SourcePicker from './SourcePicker';
import PointOutputEditor from './PointOutputEditor';
import { numericPolicy, pointOutputIssue, remapPointOutput } from './point-output';
import OpcuaPointWorkspace from './OpcuaPointWorkspace';
import {
  commonFolderPath,
  createFolderCache,
  directoryMembers,
  loadFolderRows,
  type Folder,
} from './opcua-folder-selection';
import OpcuaStorageMapping from './OpcuaStorageMapping';
import { activeMappingGroups, routedTableGroups, SINGLE_TABLE_KEY, suggestedTableGroups } from './opcua-table-groups';
import { draftNameErrors, planTableDrafts } from './opcua-table-plan';
import {
  acquisitionReady,
  opcuaOutputPoints,
  outputDiscoveryType,
  compatible,
  discoveryTypes,
  scalarNames,
  initialAcquisition,
  matchesPointType,
  isRecordTable,
  isPointTable,
  targetConfigured,
  type AcquisitionForm,
  pointOf,
  type Point,
} from './opcua-collection';
import WizardStepBar from './WizardStepBar';
import stepBarStyles from './wizard-step-bar.module.scss';
import styles from './opcua-collector.module.scss';

export default function OpcuaCollectionEditor({
  step,
  setStep,
  onStepReady,
  onTargetBusy,
  createdTables,
  form,
  timeoutMs,
  onTimeoutChange,
  name,
  onName,
  change,
  source,
  sourceError,
  loadingSource,
  refreshSource,
  hideNameField = false,
  disabled,
}: {
  step: number;
  setStep: (step: number) => void;
  onStepReady: (ready: boolean) => void;
  onTargetBusy: (busy: boolean) => void;
  createdTables: UnsMetadata[];
  form: AcquisitionForm;
  timeoutMs: number;
  onTimeoutChange: (timeoutMs: number) => void;
  name: string;
  onName: (name: string) => void;
  change: (form: AcquisitionForm) => void;
  source?: Source;
  sourceError?: Error;
  loadingSource: boolean;
  refreshSource: () => void;
  hideNameField?: boolean;
  disabled: boolean;
}) {
  const t = useTranslate();
  const fieldHelp = (label: string, hint: string) => (
    <ProtocolFieldHelp label={t(label)} hint={t('SourceStream.fieldHelp.' + hint)} />
  );
  const canCreate = useBaseStore(() => hasPermission(ButtonPermission['uns.metadataWrite']));
  const { api, loadMetadata, nodeId } = useSourceStreamScope();
  const fieldId = useId();
  const [picker, setPicker] = useState(false);
  const [folderBusy, setFolderBusy] = useState(false);
  const [verifiedFolder, setVerifiedFolder] = useState('');
  const previousMode = useRef<{ previous: AcquisitionForm; next: AcquisitionForm }>();
  const initialRuleScope = useRef<string>();
  const [mappingPoints, setMappingPoints] = useState<Point[]>();
  const metadata = useRequest(() => loadMetadata(), { refreshDeps: [loadMetadata] });
  const items = useMemo(() => {
    const ids = new Set((metadata.data ?? []).map((item) => item.id));
    return [...(metadata.data ?? []), ...createdTables.filter((item) => !ids.has(item.id))];
  }, [metadata.data, createdTables]);
  const matchesSource = sameRuntimeInt64(source?.id, form.sourceId);
  const current =
    !sourceError && source?.document && matchesSource && sameRuntimeInt64(source.configRevision, form.revision)
      ? source
      : undefined;
  const folderCache = useMemo(() => {
    if (!current) return;
    const cache = createFolderCache();
    const load = async (folder: Folder) => {
      const parent = current.document.opcua?.nodeIds?.length ? '' : 'opcua:' + folder.id;
      const { list, total } = await (form.mode === 'manual' ? api.browseOpcuaSelection : api.discover)(
        current.id,
        current.revision,
        parent
      );
      const rows = list ?? [];
      if (total > rows.length) throw Object.assign(new Error('Incomplete folder'), { code: 'previewLimit' });
      return rows;
    };
    return { directories: cache.directories, read: (folder: Folder) => loadFolderRows(cache, folder, load) };
  }, [api, current, form.mode]);
  const restricted = !!current?.document.opcua?.nodeIds?.length;
  const table = items.find((item) => item.id === form.target && item.kind === 'collection' && !item.deletedAt);
  // A Stream started from a Namespace Table can arrive with only its target ID populated.
  useEffect(() => {
    if (!table || form.storage || form.field || form.sample) return;
    const storage = isRecordTable(table.data) ? 'recordTable' : isPointTable(table.data) ? 'pointTable' : undefined;
    if (storage)
      change({
        ...form,
        storage,
        type: form.mode === 'rule' ? form.type || (storage === 'recordTable' ? 'declared' : '') : '',
      });
  }, [table, form, change]);
  const recordType = table?.data.recordSchema?.properties?.[form.field]?.type;
  const sampleType = table?.data.sampleSchema?.properties?.[form.sample]?.type;
  const valueType = sampleType ?? recordType;
  const changePoints = (next: AcquisitionForm) => {
    if (next.points === form.points || !next.pointOutput?.overrides) return change(next);
    const keys = new Map(next.points.map((point) => [point.key, point.key]));
    change({ ...next, pointOutput: remapPointOutput(next.pointOutput, keys) });
  };
  const patch = (fields: Partial<AcquisitionForm>) => changePoints({ ...form, ...fields });
  const scope = JSON.stringify([form.sourceId, form.revision, form.root, form.namespaceUri]);
  const browseReady = useCallback((ready: boolean) => setVerifiedFolder(ready ? scope : ''), [scope]);
  const sourceReady = !!current && !!name.trim();
  const outputPoints = useMemo(() => opcuaOutputPoints(form), [form]);
  const discoveryType = outputDiscoveryType(form);
  const pointsReady =
    sourceReady &&
    !pointOutputIssue(form.pointOutput, outputPoints, discoveryType) &&
    !folderBusy &&
    form.samplingMs >= 100 &&
    form.samplingMs <= 60000 &&
    (form.mode === 'manual'
      ? form.points.length > 0
      : !!form.type && !restricted && verifiedFolder === scope && form.scanSeconds >= 1 && form.scanSeconds <= 86400);
  useEffect(() => {
    if (step !== 1 || disabled || form.mode !== 'rule' || form.policy !== 'auto' || initialRuleScope.current === scope)
      return;
    initialRuleScope.current = scope;
    if (form.mapping || form.target) return;
    change({
      ...form,
      storage: 'recordTable',
      field: '',
      sample: '',
      type: form.type || 'declared',
      mapping: { depth: suggestedTableGroups(form.points).depth, targets: {} },
    });
  }, [step, scope, form, disabled, change]);
  useEffect(() => {
    if (
      step !== 1 ||
      form.mode !== 'manual' ||
      form.influx ||
      form.mapping ||
      !form.points.length ||
      disabled ||
      metadata.loading ||
      metadata.error
    )
      return;
    // Keep the explicit record/sample field bindings of legacy destinations.
    if (form.target && (!table || !isRecordTable(table.data))) return;
    const { depth, groups } = suggestedTableGroups(form.points);
    const single = !!form.target || groups.length < 2;
    const mapping: NonNullable<AcquisitionForm['mapping']> = {
      depth,
      ...(single && { single: true }),
      targets: form.target ? { [SINGLE_TABLE_KEY]: form.target } : {},
    };
    if (!form.target && canCreate) {
      mapping.drafts = planTableDrafts(
        single ? routedTableGroups(form.points, mapping) : groups,
        items,
        undefined,
        mapping.targets,
        '',
        name
      );
    }
    change({ ...form, target: '', storage: 'recordTable', type: '', field: '', sample: '', mapping });
  }, [step, form, table, disabled, metadata.loading, metadata.error, canCreate, items, name, change]);
  // Resolve only manual points that need type information for their output policy or scalar destination.
  const scalarTarget = step === 1 && (form.influx || (form.target && form.storage !== 'recordTable'));
  const pending =
    form.mode === 'manual'
      ? form.points
          .filter(
            (p) =>
              p.type === 'unresolved' &&
              (scalarTarget || numericPolicy(form.pointOutput?.overrides?.[p.key] ?? form.pointOutput?.policy))
          )
          .map((p) => p.ref)
      : [];
  const pendingTypes = JSON.stringify(pending);
  const [resolvedCount, setResolvedCount] = useState(0);
  const latest = useLatest({ form, change });
  const [failedTypes, setFailedTypes] = useState<string>();
  const [typeRetry, setTypeRetry] = useState(0);
  useEffect(() => {
    if (disabled || !current || pendingTypes === '[]') return;
    let cancelled = false;
    setResolvedCount(0);
    const refs: string[] = JSON.parse(pendingTypes);
    describePoints(
      refs,
      (batch) => api.discover(current.id, current.revision, '', batch),
      () => cancelled,
      setResolvedCount
    )
      .then((rows) => {
        if (cancelled || !latest.current) return;
        const types = new Map(
          rows
            .map(pointOf)
            .filter((point) => !!point)
            .map((point) => [point.key, point])
        );
        const { form: active, change: update } = latest.current;
        const requested = new Set(refs);
        update({
          ...active,
          points: active.points.map((point) =>
            point.type === 'unresolved' && requested.has(point.ref)
              ? {
                  ...point,
                  type: types.get(point.key)?.type ?? 'unsupported',
                  unit: types.get(point.key)?.unit ?? point.unit,
                }
              : point
          ),
        });
      })
      .catch(() => {
        if (!cancelled) setFailedTypes(pendingTypes);
      });
    return () => {
      cancelled = true;
    };
  }, [api, current, disabled, latest, pendingTypes, typeRetry]);
  const validTargets = useMemo(() => {
    if (!form.mapping) return targetConfigured(form, table);
    const { targets, drafts } = form.mapping;
    const groups = activeMappingGroups(form);
    if (Object.keys(draftNameErrors(groups, drafts, targets, items)).length) return false;
    const valid = new Set(
      items
        .filter((item) => item.kind === 'collection' && !item.deletedAt && !item.mountId && isRecordTable(item.data))
        .map((item) => item.id)
    );
    const folders = new Set(
      items.filter((item) => item.kind === 'folder' && !item.deletedAt && !item.mountId).map((item) => item.id)
    );
    return groups.every(({ key }) => {
      if (targets[key]) return valid.has(targets[key]);
      const draft = drafts?.[key];
      return canCreate && draft && (!draft.parentId || folders.has(draft.parentId));
    });
  }, [form, table, items, canCreate]);
  const ready = [
    pointsReady,
    sourceReady &&
      acquisitionReady(form, true) &&
      (!!form.influx || (!metadata.loading && !metadata.error && validTargets)),
  ][step];
  useEffect(() => onStepReady(ready), [ready, onStepReady]);

  const nameField = (
    <Form.Item label={t('SourceStream.name')} htmlFor={fieldId + '-name'} required>
      <Input
        id={fieldId + '-name'}
        value={name}
        onChange={(e) => {
          if (Array.from(e.target.value).length <= MAX_LENGTHS.name) onName(e.target.value);
        }}
      />
    </Form.Item>
  );
  const method = form.method ?? (form.mode === 'rule' ? 'poll' : 'subscribe');
  const samplingLabel = t(method === 'poll' ? 'Acquisition.pollInterval' : 'Acquisition.sampling');
  const switchPointMode = (mode: AcquisitionForm['mode']) => {
    const last = previousMode.current;
    const previous = last?.previous.mode === mode ? last.previous : undefined;
    let next: AcquisitionForm = { ...form, mode, influx: undefined };
    // Preserve destination-specific settings when toggling back without editing the mapping.
    if (
      previous &&
      (previous.influx ||
        form.influx ||
        (isEqual(form.mapping, last?.next.mapping) &&
          isEqual(form.points, last?.next.points) &&
          form.target === last?.next.target))
    ) {
      next = { ...previous, samplingMs: form.samplingMs, method: form.method };
    } else if (mode === 'rule') {
      const path = commonFolderPath(form.points);
      const root = path?.at(-1);
      next = {
        ...next,
        type: previous?.type || (form.target && form.storage !== 'recordTable' ? '' : 'declared'),
        root: root?.id ?? initialAcquisition.root,
        rootPath: path,
        namespaceUri: root?.namespaceUri ?? initialAcquisition.namespaceUri,
        policy: previous?.policy ?? 'auto',
        recursive: previous?.recursive ?? true,
      };
    } else {
      next.type = valueType ?? '';
    }
    previousMode.current = { previous: form, next };
    change(next);
  };

  const step1Controls =
    step === 0 && current ? (
      <>
        {!restricted && (
          <>
            <ProtocolFieldHelp
              label={t('Acquisition.mode')}
              hint={t('SourceStream.fieldHelp.opcua.pointMode')}
              showLabel={false}
            />
            <Segmented<AcquisitionForm['mode']>
              size="small"
              disabled={disabled}
              aria-label={t('Acquisition.mode')}
              value={form.mode}
              options={[
                { value: 'manual', label: t('Acquisition.select') },
                { value: 'rule', label: t('Acquisition.scheduled') },
              ]}
              onChange={switchPointMode}
            />
            <span className={stepBarStyles.controlDivider} aria-hidden="true" />
          </>
        )}
        <span className={stepBarStyles.inlineField}>
          <ProtocolFieldHelp
            label={t('Acquisition.method')}
            hint={t('SourceStream.fieldHelp.opcua.method')}
            showLabel={false}
          />
          <Select
            size="small"
            disabled={disabled}
            aria-label={t('Acquisition.method')}
            value={method}
            className={styles['inline-method']}
            options={(['subscribe', 'poll'] as const).map((value) => ({
              value,
              label: t('Acquisition.' + value),
            }))}
            onChange={(value) => patch({ method: value })}
          />
        </span>
        <span className={stepBarStyles.inlineField}>
          <ProtocolFieldHelp
            label={samplingLabel}
            hint={t(
              method === 'poll' ? 'SourceStream.fieldHelp.pollInterval' : 'SourceStream.fieldHelp.opcua.sampling'
            )}
            showLabel={false}
          />
          <InputNumber
            id={fieldId + '-sampling'}
            size="small"
            disabled={disabled}
            aria-label={samplingLabel}
            className={styles['inline-sampling']}
            min={100}
            max={60000}
            precision={0}
            addonAfter="ms"
            value={form.samplingMs}
            onChange={(n) => patch({ samplingMs: n ?? 0 })}
          />
        </span>
      </>
    ) : undefined;

  return (
    <div className={styles.collector}>
      <WizardStepBar
        current={step}
        onChange={setStep}
        items={[
          { title: t('Acquisition.mode'), disabled },
          { title: t('Acquisition.destination'), disabled: disabled || !pointsReady },
        ]}
        controls={step1Controls}
      />
      <Form
        layout="vertical"
        component="div"
        disabled={disabled}
        className={step === 0 ? styles.points : styles.destination}
      >
        {step === 0 && !hideNameField && <div className={styles.parameters}>{nameField}</div>}
        {(sourceError || (matchesSource && !current)) && (
          <Alert
            type="warning"
            message={t(
              sourceError
                ? 'SourceStream.loadFailed'
                : !source?.document
                  ? 'SourceStream.forbidden'
                  : 'Acquisition.reselect'
            )}
            action={sourceError && <ComButton onClick={refreshSource}>{t('SourceStream.refresh')}</ComButton>}
          />
        )}
        {loadingSource && !current && <Spin />}
        {current && folderCache && step === 0 && (
          <>
            {form.mode === 'rule' && (
              <div className={styles.rule}>
                <Form.Item label={fieldHelp('Acquisition.prefix', 'opcua.prefix')}>
                  <Input
                    value={form.prefix}
                    maxLength={128}
                    onChange={(event) =>
                      patch({ prefix: event.target.value, ...(form.policy === 'confirm' && { points: [] }) })
                    }
                  />
                </Form.Item>
                <Form.Item label={fieldHelp('SourceStream.nodeDataType', 'opcua.nodeType')}>
                  <Select
                    popupMatchSelectWidth={false}
                    labelRender={({ label, value }) => label ?? t('Acquisition.type.' + value)}
                    value={form.type || undefined}
                    disabled={disabled}
                    options={discoveryTypes(form).map((value) => ({
                      value,
                      label: scalarNames[value] ?? t('Acquisition.type.' + value),
                    }))}
                    onChange={(type) =>
                      patch({
                        type,
                        points:
                          form.policy === 'confirm'
                            ? []
                            : form.points.filter((p) => matchesPointType({ ...form, type }, p)),
                        field: recordType && compatible(type, recordType) ? form.field : '',
                        sample: sampleType && compatible(type, sampleType) ? form.sample : '',
                      })
                    }
                  />
                </Form.Item>
                <Form.Item label={fieldHelp('Acquisition.scan', 'opcua.scan')}>
                  <InputNumber
                    min={1}
                    max={86400}
                    precision={0}
                    addonAfter="s"
                    value={form.scanSeconds}
                    onChange={(n) => patch({ scanSeconds: n ?? 0 })}
                  />
                </Form.Item>
                <Form.Item label={fieldHelp('Acquisition.admit', 'opcua.admit')}>
                  <Select
                    value={form.policy}
                    options={[
                      { value: 'auto', label: t('Acquisition.auto') },
                      { value: 'confirm', label: t('Acquisition.confirm') },
                    ]}
                    onChange={(policy) =>
                      patch({
                        policy,
                        ...(policy === 'confirm' ? { recursive: false, points: [] } : {}),
                      })
                    }
                  />
                </Form.Item>
                <Form.Item className={styles['checkbox-item']} label=" ">
                  <span className={styles['label-with-help']}>
                    <Checkbox
                      checked={form.policy === 'auto' && !!form.recursive}
                      disabled={disabled || form.policy === 'confirm'}
                      onChange={(e) =>
                        patch({
                          recursive: e.target.checked,
                          points: form.points.filter((p) => e.target.checked || p.path?.at(-1)?.id === form.root),
                        })
                      }
                    >
                      {t('Acquisition.subfolders')}
                    </Checkbox>
                    {form.policy === 'confirm' && <HelpTooltip title={t('Acquisition.recursiveAutoOnlyHint')} />}
                  </span>
                </Form.Item>
              </div>
            )}
            <PointOutputEditor
              resolving={
                pending.length && failedTypes !== pendingTypes
                  ? { done: resolvedCount, total: pending.length }
                  : undefined
              }
              disabled={disabled}
              value={form.pointOutput}
              points={outputPoints}
              discoveryType={discoveryType}
              onChange={(pointOutput) => patch({ pointOutput })}
            />
            <OpcuaPointWorkspace
              key={[nodeId, current.id, current.revision, current.configRevision, form.mode].join(':')}
              folderCache={folderCache}
              source={current}
              form={form}
              disabled={disabled}
              onChange={changePoints}
              onBrowseReady={browseReady}
              onFolderBusy={setFolderBusy}
            />
          </>
        )}
        {failedTypes === pendingTypes && (
          <Alert
            type="error"
            message={t('SourceStream.loadFailed')}
            action={
              <ComButton
                onClick={() => {
                  setFailedTypes(undefined);
                  setTypeRetry((n) => n + 1);
                }}
              >
                {t('UnsMeta.retry')}
              </ComButton>
            }
          />
        )}
        {step === 1 && current && form.mode === 'manual' && (
          <Form.Item label={fieldHelp('Acquisition.destination', 'opcua.destination')}>
            <Segmented
              value={form.influx ? 'influx' : 'collection'}
              options={[
                { value: 'collection', label: t('UnsMeta.collection') },
                { value: 'influx', label: t('SourceStream.catalogName.influxdb') },
              ]}
              disabled={disabled}
              onChange={(value) =>
                patch({
                  influx:
                    value === 'influx'
                      ? { sourceId: 0, revision: 0, name: '', database: '', measurement: 'opcua' }
                      : undefined,
                  target: '',
                  storage: undefined,
                  mapping: undefined,
                  field: '',
                  sample: '',
                  type: '',
                })
              }
            />
          </Form.Item>
        )}
        {step === 1 && current && form.influx && (
          <>
            <Form.Item label={t('SourceStream.catalogName.influxdb')} required>
              <ComButton disabled={disabled} onClick={() => setPicker(true)}>
                {form.influx.name || t('Acquisition.influxConnection')}
              </ComButton>
            </Form.Item>
            {picker && (
              <SourcePicker
                onClose={() => setPicker(false)}
                disabledReason={(s) =>
                  !validInfluxDestination(influxDestination(s.document)) ||
                  (s.document.extensions?.influxdb2 &&
                    (!s.document.credentialRef || s.document.http?.authentication !== 'custom'))
                    ? t('Acquisition.influxConnection')
                    : undefined
                }
                onSelect={(s) => {
                  const destination = influxDestination(s.document);
                  if (!destination) return;
                  patch({
                    influx: {
                      ...destination,
                      measurement: form.influx!.measurement,
                      sourceId: s.id,
                      revision: s.configRevision,
                      name: s.name,
                    },
                  });
                  setPicker(false);
                }}
              />
            )}
            <Form.Item
              label={fieldHelp('Acquisition.measurement', 'opcua.measurement')}
              htmlFor={fieldId + '-measurement'}
              required
            >
              <Input
                id={fieldId + '-measurement'}
                value={form.influx.measurement}
                onChange={(e) => patch({ influx: { ...form.influx!, measurement: e.target.value } })}
              />
            </Form.Item>
            {pendingTypes === '[]' &&
              form.points.some((p) => !['number', 'integer', 'boolean', 'string'].includes(p.type)) && (
                <Alert type="warning" message={t('Acquisition.influxScalar')} />
              )}
          </>
        )}
        {step === 1 &&
          !form.influx &&
          current &&
          (metadata.error ? (
            <Alert
              type="error"
              message={t('UnsMeta.loadFailed')}
              action={<ComButton onClick={metadata.refresh}>{t('SourceStream.refresh')}</ComButton>}
            />
          ) : (
            <OpcuaStorageMapping
              form={form}
              name={name}
              items={items}
              table={table}
              disabled={disabled || metadata.loading}
              onSelectMappingPoints={() => setMappingPoints(form.points)}
              discovered={
                folderCache?.directories.has(form.root)
                  ? directoryMembers(folderCache.directories.get(form.root)!.rows).points
                  : undefined
              }
              onChange={change}
              onBusy={onTargetBusy}
              onCreated={(item) =>
                metadata.mutate((rows) => [...(rows ?? []).filter((row) => row.id !== item.id), item])
              }
            />
          ))}
        {step === 1 && (
          <section className={styles.notifications}>
            <div className={styles['notification-setting']}>
              <label htmlFor={fieldId + '-timeout'}>{fieldHelp('StreamReadme.timeout', 'opcua.runTimeout')}</label>
              <InputNumber
                id={fieldId + '-timeout'}
                min={0.001}
                max={MAX_PROGRAM_TIMEOUT_MS / 1000}
                addonAfter="s"
                value={timeoutMs / 1000}
                disabled={disabled}
                onChange={(seconds) => seconds !== null && onTimeoutChange(Math.round(seconds * 1000))}
              />
            </div>
            {current && !form.influx && (
              <div className={styles['notification-setting']}>
                <label htmlFor={fieldId + '-notifications'}>{t('SourceStream.structureNotifications')}</label>
                <Switch
                  id={fieldId + '-notifications'}
                  checked={!!form.structureNotifications}
                  disabled={disabled}
                  onChange={(checked) => patch({ structureNotifications: checked })}
                />
              </div>
            )}
            {current && !form.influx && form.structureNotifications && (
              <Form.Item required label={t('fleet.alarm.recipients')}>
                <RecipientSelector
                  disabled={disabled}
                  value={recipientSubjects(form.recipients)}
                  onChange={(value) => patch({ recipients: selectedRecipients(value) })}
                />
              </Form.Item>
            )}
          </section>
        )}
        {mappingPoints && step === 1 && current && folderCache && (
          <ProModal
            open
            width={1000}
            title={t('Acquisition.mappingPoints')}
            footer={undefined}
            okButtonProps={{ disabled: disabled || folderBusy }}
            onCancel={() => setMappingPoints(undefined)}
            onOk={() => {
              if (disabled || folderBusy || !form.mapping) return;
              const mapping =
                form.points.length || !mappingPoints.length
                  ? form.mapping
                  : { ...form.mapping, depth: suggestedTableGroups(mappingPoints).depth };
              changePoints({ ...form, points: mappingPoints, mapping });
              setMappingPoints(undefined);
            }}
          >
            <OpcuaPointWorkspace
              folderCache={folderCache}
              source={current}
              form={{ ...form, points: mappingPoints }}
              disabled={disabled}
              onChange={(next) => setMappingPoints(next.points)}
              onFolderBusy={setFolderBusy}
              mappingSelection
            />
          </ProModal>
        )}
      </Form>
    </div>
  );
}
