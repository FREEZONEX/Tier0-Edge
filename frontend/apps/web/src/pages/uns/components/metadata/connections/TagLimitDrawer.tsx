import { useCallback, useMemo, useState } from 'react';
import { Alert, App, Button, Checkbox, Drawer, Form, InputNumber, Select, Space, Spin, Typography } from 'antd';
import type { ConnectStream, ConnectWorkspaceData } from '@/apis/core-api/connect-workspace';
import {
  alarmSeverities,
  getAlarmRules,
  getLocalAlarmRules,
  putAlarmRule,
  putLocalAlarmRule,
  type AlarmPoint,
  type AlarmSeverity,
} from '@/apis/core-api/fleet-alarms';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useTranslate } from '@/hooks';
import { recordSampleSchema, useAlarmRead } from '@/pages/fleet-management/alarms/alarm-targets';
import { measurementUnit } from '@/pages/fleet-management/alarms/alarm-preview';
import type { FlowTagRow } from './flow-tag-table';
import type { TagLiveValue } from './flow-tag-values';
import { loadTagValues } from './load-tag-values';
import {
  indexRules,
  limitChange,
  limitsFor,
  numericField,
  pointKey,
  prepareLimitTargets,
  sampledTag,
  singleInput,
  singleOutput,
  targetGroup,
  type LimitTarget,
  type PointRules,
} from './tag-alarms';

type RuleIndex = Map<string, { index: Map<string, PointRules>; output?: AlarmPoint } | null>;

async function readRules(nodeId: string | undefined, streams: ConnectStream[], signal: AbortSignal) {
  const result: RuleIndex = new Map();
  for (let i = 0; i < streams.length; i += 4) {
    signal.throwIfAborted();
    await Promise.all(
      streams.slice(i, i + 4).map(async (stream) => {
        const streamId = String(stream.id);
        const version = String(stream.activeVersion);
        const query = {
          streamId,
          points: singleInput(stream) ? { page: 1, size: 1, search: '', activeVersion: version } : undefined,
        };
        try {
          const snapshot = nodeId
            ? await getAlarmRules(nodeId, signal, query)
            : await getLocalAlarmRules(query, signal);
          result.set(streamId, {
            index: indexRules(snapshot.items ?? [], snapshot.staleRuleIds ?? [], version),
            output: singleOutput(snapshot.pointPage, version),
          });
        } catch {
          result.set(streamId, null);
        }
      })
    );
  }
  return result;
}

export function useTagRules(data: ConnectWorkspaceData, rows: FlowTagRow[], visible: boolean) {
  const { nodeId } = useSourceStreamScope();
  const streamIds = JSON.stringify(
    [...new Set(visible ? rows.filter(sampledTag).map((row) => String(row.streamId)) : [])].sort()
  );
  const request = useCallback(
    (signal: AbortSignal) => {
      const ids = new Set<string>(JSON.parse(streamIds));
      return readRules(
        nodeId,
        data.streams.filter((s) => ids.has(String(s.id))),
        signal
      );
    },
    [data.streams, nodeId, streamIds]
  );
  return useAlarmRead(streamIds === '[]' ? undefined : request);
}

function resolveTargets(
  data: ConnectWorkspaceData,
  rows: FlowTagRow[],
  readings: Record<string, TagLiveValue>,
  rules: RuleIndex
) {
  const streams = new Map(data.streams.map((s) => [s.id, s]));
  const collections = new Map(data.resources.filter((r) => r.kind === 'collection').map((c) => [c.id, c]));
  const targets: LimitTarget[] = [];
  for (const row of rows) {
    const stream = row.streamId && streams.get(row.streamId);
    const collection = row.targetCollectionId && collections.get(row.targetCollectionId);
    const snapshot = rules.get(String(row.streamId));
    const output = snapshot?.output;
    const record = readings[row.key];
    const recordId =
      record?.source === 'sample'
        ? record.recordId
        : output?.collectionId === row.targetCollectionId
          ? output?.id
          : undefined;
    if (
      !stream ||
      !stream.editable ||
      !stream.activeVersion ||
      !stream.alarmEntryId ||
      !collection ||
      !snapshot ||
      !recordId
    )
      continue;
    const streamId = String(stream.id);
    const { index } = snapshot;
    const { schema } = recordSampleSchema(collection, {
      data:
        record && Object.hasOwn(record, 'sampleSchema')
          ? { sampleSchema: record.sampleSchema }
          : output?.id === recordId
            ? output.data
            : {},
    });
    const field = numericField(schema?.properties);
    if (!field) continue;
    const [key, spec] = field;
    const point = index.get(pointKey(streamId, collection.id, recordId));
    const existing = limitsFor(point);
    if (point?.stale || (!existing && point?.rules.some((rule) => rule.kind === 'threshold'))) continue;
    const binding = {
      streamId,
      versionId: String(stream.activeVersion),
      entryId: stream.alarmEntryId,
      collectionId: collection.id,
      recordId,
      field: key,
      unit: spec.unit || undefined,
    };
    if (
      existing &&
      (existing.binding.entryId !== binding.entryId ||
        existing.binding.field !== key ||
        existing.binding.unit !== binding.unit)
    )
      continue;
    targets.push({
      name: row.name === recordId ? row.name : row.name + ' → ' + recordId,
      binding,
      unit: measurementUnit(key, spec.unit, record?.unit ?? output?.data.unit),
      existing,
    });
  }
  return targets;
}

export function TagLimitDrawer({
  data,
  rows,
  onClose,
  onSaved,
}: {
  data: ConnectWorkspaceData;
  rows: FlowTagRow[];
  onClose: () => void;
  onSaved: () => void;
}) {
  const t = useTranslate();
  const { dataAction } = useSourceStreamScope();
  const [saving, setSaving] = useState(false);
  const rules = useTagRules(data, rows, true);
  const readPoints = useCallback(
    async (signal: AbortSignal) => {
      const grouped = new Map<string, FlowTagRow[]>();
      for (const row of rows) {
        if (!row.targetCollectionId) continue;
        const group = grouped.get(row.targetCollectionId) ?? [];
        group.push(row);
        grouped.set(row.targetCollectionId, group);
      }
      const result: Record<string, TagLiveValue> = {};
      for (const [id, group] of grouped) {
        for (let i = 0; i < group.length; i += 40) {
          signal.throwIfAborted();
          Object.assign(result, await loadTagValues(id, group.slice(i, i + 40), signal, dataAction, undefined, true));
        }
      }
      return result;
    },
    [rows, dataAction]
  );
  const points = useAlarmRead(readPoints);
  const targets = useMemo(
    () => (points.data && rules.data ? resolveTargets(data, rows, points.data, rules.data) : []),
    [data, rows, points.data, rules.data]
  );
  const failed = rules.failed || points.failed || (rules.data && Array.from(rules.data.values()).includes(null));
  return (
    <Drawer
      open
      width={480}
      title={t('FlowTagTable.alarmSettings')}
      onClose={onClose}
      closable={!saving}
      maskClosable={!saving}
      keyboard={!saving}
    >
      {rules.loading || points.loading ? (
        <Spin />
      ) : failed ? (
        <Alert
          type="error"
          message={t('fleet.alarm.rulesLoadFailed')}
          action={
            <Button
              onClick={() => {
                rules.refresh();
                points.refresh();
              }}
            >
              {t('common.refresh')}
            </Button>
          }
        />
      ) : !targets.length ? (
        <Alert type="info" message={t('FlowTagTable.noLimits')} />
      ) : (
        <LimitForm
          targets={targets}
          count={rows.length}
          saving={saving}
          setSaving={setSaving}
          onClose={onClose}
          onSaved={onSaved}
        />
      )}
    </Drawer>
  );
}

function LimitForm({
  targets,
  count,
  saving,
  setSaving,
  onClose,
  onSaved,
}: {
  targets: LimitTarget[];
  count: number;
  saving: boolean;
  setSaving: (value: boolean) => void;
  onClose: () => void;
  onSaved: () => void;
}) {
  const t = useTranslate();
  const { message } = App.useApp();
  const { nodeId } = useSourceStreamScope();
  const single = count === 1 ? targets[0] : undefined;
  const [group, setGroup] = useState(() => targetGroup(targets[0]));
  const [update, setUpdate] = useState(!!single);
  const [low, setLow] = useState(single?.existing?.low);
  const [high, setHigh] = useState(single?.existing?.high);
  const [severity, setSeverity] = useState<AlarmSeverity | undefined>(
    single?.existing?.severity ?? (single ? 'warning' : undefined)
  );
  const [failures, setFailures] = useState<LimitTarget[]>();
  const groups = new Map(targets.map((target) => [targetGroup(target), target]));
  const unit = groups.get(group)?.unit;
  const selected = failures ?? prepareLimitTargets(targets, group, update);
  const existing = selected.filter((target) => target.existing).length;
  const invalid = selected.some((target) => !limitChange(target, low, high, severity));
  const submit = async () => {
    if (!selected.length || invalid || saving) return;
    setSaving(true);
    const failed: LimitTarget[] = [];
    for (const target of selected) {
      const next = { ...limitChange(target, low, high, severity)!, recipients: undefined };
      const scope = { streamId: target.binding.streamId! };
      try {
        if (nodeId) await putAlarmRule(nodeId, next, scope, { _noMessage: true });
        else await putLocalAlarmRule(scope, next, { _noMessage: true });
      } catch {
        failed.push(target);
      }
    }
    setSaving(false);
    onSaved();
    if (failed.length) setFailures(failed);
    else {
      message.success(t('FlowTagTable.savedLimits', { count: selected.length }));
      onClose();
    }
  };
  const label = (target: LimitTarget) => [target.binding.field, target.unit].filter(Boolean).join(' · ');
  return (
    <Form layout="vertical" disabled={saving} onFinish={submit}>
      <Form.Item>
        {groups.size > 1 ? (
          <Select
            aria-label={t('FlowTagTable.measurement')}
            disabled={saving || !!failures}
            value={group}
            options={Array.from(groups, ([value, target]) => ({ value, label: label(target) }))}
            onChange={(value) => {
              setGroup(value);
              setLow(undefined);
              setHigh(undefined);
              setUpdate(false);
            }}
          />
        ) : (
          <Typography.Text strong>
            {single ? single.name + ' · ' : ''}
            {label(targets[0])}
          </Typography.Text>
        )}
      </Form.Item>
      {!single && !failures && !!selected.length && (
        <Form.Item>
          <details>
            <summary>{t('FlowTagTable.selectedTags', { count: selected.length })}</summary>
            <ul>
              {selected.map(({ binding, name }) => (
                <li key={JSON.stringify(binding)}>{name}</li>
              ))}
            </ul>
          </details>
        </Form.Item>
      )}
      <Space align="start" wrap>
        <Form.Item label={t('fleet.alarm.lowLimit')} htmlFor="tag-alarm-low">
          <InputNumber
            style={{ width: 176 }}
            id="tag-alarm-low"
            value={low ?? null}
            onChange={(value) => setLow(value ?? undefined)}
            suffix={unit}
            placeholder={t('fleet.alarm.optionalLimit')}
          />
        </Form.Item>
        <Form.Item label={t('fleet.alarm.highLimit')} htmlFor="tag-alarm-high">
          <InputNumber
            style={{ width: 176 }}
            id="tag-alarm-high"
            value={high ?? null}
            onChange={(value) => setHigh(value ?? undefined)}
            suffix={unit}
            placeholder={t('fleet.alarm.optionalLimit')}
          />
        </Form.Item>
      </Space>
      <Form.Item label={t('fleet.alarm.severity')} htmlFor="tag-alarm-severity">
        <Select
          id="tag-alarm-severity"
          value={severity}
          placeholder={t('FlowTagTable.keepSeverity')}
          allowClear={!single}
          onChange={setSeverity}
          options={alarmSeverities.map((value) => ({ value, label: t('fleet.alarm.' + value) }))}
        />
      </Form.Item>
      {!single && !failures && targets.some((target) => targetGroup(target) === group && target.existing) && (
        <Form.Item>
          <Checkbox checked={update} onChange={(event) => setUpdate(event.target.checked)}>
            {t('FlowTagTable.replaceLimits')}
          </Checkbox>
        </Form.Item>
      )}
      <Form.Item>
        {failures ? (
          <Alert
            type="error"
            message={t('FlowTagTable.failedLimits', { count: failures.length })}
            description={failures.map((target) => target.name).join(', ')}
          />
        ) : !single ? (
          <Typography.Text>
            {t('FlowTagTable.limitSummary', {
              create: selected.length - existing,
              update: existing,
              skip: count - selected.length,
            })}
          </Typography.Text>
        ) : (
          single.existing &&
          !single.existing.enabled && <Typography.Text type="secondary">{t('fleet.alarm.inactive')}</Typography.Text>
        )}
        {invalid && (
          <div>
            <Typography.Text type={low == null && high == null ? 'secondary' : 'danger'}>
              {t(low == null && high == null ? 'fleet.alarm.thresholdRequired' : 'fleet.alarm.invalidLimits')}
            </Typography.Text>
          </div>
        )}
      </Form.Item>
      <Space>
        <Button onClick={onClose}>{t('common.cancel')}</Button>
        <Button type="primary" loading={saving} htmlType="submit" disabled={saving || invalid || !selected.length}>
          {failures
            ? t('UnsMeta.retry')
            : single
              ? t(single.existing ? 'common.save' : 'fleet.alarm.saveEnable')
              : t('FlowTagTable.applyLimits', { count: selected.length })}
        </Button>
      </Space>
    </Form>
  );
}
