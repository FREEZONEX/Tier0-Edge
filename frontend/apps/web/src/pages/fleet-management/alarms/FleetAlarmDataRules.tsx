import { type ReactNode, useCallback, useId, useMemo, useState } from 'react';
import PointBatch from './PointBatch';
import AlarmOptions from './AlarmOptions';
import { Alert, Button, Empty, Pagination, Spin, Typography } from 'antd';
import { Search } from '@carbon/icons-react';
import { useDebounce } from 'ahooks';
import {
  alarmKindLabelKey,
  getAlarmPoints,
  type AlarmBinding,
  type AlarmKind,
  type AlarmPoint,
  type AlarmRule,
  dataAlarmKinds,
} from '@/apis/core-api/fleet-alarms';
import { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import type { ProgramEntry, Stream } from '@/apis/core-api/source-stream';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { formatTagPrimaryLabel } from '@/pages/uns/components/metadata/connections/flow-tag-values';
import { recordName } from '@/pages/uns/components/metadata/data-values';
import { canReadUnsMetadata } from '@/pages/uns/metadata-permission';
import { useBaseStore } from '@/stores/base';
import {
  alarmQualityInterval,
  alarmStateField,
  localAlarmMetadata,
  recordSampleSchema,
  streamOutputCollections,
  useAlarmRead,
  type AlarmStateField,
} from './alarm-targets';
import { measurementUnit, preferredField } from './alarm-preview';
import styles from './FleetAlarms.module.scss';

const RECORD_PAGE_SIZE = 20;
const NUMERIC_TYPES = new Set(['integer', 'number']);
const FLAT_SIGNAL_TYPES = new Set(['integer', 'number', 'boolean', 'string']);
const dataKind = (kind: AlarmKind) => dataAlarmKinds.some((candidate) => candidate === kind);
const pointKey = (collectionId: string, recordId: string) => JSON.stringify([collectionId, recordId]);
const pointLabel = (record: AlarmPoint) => {
  const name = recordName(record);
  const tagCode =
    [record.data.tagCode, record.data.nodeId, record.data.address].find(
      (value): value is string => typeof value === 'string' && !!value.trim()
    ) || '';
  return formatTagPrimaryLabel({ name: name === record.id && tagCode ? '' : name, tagCode });
};

export type RenderAlarmRule = (
  kind: AlarmKind,
  binding: AlarmBinding,
  options?: {
    title?: string;
    displayUnit?: string;
    samplingMs?: number;
    workspace?: boolean;
    actionSlot?: HTMLDivElement | null;
    intervalMs?: number;
    persisted?: AlarmRule;
    stale?: boolean;
    stateField?: AlarmStateField;
  }
) => ReactNode;

interface RecordWorkspaceProps {
  collections: UnsMetadata[];
  nodeId?: string;
  initialCollectionId?: string;
  stream: Stream;
  entry?: ProgramEntry;
  rules: AlarmRule[];
  renderRule: RenderAlarmRule;
  readOnly: boolean;
  target?: AlarmRule;
  initialRecordId?: string;
}

function PreviousRule({ rule, renderRule }: { rule: AlarmRule; renderRule: RenderAlarmRule }) {
  const label = [rule.binding.recordId, rule.binding.field].filter(Boolean).join(' / ');
  return (
    <div className={styles['previous-rule']}>
      {label && <Typography.Text type="secondary">{label}</Typography.Text>}
      {renderRule(rule.kind, rule.binding, { persisted: rule, stale: true })}
    </div>
  );
}

function pointOptions(
  stream: Stream,
  entry: ProgramEntry | undefined,
  currentRecord: AlarmPoint | undefined,
  collection: UnsMetadata | undefined,
  field?: string
) {
  const streamId = String(stream.id);
  const collectionId = currentRecord?.collectionId;
  const result = currentRecord && collection ? recordSampleSchema(collection.data, currentRecord) : undefined;
  const schema = result?.schema;
  const sampleFields = Object.entries(schema?.properties ?? {});
  const selectedField = preferredField(sampleFields, field);
  const unit = selectedField && measurementUnit(selectedField[0], selectedField[1].unit, currentRecord?.data.unit);
  const versionId = String(stream.activeVersion);
  const baseBinding = { streamId, versionId, entryId: entry?.id, collectionId };
  const intervalMs = entry?.kind === 'interval' && entry.intervalMs ? entry.intervalMs : undefined;
  const qualityIntervalMs = alarmQualityInterval(stream, entry);
  const measurement =
    selectedField && currentRecord
      ? {
          ...baseBinding,
          recordId: currentRecord.id,
          field: selectedField[0],
          unit: selectedField[1].unit || undefined,
        }
      : undefined;
  const numeric = selectedField && NUMERIC_TYPES.has(selectedField[1].type);
  const flat = selectedField && FLAT_SIGNAL_TYPES.has(selectedField[1].type);
  const stateField = selectedField && alarmStateField(selectedField[1]);
  const title = [currentRecord && pointLabel(currentRecord).primary, selectedField?.[1].title || selectedField?.[0]]
    .filter(Boolean)
    .join(' / ');
  const choices: Parameters<RenderAlarmRule>[] = [];
  if (currentRecord && entry && schema) {
    if (measurement && numeric) choices.push(['threshold', measurement]);
    choices.push(['quality', { ...baseBinding, recordId: currentRecord.id }]);
    if (measurement) {
      choices.push(['missing', measurement, { intervalMs }]);
      if (stateField) choices.push(['state', measurement, { stateField }]);
      if (numeric) choices.push(['rate', measurement]);
      choices.push(['stale', measurement]);
      if (qualityIntervalMs && flat) choices.push(['flat', measurement, { intervalMs: qualityIntervalMs }]);
      if (qualityIntervalMs) choices.push(['frequency', measurement, { intervalMs: qualityIntervalMs }]);
    }
  }
  return { result, schema, sampleFields, selectedField, unit, qualityIntervalMs, title, choices };
}

export default function FleetAlarmDataRules({
  showPoints,
  onBatchSaved,
  navigation,
  children,
  initialView,
  history,
  onEntryChange,
  nodeId,
  initialCollectionId,
  stream,
  entry,
  rules,
  renderRule,
  readOnly,
  target: linkedRule,
  initialRecordId,
}: Omit<RecordWorkspaceProps, 'collections'> & {
  showPoints: boolean;
  onBatchSaved: () => void;
  navigation: (active: string, onSelect: (id: string) => void) => ReactNode;
  children: (active: string) => ReactNode;
  initialView?: 'streamExecution' | 'streamWrite' | 'history';
  history?: ReactNode;
  onEntryChange: (id: string) => void;
}) {
  const t = useTranslate('fleet.alarm');
  const tCommon = useTranslate('common');
  const user = useBaseStore((state) => state.currentUserInfo);
  const authEnable = useBaseStore((state) => state.systemInfo?.authEnable);
  const metadataAllowed = canReadUnsMetadata(user, authEnable);
  const metadata = useMemo(() => (nodeId ? fleetMetadata(nodeId) : localAlarmMetadata), [nodeId]);
  const manifest = stream.manifest;
  const loadCollections = useCallback(
    (signal: AbortSignal) => (manifest ? streamOutputCollections(manifest, metadata, signal) : Promise.resolve([])),
    [manifest, metadata]
  );
  const collectionQuery = useAlarmRead(showPoints && metadataAllowed && manifest ? loadCollections : undefined);
  const collections = collectionQuery.data ?? [];
  const previousTarget =
    linkedRule &&
    collectionQuery.data &&
    (!manifest?.entries?.some((item) => item.id === linkedRule.binding.entryId) ||
      !collections.some((item) => item.id === linkedRule.binding.collectionId));

  const target = !previousTarget && linkedRule?.binding.entryId === entry?.id ? linkedRule : undefined;
  const [requested, onSelect] = useState<string>();
  const entries = manifest?.entries ?? [];
  const pointRules = rules.filter((rule) => dataKind(rule.kind) && rule.binding.streamId === String(stream.id));
  const pointStatus = !metadataAllowed ? (
    <Alert type="info" message={tCommon('noPermissionMessage')} />
  ) : collectionQuery.failed ? (
    <Alert
      type="error"
      message={t('collectionLoadFailed')}
      action={<Button onClick={collectionQuery.refresh}>{t('refresh')}</Button>}
    />
  ) : !collectionQuery.loading && !collections.length && (pointRules.length || initialRecordId) ? (
    <Alert type="info" message={t('pointUnavailable')} />
  ) : null;
  const [filterTable, setFilterTable] = useState<string>();
  const [hasRules, setHasRules] = useState<boolean>();
  const headingId = useId();
  const [actionSlot, setActionSlot] = useState<HTMLDivElement | null>(null);
  const [chosenKinds, setChosenKinds] = useState<Record<string, AlarmKind>>({});
  const targetBinding = target?.binding;
  const recordId = targetBinding?.recordId ?? initialRecordId;
  const [query, setQuery] = useState('');
  const search = useDebounce(query.trim(), { wait: 200 });
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(RECORD_PAGE_SIZE);
  const linkedCollection = targetBinding?.collectionId ?? initialCollectionId;
  const [locate, setLocate] = useState(!!(recordId && linkedCollection));
  const [selection, select] = useState<{ id: string; collectionId: string; field?: string } | undefined>(
    recordId && linkedCollection
      ? { id: recordId, collectionId: linkedCollection, field: targetBinding?.field }
      : undefined
  );
  const streamId = String(stream.id);
  const loadRecords = useCallback(
    (signal: AbortSignal) =>
      getAlarmPoints(
        nodeId,
        streamId,
        {
          page,
          size: pageSize,
          search,
          collectionId: filterTable,
          hasRules,
          ...(locate ? { locate: recordId, locateCollectionId: linkedCollection } : {}),
        },
        signal
      ),
    [nodeId, streamId, pageSize, page, search, filterTable, hasRules, locate, recordId, linkedCollection]
  );
  const records = useAlarmRead(collections.length ? loadRecords : undefined, hasRules === undefined ? 0 : rules.length);
  const recordRows = records.data?.list ?? [];
  const selectedRecord =
    selection && recordRows.find((row) => row.id === selection.id && row.collectionId === selection.collectionId);
  const currentRecord =
    selectedRecord ??
    (locate
      ? undefined
      : (recordRows.find((record) => {
          const collection = collections.find((item) => item.id === record.collectionId);
          return collection && recordSampleSchema(collection.data, record).schema;
        }) ?? recordRows[0]));
  const selectedId = currentRecord?.id;
  const collectionId = currentRecord?.collectionId;
  const collection = collections.find((item) => item.id === collectionId);
  const { result, schema, sampleFields, selectedField, unit, qualityIntervalMs, title, choices } = pointOptions(
    stream,
    entry,
    currentRecord,
    collection,
    selectedRecord ? selection?.field : undefined
  );
  const recordRules = rules.filter(
    (rule) =>
      dataKind(rule.kind) &&
      rule.binding.streamId === streamId &&
      rule.binding.entryId === entry?.id &&
      rule.binding.collectionId === collectionId
  );
  const currentRecordRules = recordRules.filter((rule) => rule.binding.recordId === selectedId);
  const recordCounts = new Map<string, number>();
  for (const rule of rules) {
    const b = rule.binding;
    if (dataKind(rule.kind) && b.streamId === streamId && b.collectionId && b.recordId) {
      const key = pointKey(b.collectionId, b.recordId);
      recordCounts.set(key, (recordCounts.get(key) ?? 0) + 1);
    }
  }
  const fieldCounts = new Map<string, number>();
  for (const rule of currentRecordRules) {
    const field = rule.binding.field;
    if (field) fieldCounts.set(field, (fieldCounts.get(field) ?? 0) + 1);
  }
  const isStale = (rule: AlarmRule) => {
    if (!rule.binding.field) return !schema;
    const candidate = sampleFields.find(([key]) => key === rule.binding.field)?.[1];
    if (!candidate) return true;
    if (rule.kind === 'state') return !alarmStateField(candidate);
    if (rule.kind === 'flat') return !qualityIntervalMs || !FLAT_SIGNAL_TYPES.has(candidate.type);
    if (rule.kind === 'frequency') return !qualityIntervalMs;
    return (rule.kind === 'threshold' || rule.kind === 'rate') && !NUMERIC_TYPES.has(candidate.type);
  };
  const missingLinked = locate && !!records.data && !currentRecord;
  const missingTarget = missingLinked ? target : undefined;
  const previous = currentRecord
    ? currentRecordRules.filter((rule) => (rule.enabled || rule.id === target?.id) && isStale(rule))
    : missingTarget
      ? [missingTarget]
      : [];
  const stored = ([kind, binding]: Parameters<RenderAlarmRule>) =>
    currentRecordRules.find((r) => r.kind === kind && r.binding.field === binding.field);
  const scope = JSON.stringify([entry?.id, collectionId, selectedId, selectedField?.[0]]);
  const visible = readOnly ? choices.filter(stored) : choices;
  const initial =
    selectedId === targetBinding?.recordId &&
    collectionId === targetBinding?.collectionId &&
    (!targetBinding?.field || targetBinding.field === selectedField?.[0])
      ? target?.kind
      : undefined;
  const selected =
    visible.find(([kind]) => kind === (chosenKinds[scope] ?? initial)) ??
    visible.find(stored) ??
    (selectedField?.[1].type === 'boolean' ? visible.find(([kind]) => kind === 'state') : undefined) ??
    visible[0];
  const label = currentRecord && pointLabel(currentRecord);
  const countBadge = (count: number) =>
    count > 0 && (
      <span className={styles['configured-count']} aria-label={t('configuredCount', { count })}>
        {t('configuredShort', { count })}
      </span>
    );
  const batch = requested === 'batch' && !nodeId && !!entry;
  const resetPage = () => {
    if (!batch) onSelect('points');
    setPage(1);
    setLocate(false);
  };
  const total = records.data?.total ?? 0;
  const multipleCollections = collections.length > 1;
  const loadingPoints = collectionQuery.loading || records.loading;
  const hasPoints = showPoints && (loadingPoints || !!collections.length || !!pointStatus || !!previousTarget);
  const preferPoints = hasPoints && (metadataAllowed || !!recordId);
  const active =
    requested ?? initialView ?? (previousTarget ? 'previous' : preferPoints ? 'points' : 'streamExecution');
  const pointsActive = active === 'points';
  const canShowHistory = metadataAllowed && !!history;
  const historyActive = canShowHistory && active === 'history';
  const isData = pointsActive || batch || active === 'summary' || active === 'previous';
  const controls = (
    <div className={styles['record-controls']}>
      <div className={styles.search}>
        <Search size={16} />
        <input
          type="search"
          aria-label={t('recordSearch')}
          title={t('recordSearch')}
          placeholder={t('pointSearch')}
          value={query}
          maxLength={256}
          onChange={(e) => {
            setQuery(e.target.value);
            resetPage();
          }}
        />
      </div>
      {multipleCollections && (
        <select
          className={styles.select}
          aria-label={t('pointTable')}
          value={filterTable ?? ''}
          onChange={(e) => {
            setFilterTable(e.target.value || undefined);
            resetPage();
          }}
        >
          <option value="">{t('pointTable')}</option>
          {collections.map((item) => (
            <option key={item.id} value={item.id}>
              {item.data.name || item.id}
            </option>
          ))}
        </select>
      )}
      <AlarmOptions
        label={t('pointAlarms')}
        value={hasRules === undefined ? 'all' : String(hasRules)}
        options={[
          { value: 'all', label: tCommon('all') },
          { value: 'true', label: tCommon('configured') },
          { value: 'false', label: tCommon('unconfigured') },
        ]}
        onChange={(value) => {
          setHasRules(value === 'all' ? undefined : value === 'true');
          resetPage();
        }}
      />
    </div>
  );
  const pagination = total > RECORD_PAGE_SIZE && (
    <Pagination
      className={styles['record-pagination']}
      size="small"
      simple={!batch}
      current={records.data?.page ?? page}
      pageSize={pageSize}
      total={total}
      showSizeChanger
      pageSizeOptions={[20, 50, 100]}
      onChange={(next, size) => {
        if (!batch) onSelect('points');
        setPage(size !== pageSize ? 1 : next);
        setPageSize(size);
        setLocate(false);
        select(undefined);
      }}
    />
  );
  return (
    <>
      {(hasPoints || canShowHistory) && (
        <div className={styles.modeSlot}>
          <AlarmOptions
            label={t('title')}
            value={historyActive ? 'history' : isData ? 'points' : 'streamExecution'}
            options={[
              ...(hasPoints ? [{ value: 'points', label: t('pointAlarms') }] : []),
              { value: 'streamExecution', label: t('runtimeRules') },
              ...(canShowHistory ? [{ value: 'history', label: t('history') }] : []),
            ]}
            onChange={(value) => onSelect(value)}
          />
          {!nodeId && isData && !!entry && !!collections.length && (batch || !readOnly) && (
            <div className={styles.actions}>
              <button
                type="button"
                onClick={() => {
                  onSelect(batch ? 'points' : 'batch');
                  setLocate(false);
                  if (!batch) setPage(1);
                }}
              >
                {t(batch ? 'single' : 'batch')}
              </button>
            </div>
          )}
        </div>
      )}
      {historyActive && history}
      {batch && entry && (
        <section className={styles.batch} aria-label={t('batch')}>
          <div className={styles.batchFilters}>{controls}</div>
          <PointBatch
            key={JSON.stringify([streamId, stream.activeVersion, entry.id, query, filterTable, hasRules])}
            streamId={streamId}
            filter={{
              entryId: entry.id,
              versionId: String(stream.activeVersion),
              collectionId: filterTable,
              search,
              hasRules,
            }}
            pagination={pagination}
            rows={recordRows}
            rules={pointRules}
            total={total}
            loading={loadingPoints || search !== query.trim()}
            disabled={readOnly}
            failed={records.failed}
            retry={records.refresh}
            label={pointLabel}
            fieldFor={(row) => {
              const table = collections.find((item) => item.id === row.collectionId);
              const schema = table && recordSampleSchema(table.data, row).schema;
              const field = preferredField(Object.entries(schema?.properties ?? {}));
              return (
                field && {
                  key: field[0],
                  unit: measurementUnit(field[0], field[1].unit, row.data.unit),
                  type: field[1].type,
                }
              );
            }}
            onSaved={() => {
              onBatchSaved();
              records.refresh();
            }}
            openPoint={(row) => {
              select({ id: row.id, collectionId: row.collectionId });
              onSelect('points');
            }}
          />
        </section>
      )}
      <div className={styles['record-workspace']} style={historyActive || batch ? { display: 'none' } : undefined}>
        <aside className={styles['record-sidebar']} aria-label={t('streamAlarms')}>
          {entries.length !== 1 && (
            <select
              className={styles.select}
              aria-label={t('entry')}
              value={entry?.id ?? ''}
              disabled={!entries.length}
              onChange={(e) => onEntryChange(e.target.value)}
            >
              <option value="" disabled>
                {t('chooseEntry')}
              </option>
              {entries.map((item) => (
                <option key={item.id} value={item.id}>
                  {item.id}
                </option>
              ))}
            </select>
          )}

          {!batch && isData && hasPoints && (
            <>
              <div className={styles.pointHeading}>
                <h3>
                  {t('pointName')}
                  {records.data && <span>{total}</span>}
                </h3>
                {!!collections.length && !!pointRules.length && (
                  <button type="button" aria-pressed={active === 'summary'} onClick={() => onSelect('summary')}>
                    {t('allPointRules')} ({pointRules.length})
                  </button>
                )}
              </div>
              {previousTarget && (
                <button
                  type="button"
                  className={styles.target}
                  aria-pressed={active === 'previous'}
                  onClick={() => onSelect('previous')}
                >
                  {t('needsBinding')}
                </button>
              )}
              {!!collections.length && (
                <>
                  {controls}
                  {!!recordRows.length && (
                    <ul className={styles['record-list']}>
                      {recordRows.map((record) => {
                        const key = pointKey(record.collectionId, record.id);
                        const active = currentRecord === record;
                        const collectionName = collections.find((item) => item.id === record.collectionId)?.data.name;
                        const { primary, secondaryCode } = pointLabel(record);

                        const subtitle = [secondaryCode, multipleCollections && (collectionName || record.collectionId)]
                          .filter(Boolean)
                          .join(' · ');
                        return (
                          <li key={key} className={styles['record-item']}>
                            <button
                              type="button"
                              className={styles['record-button']}
                              aria-pressed={active && pointsActive}
                              onClick={() => {
                                onSelect('points');
                                if (!active || !selectedRecord)
                                  select({ id: record.id, collectionId: record.collectionId });
                              }}
                            >
                              <span
                                className={styles['record-label']}
                                title={subtitle ? `${primary} · ${subtitle}` : primary}
                              >
                                {primary}
                                {subtitle && <small>{subtitle}</small>}
                              </span>
                              {countBadge(recordCounts.get(key) ?? 0)}
                            </button>
                          </li>
                        );
                      })}
                    </ul>
                  )}
                  {pagination}
                </>
              )}
            </>
          )}
          {!isData && navigation(active, onSelect)}
        </aside>
        <div className={styles.detail}>
          {children(active)}
          {isData && pointStatus}
          {isData && records.failed && !records.loading && (
            <Alert
              type="error"
              showIcon
              message={t('recordLoadFailed')}
              action={
                <Button size="small" onClick={records.refresh}>
                  {t('refresh')}
                </Button>
              }
            />
          )}
          {active === 'summary' && (
            <>
              <h3>{t('pointAlarms')}</h3>
              <PointRuleList
                nodeId={nodeId}
                stream={stream}
                entry={entry}
                readOnly={readOnly}
                collections={collections}
                rules={pointRules}
                renderRule={renderRule}
              />
            </>
          )}
          {previousTarget && linkedRule && active === 'previous' && (
            <PreviousRule rule={linkedRule} renderRule={renderRule} />
          )}
          {pointsActive && (
            <section className={styles['rule-surface']} aria-labelledby={currentRecord ? headingId : undefined}>
              {missingLinked && !target && <Alert type="info" showIcon message={t('pointUnavailable')} />}
              {currentRecord && (
                <div className={styles['measurement-heading']}>
                  <div className={styles.identity}>
                    <div>
                      <h2 id={headingId}>{label?.primary}</h2>
                      {label?.secondaryCode && <small title={label.secondaryCode}>{label.secondaryCode}</small>}
                    </div>
                    <div>
                      {sampleFields.length === 1 &&
                        selectedField &&
                        (selectedField[0] !== 'value' || selectedField[1].title || unit) && (
                          <span>{[selectedField[1].title || selectedField[0], unit].filter(Boolean).join(' · ')}</span>
                        )}
                      {sampleFields.length > 1 && (
                        <select
                          aria-label={t('fieldSelect')}
                          value={selectedField?.[0] ?? ''}
                          onChange={(e) =>
                            select({
                              id: currentRecord.id,
                              collectionId: currentRecord.collectionId,
                              field: e.target.value,
                            })
                          }
                        >
                          <option value="" disabled>
                            {t('fieldSelect')}
                          </option>
                          {sampleFields.map(([key, field]) => (
                            <option key={key} value={key}>
                              {[
                                field.title || key,
                                measurementUnit(key, field.unit, currentRecord.data.unit),
                                fieldCounts.has(key) && t('configuredShort', { count: fieldCounts.get(key) }),
                              ]
                                .filter(Boolean)
                                .join(' · ')}
                            </option>
                          ))}
                        </select>
                      )}
                      {!!qualityIntervalMs && <span>{t('cadence', { seconds: qualityIntervalMs / 1000 })}</span>}
                    </div>
                  </div>
                  {selected && (
                    <select
                      className={styles.ruleSelect}
                      aria-label={t('chooseRuleType')}
                      value={selected[0]}
                      onChange={(event) => {
                        const kind = event.target.value as AlarmKind;
                        setChosenKinds((current) => ({ ...current, [scope]: kind }));
                      }}
                    >
                      {visible.map((choice) => {
                        const kind = choice[0];
                        const rule = stored(choice);
                        return (
                          <option key={kind} value={kind}>
                            {t(kind === 'quality' ? 'recordQuality' : alarmKindLabelKey(kind))}
                            {rule && kind !== selected[0] && ` · ${t(rule.enabled ? 'ruleOn' : 'ruleOff')}`}
                          </option>
                        );
                      })}
                    </select>
                  )}
                  <div ref={setActionSlot} />
                </div>
              )}
              {!currentRecord && loadingPoints && (
                <div className={styles.pointStatus} role="status">
                  <Spin size="small" delay={150} />
                  {tCommon('loading')}
                </div>
              )}
              {!currentRecord && records.data && !loadingPoints && !records.failed && !missingLinked && (
                <div className={styles.pointStatus} role="status">
                  {t('noRecords')}
                </div>
              )}
              {currentRecord && !entry && <Typography.Text type="secondary">{t('chooseEntry')}</Typography.Text>}
              {currentRecord && entry && (
                <>
                  {!schema && (
                    <Alert
                      type={result?.invalid ? 'warning' : 'info'}
                      showIcon
                      message={t(result?.invalid ? 'schemaInvalid' : 'noSampleSchema')}
                    />
                  )}
                  {readOnly && choices.length > 0 && !visible.length && !previous.length && (
                    <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('emptyRules')} />
                  )}
                  {selected &&
                    renderRule(selected[0], selected[1], {
                      ...selected[2],
                      workspace: true,
                      actionSlot,
                      title: selected[0] === 'quality' ? label?.primary : title,
                      displayUnit: selected[0] === 'threshold' || selected[0] === 'rate' ? unit : undefined,
                      samplingMs: qualityIntervalMs,
                    })}
                </>
              )}
              {previous.map((rule) => (
                <PreviousRule key={rule.id} rule={rule} renderRule={renderRule} />
              ))}
            </section>
          )}
        </div>
      </div>
    </>
  );
}

function PointRuleList({ nodeId, stream, collections, rules, renderRule }: RecordWorkspaceProps) {
  const t = useTranslate('fleet.alarm');
  const [page, setPage] = useState(1);
  const streamId = String(stream.id);
  const loadPoints = useCallback(
    (signal: AbortSignal) =>
      getAlarmPoints(nodeId, streamId, { page, size: RECORD_PAGE_SIZE, search: '', hasRules: true }, signal),
    [nodeId, streamId, page]
  );
  const points = useAlarmRead(loadPoints, rules.length);
  if (points.failed)
    return (
      <Alert
        type="error"
        showIcon
        message={t('recordLoadFailed')}
        action={<Button onClick={points.refresh}>{t('refresh')}</Button>}
      />
    );
  if (!points.data) return <Spin className={styles['scope-status']} />;
  const entries = stream.manifest?.entries ?? [];
  const byId = new Map(points.data.list.map((point) => [pointKey(point.collectionId, point.id), point]));
  return (
    <div>
      {rules.map((rule) => {
        const { collectionId, recordId, entryId, field } = rule.binding;
        const point = collectionId && recordId ? byId.get(pointKey(collectionId, recordId)) : undefined;
        if (!point) return null;
        const entry = entries.find((item) => item.id === entryId);
        const collection = collections.find((item) => item.id === collectionId);
        const { choices, unit, title, qualityIntervalMs } = pointOptions(stream, entry, point, collection, field);
        const choice = choices.find(([kind, binding]) => kind === rule.kind && binding.field === field);
        const pointTitle = [
          entries.length > 1 && entryId,
          collections.length > 1 && collection?.data.name,
          !field ? pointLabel(point).primary : title,
        ]
          .filter(Boolean)
          .join(' / ');
        return renderRule(rule.kind, choice?.[1] ?? rule.binding, {
          ...choice?.[2],
          persisted: rule,
          stale: !choice,
          title: pointTitle,
          displayUnit: rule.kind === 'threshold' || rule.kind === 'rate' ? unit : undefined,
          samplingMs: qualityIntervalMs,
        });
      })}
      {!points.data.list.length && <Alert type="info" message={t('pointUnavailable')} />}
      <Pagination
        size="small"
        hideOnSinglePage
        current={points.data.page}
        total={points.data.total}
        pageSize={RECORD_PAGE_SIZE}
        showSizeChanger={false}
        onChange={setPage}
      />
    </div>
  );
}
