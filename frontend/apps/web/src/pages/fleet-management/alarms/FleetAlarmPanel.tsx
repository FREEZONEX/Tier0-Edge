import { hasRuntimeID } from '../../../apis/core-api/runtime-int64.ts';
import { useCallback, useMemo, useState, useEffect } from 'react';
import { isEqual } from 'lodash-es';
import {
  alarmRequiresInterval,
  dataAlarmKinds,
  getAlarmRules,
  getLocalAlarmRules,
  putAlarmRule,
  putLocalAlarmRule,
  runtimeAlarmKinds,
  type AlarmRule,
} from '@/apis/core-api/fleet-alarms';
import { fleetNativeSources } from '@/apis/core-api/fleet-native-sources';
import { isProgramDocument, sourceStreamApi, type Stream } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import FleetAlarmDataRule, { type PointDrafts } from './FleetAlarmDataRule';
import FleetAlarmDataRules, { type RenderAlarmRule } from './FleetAlarmDataRules';
import FleetAlarmRule from './FleetAlarmRule';
import FleetAlarmHistory from './FleetAlarmHistory';
import FleetAlarmRuntimeRules from './FleetAlarmRuntimeRules';
import { alarmRuleKey, alarmStateFits, defaultRule, useAlarmRead } from './alarm-targets';
import SourceWatchAlarm from './SourceWatchAlarm';
import styles from './FleetAlarms.module.scss';

interface StreamAlarmProps {
  stream: Stream;
  nodeId?: string;
  canWrite: boolean;
  canWriteSources?: boolean;
  initialRuleId?: string;
  initialInstanceId?: string;
  onGotoRule?: (streamId: string, ruleId?: string) => void;
  initialCollectionId?: string;
  initialRecordId?: string;
}

export default function FleetAlarmPanel({ stream, nodeId, ...props }: StreamAlarmProps) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const streamId = stream.id;
  const api = useMemo(() => (nodeId ? fleetNativeSources(nodeId).api : sourceStreamApi), [nodeId]);
  const loadStream = useCallback(
    (signal: AbortSignal) => api.stream(streamId, { signal, _noMessage: true }),
    [api, streamId]
  );
  const active = useAlarmRead(hasRuntimeID(stream.activeVersion) && !stream.manifest ? loadStream : undefined);
  const published = stream.manifest ? stream : active.data;
  if (!hasRuntimeID(stream.activeVersion)) return <p className={styles.alarmNotice}>{t('publishFirst')}</p>;
  if (active.loading)
    return (
      <span role="status" className={styles.muted}>
        {common('loading')}
      </span>
    );
  if (active.failed)
    return (
      <div role="alert" className={styles.alarmNotice}>
        {t('streamLoadFailed')}{' '}
        <button type="button" onClick={active.refresh}>
          {t('refresh')}
        </button>
      </div>
    );
  if (!published?.manifest || !hasRuntimeID(published.activeVersion)) {
    return <p className={styles.alarmNotice}>{t('manifestUnavailable')}</p>;
  }
  return (
    <StreamAlarmRules
      key={JSON.stringify([
        nodeId,
        streamId,
        published.activeVersion,
        props.initialRuleId,
        props.initialInstanceId,
        props.initialCollectionId,
        props.initialRecordId,
      ])}
      {...props}
      stream={published}
      nodeId={nodeId}
    />
  );
}

function StreamAlarmRules({
  stream,
  nodeId,
  canWrite,
  canWriteSources = canWrite,
  initialRuleId,
  initialInstanceId,
  onGotoRule,
  initialCollectionId,
  initialRecordId,
}: StreamAlarmProps) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const streamId = String(stream.id);
  const isHost = useBaseStore((state) => state.systemInfo?.cluster?.isHost === true);
  const [drafts] = useState<PointDrafts>(() => new Map());
  useEffect(() => {
    const beforeUnload = (event: BeforeUnloadEvent) => {
      if (drafts.size) event.preventDefault();
    };
    window.addEventListener('beforeunload', beforeUnload);
    return () => window.removeEventListener('beforeunload', beforeUnload);
  }, [drafts]);
  const [entryId, setEntryId] = useState<string>();
  const [openRule, setOpenRule] = useState<string>();
  const [confirmedRules, setConfirmedRules] = useState<AlarmRule[]>([]);
  const loadRules = useCallback(
    (signal: AbortSignal) =>
      nodeId ? getAlarmRules(nodeId, signal, { streamId }) : getLocalAlarmRules({ streamId }, signal),
    [nodeId, streamId]
  );
  const configuration = useAlarmRead(loadRules);
  const rules = useMemo(() => {
    const latest = new Map((configuration.data?.items ?? []).map((rule) => [rule.id, rule]));
    for (const rule of confirmedRules) {
      if ((latest.get(rule.id)?.revision ?? 0) <= rule.revision) latest.set(rule.id, rule);
    }
    return [...latest.values()];
  }, [configuration.data, confirmedRules]);
  const staleIds = new Set(configuration.data?.staleRuleIds);
  const target = initialRuleId ? rules.find((rule) => rule.id === initialRuleId) : undefined;
  const runtimeTarget = target && !dataAlarmKinds.some((kind) => kind === target.kind);
  const entries = stream.manifest?.entries ?? [];
  const selectedEntry = entryId ?? target?.binding.entryId;
  const entry = entries.find((item) => item.id === selectedEntry) ?? (entries.length === 1 ? entries[0] : undefined);
  const localOutputs =
    stream.manifest?.topics?.filter((topic) => topic.access !== 'read' && topic.location !== 'cloud') ?? [];
  const showWrite =
    localOutputs.length > 0 || rules.some((rule) => rule.kind === 'streamWrite' && rule.binding.entryId === entry?.id);
  const showPoints =
    localOutputs.some((topic) => topic.space !== 'legacy') ||
    !!initialRecordId ||
    rules.some((rule) => dataAlarmKinds.some((kind) => kind === rule.kind));
  const sourceIds = hasPermission(ButtonPermission['uns.sources'])
    ? new Set(entries.flatMap((item) => (item.kind === 'source-event' && item.sourceId ? [item.sourceId] : [])))
    : [];
  const initialView = runtimeTarget ? (target.kind === 'streamWrite' ? 'streamWrite' : 'streamExecution') : undefined;
  const binding = entry ? { streamId, versionId: String(stream.activeVersion), entryId: entry.id } : undefined;
  const paused = stream.status === 'disabled' || stream.executionState === 'disabled';
  const statusNote = paused
    ? t('streamPaused')
    : stream.executionState && stream.executionState !== 'ready'
      ? t('streamNotReady')
      : undefined;
  const readOnly = !canWrite || !configuration.data || configuration.loading || configuration.failed;
  const activeDocument = stream.activeDocument;
  const aliases = new Map(
    activeDocument && isProgramDocument(activeDocument)
      ? activeDocument.sources?.map(({ sourceId, alias }) => [sourceId, alias] as const)
      : []
  );
  const periodicSources = stream.manifest?.sources
    ?.filter(({ resources }) => resources?.some((ref) => ref.startsWith('opcua:') || ref.startsWith('modbus:')))
    .map(({ id }) => ({ value: id, label: aliases.get(id) || id }));
  const renderRule: RenderAlarmRule = (kind, binding, options) => {
    const dataKind = dataAlarmKinds.find((candidate) => candidate === kind);
    const key = alarmRuleKey(kind, binding);
    const matching = rules.filter((item) => alarmRuleKey(item.kind, item.binding) === key);
    const stored =
      options?.persisted ??
      matching.find((item) => item.id === initialRuleId) ??
      matching.find(
        (item) =>
          item.binding.versionId === binding.versionId && item.binding.unit === binding.unit && !staleIds.has(item.id)
      ) ??
      matching[0];
    const rule = stored ?? defaultRule(kind, binding, options?.intervalMs);
    const sourceOptions = kind === 'missing' && options?.intervalMs ? periodicSources : undefined;
    const canRebind =
      !!stored &&
      !options?.stale &&
      (staleIds.has(stored.id) ||
        stored.binding.versionId !== binding.versionId ||
        stored.binding.unit !== binding.unit);
    const stale = options?.stale || canRebind;
    const editorKey = options?.stale ? `${key}/previous` : key;
    const open = openRule === undefined ? !!target && target.id === rule.id : openRule === editorKey;
    const draftId = `${editorKey}/${rule.revision}`;
    const save = async (next: AlarmRule) => {
      // 未变更通知目标时省略该字段，由后端保留原绑定，避免重新校验已停用的连接器。
      const value = isEqual(next.recipients, rule.recipients) ? { ...next, recipients: undefined } : next;
      const request = dataKind ? { _noMessage: true } : undefined;
      const result = nodeId
        ? await putAlarmRule(nodeId, value, { streamId }, request)
        : await putLocalAlarmRule({ streamId }, value, request);
      drafts.delete(draftId);
      setOpenRule('');
      setConfirmedRules((items) => [...items.filter((item) => item.id !== result.id), result]);
      if (stale) configuration.refresh();
    };
    const rebind = canRebind
      ? () => {
          const changedUnit = rule.binding.unit !== binding.unit;
          const usesInterval = alarmRequiresInterval(kind);
          const incompatibleState =
            kind === 'state' &&
            options?.stateField &&
            rule.stateValue !== undefined &&
            !alarmStateFits(rule.stateValue, options.stateField);
          const sourceId = kind === 'missing' ? rule.binding.sourceId : undefined;
          const incompatibleSource = !!sourceId && !sourceOptions?.some(({ value }) => value === sourceId);
          return save({
            ...rule,
            binding: sourceId && !incompatibleSource ? { ...binding, sourceId } : binding,
            enabled:
              !changedUnit &&
              !incompatibleState &&
              !incompatibleSource &&
              (!usesInterval || !!options?.intervalMs) &&
              rule.enabled,
            expectedIntervalMs: usesInterval ? options?.intervalMs : rule.expectedIntervalMs,
            ...(changedUnit ? { high: undefined, low: undefined, hysteresis: 0, rateLimit: undefined } : {}),
            ...(incompatibleState ? { stateValue: undefined, delayMs: 0 } : {}),
            ...(incompatibleSource ? { delayMs: 0 } : {}),
          });
        }
      : undefined;
    const props = { rule, readOnly, stale, onRebind: rebind, onApply: save };
    if (dataKind) {
      return (
        <FleetAlarmDataRule
          key={draftId}
          drafts={drafts}
          draftId={draftId}
          kind={dataKind}
          intervalMs={options?.intervalMs}
          fleet={Boolean(nodeId) || isHost}
          stateField={options?.stateField}
          sourceOptions={sourceOptions}
          onRefresh={configuration.refresh}
          nodeId={nodeId}
          title={options?.title}
          displayUnit={options?.displayUnit}
          samplingMs={options?.samplingMs}
          statusNote={statusNote}
          workspace={options?.workspace}
          actionSlot={options?.actionSlot}
          settingsOpen={!!options?.workspace || open}
          onToggleSettings={() => setOpenRule(open ? '' : editorKey)}
          {...props}
        />
      );
    }
    const runtimeKind = runtimeAlarmKinds.find((candidate) => candidate === kind);
    return (
      runtimeKind && (
        <FleetAlarmRule
          key={`${editorKey}/${rule.revision}`}
          {...props}
          rule={{ ...rule, kind: runtimeKind }}
          statusNote={statusNote}
        />
      )
    );
  };
  return (
    <div className={styles.alarms} aria-busy={configuration.loading}>
      {configuration.failed && (
        <div role="alert" className={styles.alarmNotice}>
          {t('rulesLoadFailed')}{' '}
          <button type="button" onClick={configuration.refresh}>
            {t('refresh')}
          </button>
        </div>
      )}
      {!canWrite && !configuration.failed && (
        <div role="status" className={styles.alarmNotice}>
          {t('readOnly')}
        </div>
      )}
      {!!configuration.data?.droppedObservations && (
        <div role="alert" className={styles.alarmNotice}>
          {t('observationsDropped', { count: configuration.data.droppedObservations })}
        </div>
      )}
      {configuration.loading && !configuration.data ? (
        <div role="status" className={styles.alarmNotice}>
          {common('loading')}
        </div>
      ) : (
        <div className={styles.runtime}>
          <FleetAlarmDataRules
            key={JSON.stringify([target?.id, entry?.id])}
            nodeId={nodeId}
            stream={stream}
            entry={entry}
            rules={rules}
            renderRule={renderRule}
            readOnly={readOnly}
            target={runtimeTarget ? undefined : target}
            initialCollectionId={initialCollectionId}
            initialRecordId={initialRecordId}
            showPoints={showPoints}
            onBatchSaved={configuration.refresh}
            initialView={!nodeId && initialInstanceId ? 'history' : initialView}
            history={
              !nodeId && onGotoRule && (showPoints || initialInstanceId) ? (
                <FleetAlarmHistory
                  nodeId=""
                  localStreamId={streamId}
                  localStreamName={stream.name}
                  instanceId={initialInstanceId}
                  onGotoRule={onGotoRule}
                  canAcknowledge={canWrite}
                />
              ) : undefined
            }
            onEntryChange={(id) => {
              setEntryId(id);
              setOpenRule('');
            }}
            navigation={(active, onSelect) => (
              <FleetAlarmRuntimeRules
                active={active}
                onSelect={onSelect}
                showWrite={showWrite}
                sourceIds={[...sourceIds]}
                aliases={aliases}
              />
            )}
          >
            {(active) => (
              <>
                {!binding && (active === 'streamExecution' || active === 'streamWrite') && (
                  <span className={styles.muted}>{t('chooseEntry')}</span>
                )}
                <div hidden={active !== 'streamExecution'}>{binding && renderRule('streamExecution', binding)}</div>
                {showWrite && (
                  <div hidden={active !== 'streamWrite'}>{binding && renderRule('streamWrite', binding)}</div>
                )}
                {[...sourceIds].map((sourceId) => (
                  <div key={sourceId} hidden={active !== sourceId}>
                    <SourceWatchAlarm sourceId={sourceId} nodeId={nodeId} canWrite={canWriteSources} />
                  </div>
                ))}
              </>
            )}
          </FleetAlarmDataRules>
        </div>
      )}
    </div>
  );
}
