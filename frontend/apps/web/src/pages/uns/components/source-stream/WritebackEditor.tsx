import { hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useMemo, useState, type FC } from 'react';
import { Alert, Checkbox, Empty, Input, InputNumber, Select, Space, Spin, Switch, Tag } from 'antd';
import { Add, Folder, Renew, TrashCan } from '@carbon/icons-react';
import { ListTree } from 'lucide-react';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { isProgramDocument, type NativeResource, type Source } from '@/apis/core-api/source-stream';
import ComButton from '@/components/com-button';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import {
  defaultValueForKind,
  isWritableOpcuaResource,
  opcuaCandidateFromResource,
  protocolSupportsLiveReadback,
  resolveProtocolAdapter,
  type WritebackCandidate,
  type WritebackValueKind,
} from './protocol-adapters';
import { savedTagTable, type ModbusTableType, type S7AreaType, type S7WireType } from './tag-table-acquisition';
import {
  buildManualFieldbusTarget,
  fieldbusCandidateFromTagRow,
  sanitizeTargetId,
  targetFromCandidate,
  validateWritebackValue,
  writebackReady,
  type WritebackHttpMethod,
  type WritebackSpec,
  type WritebackTarget,
} from './writeback-program';
import LiveMqttTopicPicker from './LiveMqttTopicPicker';
import WritebackValueField from './WritebackValueField';
import WizardStepBar from './WizardStepBar';
import styles from './writeback.module.scss';

const HTTP_METHODS: WritebackHttpMethod[] = ['POST', 'PUT', 'PATCH', 'DELETE'];
const MANUAL_VALUE_KINDS: WritebackValueKind[] = ['number', 'integer', 'boolean', 'string', 'json'];
const MODBUS_WRITABLE_TABLES: { value: ModbusTableType; label: string }[] = [
  { value: 'holding-register', label: 'Holding Register (FC06/16)' },
  { value: 'coil', label: 'Coil (FC05/15)' },
];
const S7_AREAS: S7AreaType[] = ['db', 'merker', 'input', 'output'];
const S7_AREA_LABELS: Record<string, { key: string; fallback: string }> = {
  db: { key: 'Fieldbus.s7AreaDb', fallback: 'DB' },
  merker: { key: 'Fieldbus.s7AreaMerker', fallback: 'Merker (M)' },
  input: { key: 'Fieldbus.s7AreaInput', fallback: 'Input (I)' },
  output: { key: 'Fieldbus.s7AreaOutput', fallback: 'Output (Q)' },
};
const S7_WIRE_TYPES: S7WireType[] = [
  'bool',
  'byte',
  'int16',
  'uint16',
  'int32',
  'uint32',
  'float32',
  'float64',
  'string',
];
const KNX_DPTS = ['1.001', '5.001', '5.010', '9.001', '9.004', '9.007', '12.001', '13.001', '14.056'];
const BACNET_WRITABLE_OBJECTS = [
  { value: 1, label: 'Analog Output (AO)' },
  { value: 2, label: 'Analog Value (AV)' },
  { value: 4, label: 'Binary Output (BO)' },
  { value: 5, label: 'Binary Value (BV)' },
];

const WritebackEditor: FC<{
  source?: Source;
  spec: WritebackSpec;
  name: string;
  hideNameField?: boolean;
  step: number;
  setStep: (step: number) => void;
  onName: (name: string) => void;
  onChange: (spec: WritebackSpec) => void;
  onStepReady: (ready: boolean) => void;
  disabled?: boolean;
}> = ({
  source: initialSource,
  spec,
  name,
  hideNameField = false,
  step,
  setStep,
  onName,
  onChange,
  onStepReady,
  disabled = false,
}) => {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const [loadedSource, setLoadedSource] = useState<Source | undefined>(initialSource);
  const source = initialSource ?? loadedSource;

  useEffect(() => {
    if (initialSource || !spec.sourceId) return;
    let alive = true;
    sourceStreamApi
      .source(spec.sourceId)
      .then((item) => {
        if (alive) setLoadedSource(item);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [initialSource, spec.sourceId, sourceStreamApi]);

  const adapter = useMemo(() => resolveProtocolAdapter(source), [source]);
  const supportsReadback = protocolSupportsLiveReadback(spec.protocol);

  // OPC UA online browse state
  const [browsePath, setBrowsePath] = useState<{ id: string; name: string }[]>([{ id: 'i=85', name: 'Objects' }]);
  const [browseItems, setBrowseItems] = useState<NativeResource[]>([]);
  const [browsing, setBrowsing] = useState(false);
  const [browseError, setBrowseError] = useState(false);

  const currentFolder = browsePath[browsePath.length - 1]?.id ?? 'i=85';

  const loadOpcuaFolder = async (parentId: string) => {
    if (!source || !spec.sourceId || spec.transport !== 'opcua-variable') return;
    setBrowsing(true);
    setBrowseError(false);
    try {
      const result = await sourceStreamApi.discover(source.id, source.revision, parentId);
      setBrowseItems(result?.list ?? []);
    } catch {
      setBrowseError(true);
      setBrowseItems([]);
    } finally {
      setBrowsing(false);
    }
  };

  useEffect(() => {
    if (spec.transport === 'opcua-variable' && source && hasRuntimeID(source.id)) {
      loadOpcuaFolder(currentFolder);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [source?.id, source?.revision, spec.transport, currentFolder]);

  // Manual target add inputs (OPC UA NodeId / MQTT topic / HTTP endpoint)
  const [manualAddress, setManualAddress] = useState('');
  const [manualLabel, setManualLabel] = useState('');
  const [manualKind, setManualKind] = useState<WritebackValueKind>(
    spec.transport === 'mqtt-publish' || spec.transport === 'http-request' ? 'json' : 'number'
  );
  const [manualMethod, setManualMethod] = useState<WritebackHttpMethod>('POST');
  const [mqttPickerOpen, setMqttPickerOpen] = useState(false);

  // Manual fieldbus target inputs (Modbus TCP / S7 / KNX / BACnet)
  const [fbPointId, setFbPointId] = useState('');
  const [fbLabel, setFbLabel] = useState('');
  const [fbUnit, setFbUnit] = useState('');
  const [fbModbusTable, setFbModbusTable] = useState<ModbusTableType>('holding-register');
  const [fbModbusAddr, setFbModbusAddr] = useState<number>(0);
  const [fbModbusQty, setFbModbusQty] = useState<number>(1);
  const [fbModbusUnitId, setFbModbusUnitId] = useState<number | undefined>();
  const [fbS7Area, setFbS7Area] = useState<S7AreaType>('db');
  const [fbS7Db, setFbS7Db] = useState<number>(1);
  const [fbS7Start, setFbS7Start] = useState<number>(0);
  const [fbS7Type, setFbS7Type] = useState<S7WireType>('float32');
  const [fbKnxGroup, setFbKnxGroup] = useState('1/0/1');
  const [fbKnxDpt, setFbKnxDpt] = useState('1.001');
  const [fbBacnetType, setFbBacnetType] = useState<number>(1);
  const [fbBacnetInst, setFbBacnetInst] = useState<number>(0);
  const [fbBacnetProp, setFbBacnetProp] = useState<number>(85);

  // Discover writable fieldbus points from existing Collect Tag Table Streams on the same Source
  const [streamCandidates, setStreamCandidates] = useState<WritebackCandidate[]>([]);
  const [loadingStreamCandidates, setLoadingStreamCandidates] = useState(false);

  useEffect(() => {
    const isFieldbus = spec.transport === 'modbus-range' || spec.transport === 'fieldbus-point';
    if (!isFieldbus || !spec.sourceId || !adapter.capabilities.supportsManualTargetInput) return;
    let alive = true;
    const handle = window.setTimeout(() => {
      setLoadingStreamCandidates(true);
      sourceStreamApi
        .streams({ sourceId: spec.sourceId, page: 1, size: 100 })
        .then((res) => {
          if (!alive) return;
          const discovered: WritebackCandidate[] = [];
          for (const st of res.list ?? []) {
            const doc = hasRuntimeID(st.activeVersion) && st.activeDocument ? st.activeDocument : st.document;
            if (!doc || !isProgramDocument(doc)) continue;
            const tableSpec = savedTagTable(doc);
            if (!tableSpec || tableSpec.protocol !== spec.protocol) continue;
            for (const tag of tableSpec.tags) {
              const cand = fieldbusCandidateFromTagRow(spec.protocol, tag, st.name);
              if (cand) discovered.push(cand);
            }
          }
          setStreamCandidates(discovered);
        })
        .catch(() => {
          if (alive) setStreamCandidates([]);
        })
        .finally(() => {
          if (alive) setLoadingStreamCandidates(false);
        });
    }, 0);
    return () => {
      alive = false;
      window.clearTimeout(handle);
    };
  }, [spec.sourceId, spec.protocol, spec.transport, sourceStreamApi, adapter]);

  const builtInCandidates = useMemo(() => {
    const base = source ? adapter.listWritableCandidates(source) : [];
    if (!adapter.capabilities.supportsManualTargetInput) return base;
    const byRef = new Map<string, WritebackCandidate>();
    for (const c of base) byRef.set(c.resourceRef, c);
    for (const c of streamCandidates) {
      if (!byRef.has(c.resourceRef)) byRef.set(c.resourceRef, c);
    }
    return [...byRef.values()];
  }, [source, adapter, streamCandidates]);

  const selectedRefs = useMemo(() => new Set(spec.targets.map((item) => item.resourceRef)), [spec.targets]);

  const addManualFieldbusTarget = () => {
    if (disabled) return;
    const existing = new Set(spec.targets.map((item) => item.id));
    const target = buildManualFieldbusTarget(
      spec.protocol,
      {
        pointId: fbPointId,
        label: fbLabel,
        unit: fbUnit,
        modbusTable: fbModbusTable,
        modbusAddress: fbModbusAddr,
        modbusQuantity: fbModbusQty,
        modbusUnitId: fbModbusUnitId,
        s7Area: fbS7Area,
        s7DbNumber: fbS7Db,
        s7Start: fbS7Start,
        s7DataType: fbS7Type,
        knxGroupAddress: fbKnxGroup,
        knxDpt: fbKnxDpt,
        bacnetObjectType: fbBacnetType,
        bacnetInstance: fbBacnetInst,
        bacnetProperty: fbBacnetProp,
      },
      existing
    );
    if (!target || selectedRefs.has(target.resourceRef)) return;
    onChange({ ...spec, targets: [...spec.targets, target] });
    setFbPointId('');
    setFbLabel('');
    setFbUnit('');
  };

  const step0Ready = !!name.trim() && spec.targets.length > 0;
  const step1Ready = !!name.trim() && writebackReady(spec);

  useEffect(() => {
    onStepReady(step === 0 ? step0Ready : step1Ready);
  }, [step, step0Ready, step1Ready, onStepReady]);

  const toggleCandidate = (candidate: WritebackCandidate) => {
    if (disabled) return;
    if (selectedRefs.has(candidate.resourceRef)) {
      onChange({ ...spec, targets: spec.targets.filter((item) => item.resourceRef !== candidate.resourceRef) });
      return;
    }
    const existing = new Set(spec.targets.map((item) => item.id));
    onChange({ ...spec, targets: [...spec.targets, targetFromCandidate(candidate, existing)] });
  };

  const addManualTarget = () => {
    if (disabled) return;
    const raw = manualAddress.trim();
    if (!raw) return;
    const existing = new Set(spec.targets.map((item) => item.id));
    if (spec.transport === 'opcua-variable') {
      const resourceRef = raw.startsWith('opcua:') ? raw : `opcua:${raw}`;
      if (selectedRefs.has(resourceRef)) return;
      const label = manualLabel.trim() || raw.replace(/^opcua:/, '');
      const target: WritebackTarget = {
        id: sanitizeTargetId(label, existing),
        label,
        resourceRef,
        valueKind: manualKind,
        defaultValue: defaultValueForKind(manualKind),
        allowOverride: true,
      };
      onChange({ ...spec, targets: [...spec.targets, target] });
      setManualAddress('');
      setManualLabel('');
      return;
    }
    if (spec.transport === 'mqtt-publish') {
      const topic = raw.replace(/^mqtt:/, '');
      if (!topic || topic.includes('+') || topic.includes('#')) return;
      const resourceRef = `mqtt:${topic}`;
      if (selectedRefs.has(resourceRef)) return;
      const label = manualLabel.trim() || topic;
      const target: WritebackTarget = {
        id: sanitizeTargetId(label, existing),
        label,
        resourceRef,
        valueKind: manualKind,
        defaultValue: defaultValueForKind(manualKind),
        allowOverride: true,
      };
      onChange({ ...spec, targets: [...spec.targets, target] });
      setManualAddress('');
      setManualLabel('');
      return;
    }
    if (spec.transport === 'http-request') {
      const path = raw.startsWith('/') ? raw : `/${raw}`;
      const resourceRef = `http:${manualMethod}:${path}`;
      const label = manualLabel.trim() || `${manualMethod} ${path}`;
      const target: WritebackTarget = {
        id: sanitizeTargetId(label, existing),
        label,
        resourceRef,
        valueKind: 'json',
        defaultValue: {},
        allowOverride: true,
        httpMethod: manualMethod,
        httpPath: path,
      };
      onChange({ ...spec, targets: [...spec.targets, target] });
      setManualAddress('');
      setManualLabel('');
    }
  };

  const updateTarget = (index: number, patch: Partial<WritebackTarget>) => {
    if (disabled) return;
    const next = spec.targets.map((item, idx) => (idx === index ? { ...item, ...patch } : item));
    onChange({ ...spec, targets: next });
  };

  const removeTarget = (index: number) => {
    if (disabled) return;
    onChange({ ...spec, targets: spec.targets.filter((_, idx) => idx !== index) });
  };

  const opcuaFolders = useMemo(
    () => browseItems.filter((item) => Number(item.metadata?.nodeClass) === 1),
    [browseItems]
  );
  const opcuaWritableNodes = useMemo(
    () => browseItems.filter(isWritableOpcuaResource).map(opcuaCandidateFromResource),
    [browseItems]
  );

  return (
    <div className={styles['wizard-shell']}>
      <WizardStepBar
        current={step}
        onChange={(next) => {
          if (next === 0 || step0Ready) setStep(next);
        }}
        items={[
          { title: t('Writeback.stepTargets'), disabled },
          { title: t('Writeback.stepValues'), disabled: disabled || !step0Ready },
        ]}
        controls={
          step === 0 && spec.targets.length > 0 ? (
            <Tag bordered={false} style={{ marginInlineEnd: 0 }}>
              {t('Writeback.targetCountTag', { count: spec.targets.length })}
            </Tag>
          ) : undefined
        }
      />
      <div className={styles['writeback-root']}>
        {step === 0 && (
          <>
            {!hideNameField && (
              <div className={styles.parameters}>
                <label className={`${styles.field} ${styles['param-name']}`}>
                  <span className={styles['field-label']}>{t('SourceStream.name')}</span>
                  <Input
                    value={name}
                    disabled={disabled}
                    aria-label={t('SourceStream.name')}
                    count={{ max: MAX_LENGTHS.name, strategy: (v) => Array.from(v).length }}
                    onChange={(event) => {
                      const val = event.target.value;
                      if (Array.from(val).length <= MAX_LENGTHS.name) onName(val);
                    }}
                  />
                </label>
              </div>
            )}

            {spec.transport === 'opcua-variable' && (
              <div className={styles['section-card']}>
                <div className={styles['section-header']}>
                  <span className={styles['section-title']}>
                    {t('Writeback.browseWritableNodes')}
                    <HelpTooltip title={t('Writeback.opcuaWritableHint')} />
                  </span>
                  <ComButton
                    size="small"
                    icon={<Renew />}
                    loading={browsing}
                    onClick={() => loadOpcuaFolder(currentFolder)}
                  >
                    {t('SourceStream.refresh')}
                  </ComButton>
                </div>
                <div className={styles['browse-breadcrumb']}>
                  {browsePath.map((node, idx) => (
                    <Space key={node.id} size={4}>
                      {idx > 0 && <span>/</span>}
                      <ComButton
                        size="small"
                        type={idx === browsePath.length - 1 ? 'default' : 'link'}
                        onClick={() => setBrowsePath(browsePath.slice(0, idx + 1))}
                      >
                        {node.name}
                      </ComButton>
                    </Space>
                  ))}
                </div>
                {browseError && <Alert type="warning" showIcon message={t('Writeback.browseFailed')} />}
                <Spin spinning={browsing}>
                  <div className={styles['candidate-list']}>
                    {opcuaFolders.map((folder) => {
                      const nodeId = String(folder.metadata?.nodeId ?? folder.id.replace(/^opcua:/, ''));
                      return (
                        <div
                          key={folder.id}
                          className={styles['candidate-row']}
                          onClick={() => setBrowsePath([...browsePath, { id: nodeId, name: folder.name || nodeId }])}
                        >
                          <div className={styles['candidate-main']}>
                            <Folder size={16} />
                            <div className={styles['candidate-meta']}>
                              <span className={styles['candidate-name']}>{folder.name || nodeId}</span>
                              <span className={styles['candidate-ref']}>{nodeId}</span>
                            </div>
                          </div>
                          <Tag>{t('Writeback.folder')}</Tag>
                        </div>
                      );
                    })}
                    {opcuaWritableNodes.map((candidate) => {
                      const checked = selectedRefs.has(candidate.resourceRef);
                      return (
                        <div
                          key={candidate.resourceRef}
                          className={`${styles['candidate-row']} ${checked ? styles['candidate-row-selected'] : ''}`}
                          onClick={() => toggleCandidate(candidate)}
                        >
                          <div className={styles['candidate-main']}>
                            <Checkbox checked={checked} disabled={disabled} />
                            <div className={styles['candidate-meta']}>
                              <span className={styles['candidate-name']}>{candidate.label}</span>
                              <span className={styles['candidate-ref']}>{candidate.detail}</span>
                            </div>
                          </div>
                          <Space size={4}>
                            {candidate.dataType && <Tag>{candidate.dataType}</Tag>}
                            <Tag color="green">{t('Writeback.writableTag')}</Tag>
                          </Space>
                        </div>
                      );
                    })}
                    {!browsing && opcuaFolders.length === 0 && opcuaWritableNodes.length === 0 && (
                      <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('Writeback.noWritableInFolder')} />
                    )}
                  </div>
                </Spin>
              </div>
            )}

            {(spec.transport === 'modbus-range' ||
              spec.transport === 'fieldbus-point' ||
              spec.transport === 'sql-target') && (
              <>
                <div className={styles['section-card']}>
                  <div className={styles['section-header']}>
                    <span className={styles['section-title']}>
                      {t(
                        spec.transport === 'sql-target'
                          ? 'SourceStream.odbc.targets'
                          : 'Writeback.selectDeclaredTargets'
                      )}
                      <Tag>{spec.transport === 'sql-target' ? 'ODBC' : spec.protocol}</Tag>
                    </span>
                  </div>
                  <Spin spinning={loadingStreamCandidates}>
                    {builtInCandidates.length === 0 ? (
                      <Alert
                        type="info"
                        showIcon
                        message={t(
                          adapter.capabilities.supportsManualTargetInput
                            ? 'Writeback.noStreamOrSourceTargets'
                            : 'Writeback.noDeclaredWritableTargets'
                        )}
                      />
                    ) : (
                      <div className={styles['candidate-list']}>
                        {builtInCandidates.map((candidate) => {
                          const checked = selectedRefs.has(candidate.resourceRef);
                          return (
                            <div
                              key={candidate.resourceRef}
                              className={`${styles['candidate-row']} ${checked ? styles['candidate-row-selected'] : ''}`}
                              onClick={() => toggleCandidate(candidate)}
                            >
                              <div className={styles['candidate-main']}>
                                <Checkbox checked={checked} disabled={disabled} />
                                <div className={styles['candidate-meta']}>
                                  <span className={styles['candidate-name']}>{candidate.label}</span>
                                  <span className={styles['candidate-ref']}>
                                    {candidate.resourceRef} · {candidate.detail}
                                    {candidate.sourceStreamName
                                      ? ` · ${t('Writeback.importedFromStream', { stream: candidate.sourceStreamName })}`
                                      : ''}
                                  </span>
                                </div>
                              </div>
                              <Space size={4}>
                                {candidate.dataType && <Tag>{candidate.dataType}</Tag>}
                                <Tag color="green">{t('Writeback.writableTag')}</Tag>
                              </Space>
                            </div>
                          );
                        })}
                      </div>
                    )}
                  </Spin>
                </div>

                {adapter.capabilities.supportsManualTargetInput && (
                  <div className={styles['section-card']}>
                    <span className={styles['section-title']}>{t('Writeback.addFieldbusPoint')}</span>
                    <div className={styles['fieldbus-add-grid']}>
                      <label className={styles.field}>
                        <span className={styles['field-label']}>{t('Fieldbus.pointId')}</span>
                        <Input
                          disabled={disabled}
                          placeholder="setpoint"
                          value={fbPointId}
                          onChange={(e) => setFbPointId(e.target.value)}
                        />
                      </label>
                      <label className={styles.field}>
                        <span className={styles['field-label']}>{t('Writeback.displayLabel')}</span>
                        <Input
                          disabled={disabled}
                          placeholder={t('Writeback.displayLabelPlaceholder')}
                          value={fbLabel}
                          onChange={(e) => setFbLabel(e.target.value)}
                        />
                      </label>

                      {spec.protocol === 'modbus-tcp' && (
                        <>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('TagTable.colType')}</span>
                            <Select
                              disabled={disabled}
                              value={fbModbusTable}
                              options={MODBUS_WRITABLE_TABLES}
                              onChange={(v) => setFbModbusTable(v)}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('TagTable.colAddress')}</span>
                            <InputNumber
                              disabled={disabled}
                              min={0}
                              max={65535}
                              precision={0}
                              style={{ width: '100%' }}
                              value={fbModbusAddr}
                              onChange={(v) => v !== null && setFbModbusAddr(v)}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.quantity', {}, 'Quantity')}</span>
                            <InputNumber
                              disabled={disabled}
                              min={1}
                              max={fbModbusTable === 'coil' ? 1968 : 123}
                              precision={0}
                              style={{ width: '100%' }}
                              value={fbModbusQty}
                              onChange={(v) => v !== null && setFbModbusQty(v)}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.unitId', {}, 'Unit ID')}</span>
                            <InputNumber
                              disabled={disabled}
                              min={1}
                              max={247}
                              precision={0}
                              style={{ width: '100%' }}
                              placeholder={t('Writeback.optional')}
                              value={fbModbusUnitId}
                              onChange={(v) => setFbModbusUnitId(v ?? undefined)}
                            />
                          </label>
                        </>
                      )}

                      {spec.protocol === 's7' && (
                        <>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.s7Area')}</span>
                            <Select
                              disabled={disabled}
                              value={fbS7Area}
                              options={S7_AREAS.map((a) => ({
                                value: a,
                                label: t(S7_AREA_LABELS[a].key, {}, S7_AREA_LABELS[a].fallback),
                              }))}
                              onChange={setFbS7Area}
                            />
                          </label>
                          {fbS7Area === 'db' && (
                            <label className={styles.field}>
                              <span className={styles['field-label']}>{t('Fieldbus.s7DbNumber', {}, 'DB #')}</span>
                              <InputNumber
                                disabled={disabled}
                                min={1}
                                max={65535}
                                precision={0}
                                style={{ width: '100%' }}
                                value={fbS7Db}
                                onChange={(v) => v !== null && setFbS7Db(v)}
                              />
                            </label>
                          )}
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.startByte')}</span>
                            <InputNumber
                              disabled={disabled}
                              min={0}
                              max={65535}
                              precision={0}
                              style={{ width: '100%' }}
                              value={fbS7Start}
                              onChange={(v) => v !== null && setFbS7Start(v)}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.dataType')}</span>
                            <Select
                              disabled={disabled}
                              value={fbS7Type}
                              options={S7_WIRE_TYPES.map((dt) => ({ value: dt, label: dt }))}
                              onChange={setFbS7Type}
                            />
                          </label>
                        </>
                      )}

                      {spec.protocol === 'knxnet-ip' && (
                        <>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.knxGroupAddress')}</span>
                            <Input
                              disabled={disabled}
                              placeholder="1/0/1"
                              value={fbKnxGroup}
                              onChange={(e) => setFbKnxGroup(e.target.value)}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>DPT</span>
                            <Select
                              disabled={disabled}
                              value={fbKnxDpt}
                              options={KNX_DPTS.map((d) => ({ value: d, label: `DPT ${d}` }))}
                              onChange={setFbKnxDpt}
                            />
                          </label>
                        </>
                      )}

                      {spec.protocol === 'bacnet-ip' && (
                        <>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.bacnetObjectType')}</span>
                            <Select
                              disabled={disabled}
                              value={fbBacnetType}
                              options={BACNET_WRITABLE_OBJECTS}
                              onChange={setFbBacnetType}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.bacnetInstance')}</span>
                            <InputNumber
                              disabled={disabled}
                              min={0}
                              max={4194302}
                              precision={0}
                              style={{ width: '100%' }}
                              value={fbBacnetInst}
                              onChange={(v) => v !== null && setFbBacnetInst(v)}
                            />
                          </label>
                          <label className={styles.field}>
                            <span className={styles['field-label']}>{t('Fieldbus.bacnetProperty')}</span>
                            <InputNumber
                              disabled={disabled}
                              min={1}
                              max={255}
                              precision={0}
                              style={{ width: '100%' }}
                              value={fbBacnetProp}
                              onChange={(v) => v !== null && setFbBacnetProp(v)}
                            />
                          </label>
                        </>
                      )}

                      <label className={styles.field}>
                        <span className={styles['field-label']}>{t('Fieldbus.unit')}</span>
                        <Input
                          disabled={disabled}
                          placeholder="°C"
                          value={fbUnit}
                          onChange={(e) => setFbUnit(e.target.value)}
                        />
                      </label>

                      <ComButton
                        type="default"
                        icon={<Add />}
                        disabled={disabled || !fbPointId.trim()}
                        onClick={addManualFieldbusTarget}
                      >
                        {t('Writeback.addTarget')}
                      </ComButton>
                    </div>
                  </div>
                )}
              </>
            )}

            {spec.transport === 'mqtt-publish' && builtInCandidates.length > 0 && (
              <div className={styles['section-card']}>
                <span className={styles['section-title']}>{t('Writeback.declaredTopics')}</span>
                <div className={styles['candidate-list']}>
                  {builtInCandidates.map((candidate) => {
                    const checked = selectedRefs.has(candidate.resourceRef);
                    return (
                      <div
                        key={candidate.resourceRef}
                        className={`${styles['candidate-row']} ${checked ? styles['candidate-row-selected'] : ''}`}
                        onClick={() => toggleCandidate(candidate)}
                      >
                        <div className={styles['candidate-main']}>
                          <Checkbox checked={checked} disabled={disabled} />
                          <div className={styles['candidate-meta']}>
                            <span className={styles['candidate-name']}>{candidate.label}</span>
                            <span className={styles['candidate-ref']}>{candidate.resourceRef}</span>
                          </div>
                        </div>
                      </div>
                    );
                  })}
                </div>
              </div>
            )}

            {(spec.transport === 'opcua-variable' ||
              spec.transport === 'mqtt-publish' ||
              spec.transport === 'http-request') && (
              <div className={styles['section-card']}>
                <div className={styles['section-header']}>
                  <span className={styles['section-title']}>
                    {t(
                      spec.transport === 'opcua-variable'
                        ? 'Writeback.addNodeManually'
                        : spec.transport === 'mqtt-publish'
                          ? 'Writeback.addMqttTopic'
                          : 'Writeback.addHttpCommand'
                    )}
                  </span>
                  {spec.transport === 'mqtt-publish' && source?.document?.role === 'server' && (
                    <ComButton
                      size="small"
                      icon={<ListTree size={14} />}
                      disabled={disabled}
                      onClick={() => setMqttPickerOpen(true)}
                    >
                      {t('MqttPicker.browseLiveTopics')}
                    </ComButton>
                  )}
                </div>
                <div className={styles['manual-add-grid']}>
                  {spec.transport === 'http-request' ? (
                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Workflow.method')}</span>
                      <Select
                        disabled={disabled}
                        value={manualMethod}
                        onChange={setManualMethod}
                        options={HTTP_METHODS.map((m) => ({ value: m, label: m }))}
                      />
                    </label>
                  ) : (
                    <label className={styles.field}>
                      <span className={styles['field-label']}>
                        {t(spec.transport === 'opcua-variable' ? 'Writeback.nodeIdLabel' : 'Writeback.topicLabel')}
                      </span>
                      <Input
                        disabled={disabled}
                        placeholder={
                          spec.transport === 'opcua-variable' ? 'ns=2;s=Tank.ValveOpen' : 'factory/line1/cmd'
                        }
                        value={manualAddress}
                        onChange={(e) => setManualAddress(e.target.value)}
                      />
                    </label>
                  )}

                  {spec.transport === 'http-request' ? (
                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Workflow.requestPath')}</span>
                      <Input
                        disabled={disabled}
                        placeholder="/api/v1/commands"
                        value={manualAddress}
                        onChange={(e) => setManualAddress(e.target.value)}
                      />
                    </label>
                  ) : (
                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Writeback.displayLabel')}</span>
                      <Input
                        disabled={disabled}
                        placeholder={t('Writeback.displayLabelPlaceholder')}
                        value={manualLabel}
                        onChange={(e) => setManualLabel(e.target.value)}
                      />
                    </label>
                  )}

                  {spec.transport !== 'http-request' ? (
                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Writeback.valueType')}</span>
                      <Select
                        disabled={disabled}
                        value={manualKind}
                        onChange={setManualKind}
                        options={MANUAL_VALUE_KINDS.map((kind) => ({
                          value: kind,
                          label: t(`Writeback.type.${kind}`),
                        }))}
                      />
                    </label>
                  ) : (
                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Writeback.displayLabel')}</span>
                      <Input
                        disabled={disabled}
                        placeholder={t('Writeback.displayLabelPlaceholder')}
                        value={manualLabel}
                        onChange={(e) => setManualLabel(e.target.value)}
                      />
                    </label>
                  )}

                  <ComButton
                    type="default"
                    icon={<Add />}
                    disabled={disabled || !manualAddress.trim()}
                    onClick={addManualTarget}
                  >
                    {t('Writeback.addTarget')}
                  </ComButton>
                </div>
              </div>
            )}

            <div className={styles['section-card']}>
              <div className={styles['section-header']}>
                <span className={styles['section-title']}>
                  {t('Writeback.selectedTargets', { count: spec.targets.length })}
                </span>
              </div>
              {spec.targets.length === 0 ? (
                <Alert type="info" showIcon message={t('Writeback.selectAtLeastOne')} />
              ) : (
                <div className={styles['selected-chips']}>
                  {spec.targets.map((target, idx) => (
                    <Tag
                      key={target.id}
                      closable={!disabled}
                      onClose={(event) => {
                        event.preventDefault();
                        removeTarget(idx);
                      }}
                    >
                      {target.label} ({target.resourceRef})
                    </Tag>
                  ))}
                </div>
              )}
            </div>
          </>
        )}

        {step === 1 && (
          <>
            <div className={styles['options-bar']}>
              {supportsReadback && (
                <label className={styles['option-toggle']}>
                  <Switch
                    size="small"
                    disabled={disabled}
                    checked={spec.verifyReadback}
                    onChange={(verifyReadback) => onChange({ ...spec, verifyReadback })}
                  />
                  <span>{t('Writeback.verifyReadback')}</span>
                </label>
              )}
              <label className={styles['option-toggle']}>
                <Switch
                  size="small"
                  disabled={disabled}
                  checked={spec.requireConfirm}
                  onChange={(requireConfirm) => onChange({ ...spec, requireConfirm })}
                />
                <span>{t('Writeback.requireConfirm')}</span>
              </label>
              <label className={styles['option-toggle']}>
                <Switch
                  size="small"
                  disabled={disabled}
                  checked={spec.requireReason}
                  onChange={(requireReason) => onChange({ ...spec, requireReason })}
                />
                <span>{t('Writeback.requireReason')}</span>
              </label>
            </div>

            {spec.targets.map((target, idx) => {
              const numericBoundsSupported =
                target.valueKind === 'number' || target.valueKind === 'integer' || target.valueKind === 'uint16-array';
              const inverted =
                numericBoundsSupported &&
                typeof target.min === 'number' &&
                typeof target.max === 'number' &&
                target.min > target.max;
              const issue = inverted ? undefined : validateWritebackValue(target, target.defaultValue);
              return (
                <div key={target.id} className={styles['target-card']}>
                  <div className={styles['section-header']}>
                    <Space wrap>
                      <strong>{target.label}</strong>
                      <span className={styles['mono-pill']}>{target.resourceRef}</span>
                      {target.dataType && <Tag>{target.dataType}</Tag>}
                      {target.unit && <Tag color="blue">{target.unit}</Tag>}
                    </Space>
                    <ComButton
                      size="small"
                      type="text"
                      danger
                      icon={<TrashCan />}
                      disabled={disabled || spec.targets.length <= 1}
                      onClick={() => removeTarget(idx)}
                    >
                      {t('common.delete')}
                    </ComButton>
                  </div>

                  <div className={styles['target-grid']}>
                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Writeback.displayLabel')}</span>
                      <Input
                        disabled={disabled}
                        value={target.label}
                        onChange={(e) => updateTarget(idx, { label: e.target.value })}
                      />
                    </label>

                    {spec.transport === 'http-request' && (
                      <>
                        <label className={styles.field}>
                          <span className={styles['field-label']}>{t('Workflow.method')}</span>
                          <Select
                            disabled={disabled}
                            value={target.httpMethod ?? 'POST'}
                            options={HTTP_METHODS.map((m) => ({ value: m, label: m }))}
                            onChange={(httpMethod) =>
                              updateTarget(idx, {
                                httpMethod,
                                resourceRef: `http:${httpMethod}:${target.httpPath ?? '/'}`,
                              })
                            }
                          />
                        </label>
                        <label className={styles.field}>
                          <span className={styles['field-label']}>{t('Workflow.requestPath')}</span>
                          <Input
                            disabled={disabled}
                            value={target.httpPath ?? '/'}
                            onChange={(e) =>
                              updateTarget(idx, {
                                httpPath: e.target.value,
                                resourceRef: `http:${target.httpMethod ?? 'POST'}:${e.target.value}`,
                              })
                            }
                          />
                        </label>
                      </>
                    )}

                    <div className={styles.field}>
                      <span className={styles['field-label']}>{t('Writeback.presetValue')}</span>
                      <WritebackValueField
                        target={target}
                        value={target.defaultValue}
                        disabled={disabled}
                        onChange={(defaultValue) => updateTarget(idx, { defaultValue })}
                      />
                      {issue && <span className={styles['field-error']}>{t(`Writeback.issue.${issue}`)}</span>}
                    </div>

                    <label className={styles.field}>
                      <span className={styles['field-label']}>{t('Writeback.allowOverride')}</span>
                      <div className={styles['bool-field']}>
                        <Switch
                          size="small"
                          disabled={disabled}
                          checked={target.allowOverride}
                          onChange={(allowOverride) => updateTarget(idx, { allowOverride })}
                        />
                        <span className={styles['bool-label']}>
                          {t(target.allowOverride ? 'Writeback.overrideEnabled' : 'Writeback.overrideLocked')}
                        </span>
                      </div>
                    </label>

                    {numericBoundsSupported && (
                      <div className={styles.bounds}>
                        <label className={styles.field}>
                          <span className={styles['field-label']}>{t('Writeback.minBound')}</span>
                          <InputNumber
                            disabled={disabled}
                            status={inverted ? 'error' : undefined}
                            aria-invalid={inverted}
                            style={{ width: '100%' }}
                            placeholder={t('Writeback.optional')}
                            value={target.min ?? null}
                            onChange={(v) => updateTarget(idx, { min: v === null ? undefined : v })}
                          />
                        </label>
                        <label className={styles.field}>
                          <span className={styles['field-label']}>{t('Writeback.maxBound')}</span>
                          <InputNumber
                            disabled={disabled}
                            status={inverted ? 'error' : undefined}
                            aria-invalid={inverted}
                            style={{ width: '100%' }}
                            placeholder={t('Writeback.optional')}
                            value={target.max ?? null}
                            onChange={(v) => updateTarget(idx, { max: v === null ? undefined : v })}
                          />
                        </label>
                        {inverted && (
                          <span role="alert" className={styles['field-error']}>
                            {t('dataQuality.range.invalid')}
                          </span>
                        )}
                      </div>
                    )}
                  </div>
                </div>
              );
            })}
          </>
        )}
      </div>
      {spec.transport === 'mqtt-publish' && source && hasRuntimeID(source.id) && (
        <LiveMqttTopicPicker
          open={mqttPickerOpen}
          sourceId={source.id}
          mode="writeback"
          onClose={() => setMqttPickerOpen(false)}
          onSelectWritebackTopic={(topic, samplePayload) => {
            const cleanTopic = topic.replace(/^\/+/, '');
            if (!cleanTopic || cleanTopic.includes('+') || cleanTopic.includes('#')) return;
            const resourceRef = `mqtt:${cleanTopic}`;
            if (selectedRefs.has(resourceRef)) return;
            let parsedDefault: unknown = {};
            let kind: WritebackValueKind = 'json';
            const trimmed = samplePayload.trim();
            if (trimmed) {
              try {
                const parsed = JSON.parse(trimmed);
                if (typeof parsed === 'boolean') {
                  kind = 'boolean';
                  parsedDefault = parsed;
                } else if (typeof parsed === 'number' && Number.isFinite(parsed)) {
                  kind = 'number';
                  parsedDefault = parsed;
                } else if (typeof parsed === 'string') {
                  kind = 'string';
                  parsedDefault = parsed;
                } else {
                  kind = 'json';
                  parsedDefault = parsed;
                }
              } catch {
                kind = 'string';
                parsedDefault = trimmed;
              }
            }
            const existing = new Set(spec.targets.map((item) => item.id));
            const label = cleanTopic.split('/').filter(Boolean).pop() || cleanTopic;
            onChange({
              ...spec,
              targets: [
                ...spec.targets,
                {
                  id: sanitizeTargetId(label, existing),
                  label,
                  resourceRef,
                  valueKind: kind,
                  defaultValue: parsedDefault,
                  allowOverride: true,
                },
              ],
            });
          }}
        />
      )}
    </div>
  );
};

export default WritebackEditor;
